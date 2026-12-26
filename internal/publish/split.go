package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
)

// A ship split over jobs. The jobs that build (Build) run the project's code — its Dockerfiles, its
// commands — and read the registry alone; one reads the built content (Inspect); the last one (Ship,
// with Parts) runs none of it, and alone may write and sign. Each plans the ship as Ship does, from
// the same tree: a part is taken for the inputs digest its node has there, never for its name.

// NodeDisk is the node of the disk of format.
func NodeDisk(format string) string { return "disk/" + format }

// SplitNodes are the nodes a project's release is built from, each a job's, in the order they need
// one another: the release's values, the images built, the OS bundle, its disks.
func SplitNodes(p *project.Project, g *graph.Graph) []string {
	out := []string{NodeRelease}
	for _, n := range g.Nodes {
		if n.Kind == graph.KindImage && n.Pinned == "" {
			out = append(out, n.ID)
		}
	}
	if k := p.Spec.Shapes.Kairos; k != nil {
		out = append(out, graph.KindOSBundle)
		for _, f := range k.Formats() {
			out = append(out, NodeDisk(f))
		}
	}
	return out
}

// building is a job making parts.
type building struct {
	nodes []string // those it was asked
	out   string
	made  map[string]string // the parts written: their digests by node
	// upstream are the images a pinned reference gives, read from there: nothing mirrored them yet.
	upstream map[string]name.Digest
}

func (b *building) wants(node string) bool { return slices.Contains(b.nodes, node) }

// sameInputs is what the jobs of one release share.
const sameInputs = "every job works from the same commit, untracked files (images.<key>.untracked) and pull account, with the same channel and revision, and no other release of the project is published or yanked meanwhile (one was: run every job again, not the failed ones alone)"

// given is the part node, made of the inputs key for repo; nil when this run is to build it, and an
// error when it is not and was given none.
func (p *Publisher) given(node, repo, key string) (*Part, error) {
	part := p.Parts.Node(node)
	if part == nil {
		if p.building != nil && !p.building.wants(node) {
			return nil, fmt.Errorf("%s: the registry holds none of these inputs, and no part %s was given (--parts): run its job first (stowage build %s)", node, node, node)
		}
		if p.building == nil && p.Parts != nil {
			return nil, fmt.Errorf("%s: the registry holds none of these inputs (%s), and no part of it was given: run its job again (stowage build %s), or every job if a release of the project was published or yanked since the first", node, key, node)
		}
		return nil, nil
	}
	r, err := p.Registry.Repo(repo)
	if err != nil {
		return nil, err
	}
	if part.Inputs != key || part.Repository != r.Name() {
		return nil, fmt.Errorf("%s: its part was made of the inputs %s for %s, and this run's are %s for %s: %s", node, part.Inputs, part.Repository, key, r.Name(), sameInputs)
	}
	return part, nil
}

// take is the artifact of the part node (given): pushed by digest to repo, or, in a job that builds,
// read where it is. ok is false when this run is to build it.
func (p *Publisher) take(ctx context.Context, node, repo, key string) (d name.Digest, ok bool, err error) {
	part, err := p.given(node, repo, key)
	if err != nil || part == nil {
		return d, false, err
	}
	if d, err = p.Registry.Digest(repo, part.Digest); err != nil {
		return d, false, err
	}
	if p.building != nil {
		return d, true, nil
	}
	p.logf("%s: push %s", node, registry.Short(part.Digest))
	if strings.HasPrefix(node, "disk/") {
		m, err := part.artifact()
		if err != nil {
			return d, false, fmt.Errorf("%s: %w", node, err)
		}
		if _, err := p.Registry.PutManifest(ctx, d.Context(), m, nil); err != nil {
			return d, false, fmt.Errorf("%s: %w", node, err)
		}
		return d, true, nil
	}
	img, err := part.image()
	if err != nil {
		return d, false, fmt.Errorf("%s: %w", node, err)
	}
	return d, true, p.Registry.WriteImage(ctx, d, img)
}

// putImage pushes a built image by its digest, or makes it the part node. images are those an OS
// bundle is made of.
func (p *Publisher) putImage(ctx context.Context, node, key string, dst name.Digest, img v1.Image, images map[string]string) error {
	if p.building == nil {
		return p.Registry.WriteImage(ctx, dst, img)
	}
	return p.part(node, func(w *partWriter) error {
		w.Inputs, w.Images = key, images
		return w.setImage(dst.Context(), img)
	})
}

// putArtifact pushes a built artifact by its digest, or makes it the part node.
func (p *Publisher) putArtifact(ctx context.Context, node, key string, repo name.Repository, m registry.Manifest) (h v1.Hash, err error) {
	if p.building == nil {
		return p.Registry.PutManifest(ctx, repo, m, nil)
	}
	err = p.part(node, func(w *partWriter) error {
		w.Inputs = key
		h, err = w.setArtifact(repo, m)
		return err
	})
	return h, err
}

// part writes node's part, which the rest of the run reads as if it were published.
func (p *Publisher) part(node string, write func(*partWriter) error) error {
	b := p.building
	w, err := newPart(b.out, node, p.StowageVersion)
	if err != nil {
		return err
	}
	if err := write(w); err != nil {
		return fmt.Errorf("the part %s: %w", node, err)
	}
	sum, err := w.done()
	if err != nil {
		return fmt.Errorf("the part %s: %w", node, err)
	}
	if o := p.Registry.Overlay(); o != nil {
		if err := w.overlay(o); err != nil {
			return fmt.Errorf("the part %s: %w", node, err)
		}
	}
	b.made[node] = sum
	return nil
}

// source is where image img's manifest digest is read: its repository, or, in a job that builds,
// where a pinned reference names it.
func (p *Publisher) source(img, repo, digest string) (*registry.Client, name.Digest, error) {
	if p.building != nil {
		if up, ok := p.building.upstream[img]; ok {
			return p.Upstream, up.Context().Digest(digest), nil
		}
	}
	d, err := p.Registry.Digest(repo, digest)
	return p.Registry, d, err
}

// startParts has the run make parts for nodes in out, until the function it returns is called.
func (p *Publisher) startParts(nodes []string, out string) func() {
	p.building = &building{nodes: nodes, out: out, made: map[string]string{}, upstream: map[string]name.Digest{}}
	return func() { p.building = nil }
}

// Build makes the parts nodes (SplitNodes) of the ship o in out, reading those they need from
// p.Parts and the registry, and writing nothing there. It returns each part's digest by node, none
// for an artifact the registry already holds.
func (p *Publisher) Build(ctx context.Context, o ShipOptions, nodes []string, out string) (map[string]string, error) {
	if err := p.canMakeInstaller(); err != nil {
		return nil, err
	}
	defer p.startParts(nodes, out)()
	disks := slices.ContainsFunc(nodes, func(n string) bool { return strings.HasPrefix(n, "disk/") })
	os := disks || slices.Contains(nodes, graph.KindOSBundle)
	o.Disks = o.Disks || disks
	sp, err := p.planShip(ctx, &o)
	if err != nil {
		return nil, err
	}
	known := SplitNodes(p.Project, sp.g)
	for _, n := range nodes {
		if !slices.Contains(known, n) {
			return nil, fmt.Errorf("%s is no part of this release (%s)", n, strings.Join(known, ", "))
		}
	}
	if p.building.wants(NodeRelease) {
		if err := p.part(NodeRelease, func(w *partWriter) error {
			w.Inputs, w.Version, w.Revision, w.Channel, w.Changelog = sp.release.Inputs, o.Version, o.Revision, o.Channel, sp.g.Changelog
			return nil
		}); err != nil {
			return nil, err
		}
	}
	images := map[string]string{}
	for _, pl := range sp.plans {
		node := graph.KindImage + "/" + pl.image
		switch {
		case pl.action == actCopy:
			p.building.upstream[pl.image] = pl.from
		case pl.action != actBuild:
		case p.building.wants(node), p.Parts.Node(node) != nil:
			p.step("image " + pl.image)
			if err := p.prepareImage(ctx, o.Version, pl); err != nil {
				return nil, err
			}
		case !os:
			continue
		default:
			// A disk's job is given the OS bundle, not each image it holds: the bundle's inputs, checked
			// against this tree's below, are of the images its part names.
			b := p.Parts.Node(graph.KindOSBundle)
			if b == nil || b.Images[pl.image] == "" {
				return nil, fmt.Errorf("%s: the registry holds none of these inputs, and no part %s was given (--parts): run its job first (stowage build %s)", node, node, node)
			}
			pl.digest = b.Images[pl.image]
		}
		images[pl.image] = pl.digest
	}
	if !os {
		return p.building.made, nil
	}
	configs, manifests := map[string]string{}, map[string]string{}
	if p.Parts.Node(graph.KindOSBundle) == nil {
		platform, err := v1.ParsePlatform(graph.Platform)
		if err != nil {
			return nil, err
		}
		for _, pl := range sp.plans {
			from, d, err := p.source(pl.image, p.imageRepo(pl.image), pl.digest)
			if err != nil {
				return nil, err
			}
			pm, pc, err := from.PlatformImage(ctx, d, *platform)
			if err != nil {
				return nil, fmt.Errorf("image %s: %w", pl.image, err)
			}
			manifests[pl.image], configs[pl.image] = pm.String(), pc.String()
		}
	}
	osNode, _ := sp.g.Node(graph.KindOSBundle)
	var immutable *Ref
	if sp.existing != nil && !sp.channel.Mutable {
		immutable = sp.existing
	}
	p.step("os bundle")
	if _, err := p.planOS(ctx, o, disks, sp.tag, sp.channel.Mutable || sp.existing == nil, osNode.Inputs, images, configs, manifests, sp.sources, immutable); err != nil {
		return nil, err
	}
	return p.building.made, nil
}

// Inspect makes the part NodeInspect of the ship o in out: the SBOM of each image and of the OS
// bundle that has none a trusted key or workflow attested, and what p.VEX says of the programs each
// lists. It returns the part's digest.
func (p *Publisher) Inspect(ctx context.Context, o ShipOptions, out string) (string, error) {
	if !p.Project.Spec.Signs() {
		return "", errors.New("signing is none: such a release carries no SBOM, and nothing is inspected")
	}
	if err := p.canMakeInstaller(); err != nil {
		return "", err
	}
	defer p.startParts([]string{NodeInspect}, out)()
	sp, err := p.planShip(ctx, &o)
	if err != nil {
		return "", err
	}
	type subject struct {
		what string
		from *registry.Client
		d    name.Digest
	}
	var subjects []subject
	images := map[string]string{}
	for _, pl := range sp.plans {
		if pl.action == actCopy {
			p.building.upstream[pl.image] = pl.from
		} else if err := p.prepareImage(ctx, o.Version, pl); err != nil {
			return "", err
		}
		images[pl.image] = pl.digest
		from, d, err := p.source(pl.image, p.imageRepo(pl.image), pl.digest)
		if err != nil {
			return "", err
		}
		subjects = append(subjects, subject{"image " + pl.image, from, d})
	}
	if p.hasOS() {
		osNode, _ := sp.g.Node(graph.KindOSBundle)
		var immutable *Ref
		if sp.existing != nil && !sp.channel.Mutable {
			immutable = sp.existing
		}
		osp, err := p.planOS(ctx, o, false, sp.tag, sp.channel.Mutable || sp.existing == nil, osNode.Inputs, images, nil, nil, sp.sources, immutable)
		if err != nil {
			return "", err
		}
		d, err := p.Registry.Digest(p.osRepo(), osp.os.digest)
		if err != nil {
			return "", err
		}
		subjects = append(subjects, subject{"os bundle", p.Registry, d})
	}
	err = p.part(NodeInspect, func(w *partWriter) error {
		j := &judging{}
		seen := map[string]bool{}
		for _, s := range subjects {
			p.step("inspect " + s.what)
			// Published, it is attested on the digest in the project's own repository.
			doc, err := p.Signer.Attestation(ctx, p.published(s.what, s.d))
			if errors.Is(err, ErrNoAttestation) {
				if doc, err = p.readSBOM(ctx, s.from, s.d); err == nil {
					err = w.add("sbom/"+strings.TrimPrefix(s.d.DigestStr(), "sha256:"), "", bytes.NewReader(doc))
				}
			}
			if err != nil {
				return fmt.Errorf("the SBOM of %s: %w", s.what, err)
			}
			key := docKey(doc)
			if p.VEX == nil || seen[key] {
				continue
			}
			seen[key] = true
			judged, err := p.judgeBinaries(ctx, j, s.from, s.d, sbom.Platform, doc)
			if err != nil {
				return err
			}
			b, err := json.Marshal(judged)
			if err != nil {
				return err
			}
			if err := w.add("vex/"+key, "", bytes.NewReader(b)); err != nil {
				return err
			}
		}
		return nil
	})
	return p.building.made[NodeInspect], err
}

// published is d in the repository the release publishes what in.
func (p *Publisher) published(what string, d name.Digest) name.Digest {
	if img, ok := strings.CutPrefix(what, "image "); ok {
		if r, err := p.Registry.Digest(p.imageRepo(img), d.DigestStr()); err == nil {
			return r
		}
	}
	return d
}

// readSBOM is the SBOM of d's image for the platform a release runs on, read through a proxy of
// that one image: the tool that parses it holds no account, and what a part gives is in no registry.
func (p *Publisher) readSBOM(ctx context.Context, from *registry.Client, d name.Digest) ([]byte, error) {
	m, ok := p.SBOM.(ProxiedSBOM)
	if !ok {
		return nil, errors.New("no SBOM maker")
	}
	platform, err := v1.ParsePlatform(sbom.Platform)
	if err != nil {
		return nil, err
	}
	pm, _, err := from.PlatformImage(ctx, d, *platform)
	if err != nil {
		return nil, err
	}
	src, acct, stop, err := from.ReadProxy(ctx, d.Context().Digest(pm.String()))
	if err != nil {
		return nil, err
	}
	defer stop()
	return m.Proxied(ctx, src, acct, d, sbom.Platform)
}

// checkParts refuses a ship whose parts are not all there, or not of this tree: the images', the OS
// bundle's and its disks', each found before anything is written.
func (p *Publisher) checkParts(ctx context.Context, o *ShipOptions, sp *shipPlan) error {
	images := map[string]string{}
	for _, pl := range sp.plans {
		images[pl.image] = pl.digest
		if pl.action != actBuild {
			continue
		}
		part, err := p.given(graph.KindImage+"/"+pl.image, p.imageRepo(pl.image), pl.node.Inputs)
		if err != nil {
			return err
		}
		images[pl.image] = part.Digest
	}
	if !p.hasOS() {
		return nil
	}
	mutable := sp.channel.Mutable || sp.existing == nil
	// held is the digest of node's artifact, which the registry holds or a part gives.
	held := func(node, repo, tag, key string, of func(release.Artifacts) string) (string, error) {
		t, err := p.Registry.Tag(repo, tag)
		if err != nil {
			return "", err
		}
		a := &artifact{what: node, tag: t, key: key}
		var cands []string
		for _, src := range sp.sources {
			cands = append(cands, of(src.Manifest.Artifacts))
		}
		if err := p.planKept(ctx, a, mutable, cands); err != nil || a.action != actBuild {
			return a.digest, err
		}
		part, err := p.given(node, repo, key)
		if err != nil {
			return "", err
		}
		return part.Digest, nil
	}
	osNode, _ := sp.g.Node(graph.KindOSBundle)
	bundle, err := held(graph.KindOSBundle, p.osRepo(), sp.tag, graph.OSKey(osNode.Inputs, images), func(a release.Artifacts) string { return a.OS })
	if err != nil || !o.Disks {
		return err
	}
	for _, f := range p.Project.Spec.Shapes.Kairos.Formats() {
		if _, err := held(NodeDisk(f), p.diskRepo(), release.DiskTag(sp.tag, f), graph.DiskKey(bundle, f), func(a release.Artifacts) string { return a.Disks[f] }); err != nil {
			return err
		}
	}
	return nil
}

// isInstaller reports whether d is the installer's, the one artifact a run that publishes parts makes.
func (p *Publisher) isInstaller(d name.Digest) bool {
	r, err := p.Registry.Repo(p.installerRepo())
	return err == nil && d.Context().Name() == r.Name()
}

// noBuild refuses a build in a run that publishes parts: whatever is missing was another job's.
type noBuild struct{}

func (noBuild) Build(context.Context, *project.Project, BuildRequest) (v1.Image, func(), error) {
	return nil, nil, errors.New("this run publishes what other jobs built, and builds nothing")
}

type noDisks struct{}

func (noDisks) Build(context.Context, kairos.DiskRequest) (kairos.Disks, func(), error) {
	return kairos.Disks{}, nil, errors.New("this run publishes what other jobs built, and makes no disk")
}

// UseParts has the publisher take what ps holds in place of building, and build nothing: the
// release's version, which it returns with its options, and its changelog are the part
// NodeRelease's.
func (p *Publisher) UseParts(ps *Parts) (ShipOptions, error) {
	o, err := p.UseRelease(ps)
	if err != nil {
		return o, err
	}
	if p.signed() && ps.Node(NodeInspect) == nil {
		return ShipOptions{}, fmt.Errorf("no part %s: its job reads the SBOMs this one signs (stowage inspect)", NodeInspect)
	}
	p.Parts, p.Builder, p.Disks = ps, noBuild{}, noDisks{}
	return o, nil
}

// UseRelease has the publisher take the changelog from the part NodeRelease, and returns the ship it
// is of: its version, channel and revision.
func (p *Publisher) UseRelease(ps *Parts) (ShipOptions, error) {
	rel := ps.Node(NodeRelease)
	if rel == nil {
		return ShipOptions{}, fmt.Errorf("no part %s: its job gives the version and the changelog (stowage build %s)", NodeRelease, NodeRelease)
	}
	if _, ok := p.Project.Spec.Channels[rel.Channel]; !ok {
		return ShipOptions{}, fmt.Errorf("the part %s is for the channel %q, which is not declared", NodeRelease, rel.Channel)
	}
	p.Project.Changelog = givenChangelog(rel.Changelog)
	return ShipOptions{Version: rel.Version, Revision: rel.Revision, Channel: rel.Channel}, nil
}

// givenChangelog is the one section another job read.
type givenChangelog string

func (c givenChangelog) Versions() ([]string, error)          { return nil, nil }
func (c givenChangelog) Section(string) (string, bool, error) { return string(c), true, nil }

// Made is the parts written, one line each: `<node> <digest>`.
func Made(w io.Writer, made map[string]string) error {
	for _, n := range slices.Sorted(maps.Keys(made)) {
		if _, err := fmt.Fprintf(w, "%s %s\n", n, made[n]); err != nil {
			return err
		}
	}
	return nil
}
