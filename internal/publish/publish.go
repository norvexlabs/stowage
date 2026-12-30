// Package publish puts a project's releases on its registry and manages them there: ship, verify,
// promote, yank, prune and the release listing.
//
// Ship is idempotent. Every image carries its inputs digest as an annotation; an image whose tag
// already carries the same digest is left alone, one found under another release's tag is
// re-tagged, and only the rest is built. On an immutable channel, a tag that exists with other
// inputs is refused before anything is written. The channel pointer moves last, after the release
// verified.
package publish

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"golang.org/x/sync/errgroup"

	"github.com/norvexlabs/stowage/internal/digest"
	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/installerbin"
	"github.com/norvexlabs/stowage/internal/lock"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/version"
)

// BuildRequest is one image to build.
type BuildRequest struct {
	Image string // the spec's images key
	// Version is the project version, passed as graph.VersionArg when the Dockerfile reads it.
	Version string
	Inputs  string
	// Recipe is the Dockerfile of an image Stowage itself supplies (the front, the OS bundle);
	// nil for a spec image. It is built with Context, a directory, or with an empty context.
	Recipe  []byte
	Context string
	// Large marks a build whose export is gigabytes (the OS bundle): it is refused in a work
	// directory in memory.
	Large bool
}

// RecipeStage names the final stage of every recipe Stowage supplies (BuildRequest.Recipe), the
// only stage of one that installs from a distribution's archive: the build takes it fresh, or from
// the cache for the UTC day at most (DockerBuilder.RecipeCache).
const RecipeStage = "image"

// Builder builds a project image. The cleanup function is always safe to call.
type Builder interface {
	Build(ctx context.Context, p *project.Project, r BuildRequest) (v1.Image, func(), error)
}

// Publisher acts on one project's registry.
type Publisher struct {
	// SignedReadBack is the waits between reads of a signature or an attestation just written
	// that the registry does not serve yet (nil: signedReadBack); a test shortens them.
	SignedReadBack []time.Duration
	Project        *project.Project
	// Registry writes with the publisher's credentials; Upstream reads pinned upstream images;
	// Anonymous reads with no account, as an install does when registry.pull is none (nil checks
	// nothing).
	Registry, Upstream, Anonymous *registry.Client
	Builder                       Builder
	// Parts are the artifacts other jobs built, published in place of a build (nil: none was handed
	// over).
	Parts *Parts
	// building is set while a job of a split ship makes its part: nothing is signed or attested, and
	// a build's result goes to its part.
	building *building
	// Signer signs and checks every image and release manifest when the project configures
	// signing; it is required then.
	Signer Signer
	// SBOM makes an image's SBOM, which a signing project attests on every image, the installer and
	// the OS bundle; it is required then.
	SBOM SBOMMaker
	// Scan scans a release's SBOMs for the audit gate (spec audit) before a channel points at it;
	// it is required then. AuditOverride, when set, is the publisher's reason to publish past a
	// finding the gate refuses: recorded on the release manifest it writes (AuditOverrideAnnotation).
	Scan *sbom.Scanner
	// VEX judges the Go binaries a signed release's artifacts carry, for the VEX each ship and
	// promotion attests beside their SBOMs (nil: none is made).
	VEX            VEXJudge
	AuditOverride  string
	StowageVersion string
	// Installer is the installer executable per platform every release's installer image is made
	// of, one image each (the OS bundle carries the target's); Pull is the pull account baked into
	// them (nil when registry.pull is not a token).
	Installer installerbin.Set
	Pull      *payload.Account
	// Disks makes the OS bundle's disk images, and WorkDir (on disk) holds the bundle's build
	// context: both are needed for a project with the kairos shape.
	Disks   DiskMaker
	WorkDir string
	// Cloud registers the disks of cloud_publish's clouds as images; CloudVars are each cloud's
	// settings, a cloud without any not uploaded to.
	Cloud     CloudUploader
	CloudVars map[string]map[string]string
	// CloudErr, when set, refuses a ship or a promote (the clouds' settings could not be read);
	// the other commands never register an image.
	CloudErr error
	// Deleter deletes a manifest by digest (registry.delete); nil is the registry's distribution
	// API.
	Deleter Deleter
	// checkDisksOf is the release tag whose disks the running ship published: verify checks them
	// before the channel's set names them.
	checkDisksOf string
	// marked are the held marks this run made (markHeld): a ship or a yank sweeps those alone.
	marked []name.Tag
	// snap is the tags a prune's removals judge holders by (nil: none, each untag reads them).
	snap tagSnapshot
	// imageConfigs are the linux/amd64 configs of the images of the release being shipped, by
	// digest, which its installer carries (installerFiles).
	imageConfigs map[string][]byte
	// lastIndex is the installer index installerIndex made last, by what it was made of: a ship
	// making the kept release's again has it.
	lastIndex struct {
		key [sha256.Size]byte
		idx v1.ImageIndex
	}
	// indexes is, by digest, the manifests each index read by manifestsOf names (nil for an
	// image), and whether a manifest a HEAD or an index's entry described is an index (index):
	// content by digest never changes, so each index is read once per run, and an image never.
	indexes struct {
		sync.Mutex
		of    map[v1.Hash][]v1.Descriptor
		index map[v1.Hash]bool
	}
	// layers is, by what an installer image's layer is made of (installerLayer), its sums and
	// compressed stream: read once per run, never its tar.
	layers struct {
		sync.Mutex
		of map[[sha256.Size]byte]layerSums
	}
	// trusted is, by repo@digest, what the running ship found signed (verify) and the SBOM it
	// found attested by a trusted key (attestation): a positive answer holds for the ship, so each
	// artifact's signatures and attestation are read and checked once there — not again by the
	// release's verification or the audit gate. each is, by "sign "/"attest " and repo@digest,
	// what it found signed or attested by each signing key. A negative answer or a failure is
	// never kept; nil maps (outside a ship) keep nothing, so every other command reads the
	// registry each time.
	trusted struct {
		sync.Mutex
		signed   map[string]bool
		attested map[string][]byte
		each     map[string]bool
	}
	Now     func() time.Time
	Log     io.Writer
	logging sync.Mutex // one line at a time to Log
	making  sync.Mutex // one SBOM made at a time: syft holds an image's file list in memory
	// Step, when set, is told each step of a ship (or a promote) as it starts, by name, in order:
	// a terminal's checklist. It never writes to Log.
	Step func(name string)
}

func (p *Publisher) logf(format string, a ...any) {
	if p.Log != nil {
		p.logging.Lock()
		defer p.logging.Unlock()
		fmt.Fprintf(p.Log, format+"\n", a...)
	}
}

// step tells Step the ship's step name starts.
func (p *Publisher) step(name string) {
	if p.Step != nil {
		p.Step(name)
	}
}

// imageName is an image's repository under the registry prefix.
func (p *Publisher) imageName(image string) string { return p.Project.Spec.Name + "-" + image }

func (p *Publisher) imageRepo(image string) string {
	return p.Project.Spec.Registry.Prefix + "/" + p.imageName(image)
}

func (p *Publisher) releaseRepo() string {
	return p.Project.Spec.Registry.Prefix + "/" + p.Project.Spec.Name + "-release"
}

// Ref is a published release manifest and its digest.
type Ref struct {
	Manifest *release.Manifest
	Digest   v1.Hash
	// AuditOverride is the reason the release was published past its audit gate ("" for none).
	AuditOverride string
	// NodeInputs is its NodeInputsAnnotation, Untracked its UntrackedAnnotation ("" for a release
	// published without one).
	NodeInputs, Untracked string
}

// releaseRecords are the publisher's records on a release manifest's artifact beside its inputs
// digest, each an annotation when set: the audit override's reason, NodeInputsAnnotation and
// UntrackedAnnotation.
type releaseRecords struct{ override, nodes, untracked string }

// UntrackedAnnotation records on a release manifest's artifact each untracked file its images were
// built with (images.<key>.untracked), by "<key>/<path>": its SHA-256, " executable" after it for
// an executable one, or "absent" for one that was not there (JSON). The signature covers it, and
// no install reads it.
const UntrackedAnnotation = "dev.stowage.untracked"

func (p *Publisher) readRelease(ctx context.Context, tag string) (*Ref, error) {
	t, err := p.Registry.Tag(p.releaseRepo(), tag)
	if err != nil {
		return nil, err
	}
	a, d, err := p.Registry.GetArtifact(ctx, t, release.MediaType)
	if err != nil || a == nil {
		return nil, err
	}
	m, err := release.Decode(a.Data)
	if err == nil {
		err = m.Annotated(a.Annotations)
	}
	if ne, ok := errors.AsType[*release.NeedsError](err); ok {
		// A later Stowage published it: never passed over, as its release_seq and its tag count.
		return nil, fmt.Errorf("%s: %w: move stowage.lock to the Stowage that reads it (stowage lock --update)", t, ne)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", t, registry.ErrNotArtifact, err)
	}
	if m.Name != p.Project.Spec.Name {
		return nil, fmt.Errorf("%s: release of %q, not %q: %w", t, m.Name, p.Project.Spec.Name, registry.ErrNotArtifact)
	}
	return &Ref{Manifest: m, Digest: d, AuditOverride: a.Annotations[AuditOverrideAnnotation], NodeInputs: a.Annotations[NodeInputsAnnotation],
		Untracked: a.Annotations[UntrackedAnnotation]}, nil
}

// AuditOverrideAnnotation records on a release manifest's artifact the reason it was published past
// its audit gate: the signature covers it, and no install reads it.
const AuditOverrideAnnotation = "dev.stowage.audit-override"

// NodeInputsAnnotation records on a release manifest's artifact the inputs digest of each node of
// its build and of each field the digest hashes (nodeInputs, JSON): what names the nodes and
// fields that differ when the release is built again with other inputs. The signature covers it,
// and no install reads it.
const NodeInputsAnnotation = "dev.stowage.node-inputs"

// nodeInput is a node's entry in NodeInputsAnnotation.
type nodeInput struct {
	Inputs string            `json:"inputs"`
	Fields map[string]string `json:"fields"`
}

// nodeInputs is NodeInputsAnnotation's value for the graph g.
func nodeInputs(g *graph.Graph) (string, error) {
	m := map[string]nodeInput{}
	for _, n := range g.Nodes {
		m[n.ID] = nodeInput{n.Inputs, n.Fields}
	}
	b, err := json.Marshal(m) // its keys sorted
	return string(b), err
}

// inputsDiff names what differs between the release published (its NodeInputsAnnotation, was) and
// the graph g: each node whose inputs differ, with the fields that do ("installer: changelog");
// the release's own fields when no node of it differs. Empty when was is empty or unreadable (a
// release published without it): the refusal then names nothing more.
func inputsDiff(was string, g *graph.Graph) string {
	var old map[string]nodeInput
	if was == "" || json.Unmarshal([]byte(was), &old) != nil {
		return ""
	}
	fields := func(a, b map[string]string) string {
		var out []string
		keys := append(slices.Collect(maps.Keys(a)), slices.Collect(maps.Keys(b))...)
		slices.Sort(keys)
		for _, k := range slices.Compact(keys) {
			if a[k] != b[k] {
				out = append(out, k)
			}
		}
		return strings.Join(out, ", ")
	}
	var out []string
	seen := map[string]bool{}
	var rel graph.Node
	for _, n := range g.Nodes {
		seen[n.ID] = true
		o, ok := old[n.ID]
		switch {
		case n.Kind == graph.KindRelease:
			rel = n
		case !ok:
			out = append(out, n.ID+": new")
		case o.Inputs != n.Inputs:
			out = append(out, strings.TrimSuffix(n.ID+": "+fields(o.Fields, n.Fields), ": "))
		}
	}
	for _, id := range slices.Sorted(maps.Keys(old)) {
		if !seen[id] {
			out = append(out, id+": gone")
		}
	}
	if len(out) == 0 && old[rel.ID].Inputs != rel.Inputs {
		if f := fields(old[rel.ID].Fields, rel.Fields); f != "" {
			out = append(out, rel.ID+": "+f)
		}
	}
	return strings.Join(out, "; ")
}

// untracked says each image's untracked files (images.<key>.untracked), their SHA-256 or that one
// is absent, and refuses a required one absent, before anything is built. It returns
// UntrackedAnnotation's value, "" when no image declares one.
func (p *Publisher) untracked() (string, error) {
	sums := map[string]string{}
	for _, key := range p.Project.Spec.ImageNames() {
		img := p.Project.Spec.Images[key]
		for _, u := range img.Untracked {
			clean, abs, ok, err := spec.UntrackedFile(p.Project.Root, u.Path)
			if err != nil {
				return "", fmt.Errorf("images.%s.untracked: %w", key, err)
			}
			switch {
			case !ok && u.Required:
				return "", fmt.Errorf("images.%s.untracked: %s is required and absent: put it in the working tree (a hook ship takes it from there at the commit), or ship without requiring it", key, clean)
			case !ok:
				sums[key+"/"+clean] = "absent"
				p.logf("image %s: untracked %s is absent: built without it", key, clean)
			default:
				sum, mode, err := digest.FileSum(abs)
				if err != nil {
					return "", fmt.Errorf("images.%s.untracked: %s: %w", key, clean, err)
				}
				if mode == "x" {
					sum += " executable"
				}
				sums[key+"/"+clean] = sum
				p.logf("image %s: untracked %s %s", key, clean, sum)
			}
		}
	}
	if len(sums) == 0 {
		return "", nil
	}
	b, err := json.Marshal(sums) // its keys sorted
	return string(b), err
}

// writeRelease pushes m by digest, signs it, and only then moves tag to it: a release tag never
// holds an unsigned manifest of a signed project.
func (p *Publisher) writeRelease(ctx context.Context, tag string, m *release.Manifest, rec releaseRecords) (v1.Hash, error) {
	data, err := m.Encode()
	if err != nil {
		return v1.Hash{}, err
	}
	t, err := p.Registry.Tag(p.releaseRepo(), tag)
	if err != nil {
		return v1.Hash{}, err
	}
	ann := map[string]string{registry.InputsAnnotation: m.Inputs}
	for k, v := range m.Annotations() {
		ann[k] = v
	}
	for k, v := range map[string]string{AuditOverrideAnnotation: rec.override, NodeInputsAnnotation: rec.nodes, UntrackedAnnotation: rec.untracked} {
		if v != "" {
			ann[k] = v
		}
	}
	d, err := p.Registry.PushArtifact(ctx, t.Repository, registry.Artifact{
		Type: release.MediaType, Data: data,
		Annotations: ann,
	})
	if err != nil {
		return v1.Hash{}, err
	}
	if err := p.ensureReleaseSigned(ctx, d, m); err != nil {
		return v1.Hash{}, err
	}
	if err := p.Registry.Retag(ctx, d, t); err != nil {
		return v1.Hash{}, err
	}
	return v1.NewHash(d.DigestStr())
}

// auditPolicy is the spec's audit gate, checked before anything is built: nil when the project
// declares none. A gate that cannot judge (an unsigned project, no scanner, a database file that
// is not there, a policy or an allowlist that does not parse) stops the ship here.
func (p *Publisher) auditPolicy() (*sbom.Policy, error) {
	// The reason is recorded as written, less the blanks around it.
	given := p.AuditOverride != ""
	p.AuditOverride = strings.TrimSpace(p.AuditOverride)
	if given && p.AuditOverride == "" {
		return nil, errors.New("--audit-override: the reason is blank: say why the release is published past its gate")
	}
	pol := p.Project.Spec.Audit
	if pol == nil {
		if p.AuditOverride != "" {
			return nil, errors.New("--audit-override: the project declares no audit gate (audit), so there is nothing to override and no reason would be recorded")
		}
		return nil, nil
	}
	if !p.signed() {
		return nil, errors.New("audit: the project signs no release (signing): its releases carry no SBOM to audit")
	}
	if p.Scan == nil {
		return nil, errors.New("audit: no scanner is set")
	}
	if p.Scan.DB != "" {
		if _, err := os.Stat(p.Scan.DB); err != nil {
			return nil, fmt.Errorf("audit: the database: %w", err)
		}
	}
	min, on, err := sbom.FailOn(pol.FailOn)
	if err != nil || !on {
		return nil, fmt.Errorf("audit.fail_on %q: one of negligible, low, medium, high, critical", pol.FailOn)
	}
	policy := &sbom.Policy{FailOn: min, On: true, FixableOnly: pol.Fixable()}
	if pol.Allow != "" {
		path, err := spec.ProjectPath(p.Project.Root, pol.Allow)
		if err != nil {
			return nil, fmt.Errorf("audit.allow: %w", err)
		}
		doc, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("audit.allow: %w", err)
		}
		if policy.Allow, err = sbom.ParseAllowances(doc, p.Now()); err != nil {
			return nil, fmt.Errorf("audit.allow: %s: %w", pol.Allow, err)
		}
	}
	return policy, nil
}

// auditGate scans the SBOMs of a release's artifacts (m's) under policy (auditPolicy; nil: no
// gate), before the release manifest is written and before any release tag or channel moves to
// it. A disk carries its bundle's SBOM, which the bundle's scan judges. It returns the
// publisher's override reason when the gate refused a finding and AuditOverride accepted it, ""
// when the release passes. An artifact left unaudited is refused whatever the override: what is
// not scanned is not judged. unchanged is the published release m is, shipped again unchanged
// (nil for a manifest about to be written): its manifest is not written again, so an override is
// accepted only when one is recorded on it already, which stands; another reason is recorded on a
// new revision. Once the gate lets the release through (it passed, an override published it), it
// records that gate on the release's installer (recordGate) for the release's readers, whose
// audits take the allowances it held: a refused gate records nothing.
func (p *Publisher) auditGate(ctx context.Context, m *release.Manifest, policy *sbom.Policy, unchanged *Ref) (string, error) {
	judged, err := p.ensureVEX(ctx, m.Artifacts)
	if err != nil {
		return "", err
	}
	if policy == nil {
		return "", nil
	}
	tag := m.Tag
	// The gate applies the VEX this ship judged, never one attested before it: what could not be
	// judged now counts.
	judgedVEX := func(_ context.Context, d name.Digest) ([]byte, error) { return judged[d.String()], nil }
	all, err := p.auditTargets(ctx, m.Artifacts)
	if err != nil {
		return "", err
	}
	var targets []sbom.Target
	for _, t := range all {
		if !t.Disk {
			targets = append(targets, t)
		}
	}
	rep, err := sbom.Audit(ctx, p.attestation, judgedVEX, *p.Scan, targets, p.logf)
	if err != nil {
		return "", err
	}
	rep.Project, rep.Version, rep.Revision, rep.Channel, rep.Tag = m.Name, m.ProjectVersion, m.Revision, m.Channel, m.Tag
	g := rep.Judge(*policy, p.Now())
	for _, n := range g.Accepted() {
		p.logf("audit: %s", n)
	}
	for _, n := range g.Notes() {
		p.logf("audit: %s", n)
	}
	gerr := g.Err(*policy)
	if gerr == nil {
		p.logf("audit: %s passes (%d artifacts, %d findings accepted by audit.allow)", tag, len(rep.Subjects), g.Allowed)
		if p.AuditOverride != "" {
			p.logf("audit: --audit-override is not needed: nothing is recorded")
		}
		return p.letThrough(ctx, tag, all, *policy, "")
	}
	if p.Log != nil {
		_ = rep.PrintAll(p.Log)
	}
	where := "no channel moves to it"
	recorded := ""
	if unchanged != nil {
		recorded = unchanged.AuditOverride
		where = "this ship moves nothing (a channel already pointing at the release stays there)"
	}
	switch {
	case len(g.NotAudited) > 0:
		return "", fmt.Errorf("release %s: %w; %s: each artifact's SBOM must be attested and scanned (--audit-db FILE scans without grype's servers); no override publishes past it", tag, gerr, where)
	case p.AuditOverride == "" && recorded != "":
		return "", fmt.Errorf("release %s: %w; %s: it was published past its gate (%s): ship or promote it again with --audit-override REASON to keep that override, which stands (another reason is recorded on a new revision of the release, %d), or fix them", tag, gerr, where, recorded, m.Revision+1)
	case p.AuditOverride == "":
		return "", fmt.Errorf("release %s: %w; %s: fix them and ship again, accept one for a while in audit.allow, or ship or promote with --audit-override REASON (recorded in the release)", tag, gerr, where)
	case unchanged == nil:
		p.logf("audit: %s published past its gate (%v): %s", tag, gerr, p.AuditOverride)
		return p.letThrough(ctx, tag, all, *policy, p.AuditOverride)
	case recorded == "":
		return "", fmt.Errorf("release %s: %w; %s: it is published unchanged without an override, and its manifest is not written again to record one: publish a new revision of the release (%d) with --audit-override REASON (ship --revision %d; a promotion of it once the source channel holds it), or fix them", tag, gerr, where, m.Revision+1, m.Revision+1)
	default:
		p.logf("audit: %s past its gate (%v) by the override recorded on it: %s", tag, gerr, recorded)
		if p.AuditOverride != recorded {
			p.logf("audit: this ship's reason is not recorded (the release's manifest is not written again; a new revision records it): %s", p.AuditOverride)
		}
		return p.letThrough(ctx, tag, all, *policy, recorded)
	}
}

// letThrough records the gate policy a release (tag, its artifacts targets) passed, or was
// published past for override, on its installer's index, and returns override.
func (p *Publisher) letThrough(ctx context.Context, tag string, targets []sbom.Target, policy sbom.Policy, override string) (string, error) {
	if !p.signed() {
		return override, nil
	}
	d, ok := sbom.InstallerDigest(targets)
	if !ok {
		return "", fmt.Errorf("release %s: no installer to record its audit gate on", tag)
	}
	if err := p.recordGate(ctx, d, policy, override); err != nil {
		return "", fmt.Errorf("release %s: %w", tag, err)
	}
	return override, nil
}

// signed reports whether what the run writes is signed: the project signs its releases, and the run
// publishes.
func (p *Publisher) signed() bool { return p.building == nil && p.Project.Spec.Signs() }

// verifyOnce is check, the check of d's signature, its nil answer kept for the running ship
// (trusted).
func (p *Publisher) verifyOnce(d name.Digest, check func() error) error {
	p.trusted.Lock()
	ok := p.trusted.signed[d.String()]
	p.trusted.Unlock()
	if ok {
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	p.trusted.Lock()
	if p.trusted.signed != nil {
		p.trusted.signed[d.String()] = true
	}
	p.trusted.Unlock()
	return nil
}

// attestation is p.Signer.Attestation, a document it returns kept for the running ship (trusted).
func (p *Publisher) attestation(ctx context.Context, d name.Digest) ([]byte, error) {
	p.trusted.Lock()
	doc, ok := p.trusted.attested[d.String()]
	p.trusted.Unlock()
	if ok {
		return doc, nil
	}
	doc, err := p.Signer.Attestation(ctx, d)
	if err != nil {
		return nil, err
	}
	p.trusted.Lock()
	if p.trusted.attested != nil {
		p.trusted.attested[d.String()] = doc
	}
	p.trusted.Unlock()
	return doc, nil
}

// ensureSigned signs d with each signing key that has not, so a re-ship adds no signature, then
// checks each key's signature reads back — before the caller moves any tag to d. Each key, not
// any trusted one: an artifact an install checks by itself (the release manifest, a disk set's
// record) carries a signature every install trusts, after a run that failed between two keys
// too, and an artifact signed before a key was added gets that key's.
func (p *Publisher) ensureSigned(ctx context.Context, d name.Digest) error {
	return p.ensureEach(ctx, d, func() ([]int, error) { return p.Signer.SignedByEach(ctx, d) })
}

// signing is what is signed or attested on the digest d.
type signing struct {
	d  name.Digest
	do func(ctx context.Context) error
}

// signImage signs the image d and attests its SBOM (of its image for platform); what names it in
// an error.
func (p *Publisher) signImage(d name.Digest, platform, what string) signing {
	return signing{d, func(ctx context.Context) error {
		err := p.ensureSigned(ctx, d)
		if err == nil {
			err = p.ensureSBOM(ctx, d, platform)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	}}
}

// signers is how many digests are signed at once: a signature is mostly waiting for Sigstore's
// answers and for the registry to serve what was written.
const signers = 5

// signEach does each of all, those of different digests at once and those of one digest one after
// another, in order: a registry without the referrers API lists what refers to a digest in one
// index, read and written back by each signature, so two at once would lose one. The first failure
// stops the others and is the one returned: a key store or a Sigstore that does not answer is waited
// for once, not by each digest. No tag has moved, and a run again signs what is not.
func signEach(ctx context.Context, all []signing) error {
	of := map[string][]signing{}
	var order []string
	for _, s := range all {
		k := s.d.String()
		if of[k] == nil {
			order = append(order, k)
		}
		of[k] = append(of[k], s)
	}
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(signers)
	for _, k := range order {
		g.Go(func() error {
			for _, s := range of[k] {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := s.do(ctx); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return g.Wait()
}

// ensureReleaseSigned is ensureSigned of d, m's manifest: a workflow's signature made from another
// tag, which installs do not take, counts as none.
func (p *Publisher) ensureReleaseSigned(ctx context.Context, d name.Digest, m *release.Manifest) error {
	return p.ensureEach(ctx, d, func() ([]int, error) {
		return p.Signer.ReleaseSignedByEach(ctx, d, m.ProjectVersion, m.Revision)
	})
}

// ensureEach is ensureSigned, lacking being the signing keys whose signature d has not.
func (p *Publisher) ensureEach(ctx context.Context, d name.Digest, lackingKeys func() ([]int, error)) error {
	if !p.signed() {
		return nil
	}
	if p.Signer == nil {
		return errors.New("signing is configured and no signer is set: refusing to publish an unsigned artifact")
	}
	if p.eachDone("sign " + d.String()) {
		return nil
	}
	lacking, err := lackingKeys()
	if err != nil {
		return err
	}
	if len(lacking) > 0 {
		if err := p.Signer.Sign(ctx, d, lacking); err != nil {
			return fmt.Errorf("sign %s: %w", d, err)
		}
		if waited, err := p.readBack(ctx, func() error { return signedByEach(d, lackingKeys) }); err != nil {
			if errors.Is(err, ErrUnsigned) {
				return fmt.Errorf("signed %s, and the registry still serves no signature by each signing key%s: the registry may not serve it yet (run the ship again): %w", d, after(waited), err)
			}
			return fmt.Errorf("signed %s, and its signature could not be read back%s: %w", d, after(waited), err)
		}
		p.logf("signed %s", d)
	}
	p.markEach("sign "+d.String(), d, nil)
	return nil
}

// signedByEach is nil when d is signed by each signing key, an error wrapping ErrUnsigned when one
// lacks its signature.
func signedByEach(d name.Digest, lackingKeys func() ([]int, error)) error {
	lacking, err := lackingKeys()
	if err == nil && len(lacking) > 0 {
		err = fmt.Errorf("%s: %d of the signing keys: %w", d, len(lacking), ErrUnsigned)
	}
	return err
}

// eachDone reports whether the running ship found what (sign or attest, and the digest) done by
// each signing key.
func (p *Publisher) eachDone(what string) bool {
	p.trusted.Lock()
	defer p.trusted.Unlock()
	return p.trusted.each[what]
}

// markEach keeps, for the running ship, what done by each signing key: d signed by a trusted key
// (the signer refuses a key that is none of public_keys), or its SBOM doc attested.
func (p *Publisher) markEach(what string, d name.Digest, doc []byte) {
	p.trusted.Lock()
	defer p.trusted.Unlock()
	if p.trusted.each == nil {
		return
	}
	p.trusted.each[what] = true
	if doc == nil {
		p.trusted.signed[d.String()] = true
	} else {
		p.trusted.attested[d.String()] = doc
	}
}

// readBack runs read, the read of a signature or an attestation just written, again after each
// wait of readBackWaits while it fails with an answer a registry's read-after-write lag gives (no
// signature or attestation yet, a referrer listed and not served, a registry busy or not
// reachable: mayClear); any other answer (an account refused, a key that cannot be read) is
// returned at once. It returns the time waited. A cancelled context ends the wait.
func (p *Publisher) readBack(ctx context.Context, read func() error) (time.Duration, error) {
	waits := p.readBackWaits()
	var waited time.Duration
	for i := 0; ; i++ {
		err := read()
		if err == nil || i == len(waits) || !mayClear(err) {
			return waited, err
		}
		select {
		case <-ctx.Done():
			return waited, fmt.Errorf("waiting for it to read back: %w", ctx.Err())
		case <-time.After(waits[i]):
			waited += waits[i]
		}
	}
}

// mayClear reports whether err is an answer a registry gives while it does not serve what was
// just written: no signature or attestation yet, a manifest or blob not found (404), a registry
// busy (429, 5xx), a connection that failed or timed out (never a certificate refused, a proxy's
// refusal or a URL: those do not clear by waiting).
func mayClear(err error) bool {
	if errors.Is(err, ErrUnsigned) || errors.Is(err, ErrNoAttestation) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var te *transport.Error
	if errors.As(err, &te) {
		return te.StatusCode == http.StatusNotFound || te.StatusCode == http.StatusTooManyRequests || te.StatusCode >= 500
	}
	if errors.As(err, new(*net.OpError)) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout() && !errors.Is(err, context.DeadlineExceeded)
}

// after is " after d" for a wait d, "" for none.
func after(d time.Duration) string {
	if d == 0 {
		return ""
	}
	return " after " + d.String()
}

// readBackWaits is SignedReadBack, else signedReadBack.
func (p *Publisher) readBackWaits() []time.Duration {
	if p.SignedReadBack != nil {
		return p.SignedReadBack
	}
	return signedReadBack
}

// signedReadBack is the waits between reads of a signature just written: a minute in all.
var signedReadBack = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second, 30 * time.Second}

// ensureSBOMOf attests on d the SBOM attested on src (what names it), by each signing key that
// has not: d holds src's software — a disk its bundle's, an installer index its target image's —,
// so its SBOM is src's (or the one some keys already attested on d), read back attested.
func (p *Publisher) ensureSBOMOf(ctx context.Context, d, src name.Digest, what string) error {
	if !p.signed() {
		return nil
	}
	return p.ensureAttested(ctx, d, func() ([]byte, error) {
		doc, err := p.attestation(ctx, src)
		if err != nil {
			return nil, fmt.Errorf("the SBOM of %s %s, for %s: %w", what, src, d, err)
		}
		return doc, nil
	}, " ("+what+"'s)")
}

// ensureAttested attests d's SBOM by each signing key that has not: the document the others
// attested when some did (a digest carries one SBOM), else fresh's; then reads each back.
func (p *Publisher) ensureAttested(ctx context.Context, d name.Digest, fresh func() ([]byte, error), logSuffix string) error {
	if p.eachDone("attest " + d.String()) {
		return nil
	}
	doc, lacking, err := p.Signer.AttestedByEach(ctx, d)
	if err != nil {
		return err
	}
	if len(lacking) > 0 {
		if doc == nil {
			if doc, err = fresh(); err != nil {
				return err
			}
		}
		if err := p.Signer.Attest(ctx, d, doc, lacking); err != nil {
			return fmt.Errorf("attest the SBOM of %s: %w", d, err)
		}
		if waited, err := p.readBack(ctx, func() error {
			var lacking []int
			doc, lacking, err = p.Signer.AttestedByEach(ctx, d)
			if err == nil && len(lacking) > 0 {
				err = fmt.Errorf("%s: %d of the signing keys: %w", d, len(lacking), ErrNoAttestation)
			}
			return err
		}); err != nil {
			if errors.Is(err, ErrNoAttestation) {
				return fmt.Errorf("attested the SBOM of %s, and the registry still serves no attestation by each signing key%s: the registry may not serve it yet (run the ship again): %w", d, after(waited), err)
			}
			return fmt.Errorf("attested the SBOM of %s, and its attestation could not be read back%s: %w", d, after(waited), err)
		}
		p.logf("attested the SBOM of %s%s", d, logSuffix)
	}
	p.markEach("attest "+d.String(), d, doc)
	return nil
}

// SBOMMaker makes an image's SBOM (SPDX JSON) from the registry: of platform's image (os/arch),
// which an index resolves to.
type SBOMMaker interface {
	SBOM(ctx context.Context, d name.Digest, platform string) ([]byte, error)
}

// ensureSBOM attests the SBOM of d (its image for platform) by each signing key that has not, so a
// re-ship makes none, then checks each key's attestation reads back. A signing project's images,
// installer and OS bundle each carry one; the SBOM of a digest never changes: a key added attests
// the one the others did, and a later syft makes no new one.
func (p *Publisher) ensureSBOM(ctx context.Context, d name.Digest, platform string) error {
	if !p.signed() {
		return nil
	}
	if p.Signer == nil || p.SBOM == nil {
		return errors.New("signing is configured and no signer or SBOM maker is set: refusing to publish an image without its SBOM")
	}
	return p.ensureAttested(ctx, d, func() ([]byte, error) {
		if doc, err := p.Parts.sbomOf(d); err != nil || doc != nil {
			return doc, err
		}
		// Of a release made by several jobs, this one makes the installer alone: what another built
		// or took from upstream is read by the job that inspects it.
		if p.Parts != nil && !p.isInstaller(d) {
			return nil, fmt.Errorf("the SBOM of %s: the part %s holds none: run its job again (stowage inspect)", d, NodeInspect)
		}
		p.making.Lock()
		defer p.making.Unlock()
		doc, err := p.SBOM.SBOM(ctx, d, platform)
		if err != nil {
			return nil, fmt.Errorf("the SBOM of %s: %w", d, err)
		}
		return doc, nil
	}, "")
}

// pointer reads a channel's pointer; nil when the channel has none yet.
func (p *Publisher) pointer(ctx context.Context, channel string) (*Ref, error) {
	return p.readRelease(ctx, channel)
}

func (p *Publisher) movePointer(ctx context.Context, channel string, to *Ref) error {
	src, err := p.Registry.Digest(p.releaseRepo(), to.Digest.String())
	if err != nil {
		return err
	}
	dst, err := p.Registry.Tag(p.releaseRepo(), channel)
	if err != nil {
		return err
	}
	if err := p.Registry.Retag(ctx, src, dst); err != nil {
		return err
	}
	d, err := p.Registry.Head(ctx, dst)
	if err != nil {
		return err
	}
	if d == nil || d.Digest != to.Digest {
		return fmt.Errorf("channel pointer %s did not move to %s", dst, to.Digest)
	}
	return nil
}

// releaseTag is the tag a version ships under on a channel at a revision.
func (p *Publisher) releaseTag(v, channel string, revision int) (string, error) {
	ch, ok := p.Project.Spec.Channels[channel]
	if !ok {
		return "", fmt.Errorf("channel %q is not declared", channel)
	}
	st, err := p.Project.Scheme.Tag(v)
	if err != nil {
		return "", err
	}
	return version.ChannelTag(ch.Tag, st, revision)
}

// ShipOptions selects what Ship publishes.
type ShipOptions struct {
	Version  string
	Channel  string
	Revision int
	// NoBuild refuses to build: every image must already exist with the same inputs (promote).
	NoBuild bool
	// Sources are releases whose images may be re-tagged, beyond the channels' pointers.
	Sources []*Ref
	// Promoted is the release a promotion re-publishes: its changelog is carried over, and its
	// runtime pins must equal the tree's.
	Promoted *Ref
	// Disks publishes the kairos shape's disks (and registers cloud_publish's images); without
	// it the release publishes none and its installs boot its channel's disk set. A promotion
	// publishes the disks the release it promotes published. shapes.kairos.disks: always sets it
	// for every ship but a promotion.
	Disks bool
	// changelog is the section the release's graph hashed (graph.Graph.Changelog), set by Ship.
	changelog string
}

type imageAction int

const (
	actKeep imageAction = iota
	actRetag
	actCopy
	actBuild
)

type imagePlan struct {
	node   graph.Node
	image  string
	tag    name.Tag
	action imageAction
	from   name.Digest // retag / copy source
	digest string      // known up front for keep, retag and copy
}

// shipPlan is what a ship publishes and what of it is missing, before anything is built or written.
type shipPlan struct {
	g         *graph.Graph
	release   graph.Node
	tag       string
	channel   spec.Channel
	untracked string
	existing  *Ref   // the release published under tag
	sources   []*Ref // releases whose artifacts may be re-tagged
	plans     []*imagePlan
}

// planShip plans the ship o, setting what of o the project decides (its disks, its changelog). It
// writes nothing, and refuses what a ship must not publish.
func (p *Publisher) planShip(ctx context.Context, o *ShipOptions) (*shipPlan, error) {
	s := p.Project.Spec
	ch, ok := s.Channels[o.Channel]
	if !ok {
		return nil, fmt.Errorf("channel %q is not declared", o.Channel)
	}
	// shapes.kairos.disks: always asks every ship for the disks; a promotion builds nothing, and
	// publishes the disks of the release it promotes.
	if !o.NoBuild && s.Shapes.Kairos.AlwaysDisks() {
		o.Disks = true
	}
	// The disk builder is checked before anything is built; a promotion builds nothing.
	if p.hasOS() && len(s.Shapes.Kairos.Formats()) > 0 && o.Disks && !o.NoBuild && p.Disks == nil {
		return nil, errors.New("disks: no disk builder")
	}
	tag, err := p.releaseTag(o.Version, o.Channel, o.Revision)
	if err != nil {
		return nil, err
	}
	if p.signed() {
		if err := p.Signer.Releases(ctx, o.Version, o.Revision); err != nil {
			return nil, err
		}
	}
	p.step("plan")
	g, err := p.Graph(o.Version, o.Revision, o.Channel)
	if err != nil {
		return nil, err
	}
	relNode, _ := g.Node(graph.KindRelease)
	o.changelog = g.Changelog
	// A promotion's was made for the channel it comes from (Promote compares it).
	if part := p.Parts.Node(NodeRelease); part != nil && o.Promoted == nil && part.Inputs != relNode.Inputs {
		return nil, fmt.Errorf("%s: its part was made of the inputs %s, and this run's are %s: %s", NodeRelease, part.Inputs, relNode.Inputs, sameInputs)
	}
	// A promotion builds nothing: it carries what its release was built with.
	untracked := ""
	switch {
	case o.Promoted != nil:
		untracked = o.Promoted.Untracked
	case !o.NoBuild:
		if untracked, err = p.untracked(); err != nil {
			return nil, err
		}
	}

	existing, err := p.readRelease(ctx, tag)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.Manifest.Inputs != relNode.Inputs && !ch.Mutable {
		what := ""
		if d := inputsDiff(existing.NodeInputs, g); d != "" {
			what = " (" + d + ")"
		}
		return nil, fmt.Errorf("%s %s is already published on the immutable channel %s with other inputs%s; publish a new revision (--revision %d)",
			s.Name, tag, o.Channel, what, o.Revision+1)
	}

	// A mutable tag rebuilt with other inputs and no --disks would keep disks of the build it
	// replaces, whose OS bundle is not the new one's: refused before anything is written.
	// The job that publishes decides it for those that build.
	if p.building == nil && p.hasOS() && !o.Disks && existing != nil && existing.Manifest.Inputs != relNode.Inputs && len(existing.Manifest.Artifacts.Disks) > 0 {
		there, err := p.present(ctx, diskSet{disks: existing.Manifest.Artifacts.Disks})
		if err != nil {
			return nil, err
		}
		if there {
			return nil, fmt.Errorf("%s %s is published with disks, and its build is replaced: ship it with --disks, so its disks are the new build's", s.Name, tag)
		}
	}
	sources := append([]*Ref(nil), o.Sources...)
	if existing != nil {
		sources = append(sources, existing)
	}
	for _, c := range s.ChannelNames() {
		r, err := p.pointer(ctx, c)
		if err != nil {
			return nil, err
		}
		if r != nil {
			// An install keeps its installer under one name and refuses a release that renames
			// it, so the rename is refused here, once, rather than by every install after it.
			if r.Manifest.ShortName != s.Short() {
				return nil, fmt.Errorf("short_name: the channel %s's release %s names its installer %s, this spec %s; an install keeps its installer under one name, so a project does not rename it (publish under another registry prefix)",
					c, r.Manifest.ProjectVersion, providers.Ctl(r.Manifest.ShortName), providers.Ctl(s.Short()))
			}
			sources = append(sources, r)
		}
	}

	// Plan every image before writing anything, so a refusal leaves the registry untouched.
	var plans []*imagePlan
	for _, n := range g.Nodes {
		if n.Kind != graph.KindImage {
			continue
		}
		// An image tag with no release under its tag was left by a publication that never
		// completed: nothing was published, so it may be replaced even on an immutable channel.
		pl, err := p.planImage(ctx, n, tag, ch.Mutable || existing == nil, o.NoBuild, sources)
		if err != nil {
			return nil, err
		}
		plans = append(plans, pl)
	}
	// A published release on an immutable channel is never republished with other artifacts: an
	// image that would be rebuilt or point elsewhere (registry retention removed one) is refused.
	if existing != nil && !ch.Mutable {
		for _, pl := range plans {
			if pl.action == actBuild || pl.digest != existing.Manifest.Artifacts.Images[pl.image] {
				return nil, fmt.Errorf("image %s: %s %s is published on the immutable channel %s and its image is no longer %s; publish a new revision (--revision %d)",
					pl.image, s.Name, tag, o.Channel, existing.Manifest.Artifacts.Images[pl.image], o.Revision+1)
			}
		}
	}
	// With registry.pull none, every install reads anonymously: a repository the release writes
	// that refuses it stops the run before anything is built.
	if p.anonymousReads() {
		private, err := p.privateRepos(ctx, p.shipRepos(plans, o.Channel))
		if err != nil {
			return nil, err
		}
		if len(private) > 0 {
			return nil, p.privateError(private, "then ship again")
		}
	}
	sp := &shipPlan{g: g, release: relNode, tag: tag, channel: ch, untracked: untracked, existing: existing, sources: sources, plans: plans}
	if p.Parts != nil && p.building == nil && !o.NoBuild {
		if err := p.checkParts(ctx, o, sp); err != nil {
			return nil, err
		}
	}
	return sp, nil
}

// readImageConfigs reads into imageConfigs the config of each image of m, a published release: from
// the registry, or for an image plans copies again (its tag gone), from where it is copied.
func (p *Publisher) readImageConfigs(ctx context.Context, m *release.Manifest, plans []*imagePlan) error {
	if p.Project.Spec.Shapes.Docker == nil {
		return nil // its installer carries none (installerFiles)
	}
	platform, err := v1.ParsePlatform(graph.Platform)
	if err != nil {
		return err
	}
	for _, k := range slices.Sorted(maps.Keys(m.Artifacts.Images)) {
		d, err := p.Registry.Digest(p.imageRepo(k), m.Artifacts.Images[k])
		if err != nil {
			return err
		}
		_, h, raw, err := p.Registry.PlatformConfig(ctx, d, *platform)
		if errors.Is(err, registry.ErrNoManifest) {
			if i := slices.IndexFunc(plans, func(pl *imagePlan) bool {
				return pl.image == k && pl.action == actCopy && pl.from.DigestStr() == d.DigestStr()
			}); i >= 0 {
				_, h, raw, err = p.Upstream.PlatformConfig(ctx, plans[i].from, *platform)
			}
		}
		if err != nil {
			return fmt.Errorf("image %s: %w", k, err)
		}
		p.imageConfigs[h.String()] = raw
	}
	return nil
}

// Ship publishes the project's current tree as a release of the channel.
func (p *Publisher) Ship(ctx context.Context, o ShipOptions) (*Ref, error) {
	s := p.Project.Spec
	p.trusted.Lock()
	p.trusted.signed, p.trusted.attested, p.trusted.each = map[string]bool{}, map[string][]byte{}, map[string]bool{}
	p.trusted.Unlock()
	defer func() {
		p.trusted.Lock()
		p.trusted.signed, p.trusted.attested, p.trusted.each = nil, nil, nil
		p.trusted.Unlock()
	}()
	if p.signed() && p.Signer == nil {
		return nil, errors.New("signing is configured and no signer is set: refusing to publish an unsigned release")
	}
	if err := p.readyToPublish(); err != nil {
		return nil, err
	}
	// The audit gate is checked before anything is built; it judges the release later.
	policy, err := p.auditPolicy()
	if err != nil {
		return nil, err
	}
	sp, err := p.planShip(ctx, &o)
	if err != nil {
		return nil, err
	}
	g, relNode, tag, ch, untracked, existing, sources, plans := sp.g, sp.release, sp.tag, sp.channel, sp.untracked, sp.existing, sp.sources, sp.plans
	// The published release's installer is made again from its manifest, before anything is
	// written: the same release makes the same installer, and on an immutable channel one that
	// would differ is refused here.
	var keptInstaller v1.ImageIndex
	p.imageConfigs = map[string][]byte{}
	readable := existing != nil && existing.Manifest.Inputs == relNode.Inputs
	if readable {
		err := p.readImageConfigs(ctx, existing.Manifest, plans)
		switch gone := errors.Is(err, registry.ErrNoManifest); {
		case gone && ch.Mutable:
			readable = false // an image is gone: built again below, and the installer with it
		case gone:
			return nil, fmt.Errorf("%s %s is published on the immutable channel %s, and one of its images is gone: %w; publish a new revision (--revision %d)", s.Name, tag, o.Channel, err, o.Revision+1)
		case err != nil:
			return nil, err
		}
	}
	if readable {
		img, err := p.installerIndex(existing.Manifest)
		if err != nil {
			return nil, fmt.Errorf("installer: %w", err)
		}
		d, err := img.Digest()
		if err != nil {
			return nil, err
		}
		switch had := existing.Manifest.Artifacts.Installer; {
		case d.String() == had:
			keptInstaller = img
		case !ch.Mutable:
			if had == "" {
				had = "none"
			}
			return nil, fmt.Errorf("installer: %s %s is published on the immutable channel %s with the installer %s, and it would now be %s; publish a new revision (--revision %d)",
				s.Name, tag, o.Channel, had, d, o.Revision+1)
		}
	} else if err := p.checkInstallers(); err != nil {
		// No installer index made yet: each executable is checked against its recorded sha256
		// before anything is built or written, as making one (above) does.
		return nil, err
	}
	// The chart likewise: made again from the published manifest, refused on an immutable channel
	// when it would differ.
	var keptChart *registry.Manifest
	if p.hasChart() && existing != nil && existing.Manifest.Inputs == relNode.Inputs {
		cm, err := p.chartManifest(existing.Manifest)
		if err != nil {
			return nil, fmt.Errorf("chart: %w", err)
		}
		_, h, err := cm.Body()
		if err != nil {
			return nil, err
		}
		had := "none"
		if c := existing.Manifest.Artifacts.Chart; c != nil {
			had = c.Digest
		}
		switch {
		case h.String() == had:
			keptChart = &cm
		case !ch.Mutable:
			return nil, fmt.Errorf("chart: %s %s is published on the immutable channel %s with the chart %s, and it would now be %s; publish a new revision (--revision %d)",
				s.Name, tag, o.Channel, had, h, o.Revision+1)
		}
	}
	if err := p.checkPush(ctx, plans, o.Channel); err != nil {
		return nil, err
	}
	skipped := skippedNodes(g)
	if len(skipped) > 0 {
		p.logf("not published by this stowage yet: %s", strings.Join(skipped, ", "))
	}

	// Build and mirror first, pushing by digest only: a failed build or an interrupt here leaves
	// every tag — and so the channel — as it was. Tags move once everything is in the registry.
	// Images are signed, and their linux/amd64 manifest and config read, before their tags move: a
	// tag never holds an unsigned image, and a failure here leaves every tag as it was.
	platform, err := v1.ParsePlatform(graph.Platform)
	if err != nil {
		return nil, err
	}
	configs, manifests := map[string]string{}, map[string]string{}
	var toSign []signing
	for _, pl := range plans {
		p.step("image " + pl.image)
		if err := p.prepareImage(ctx, o.Version, pl); err != nil {
			return nil, err
		}
		d, err := p.Registry.Digest(p.imageRepo(pl.image), pl.digest)
		if err != nil {
			return nil, err
		}
		pm, pc, raw, err := p.Registry.PlatformConfig(ctx, d, *platform)
		if err != nil {
			return nil, fmt.Errorf("image %s: %w", pl.image, err)
		}
		manifests[pl.image], configs[pl.image] = pm.String(), pc.String()
		p.imageConfigs[pc.String()] = raw
		toSign = append(toSign, p.signImage(d, sbom.Platform, "image "+pl.image))
	}
	if p.signed() {
		p.step("sign the images")
	}
	if err := signEach(ctx, toSign); err != nil {
		return nil, err
	}
	// A repository the first push created may be private: checked before the bundle and its disks.
	if p.anonymousReads() {
		refs, err := p.imageRefs(plans)
		if err != nil {
			return nil, err
		}
		if private := p.unreadable(ctx, refs); len(private) > 0 {
			return nil, p.privateError(private, "then ship again")
		}
	}
	images := map[string]string{}
	for _, pl := range plans {
		images[pl.image] = pl.digest
	}
	// The OS bundle preloads the images as they are about to be tagged; it and its disks are
	// built, pushed by digest and signed before any tag moves too.
	var osp *osPlan
	var recorded map[string]string // the disks a newer set replaced, which a ship again records
	if p.hasOS() {
		osNode, _ := g.Node(graph.KindOSBundle)
		var immutable *Ref
		if existing != nil && !ch.Mutable {
			immutable = existing
		}
		// A release published with disks keeps them when shipped again with the same inputs while
		// they are there; gone (a newer set replaced them), they are recorded as they were, or made
		// again with --disks.
		disks := o.Disks
		if existing != nil && existing.Manifest.Inputs == relNode.Inputs && len(existing.Manifest.Artifacts.Disks) > 0 {
			there, err := p.present(ctx, diskSet{disks: existing.Manifest.Artifacts.Disks})
			if err != nil {
				return nil, err
			}
			if there {
				disks = true
			} else if !o.Disks {
				recorded = existing.Manifest.Artifacts.Disks
			}
		}
		p.step("os bundle")
		if osp, err = p.planOS(ctx, o, disks, tag, ch.Mutable || existing == nil, osNode.Inputs, images, configs, manifests, sources, immutable); err != nil {
			return nil, err
		}
	}
	// The OpenTofu package is built, pushed by digest and signed before any tag moves too.
	var tofu *artifact
	if p.hasOpenTofu() {
		n, _ := g.Node(graph.KindOpenTofu)
		var immutable *Ref
		if existing != nil && !ch.Mutable {
			immutable = existing
		}
		p.step("opentofu")
		if tofu, err = p.planOpenTofu(ctx, o, tag, ch.Mutable || existing == nil, n, sources, immutable); err != nil {
			return nil, err
		}
	}
	// The images', the bundle's, the disks' and the OpenTofu package's release tags move, and the cloud images are
	// registered, once the audit gate passed: a refused release leaves every tag as it was (it
	// consumes its release number, claimed before the installer that carries it is made).
	moveTags := func() error {
		// The cloud images first: a failed registration leaves every tag as it was.
		if osp != nil && len(osp.disks) > 0 {
			if err := p.publishClouds(ctx, osp.disks); err != nil {
				return err
			}
		}
		for _, pl := range plans {
			if err := p.tagImage(ctx, pl); err != nil {
				return err
			}
		}
		if osp != nil {
			if err := p.tagArtifact(ctx, osp.os); err != nil {
				return err
			}
			for _, a := range osp.disks {
				if err := p.tagArtifact(ctx, a); err != nil {
					return err
				}
			}
		}
		if tofu != nil {
			if err := p.tagArtifact(ctx, tofu); err != nil {
				return err
			}
		}
		return nil
	}
	var osDigest string
	var disks map[string]string
	if osp != nil {
		osDigest, disks = osp.os.digest, map[string]string{}
		for _, a := range osp.disks {
			disks[a.format] = a.digest
		}
		if len(disks) == 0 {
			disks = recorded
		}
	}
	// A release without disks of its own records the disk set its installs boot: its channel's,
	// or, shipped again with the same inputs, the one it recorded.
	var boot *release.BootDisks
	if osp != nil && disks == nil {
		if existing != nil && existing.Manifest.Inputs == relNode.Inputs && len(existing.Manifest.Artifacts.Disks) == 0 {
			boot = existing.Manifest.Artifacts.BootDisks
		} else {
			cur, err := p.currentDisks(ctx, o.Channel)
			if err != nil {
				return nil, err
			}
			if !cur.empty() && cur.release != tag {
				boot = &release.BootDisks{Release: cur.release, Stowage: cur.stowage, Disks: cur.disks}
			}
		}
		if boot == nil {
			p.logf("no disk published, and the channel %s has none: a VM of this release cannot be created until a ship publishes disks (--disks)", o.Channel)
		} else {
			p.logf("no disk published: a VM of this release boots %s's disks, then takes this release's OS bundle", boot.Release)
		}
	}

	m := &release.Manifest{
		SchemaVersion:  release.SchemaVersion,
		Name:           s.Name,
		ShortName:      s.Short(),
		ProjectVersion: o.Version,
		Revision:       o.Revision,
		Channel:        o.Channel,
		Tag:            tag,
		Date:           p.Now().UTC(),
		Inputs:         relNode.Inputs,
		Scheme:         release.SchemeOf(s.Version.Scheme),
		StowageVersion: p.StowageVersion,
		Artifacts:      release.Artifacts{Images: images, Configs: configs, Manifests: manifests, OS: osDigest, Disks: disks, BootDisks: boot},
		Changelog:      release.Changelog{Project: g.Changelog},
	}
	if tofu != nil {
		m.Artifacts.OpenTofu = tofu.digest
	}
	if src := o.Promoted; src != nil {
		m.Changelog = src.Manifest.Changelog
	}
	var rel *Ref
	if keptInstaller != nil && (!p.hasChart() || keptChart != nil) && sameRelease(existing.Manifest, m) {
		p.logf("release %s unchanged", tag)
		// Judged again before a tag moves or a channel points at it: a finding published since
		// stops it too. The installer goes back first if it went missing: the gate reads its SBOM.
		// A yanked release is refused below, as it was.
		// A yanked one moves no tag and registers no cloud image: it is refused below, once its
		// channel's pointer is settled.
		pushed := ""
		if existing.Manifest.Yanked == nil {
			p.step("installer")
			if pushed, err = p.pushInstaller(ctx, keptInstaller); err != nil {
				return nil, err
			}
			p.step("audit")
			if _, err := p.auditGate(ctx, existing.Manifest, policy, existing); err != nil {
				return nil, err
			}
			p.step("tags")
			if err := moveTags(); err != nil {
				return nil, err
			}
		}
		// The installer and the chart are put back if they went missing.
		if pushed != "" {
			err = p.tagInstaller(ctx, pushed, tag)
		} else {
			_, err = p.publishInstaller(ctx, keptInstaller, tag)
		}
		if err != nil {
			return nil, err
		}
		if keptChart != nil {
			if _, err := p.pushChart(ctx, *keptChart, existing.Manifest); err != nil {
				return nil, err
			}
			if err := p.tagChart(ctx, existing.Manifest); err != nil {
				return nil, err
			}
		}
		rel = existing
		d, err := p.Registry.Digest(p.releaseRepo(), existing.Digest.String())
		if err != nil {
			return nil, err
		}
		// A signature lost since (deleted from the registry) is made again.
		if err := p.ensureReleaseSigned(ctx, d, existing.Manifest); err != nil {
			return nil, err
		}
	}
	if rel == nil {
		if existing != nil && existing.Manifest.Inputs == m.Inputs {
			// Same release, other artifacts recorded (a mutable re-push): its number and yank stay.
			m.ReleaseSeq = existing.Manifest.ReleaseSeq
			m.Yanked = existing.Manifest.Yanked
		} else {
			// New content — a first publication, or a mutable tag rebuilt — is a new release with a
			// new number; a yank of the build it replaces does not apply to it.
			if existing != nil && existing.Manifest.Yanked != nil {
				p.logf("release %s replaces a yanked build", tag)
			}
			if m.ReleaseSeq, err = p.claimSeq(ctx, o.Channel); err != nil {
				return nil, err
			}
		}
		if p.hasChart() {
			p.step("chart")
			cm, err := p.chartManifest(m)
			if err != nil {
				return nil, fmt.Errorf("chart: %w", err)
			}
			if m.Artifacts.Chart, err = p.pushChart(ctx, cm, m); err != nil {
				return nil, err
			}
		}
		// The installer carries the manifest as it is about to be published, less its own digest.
		p.step("installer")
		img, err := p.installerIndex(m)
		if err != nil {
			return nil, fmt.Errorf("installer: %w", err)
		}
		if m.Artifacts.Installer, err = p.pushInstaller(ctx, img); err != nil {
			return nil, err
		}
		// The gate judges every artifact the manifest names before it is written, and before any
		// release tag (the installer's, which a bootstrap runs, included) holds an artifact of it.
		// A yanked build re-pushed is judged too: its artifacts are new.
		p.step("audit")
		override, err := p.auditGate(ctx, m, policy, nil)
		if err != nil {
			return nil, err
		}
		p.step("tags")
		if err := moveTags(); err != nil {
			return nil, err
		}
		if err := p.tagInstaller(ctx, m.Artifacts.Installer, tag); err != nil {
			return nil, err
		}
		nodes, err := nodeInputs(g)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			if err := p.dropReplaced(ctx, existing.Manifest, m); err != nil {
				return nil, err
			}
		}
		p.step("release")
		d, err := p.writeRelease(ctx, tag, m, releaseRecords{override, nodes, untracked})
		if err != nil {
			return nil, err
		}
		if m.Artifacts.Chart != nil {
			if err := p.tagChart(ctx, m); err != nil {
				return nil, err
			}
		}
		rel = &Ref{Manifest: m, Digest: d, AuditOverride: override}
		p.logf("release %s published (seq %d)", tag, m.ReleaseSeq)
	}
	if len(rel.Manifest.Artifacts.Disks) > 0 && recorded == nil {
		p.checkDisksOf = tag
	}
	p.step("verify")
	err = p.verifyRelease(ctx, rel, tag)
	p.checkDisksOf = ""
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	// What the release wrote last (its chart, installer and manifest) is checked before a channel
	// points at it.
	if p.anonymousReads() {
		refs, err := p.releaseRefs(rel)
		if err != nil {
			return rel, err
		}
		if private := p.unreadable(ctx, refs); len(private) > 0 {
			return rel, p.privateError(private, fmt.Sprintf("then ship again: release %s is published, no channel points at it yet, and a run of the same inputs carries on", tag))
		}
	}
	p.step("channel")
	if y := rel.Manifest.Yanked; y != nil {
		err := fmt.Errorf("release %s is yanked (%s): it is not offered again; publish a new revision", tag, y.Reason)
		// The channel never moves forward to it; a pointer still on it (a yank that stopped
		// early) moves back as the yank would have moved it.
		if serr := p.settleLatest(ctx, o.Channel, nil); serr != nil {
			err = errors.Join(err, serr)
		}
		return rel, err
	}
	if err := p.advancePointer(ctx, o.Channel, rel); err != nil {
		return rel, err
	}
	if err := p.settleLatest(ctx, o.Channel, rel); err != nil {
		return rel, err
	}
	p.step("cleanup")
	p.sweepCharts(ctx, o.Channel)
	p.sweepOrWarn(ctx)
	if len(rel.Manifest.Artifacts.Disks) > 0 && recorded == nil {
		// A rebuilt tag's earlier disks, which no manifest names any more.
		var replaced diskSet
		if existing != nil && !maps.Equal(existing.Manifest.Artifacts.Disks, rel.Manifest.Artifacts.Disks) {
			replaced = diskSet{release: tag, disks: existing.Manifest.Artifacts.Disks}
		}
		if err := p.cleanDisks(ctx, o.Channel, rel, replaced); err != nil {
			return rel, &CleanupError{Release: tag, Err: err}
		}
	}
	return rel, nil
}

// dropReplaced removes, before now is written over was under the same tag, the tags of was's
// artifacts now has none under (an image key or a shape dropped from the spec): once now is
// written, no ship or prune of the tag names them again. Each one's content is first marked held,
// from the digest was records (so a re-run marks it again, whether or not its tag is still
// there), and this run's sweep deletes it once now is published and no other tag holds it. A run
// stopped before now is written leaves was to the re-run, which finds the same tags to drop.
func (p *Publisher) dropReplaced(ctx context.Context, was, now *release.Manifest) error {
	keep := map[[2]string]bool{}
	for _, rt := range p.releaseTags(now) {
		keep[[2]string{rt.repo, rt.tag}] = true
	}
	for _, rt := range p.releaseTags(was) {
		if keep[[2]string{rt.repo, rt.tag}] || rt.repo == p.chartRepo(was.Channel) { // chart versions are sweepCharts'
			continue
		}
		repo, err := p.Registry.Repo(rt.repo)
		if err != nil {
			return err
		}
		h, err := v1.NewHash(rt.digest)
		if err != nil {
			return fmt.Errorf("%s:%s: %w", rt.repo, rt.tag, err)
		}
		if have, err := p.Registry.Head(ctx, repo.Digest(h.String())); err != nil {
			return err
		} else if have != nil {
			if err := p.markHeld(ctx, repo, h); err != nil {
				return err
			}
		}
		t, err := p.Registry.Tag(rt.repo, rt.tag)
		if err != nil {
			return err
		}
		if err := p.Registry.DeleteTag(ctx, t); errors.Is(err, registry.ErrDeleteRefused) {
			if cur, herr := p.headFloating(ctx, t); herr != nil {
				return herr
			} else if cur != nil {
				if err := p.retire(ctx, t); err != nil {
					return err
				}
			}
		} else if err != nil {
			return err
		}
		p.logf("%s removed: release %s no longer has it", t, now.Tag)
	}
	return nil
}

// sameBoot reports whether two boot disk sets are the same.
func sameBoot(a, b *release.BootDisks) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Release == b.Release && a.Stowage == b.Stowage && maps.Equal(a.Disks, b.Disks)
}

// sameRelease reports whether a published manifest already describes the release m would: the
// same inputs, images, OS bundle, disks and OpenTofu package (the installer is compared by making it again). The publishing
// stowage's own version is not compared: what it ships to operators — the installer executable,
// the stowage.lock pins — is an input, so a newer publisher shipping the same never rewrites a
// published release.
func sameRelease(a, b *release.Manifest) bool {
	if a.Inputs != b.Inputs || len(a.Artifacts.Images) != len(b.Artifacts.Images) ||
		a.Artifacts.OS != b.Artifacts.OS || a.Artifacts.OpenTofu != b.Artifacts.OpenTofu || !maps.Equal(a.Artifacts.Disks, b.Artifacts.Disks) ||
		!sameBoot(a.Artifacts.BootDisks, b.Artifacts.BootDisks) {
		return false
	}
	for k, v := range b.Artifacts.Images {
		if a.Artifacts.Images[k] != v {
			return false
		}
	}
	return true
}

func skippedNodes(g *graph.Graph) []string {
	var out []string
	for _, n := range g.Nodes {
		switch n.Kind {
		case graph.KindImage, graph.KindChart, graph.KindOSBundle, graph.KindDisks, graph.KindOpenTofu, graph.KindInstaller, graph.KindRelease:
		default:
			out = append(out, n.ID)
		}
	}
	return out
}

func (p *Publisher) planImage(ctx context.Context, n graph.Node, tag string, mutable, noBuild bool, sources []*Ref) (*imagePlan, error) {
	img := strings.TrimPrefix(n.ID, graph.KindImage+"/")
	repo := p.imageRepo(img)
	t, err := p.Registry.Tag(repo, tag)
	if err != nil {
		return nil, err
	}
	pl := &imagePlan{node: n, image: img, tag: t}
	if n.Pinned != "" {
		return p.planPinned(ctx, pl, repo, mutable, sources)
	}
	ann, d, exists, err := p.Registry.Annotations(ctx, t)
	if err != nil {
		return nil, err
	}
	if exists {
		if ann[registry.InputsAnnotation] == n.Inputs {
			pl.action, pl.digest = actKeep, d.String()
			return pl, nil
		} else if !mutable {
			return nil, fmt.Errorf("image %s: %s exists with other inputs on an immutable channel", img, t)
		}
	}
	seen := map[string]bool{}
	for _, src := range sources {
		d := src.Manifest.Artifacts.Images[img]
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		ref, err := p.Registry.Digest(repo, d)
		if err != nil {
			return nil, err
		}
		ann, _, ok, err := p.Registry.Annotations(ctx, ref)
		if err != nil {
			return nil, err
		}
		if ok && ann[registry.InputsAnnotation] == n.Inputs {
			pl.action, pl.from, pl.digest = actRetag, ref, d
			return pl, nil
		}
	}
	if noBuild {
		return nil, fmt.Errorf("image %s: no published image has these inputs (%s); the tree differs from the release being promoted", img, n.Inputs)
	}
	pl.action = actBuild
	return pl, nil
}

func (p *Publisher) planPinned(ctx context.Context, pl *imagePlan, repo string, mutable bool, sources []*Ref) (*imagePlan, error) {
	ud, err := pinnedDigest(pl.node.Pinned)
	if err != nil {
		return nil, fmt.Errorf("image %s: %w", pl.image, err)
	}
	want := ud.DigestStr()
	pl.digest = want
	d, err := p.Registry.Head(ctx, pl.tag)
	if err != nil {
		return nil, err
	}
	if d != nil && d.Digest.String() == want {
		pl.action = actKeep
		return pl, nil
	}
	if d != nil && !mutable {
		return nil, fmt.Errorf("image %s: %s exists with another digest on an immutable channel", pl.image, pl.tag)
	}
	// One digest is wanted: whether any source records it is one question, and one HEAD answers it.
	if slices.ContainsFunc(sources, func(src *Ref) bool { return src.Manifest.Artifacts.Images[pl.image] == want }) {
		ref, err := p.Registry.Digest(repo, want)
		if err != nil {
			return nil, err
		}
		if h, err := p.Registry.Head(ctx, ref); err != nil {
			return nil, err
		} else if h != nil {
			pl.action, pl.from = actRetag, ref
			return pl, nil
		}
	}
	pl.action, pl.from = actCopy, ud
	return pl, nil
}

// pinnedDigest parses an upstream reference pinned by digest, in Docker's usual forms
// (`postgres:18-alpine@sha256:…`, a registry-less name meaning Docker Hub). The tag is ignored:
// the digest is what is mirrored.
func pinnedDigest(ref string) (name.Digest, error) {
	r, err := name.ParseReference(ref)
	if err != nil {
		return name.Digest{}, err
	}
	d, ok := r.(name.Digest)
	if !ok {
		return name.Digest{}, fmt.Errorf("%s is not pinned by digest", ref)
	}
	return d, nil
}

// prepareImage puts a planned image in the registry under its digest, untagged: a build is pushed,
// a pinned upstream image mirrored. Afterwards the plan is a keep or a re-tag.
func (p *Publisher) prepareImage(ctx context.Context, v string, pl *imagePlan) error {
	repo := pl.tag.Context().Name()
	switch pl.action {
	case actCopy:
		p.logf("image %s: mirror %s", pl.image, pl.node.Pinned)
		dst, err := p.Registry.Digest(repo, pl.digest)
		if err != nil {
			return err
		}
		if err := p.Registry.Copy(ctx, pl.from, dst, p.Upstream); err != nil {
			return err
		}
		d, err := p.Registry.Head(ctx, dst)
		if err != nil {
			return err
		}
		if d == nil || d.Digest.String() != pl.digest {
			return fmt.Errorf("image %s: mirrored digest differs from the pinned %s", pl.image, pl.digest)
		}
		pl.action, pl.from = actRetag, dst
		return nil
	case actBuild:
	default:
		return nil
	}
	node := graph.KindImage + "/" + pl.image
	if d, ok, err := p.take(ctx, node, repo, pl.node.Inputs); err != nil {
		return err
	} else if ok {
		pl.action, pl.from, pl.digest = actRetag, d, d.DigestStr()
		return nil
	}
	p.logf("image %s: build", pl.image)
	req := BuildRequest{Image: pl.image, Inputs: pl.node.Inputs, Recipe: pl.node.Recipe}
	if pl.node.ReadsVersion {
		req.Version = v
	}
	img, cleanup, err := p.Builder.Build(ctx, p.Project, req)
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()
	if err != nil {
		return fmt.Errorf("image %s: build: %w", pl.image, err)
	}
	annotated, ok := mutate.Annotations(img, map[string]string{registry.InputsAnnotation: pl.node.Inputs}).(v1.Image)
	if !ok {
		return fmt.Errorf("image %s: cannot annotate", pl.image)
	}
	d, err := annotated.Digest()
	if err != nil {
		return err
	}
	dst, err := p.Registry.Digest(repo, d.String())
	if err != nil {
		return err
	}
	if err := p.putImage(ctx, node, pl.node.Inputs, dst, annotated, nil); err != nil {
		return err
	}
	pl.action, pl.from, pl.digest = actRetag, dst, d.String()
	return nil
}

// tagImage points the image's release tag at its digest.
func (p *Publisher) tagImage(ctx context.Context, pl *imagePlan) error {
	if pl.action == actKeep {
		p.logf("image %s: %s unchanged", pl.image, pl.tag.TagStr())
		return nil
	}
	p.logf("image %s: tag %s → %s", pl.image, registry.Short(pl.digest), pl.tag.TagStr())
	return p.Registry.Retag(ctx, pl.from, pl.tag)
}

// SeqMediaType is the artifact recording a channel's highest release_seq ever claimed.
const SeqMediaType = "application/vnd.stowage.release-seq.v1+json"

type seqRecord struct {
	Channel string `json:"channel"`
	Seq     int    `json:"seq"`
}

func (p *Publisher) seqTag(channel string) (name.Tag, error) {
	return p.Registry.Tag(p.releaseRepo()+"-seq", channel)
}

// claimSeq returns the channel's next release_seq and records it before the release is written,
// so a number is never handed out twice — not after a prune, not after a failed publication (a
// failure leaves a gap). The record lives in <name>-release-seq:<channel>; without one, the
// highest number among the channel's releases on the registry is the start.
func (p *Publisher) claimSeq(ctx context.Context, channel string) (int, error) {
	t, err := p.seqTag(channel)
	if err != nil {
		return 0, err
	}
	high := 0
	a, _, err := p.Registry.GetArtifact(ctx, t, SeqMediaType)
	if err != nil {
		return 0, err
	}
	if a != nil {
		var r seqRecord
		if err := json.Unmarshal(a.Data, &r); err != nil || r.Channel != channel || r.Seq < 1 {
			return 0, fmt.Errorf("%s: unreadable sequence record", t)
		}
		high = r.Seq
	} else {
		// Every release manifest still readable counts, ordered or not by the current scheme.
		rs, err := p.scan(ctx, channel)
		if err != nil {
			return 0, err
		}
		for _, r := range rs {
			high = max(high, r.Manifest.ReleaseSeq)
		}
	}
	next := high + 1
	data, err := json.Marshal(seqRecord{channel, next})
	if err != nil {
		return 0, err
	}
	if _, err := p.Registry.PutArtifact(ctx, t, registry.Artifact{Type: SeqMediaType, Data: data}); err != nil {
		return 0, err
	}
	return next, nil
}

// advancePointer moves the channel pointer to rel, a release that is not yanked, unless it
// already points at a later release.
func (p *Publisher) advancePointer(ctx context.Context, channel string, rel *Ref) error {
	cur, err := p.livePointer(ctx, channel)
	if err != nil {
		return err
	}
	if cur != nil {
		if cur.Digest == rel.Digest {
			return nil
		}
		later := false
		if err := p.Project.Scheme.Validate(cur.Manifest.ProjectVersion); err == nil {
			if later, err = p.later(cur.Manifest, rel.Manifest); err != nil {
				return err
			}
		} else if !version.IsInvalid(err) {
			return err
		}
		// A pointer whose version the current scheme no longer reads cannot be ordered: it moves.
		if later {
			p.logf("channel %s stays on %s, later than %s", channel, cur.Manifest.Tag, rel.Manifest.Tag)
			return nil
		}
	}
	if err := p.movePointer(ctx, channel, rel); err != nil {
		return err
	}
	p.logf("channel %s → %s", channel, rel.Manifest.Tag)
	return nil
}

// livePointer returns the channel pointer's release when it is still offered: its own tag still
// holds the pointer's digest and it is not yanked. A pointer left on a release that was yanked or
// rewritten since (an interrupted yank) counts as no pointer, so the next ship replaces it.
func (p *Publisher) livePointer(ctx context.Context, channel string) (*Ref, error) {
	ptr, err := p.pointer(ctx, channel)
	if err != nil || ptr == nil {
		return nil, err
	}
	cur, err := p.readRelease(ctx, ptr.Manifest.Tag)
	if err != nil {
		return nil, err
	}
	if cur == nil || cur.Digest != ptr.Digest || cur.Manifest.Yanked != nil {
		p.logf("channel %s: pointer is on %s, which is no longer offered", channel, ptr.Manifest.Tag)
		return nil, nil
	}
	return cur, nil
}

// later reports whether a is a later release than b: higher version, or the same version at a
// higher revision.
func (p *Publisher) later(a, b *release.Manifest) (bool, error) {
	c, err := p.Project.Scheme.Compare(a.ProjectVersion, b.ProjectVersion)
	if err != nil {
		return false, err
	}
	return c > 0 || (c == 0 && a.Revision > b.Revision), nil
}

// sameVersion reports whether two valid versions are the same version for the project's scheme.
func (p *Publisher) sameVersion(a, b string) (bool, error) {
	c, err := p.Project.Scheme.Compare(a, b)
	return c == 0, err
}

// incompleteError is verifyRelease's answer "the release is not complete": a tag missing or moved,
// or a signature missing. Any other error from it is a failure to check.
type incompleteError struct{ problems []string }

func (e *incompleteError) Error() string { return strings.Join(e.problems, "; ") }

func incomplete(err error) bool {
	var ie *incompleteError
	return errors.As(err, &ie)
}

// verifyRelease checks the release tag holds rel and every image tag holds its recorded digest, and,
// for a signed project, that the manifest and every image carry a signature by a trusted key. Its
// incompleteError names every problem.
func (p *Publisher) verifyRelease(ctx context.Context, rel *Ref, tag string) error {
	return p.checkRelease(ctx, rel, tag, false)
}

// verifyCandidate is verifyRelease of a release the channel's pointer may fall back to: one missing
// signature refuses it, so the check ends at the first.
func (p *Publisher) verifyCandidate(ctx context.Context, rel *Ref) error {
	return p.checkRelease(ctx, rel, rel.Manifest.Tag, true)
}

// checkRelease is verifyRelease, ended at the first missing signature with firstUnsigned.
func (p *Publisher) checkRelease(ctx context.Context, rel *Ref, tag string, firstUnsigned bool) error {
	var problems []string
	// A missing signature is a problem of the release; a failure to check aborts, so a registry or
	// key store outage never reads as an incomplete release (and never moves a pointer back).
	signed := func(repo, digest string, verify func(d name.Digest) error) error {
		if !p.signed() {
			return nil
		}
		if p.Signer == nil {
			return errors.New("signing is configured and no signer is set to check signatures")
		}
		d, err := p.Registry.Digest(repo, digest)
		if err != nil {
			return err
		}
		if err := p.verifyOnce(d, func() error { return verify(d) }); errors.Is(err, ErrUnsigned) {
			problems = append(problems, err.Error())
			if firstUnsigned {
				return &incompleteError{problems}
			}
		} else if err != nil {
			return err
		}
		return nil
	}
	checkSig := func(repo, digest string) error {
		return signed(repo, digest, func(d name.Digest) error { return p.Signer.Verify(ctx, d) })
	}
	// The manifest as an install takes it: a workflow's signature, from the release's own tag.
	if err := signed(p.releaseRepo(), rel.Digest.String(), func(d name.Digest) error {
		return p.Signer.VerifyRelease(ctx, d, rel.Manifest.ProjectVersion, rel.Manifest.Revision)
	}); err != nil {
		return err
	}
	t, err := p.Registry.Tag(p.releaseRepo(), tag)
	if err != nil {
		return err
	}
	d, err := p.Registry.Head(ctx, t)
	if err != nil {
		return err
	}
	if d == nil || d.Digest != rel.Digest {
		problems = append(problems, fmt.Sprintf("%s does not hold %s", t, rel.Digest))
	}
	// checkTag: tag in repo holds want, signed. Only an artifact in place is checked for a
	// signature: one already missing is a problem, and its digest may be gone too.
	checkTag := func(repo, tag, want string) error {
		it, err := p.Registry.Tag(repo, tag)
		if err != nil {
			problems = append(problems, err.Error())
			return nil
		}
		d, err := p.Registry.Head(ctx, it)
		if err != nil {
			return err
		}
		switch {
		case d == nil:
			problems = append(problems, fmt.Sprintf("%s is missing", it))
		case d.Digest.String() != want:
			problems = append(problems, fmt.Sprintf("%s is %s, the release says %s", it, d.Digest, want))
		default:
			return checkSig(repo, want)
		}
		return nil
	}
	for _, img := range sortedKeys(rel.Manifest.Artifacts.Images) {
		if err := checkTag(p.imageRepo(img), rel.Manifest.Tag, rel.Manifest.Artifacts.Images[img]); err != nil {
			return err
		}
	}
	if inst := rel.Manifest.Artifacts.Installer; inst != "" {
		if err := checkTag(p.installerRepo(), rel.Manifest.Tag, inst); err != nil {
			return err
		}
		if err := p.checkInstallerImages(ctx, inst, checkSig); err != nil {
			return err
		}
	}
	if c := rel.Manifest.Artifacts.Chart; c != nil {
		if err := checkTag(p.chartRepo(rel.Manifest.Channel), c.Version, c.Digest); err != nil {
			return err
		}
	}
	if o := rel.Manifest.Artifacts.OS; o != "" {
		if err := checkTag(p.osRepo(), rel.Manifest.Tag, o); err != nil {
			return err
		}
	}
	if o := rel.Manifest.Artifacts.OpenTofu; o != "" {
		if err := checkTag(p.openTofuRepo(), rel.Manifest.Tag, o); err != nil {
			return err
		}
	}
	// A release's own disks are checked while they are its channel's set, and by the ship that
	// publishes them; others' a newer set may have replaced: its installs boot the channel's set.
	if own := (diskSet{release: rel.Manifest.Tag, disks: rel.Manifest.Artifacts.Disks}); !own.empty() {
		check := p.checkDisksOf == rel.Manifest.Tag
		if !check {
			cur, err := p.currentDisks(ctx, rel.Manifest.Channel)
			if err != nil {
				return err
			}
			check = cur.release == rel.Manifest.Tag
		}
		for _, f := range sortedKeys(own.disks) {
			if !check {
				break
			}
			if err := checkTag(p.diskRepo(), release.DiskTag(rel.Manifest.Tag, f), own.disks[f]); err != nil {
				return err
			}
		}
	}
	// The set a release without disks boots, while it is the channel's: there, or reported.
	if b := rel.Manifest.Artifacts.BootDisks; len(rel.Manifest.Artifacts.Disks) == 0 && b != nil {
		cur, err := p.currentDisks(ctx, rel.Manifest.Channel)
		if err != nil {
			return err
		}
		if cur.release == b.Release {
			for _, f := range sortedKeys(b.Disks) {
				ref, err := p.Registry.Digest(p.diskRepo(), b.Disks[f])
				if err != nil {
					return err
				}
				if d, err := p.Registry.Head(ctx, ref); err != nil {
					return err
				} else if d == nil {
					problems = append(problems, fmt.Sprintf("%s, the %s disk it boots (%s's), is missing", ref, f, b.Release))
				}
			}
		}
	}
	if len(problems) > 0 {
		return &incompleteError{problems}
	}
	return nil
}

// Verify checks a channel: its pointer (when version is empty) or one of its releases.
func (p *Publisher) Verify(ctx context.Context, channel, v string, revision int) (*Ref, error) {
	if _, ok := p.Project.Spec.Channels[channel]; !ok {
		return nil, fmt.Errorf("channel %q is not declared", channel)
	}
	if v == "" {
		ptr, err := p.pointer(ctx, channel)
		if err != nil {
			return nil, err
		}
		if ptr == nil {
			err := fmt.Errorf("channel %s has no release", channel)
			if lerr := p.verifyLatest(ctx, channel, nil); lerr != nil {
				err = fmt.Errorf("%w; %w", err, lerr)
			}
			return nil, err
		}
		if ptr.Manifest.Channel != channel {
			return nil, fmt.Errorf("channel pointer %s holds a release of channel %s", channel, ptr.Manifest.Channel)
		}
		if err := p.verifyRelease(ctx, ptr, ptr.Manifest.Tag); err != nil {
			return ptr, err
		}
		return ptr, p.verifyLatest(ctx, channel, ptr)
	}
	tag, err := p.releaseTag(v, channel, revision)
	if err != nil {
		return nil, err
	}
	r, err := p.readRelease(ctx, tag)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, fmt.Errorf("%s %s is not published on %s", p.Project.Spec.Name, tag, channel)
	}
	return r, p.verifyRelease(ctx, r, tag)
}

// Promote publishes, on channel to, the release the tree's version has on channel from, without
// building: every image must already be published with the same inputs.
func (p *Publisher) Promote(ctx context.Context, v, from, to string, revision int) (*Ref, error) {
	if from == to {
		return nil, errors.New("promote: source and target channel are the same")
	}
	// What this publisher can publish is known locally: checked before the registry is read. The
	// tree is the release's, so its pin names the stowage that published it.
	if l := p.Project.Lock; l != nil {
		if order, err := l.Compare(p.StowageVersion); err == nil && order != 0 {
			return nil, fmt.Errorf("promote: %s pins stowage %s, this is %s: promote with stowage %s, from the release's commit", lock.FileName, l.Stowage, p.StowageVersion, l.Stowage)
		}
	}
	if err := p.readyToPublish(); err != nil {
		return nil, err
	}
	p.step("source")
	src, err := p.Verify(ctx, from, v, revision)
	if err != nil {
		return nil, fmt.Errorf("promote: source: %w", err)
	}
	if src.Manifest.Yanked != nil {
		return nil, fmt.Errorf("promote: %s is yanked (%s)", src.Manifest.Tag, src.Manifest.Yanked.Reason)
	}
	// The tree must be exactly what was published: its release inputs for the source channel —
	// images (the front's recipe included), compose, spec, changelog, stowage.lock, and the
	// installer's executable and pull account — equal the source release's. Checked before anything is written.
	g, err := p.Graph(v, revision, from)
	if err != nil {
		return nil, err
	}
	if rn, _ := g.Node(graph.KindRelease); rn.Inputs != src.Manifest.Inputs {
		hint := "check out its commit; the installer's executable and the front's recipe (both this stowage's) and the pull account's password are inputs too"
		if src.Manifest.StowageVersion != p.StowageVersion {
			hint = fmt.Sprintf("it was published by stowage %s, this is %s; promote with that stowage, from its commit", src.Manifest.StowageVersion, p.StowageVersion)
		}
		return nil, fmt.Errorf("promote: the release inputs differ from %s as published (inputs %s, the release has %s): %s",
			src.Manifest.Tag, registry.Short(rn.Inputs), registry.Short(src.Manifest.Inputs), hint)
	}
	// The disks it published, while they are there: a newer set replaced them otherwise, and the
	// promotion boots the target channel's.
	disks := len(src.Manifest.Artifacts.Disks) > 0
	if disks {
		there, err := p.present(ctx, diskSet{disks: src.Manifest.Artifacts.Disks})
		if err != nil {
			return nil, err
		}
		disks = there
	}
	return p.Ship(ctx, ShipOptions{Version: v, Channel: to, Revision: revision, NoBuild: true, Sources: []*Ref{src}, Promoted: src, Disks: disks})
}

// scan reads every release manifest of the repository (of one channel when channel is set),
// skipping tags that hold something else.
func (p *Publisher) scan(ctx context.Context, channel string) ([]*Ref, error) {
	return p.scanReleases(ctx, channel, false)
}

// releaseReaders bounds the release manifests scanReleases reads at once.
const releaseReaders = 8

// scanReleases is scan; strict fails on a tag it does not read instead of skipping it, for a
// caller that deletes what no release names.
func (p *Publisher) scanReleases(ctx context.Context, channel string, strict bool) ([]*Ref, error) {
	repo, err := p.Registry.Repo(p.releaseRepo())
	if err != nil {
		return nil, err
	}
	tags, err := p.Registry.Tags(ctx, repo)
	if err != nil {
		return nil, err
	}
	pointers := map[string]bool{}
	for _, c := range p.Project.Spec.ChannelNames() {
		pointers[c] = true
	}
	for _, r := range version.ReservedTags {
		pointers[r] = true
	}
	tags = slices.DeleteFunc(tags, func(t string) bool { return pointers[t] || registry.IsReferrerTag(t) })
	// Read releaseReaders at a time, each answer in its tag's place, then judged in the listing's
	// order, as one read after another would: a tag holding something this stowage does not read
	// (another artifact, a newer manifest format) is skipped, so one stray tag cannot block every
	// ship, yank and prune; any other failure to read fails the listing, so a release is never
	// missed — the first in the listing's order, whichever read ended first.
	refs, errs := make([]*Ref, len(tags)), make([]error, len(tags))
	var g errgroup.Group
	g.SetLimit(releaseReaders)
	for i, t := range tags {
		g.Go(func() error {
			refs[i], errs[i] = p.readRelease(ctx, t)
			return nil
		})
	}
	_ = g.Wait() // each read's error is in errs
	var out []*Ref
	for i, t := range tags {
		if err := errs[i]; err != nil {
			if strict || !errors.Is(err, registry.ErrNotArtifact) {
				return nil, err
			}
			p.logf("warning: skipping %s: %v", t, err)
			continue
		}
		r := refs[i]
		if r == nil || (channel != "" && r.Manifest.Channel != channel) || r.Manifest.Tag != t {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

// Releases lists the published releases, of one channel when channel is set, oldest first. A
// release whose version the project's current scheme does not read cannot be ordered and is left
// out with a warning.
func (p *Publisher) Releases(ctx context.Context, channel string) ([]*Ref, error) {
	all, err := p.scan(ctx, channel)
	if err != nil {
		return nil, err
	}
	var out []*Ref
	for _, r := range all {
		if err := p.Project.Scheme.Validate(r.Manifest.ProjectVersion); err != nil {
			if !version.IsInvalid(err) {
				return nil, err
			}
			p.logf("warning: skipping %s: version %s is not one of the project's current scheme", r.Manifest.Tag, r.Manifest.ProjectVersion)
			continue
		}
		out = append(out, r)
	}
	var sortErr error
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Manifest, out[j].Manifest
		if a.Channel != b.Channel {
			return a.Channel < b.Channel
		}
		l, err := p.later(b, a)
		if err != nil && sortErr == nil {
			sortErr = err
		}
		return l
	})
	return out, sortErr
}

// Yank marks a release so consumers refuse to upgrade to it. When the channel pointer is on it,
// the pointer moves back to the latest release that is not yanked, or is removed when none is
// left. The release's own artifacts stay; on a registry that deletes no tag alone, what the
// pointer or :latest it retires held, once no other tag holds it, is deleted by digest.
func (p *Publisher) Yank(ctx context.Context, channel, v string, revision int, reason string) error {
	// A release is yanked whatever state its tags are in: a broken one is what needs it most.
	tag, err := p.releaseTag(v, channel, revision)
	if err != nil {
		return err
	}
	r, err := p.readRelease(ctx, tag)
	if err != nil {
		return err
	}
	if r == nil {
		return fmt.Errorf("%s %s is not published on %s", p.Project.Spec.Name, tag, channel)
	}
	if r.Manifest.Yanked == nil {
		if p.signed() && p.Signer != nil {
			if err := p.Signer.Releases(ctx, r.Manifest.ProjectVersion, r.Manifest.Revision); err != nil {
				return err
			}
		}
		m := *r.Manifest
		m.Yanked = &release.Yank{Reason: reason, Date: p.Now().UTC()}
		d, err := p.writeRelease(ctx, m.Tag, &m, releaseRecords{r.AuditOverride, r.NodeInputs, r.Untracked})
		if err != nil {
			return err
		}
		p.logf("release %s yanked (now %s)", m.Tag, registry.Short(d.String()))
	} else {
		p.logf("release %s was already yanked", r.Manifest.Tag)
	}
	// The pointer and :latest it retires leave their content marked held: what no tag holds any
	// more is deleted.
	if err := p.retreatPointer(ctx, channel); err != nil {
		return err
	}
	p.sweepOrWarn(ctx)
	return nil
}

// retreatPointer moves the channel pointer back when the release it is on is no longer offered
// (yanked, deleted, or rewritten since the pointer moved) or no longer complete.
func (p *Publisher) retreatPointer(ctx context.Context, channel string) error {
	ptr, err := p.pointer(ctx, channel)
	if err != nil {
		return err
	}
	if ptr == nil {
		// A run stopped after removing the pointer removes the installer's latest tag now.
		return p.dropLatest(ctx, channel)
	}
	live, err := p.livePointer(ctx, channel)
	if err != nil {
		return err
	}
	if live != nil {
		verr := p.verifyRelease(ctx, live, live.Manifest.Tag)
		if verr == nil {
			return p.syncLatest(ctx, channel, live)
		}
		if !incomplete(verr) {
			return verr
		}
		p.logf("channel %s: %s is incomplete: %v", channel, live.Manifest.Tag, verr)
	}
	rs, err := p.Releases(ctx, channel)
	if err != nil {
		return err
	}
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i].Manifest.Yanked == nil {
			if err := p.verifyCandidate(ctx, rs[i]); incomplete(err) {
				p.logf("channel %s: not falling back to %s: %v", channel, rs[i].Manifest.Tag, err)
				continue
			} else if err != nil {
				return err
			}
			if err := p.movePointer(ctx, channel, rs[i]); err != nil {
				return err
			}
			p.logf("channel %s → %s", channel, rs[i].Manifest.Tag)
			return p.syncLatest(ctx, channel, rs[i])
		}
	}
	t, err := p.Registry.Tag(p.releaseRepo(), channel)
	if err != nil {
		return err
	}
	p.logf("channel %s has no complete release left: pointer removed", channel)
	if err := p.untag(ctx, t); err != nil {
		return err
	}
	return p.dropLatest(ctx, channel)
}

// Prune deletes the tags of a mutable channel's releases: of version v (every revision), or of
// every release but the one its pointer is on. Image, installer, chart, OS bundle and disk tags go first, the release tag last, so an
// interrupted prune leaves a release that verify reports rather than orphan images.
func (p *Publisher) Prune(ctx context.Context, channel, v string) (pruned []string, err error) {
	ch, ok := p.Project.Spec.Channels[channel]
	if !ok {
		return nil, fmt.Errorf("channel %q is not declared", channel)
	}
	if !ch.Mutable {
		return nil, fmt.Errorf("channel %s is immutable: its releases are never deleted (yank one instead)", channel)
	}
	rs, err := p.Releases(ctx, channel)
	if err != nil {
		return nil, err
	}
	ptr, err := p.pointer(ctx, channel)
	if err != nil {
		return nil, err
	}
	if v != "" {
		if err := p.Project.Scheme.Validate(v); err != nil {
			return nil, fmt.Errorf("%s: %w", v, err)
		}
	}
	// Which releases go, decided first: a pruned release's disk is kept whole while a release the
	// prune keeps names it (its own, or the set it boots).
	prunes := map[string]bool{}
	for _, r := range rs {
		onPointer := ptr != nil && ptr.Manifest.Tag == r.Manifest.Tag
		if v == "" {
			prunes[r.Manifest.Tag] = !onPointer
			continue
		}
		same, err := p.sameVersion(r.Manifest.ProjectVersion, v)
		if err != nil {
			return nil, err
		}
		prunes[r.Manifest.Tag] = same
	}
	pruned, err = p.prune(ctx, channel, rs, ptr, prunes)
	if err == nil && v != "" && len(pruned) == 0 {
		return nil, fmt.Errorf("channel %s has no release of %s", channel, v)
	}
	return pruned, err
}

// PruneKeep deletes the tags of a channel's releases, mutable or immutable, but its keep latest
// (by the project's scheme) and the one its pointer is on, as Prune does.
func (p *Publisher) PruneKeep(ctx context.Context, channel string, keep int) ([]string, error) {
	if _, ok := p.Project.Spec.Channels[channel]; !ok {
		return nil, fmt.Errorf("channel %q is not declared", channel)
	}
	if keep < 1 {
		return nil, fmt.Errorf("--keep %d: keep 1 release or more", keep)
	}
	rs, err := p.Releases(ctx, channel)
	if err != nil {
		return nil, err
	}
	ptr, err := p.pointer(ctx, channel)
	if err != nil {
		return nil, err
	}
	// rs is oldest first: all but its last keep go, the pointer's kept.
	prunes := map[string]bool{}
	for i, r := range rs {
		prunes[r.Manifest.Tag] = i < len(rs)-keep && (ptr == nil || ptr.Manifest.Tag != r.Manifest.Tag)
	}
	pruned, err := p.prune(ctx, channel, rs, ptr, prunes)
	if err == nil && len(pruned) == 0 {
		p.logf("channel %s holds %d release(s), the pointer's among the last %d or apart: none pruned", channel, len(rs), keep)
	}
	return pruned, err
}

// prune deletes the tags of the releases of channel (rs, its pointer ptr) prunes names.
func (p *Publisher) prune(ctx context.Context, channel string, rs []*Ref, ptr *Ref, prunes map[string]bool) (pruned []string, err error) {
	pointerGone := false
	// Every channel's releases count, and one the current scheme does not order: a promotion
	// shares a disk across channels.
	everyRelease, err := p.scan(ctx, "")
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	for _, r := range everyRelease {
		if r.Manifest.Channel != channel || !prunes[r.Manifest.Tag] {
			for _, d := range bootSet(r.Manifest).digests() {
				named[d] = true
			}
		}
	}
	var kept map[string]bool // the other channels' disk sets, read once a pruned release has disks
	var touched []string     // the repositories of the tags untagged
	// The removals below judge holders by one snapshot of each repository's tags.
	p.snap = tagSnapshot{}
	// Whatever happens below, a pointer whose release lost tags is moved off it.
	defer func() {
		// The pointer and floating tags move by other means than untag: they and the sweep read
		// the registry afresh.
		p.snap = nil
		// Content whose tag was retired while another tag held it (the pointer, latest, another
		// release) goes once no tag does, whatever happened: what a tag still holds stays.
		defer func() {
			if serr := p.sweepMarked(ctx, touched...); serr != nil {
				err = errors.Join(err, serr)
			}
		}()
		if pointerGone {
			if rerr := p.retreatPointer(ctx, channel); rerr != nil {
				err = errors.Join(err, rerr)
				return
			}
		}
		// Also what a prune stopped earlier left: a pointer on a deleted release, a latest tag.
		if serr := p.settleLatest(ctx, channel, nil); serr != nil {
			err = errors.Join(err, serr)
		}
		p.sweepCharts(ctx, channel)
	}()
	for _, r := range rs {
		if !prunes[r.Manifest.Tag] {
			continue
		}
		if ptr != nil && ptr.Manifest.Tag == r.Manifest.Tag {
			pointerGone = true
		}
		for _, rt := range p.releaseTags(r.Manifest) {
			touched = append(touched, rt.repo)
			t, err := p.Registry.Tag(rt.repo, rt.tag)
			if err != nil {
				return pruned, err
			}
			if err := p.untag(ctx, t); err != nil {
				return pruned, err
			}
		}
		// The disks the release boots (its own, or another's set) go, by digest, unless a release
		// left boots them, or they are another channel's set.
		if rd := bootSet(r.Manifest); !rd.empty() {
			if kept == nil {
				if kept, err = p.keptDisks(ctx); err != nil {
					return pruned, err
				}
			}
			for _, f := range sortedKeys(rd.disks) {
				d := rd.disks[f]
				switch {
				case named[d]:
					// A release left boots it: kept whole, tag included.
					p.logf("disk %s of %s kept: a release left boots it", registry.Short(d), r.Manifest.Tag)
					continue
				case !kept[d]:
					if err := p.remove(ctx, p.diskRepo(), d); err != nil {
						return pruned, err
					}
					continue
				}
				// Another channel's set (a promotion re-tags the same disk): only this tag goes,
				// where the registry deletes a tag alone.
				t, err := p.Registry.Tag(p.diskRepo(), release.DiskTag(rd.release, f))
				if err != nil {
					return pruned, err
				}
				switch err := p.Registry.DeleteTag(ctx, t); {
				case errors.Is(err, registry.ErrDeleteRefused):
					p.logf("disk %s of %s kept: it is a channel's disk set, and the registry deletes no tag alone", registry.Short(d), r.Manifest.Tag)
				case err != nil:
					return pruned, err
				default:
					p.snap.drop(t)
				}
			}
		}
		t, err := p.Registry.Tag(p.releaseRepo(), r.Manifest.Tag)
		if err != nil {
			return pruned, err
		}
		if err := p.untag(ctx, t); err != nil {
			return pruned, err
		}
		p.logf("pruned %s", r.Manifest.Tag)
		pruned = append(pruned, r.Manifest.Tag)
	}
	return pruned, nil
}

func sortedKeys(m map[string]string) []string { return slices.Sorted(maps.Keys(m)) }

// repoTag is a tag of a repository, and the digest the release records under it.
type repoTag struct{ repo, tag, digest string }

// releaseTags are the tags a release's artifacts are published under but its disks' (which disk
// sets keep) and the release's own: each image's, the installer's, the chart's version and the
// OS bundle's.
func (p *Publisher) releaseTags(m *release.Manifest) []repoTag {
	var tags []repoTag
	for _, img := range sortedKeys(m.Artifacts.Images) {
		tags = append(tags, repoTag{p.imageRepo(img), m.Tag, m.Artifacts.Images[img]})
	}
	if m.Artifacts.Installer != "" {
		tags = append(tags, repoTag{p.installerRepo(), m.Tag, m.Artifacts.Installer})
	}
	if c := m.Artifacts.Chart; c != nil {
		tags = append(tags, repoTag{p.chartRepo(m.Channel), c.Version, c.Digest})
	}
	if m.Artifacts.OS != "" {
		tags = append(tags, repoTag{p.osRepo(), m.Tag, m.Artifacts.OS})
	}
	if m.Artifacts.OpenTofu != "" {
		tags = append(tags, repoTag{p.openTofuRepo(), m.Tag, m.Artifacts.OpenTofu})
	}
	return tags
}
