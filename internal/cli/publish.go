package cli

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/installerbin"
	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/keyless"
	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/ui"
)

// lintGate refuses to publish a project with lint errors; warnings are printed and pass.
func (o *options) lintGate() error {
	if err := o.requires(); err != nil {
		return err
	}
	res, err := lint.Run(o.root, o.specFile(), o.now())
	if err != nil {
		return err
	}
	if res.Errors() == 0 {
		return nil
	}
	p := ui.New(o.err, o.json)
	for _, f := range res.Findings {
		fmt.Fprintln(o.err, findingLine(p, f))
	}
	return fmt.Errorf("lint: %d error(s): fix them before publishing", res.Errors())
}

// access is the credential a command needs.
type access int

const (
	readAccess    access = iota // registry.pull: what operators hold
	writeAccess                 // registry.push: the publisher's
	listAccess                  // registry.pull, reading manifests only: no signature is checked
	pruneAccess                 // registry.push, deleting alone: no signature is made, so no workflow is needed
	buildAccess                 // registry.push, read alone, by a job that builds a part: nothing is signed nor checked
	inspectAccess               // registry.push, read alone, by the job that inspects them: signatures are checked
)

// writes reports whether the command changes the registry, with the push account.
func (a access) writes() bool { return a == writeAccess || a == pruneAccess }

// ships reports whether the command plans a ship, with the push account: it knows what a release is
// made of.
func (a access) ships() bool { return a.writes() || a == buildAccess || a == inspectAccess }

// publisher opens a Publisher on the project's registry. Read-only commands use the pull account,
// so a check never needs the publisher's secret.
func (o *options) publisher(ctx context.Context, p *project.Project, a access) (*publish.Publisher, error) {
	cred, key := p.Spec.Registry.Push, "registry.push"
	if !a.ships() {
		cred, key = p.Spec.Registry.Pull, "registry.pull"
	}
	kc, err := registry.Keychain(cred, o.getenv)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	builder, disks, workDir := o.builder, o.disks, ""
	kairosShape := p.Spec.Shapes.Kairos != nil
	var up publish.CloudUploader
	var cloudVars map[string]map[string]string
	var cloudErr error
	if a.ships() && (builder == nil || kairosShape) {
		// Builds land in the user's cache, on disk: an OS bundle and its disks are gigabytes.
		cache, err := o.userCacheDir()
		if err != nil {
			return nil, err
		}
		if builder == nil {
			builder = o.dockerBuilder(cache)
		}
		if kairosShape {
			workDir = filepath.Join(cache, "stowage", "os")
			if disks == nil {
				disks = &kairos.DiskBuilder{WorkDir: filepath.Join(cache, "stowage", "disks"), Stdout: o.err, Stderr: o.err}
			}
			// Only ship and promote register images: the refusal is theirs, not yank's or prune's.
			up, cloudVars, cloudErr = o.clouds(p, cache)
		}
	}
	// A large blob's push logs its progress where the run logs; on a terminal, as a progress bar.
	log := o.log()
	opts := append(slices.Clip(o.registryOpts), registry.WithLog(log), registry.WithProgress(log))
	if a == buildAccess || a == inspectAccess {
		over, err := o.parts.Overlay()
		if err != nil {
			return nil, err
		}
		opts = append(opts, registry.WithOverlay(over))
	}
	reg := registry.New(kc, opts...)
	var signer publish.Signer
	if a != listAccess && a != buildAccess {
		if signer, err = o.signer(ctx, p, kc, a, reg); err != nil {
			return nil, err
		}
	}
	var pull *payload.Account
	var del publish.Deleter
	var sboms publish.SBOMMaker
	if (a.writes() || a == inspectAccess) && p.Spec.Signs() {
		if sboms, err = o.sbomMaker(p, kc); err != nil {
			return nil, err
		}
	}
	// The audit gate's scanner, kept with stowage audit's database.
	var scan *sbom.Scanner
	if a.writes() && p.Spec.Audit != nil {
		if scan, err = o.scanner(cmp.Or(o.auditDB, o.getenv(AuditDBEnv))); err != nil {
			return nil, err
		}
	}
	// The judge of the Go binaries a signed release carries, for the VEX beside their SBOMs.
	var vex publish.VEXJudge
	if (a.writes() || a == inspectAccess) && p.Spec.Signs() {
		cache, err := o.userCacheDir()
		if err != nil {
			return nil, err
		}
		vex = publish.Govulncheck{Cache: filepath.Join(cache, "stowage", "govulncheck"), DB: o.getenv(GovulnDBEnv)}
	}
	var installers installerbin.Set
	if a.ships() {
		if installers, err = o.installerSet(); err != nil {
			return nil, fmt.Errorf("this stowage's installers: %w", err)
		}
		if pull, err = o.pullAccount(p); err != nil {
			return nil, err
		}
		if a.writes() {
			if del, err = o.deleter(p); err != nil {
				return nil, err
			}
		}
	}
	return &publish.Publisher{
		Project:        p,
		Signer:         signer,
		SBOM:           sboms,
		Registry:       reg,
		Upstream:       registry.New(authn.DefaultKeychain, o.registryOpts...),
		Anonymous:      registry.New(authn.NewMultiKeychain(), o.registryOpts...),
		Builder:        builder,
		Disks:          disks,
		WorkDir:        workDir,
		Cloud:          up,
		CloudVars:      cloudVars,
		CloudErr:       cloudErr,
		Parts:          o.parts,
		Deleter:        del,
		StowageVersion: o.buildVersion,
		Installer:      installers,
		Pull:           pull,
		Scan:           scan,
		VEX:            vex,
		AuditOverride:  o.auditOverride,
		Now:            o.now,
		Log:            log,
		Step:           log.Step,
	}, nil
}

// auditFlags are ship's and promote's: the gate's database and override.
func (o *options) auditFlags(c *cobra.Command) {
	c.Flags().StringVar(&o.auditDB, "audit-db", "", "a grype database archive the audit gate scans with, for a host that does not reach grype's servers (default: $"+AuditDBEnv+")")
	c.Flags().StringVar(&o.auditOverride, "audit-override", "", "publish past the audit gate's refusal of a finding, for this reason (recorded in the release)")
}

// AuditDBEnv is the grype database archive the audit gate scans with when --audit-db is not given:
// for a hook ship, from the commit's environment.
const AuditDBEnv = "STOWAGE_AUDIT_DB"

// GovulnDBEnv is the Go vulnerability database the VEX's judge reads (govulncheck's -db: an
// https:// or file:// URL), when set; else govulncheck's default, https://vuln.go.dev.
const GovulnDBEnv = "STOWAGE_GOVULN_DB"

// recipeCache is publish.RecipeCacheEnv's value, refused when unknown.
func (o *options) recipeCache() (publish.RecipeCache, error) {
	rc, err := publish.ParseRecipeCache(o.getenv(publish.RecipeCacheEnv))
	if err != nil {
		return "", fmt.Errorf("%s: %w", publish.RecipeCacheEnv, err)
	}
	return rc, nil
}

// dockerBuilder is the builder of a run that injects none: the local Docker engine, its work
// directory in cache, its recipes' cache as publish.RecipeCacheEnv says. Only a build reads that setting:
// a value it does not know refuses ship (recipeCache), never a command that builds nothing.
func (o *options) dockerBuilder(cache string) *publish.DockerBuilder {
	rc, err := o.recipeCache()
	if err != nil {
		rc = publish.RecipeCache(o.getenv(publish.RecipeCacheEnv)) // Build refuses it
	}
	return &publish.DockerBuilder{WorkDir: filepath.Join(cache, "stowage", "build"), Stdout: o.err, Stderr: o.err, RecipeCache: rc, Now: o.now}
}

// DisksEnv set to 1 or true publishes the disks as --disks does: for a hook ship, from the
// commit's environment.
const DisksEnv = "STOWAGE_SHIP_DISKS"

func (o *options) envDisks() bool {
	v := strings.ToLower(strings.TrimSpace(o.getenv(DisksEnv)))
	return v == "1" || v == "true"
}

// deleter is how the publisher deletes a manifest by digest (registry.delete): nil, the
// registry's distribution API, for oci.
func (o *options) deleter(p *project.Project) (publish.Deleter, error) {
	d := p.Spec.Registry.Delete
	if d.Or("oci").Name != "github" {
		return nil, nil
	}
	c, err := providers.GitHubDelete(d, p.Spec.Registry.Push)
	if err != nil {
		return nil, fmt.Errorf("registry.delete: %w", err)
	}
	token := o.getenv(c.TokenEnv)
	if token == "" {
		return nil, fmt.Errorf("registry.delete: %s is not set: the github provider deletes with it", c.TokenEnv)
	}
	return &registry.GitHubPackages{API: c.API, Token: token}, nil
}

// pullAccount is the project's pull account as the installer bakes it in: the token provider's
// user, with its password from the publisher's environment; nil when registry.pull is not a token
// or the password is not set (ship refuses then, naming the variable).
func (o *options) pullAccount(p *project.Project) (*payload.Account, error) {
	if p.Spec.Registry.Pull.Name != "token" {
		return nil, nil
	}
	c, err := providers.Token(p.Spec.Registry.Pull)
	if err != nil {
		return nil, fmt.Errorf("registry.pull: %w", err)
	}
	pw := o.getenv(c.TokenEnv)
	if pw == "" {
		return nil, nil
	}
	return &payload.Account{User: c.User, Password: pw}, nil
}

// sbomMaker is syft through the Docker CLI, reaching the registry with the publisher's
// credentials (o.sboms in tests).
func (o *options) sbomMaker(p *project.Project, kc authn.Keychain) (publish.SBOMMaker, error) {
	if o.sboms != nil {
		return o.sboms, nil
	}
	repo, err := name.NewRepository(p.Spec.Registry.Prefix, name.StrictValidation)
	if err != nil {
		return nil, err
	}
	auth, err := kc.Resolve(repo.Registry)
	if err != nil {
		return nil, err
	}
	cache, err := o.userCacheDir()
	if err != nil {
		return nil, err
	}
	return &publish.SyftMaker{Docker: sbom.DockerCLI, Registry: repo.Registry, Auth: auth, WorkDir: filepath.Join(cache, "stowage", "sbom")}, nil
}

// signer returns the project's signer, nil when it does not sign; it reads signatures with reg,
// the publisher's client. A read-only command gets a verify-only signer that reaches the
// registry with the pull account.
func (o *options) signer(ctx context.Context, p *project.Project, kc authn.Keychain, a access, reg *registry.Client) (publish.Signer, error) {
	if !p.Spec.Signs() {
		return nil, nil
	}
	c, err := providers.SigningKeys(p.Spec.Signing)
	if err != nil {
		return nil, fmt.Errorf("signing: %w", err)
	}
	repo, err := name.NewRepository(p.Spec.Registry.Prefix, name.StrictValidation)
	if err != nil {
		return nil, err
	}
	auth, err := kc.Resolve(repo.Registry)
	if err != nil {
		return nil, err
	}
	cache, err := o.userCacheDir()
	if err != nil {
		return nil, err
	}
	s := publish.CosignSigner{Cosign: o.getenv("STOWAGE_COSIGN"), Registry: repo.Registry, Auth: auth, WorkDir: filepath.Join(cache, "stowage", "sign"),
		Reader: reg}
	for _, k := range c.PublicKeys {
		path, err := spec.ProjectPath(p.Root, k)
		if err != nil {
			return nil, fmt.Errorf("signing.public_keys: %w", err)
		}
		s.PublicKeys = append(s.PublicKeys, path)
	}
	if s.Identity, err = providers.SigningIdentity(p.Spec.Signing); err != nil {
		return nil, fmt.Errorf("signing: %w", err)
	}
	if a == writeAccess && s.Identity != nil {
		if s.Workflow, err = publish.NewWorkflow(ctx, *s.Identity, &keyless.Tokens{Getenv: o.getenv}, reg, o.sigstore); err != nil {
			return nil, err
		}
	}
	if a.writes() {
		for _, k := range c.Keys {
			if !publish.KeyIsURI(k) && !filepath.IsAbs(k) {
				base := p.Root
				if o.keyRoot != "" {
					base = o.keyRoot
				}
				k = filepath.Join(base, k)
			}
			s.Keys = append(s.Keys, k)
		}
	}
	signer, err := publish.NewCosignSigner(s)
	if err != nil || len(s.Keys) == 0 {
		return signer, err
	}
	// Each key's signatures must verify with a key installs trust: checked once, before the
	// command writes anything. The signer signs with each key as it read it when made (a file's
	// private copy; env:// and KMS keys do not change under a run), the key checked. A test
	// release is signed with the run's key alone, which must be the one its public key names, so
	// no form of the project's key (env://, a copy re-encrypted) signs it.
	if o.test.Key != "" {
		err = keysListed(ctx, signer, "--test-key", func(int) error {
			return fmt.Errorf("--test-key %s is not the key of --test-public-key %s: not signed", o.test.Key, o.test.Public)
		})
	} else {
		err = keysListed(ctx, signer, "signing.keys", func(i int) error {
			return fmt.Errorf("signing.keys: %s is not the private key of any of signing.public_keys, so installs would not trust what it signs: list its public key there (cosign public-key --key %s)", c.Keys[i], signer.Keys[i])
		})
	}
	if err != nil {
		return nil, err
	}
	return signer, nil
}

// openPublisher opens the project, its publisher and the channel (the default one when empty).
func (o *options) openPublisher(ctx context.Context, channel *string, a access) (*project.Project, *publish.Publisher, error) {
	p, err := o.open()
	if err != nil {
		return nil, nil, err
	}
	if *channel == "" {
		*channel = defaultChannel(p.Spec.Channels, p.Spec.ChannelNames())
	}
	if _, ok := p.Spec.Channels[*channel]; !ok {
		return nil, nil, fmt.Errorf("channel %q is not declared (%s)", *channel, strings.Join(p.Spec.ChannelNames(), ", "))
	}
	pub, err := o.publisher(ctx, p, a)
	return p, pub, err
}

func (o *options) printRelease(p *project.Project, r *publish.Ref) error {
	if o.json {
		out := map[string]any{"digest": r.Digest.String(), "manifest": r.Manifest}
		if r.AuditOverride != "" {
			out["audit_override"] = r.AuditOverride
		}
		if o.artifacts != nil {
			out["artifacts"] = o.artifacts
		}
		return o.emitJSON(out)
	}
	m := r.Manifest
	out := ui.New(o.out, false)
	fmt.Fprintf(o.out, "%s\n%s\n", out.Heading(fmt.Sprintf("%s %s revision %d · channel %s · tag %s · seq %d", m.Name, m.ProjectVersion, m.Revision, m.Channel, m.Tag, m.ReleaseSeq)), out.Dim(r.Digest.String()))
	if r.AuditOverride != "" {
		fmt.Fprintf(o.out, "published past its audit gate: %s\n", r.AuditOverride)
	}
	for _, l := range shapeLines(p.Spec, m) {
		fmt.Fprintln(o.out, l)
	}
	return nil
}

// shapeLines name what the release can install, one line per shape the spec declares: the kairos
// shape's says whether vm create has disks to boot (the release's own, or those its manifest
// records from its channel) or is refused, with the ship that publishes them. A release on an
// immutable channel keeps the artifacts it was published with, so its disks come with the next
// revision; a mutable channel's same revision takes them.
func shapeLines(s *spec.Spec, m *release.Manifest) []string {
	var out []string
	a := m.Artifacts
	for _, sh := range s.Shapes.Names() {
		// What the release carries tells its shapes where it can: a chart, an OS bundle.
		switch {
		case sh == "kubernetes" && a.Chart == nil:
			out = append(out, "kubernetes: no chart — k8s install refused")
			continue
		case sh == "kairos" && a.OS == "":
			out = append(out, "kairos: no OS bundle — vm create and VM upgrades refused")
			continue
		case sh != "kairos":
			out = append(out, sh+": installable")
			continue
		}
		switch {
		case len(a.Disks) > 0:
			var formats []string
			for _, f := range spec.DiskFormats {
				if a.Disks[f] != "" {
					formats = append(formats, f)
				}
			}
			out = append(out, "kairos: disks "+strings.Join(formats, ", "))
		case a.BootDisks != nil:
			out = append(out, fmt.Sprintf("kairos: no disks of its own — vm create boots %s's disks, then writes this release's OS", a.BootDisks.Release))
		case len(s.Shapes.Kairos.DiskFormats) == 0:
			out = append(out, "kairos: no disk_formats — the OS bundle alone, which upgrades a VM; vm create refused")
		default:
			rev := m.Revision + 1
			if ch, ok := s.Channels[m.Channel]; ok && ch.Mutable {
				rev = m.Revision
			}
			out = append(out, fmt.Sprintf("kairos: no disks — vm create refused; a ship of %s with them publishes them (stowage ship --disks --channel %s --revision %d, from a tree at %s)",
				m.ProjectVersion, m.Channel, rev, m.ProjectVersion))
		}
	}
	return out
}

// printBootstrap prints how an operator gets the release's bootstrap script: its installer by
// digest, which a first install trusts as it is run, so checked first when the project signs.
func (o *options) printBootstrap(p *project.Project, r *publish.Ref) {
	if o.json || r == nil || r.Manifest.Artifacts.Installer == "" {
		return // a release published before its installer was recorded names none
	}
	m := r.Manifest
	ref := p.Spec.Registry.Prefix + "/" + m.Name + "-installer@" + m.Artifacts.Installer
	var keys []string
	if p.Spec.Signs() {
		c, err := providers.SigningKeys(p.Spec.Signing)
		if err != nil {
			fmt.Fprintf(o.out, "Check the installer with the project's public key: signing: %v\n", err)
		}
		for _, k := range c.PublicKeys {
			path, err := spec.ProjectPath(p.Root, k)
			var flag string
			if err == nil {
				flag, err = digestFlag(path)
			}
			if err != nil {
				fmt.Fprintf(o.out, "Check the installer with the project's public key: signing.public_keys: %v\n", err)
				continue
			}
			keys = append(keys, path+flag)
		}
	}
	// Each key the release's installs trust: in a rotation, the one that signs is either.
	lead := "Check the installer"
	for _, k := range keys {
		fmt.Fprintf(o.out, "%s: cosign verify --key %s --insecure-ignore-tlog=true %s\n", lead, k, ref)
		lead = "  or, with another key"
	}
	// The workflow at this release's tag, and the run's own ref: a branch calling the workflow at the
	// tag carries its name. cosign checks no numeric id of the repository, which an install does.
	if id, err := providers.SigningIdentity(p.Spec.Signing); err == nil && id != nil {
		tag := id.GitTag(m.ProjectVersion, m.Revision)
		if len(keys) > 0 {
			lead = "  or, by the release workflow"
		}
		fmt.Fprintf(o.out, "%s: cosign verify --certificate-identity %s --certificate-github-workflow-ref refs/tags/%s --certificate-oidc-issuer %s %s\n", lead, id.SAN(tag), tag, id.Issuer, ref)
	}
	if !p.Spec.Signs() {
		fmt.Fprintln(o.out, "Not signed (no signing): an install trusts whatever the registry serves.")
	}
	fmt.Fprintf(o.out, "Then: docker run --rm %s > %s.sh\n", ref, m.Name)
}

// digestFlag is what `cosign verify --key` needs besides the public key at path to check a
// signature made with its private key: cosign signs with the hash of the key's curve (SHA-384 for
// P-384, SHA-512 for P-521) but verifies with SHA-256 unless told. Empty for any other key.
func digestFlag(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	b, _ := pem.Decode(raw)
	if b == nil || b.Type != "PUBLIC KEY" {
		return "", fmt.Errorf("%s holds no PEM PUBLIC KEY block", path)
	}
	k, err := x509.ParsePKIXPublicKey(b.Bytes)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	if c, ok := sigverify.CurveOf(k); ok && c.Digest != "sha256" {
		return " --signature-digest-algorithm " + c.Digest, nil
	}
	return "", nil
}

// ship publishes the tree's release on channel (the default one when empty). want, when set, is
// the version the caller expects the tree to be at: another one is refused.
func (o *options) ship(ctx context.Context, channel string, revision int, want string, disks bool) error {
	// The one command that builds refuses a recipe cache it does not know, before anything.
	if _, err := o.recipeCache(); err != nil {
		return err
	}
	if err := o.readParts(); err != nil {
		return err
	}
	if o.parts != nil {
		return o.shipParts(ctx, disks)
	}
	if err := o.lintGate(); err != nil {
		return err
	}
	p, v, err := o.releaseVersion()
	if err != nil {
		return err
	}
	if want != "" {
		if c, err := p.Scheme.Compare(v, want); err != nil {
			return err
		} else if c != 0 {
			return fmt.Errorf("the tree is at %s now, not %s: not shipped", v, want)
		}
	}
	if channel == "" {
		channel = defaultChannel(p.Spec.Channels, p.Spec.ChannelNames())
	}
	pub, err := o.publisher(ctx, p, writeAccess)
	if err != nil {
		return err
	}
	if err := o.monthGuard(ctx, pub, p, channel, v); err != nil {
		return err
	}
	r, err := pub.Ship(ctx, publish.ShipOptions{Version: v, Channel: channel, Revision: revision, Disks: disks})
	return o.shipped(p, pub, r, err)
}

// monthGuard refuses the ship of a version out of its month, of which lint warns, unless the channel
// holds it already (a ship resumed, or a later revision of a version out).
func (o *options) monthGuard(ctx context.Context, pub *publish.Publisher, p *project.Project, channel, v string) error {
	if gerr := p.Scheme.Guard(v, o.now()); gerr != nil {
		out, err := o.released(ctx, pub, p, channel, v)
		if err != nil {
			return fmt.Errorf("version.scheme month_guard: %w, and whether %s holds it is not known: %v; not shipped", gerr, channel, err)
		}
		if !out {
			return fmt.Errorf("version.scheme month_guard: %w; not shipped", gerr)
		}
	}
	return nil
}

// shipped prints what a ship or a promotion published, r, or its failure err.
func (o *options) shipped(p *project.Project, pub *publish.Publisher, r *publish.Ref, err error) error {
	if r != nil && o.json {
		var rerr error
		if o.artifacts, rerr = pub.References(r); rerr != nil {
			return errors.Join(err, rerr)
		}
	}
	o.log().Finish(err)
	if err := o.published(p, r, err); err != nil {
		return err
	}
	o.printBootstrap(p, r)
	return nil
}

// published prints a release a ship or a promote published. A cleanup that failed after it is
// said apart, with exit status 3: the release is out, and is not shipped again.
func (o *options) published(p *project.Project, r *publish.Ref, err error) error {
	var ce *publish.CleanupError
	if errors.As(err, &ce) && r != nil {
		if perr := o.printRelease(p, r); perr != nil {
			return perr
		}
		ui.New(o.err, o.json).ErrorLine("stowage:", ce)
		return ExitError{Code: 3}
	}
	if err != nil {
		return err
	}
	return o.printRelease(p, r)
}

func shipCmd(o *options) *cobra.Command {
	var channel string
	var revision int
	var disks bool
	c := &cobra.Command{
		Use:   "ship",
		Short: "Build what changed, push the release and move the channel pointer",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.from != "" {
				if err := noReleaseFlags(cmd); err != nil {
					return err
				}
			}
			return o.ship(cmd.Context(), channel, revision, "", disks || o.envDisks())
		},
	}
	c.Flags().BoolVar(&disks, "disks", false, "also publish the kairos shape's disks (and register cloud_publish's images); the channel's older disk sets are removed")
	c.Flags().StringVar(&channel, "channel", "", "channel (default: the one that moves latest, else the first)")
	c.Flags().IntVar(&revision, "revision", 1, "package revision")
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	o.partFlags(c)
	o.auditFlags(c)
	return c
}

func verifyCmd(o *options) *cobra.Command {
	var channel string
	var revision int
	c := &cobra.Command{
		Use:   "verify [<version>]",
		Short: "Check a release (or the channel pointer's) is complete and digest-exact on the registry",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			p, pub, err := o.openPublisher(cmd.Context(), &channel, readAccess)
			if err != nil {
				return err
			}
			v := ""
			if len(args) == 1 {
				v = args[0]
			}
			wait := o.log().Spin("verifying the release on the registry")
			pub.Log = wait
			r, err := pub.Verify(cmd.Context(), channel, v, revision)
			wait.Stop()
			if err != nil {
				return err
			}
			if err := o.printRelease(p, r); err != nil {
				return err
			}
			if !o.json {
				fmt.Fprintln(o.out, ui.New(o.out, false).OK("ok"))
			}
			return nil
		},
	}
	c.Flags().StringVar(&channel, "channel", "", "channel (default: the one that moves latest, else the first)")
	c.Flags().IntVar(&revision, "revision", 1, "package revision (with <version>)")
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	return c
}

func promoteCmd(o *options) *cobra.Command {
	var from, to string
	var revision int
	c := &cobra.Command{
		Use:   "promote [<version>] --from <channel> --to <channel>",
		Short: "Publish a release on another channel by re-tagging it; nothing is rebuilt",
		Args: func(cmd *cobra.Command, args []string) error {
			if o.from != "" { // the version is the part release's
				return cobra.NoArgs(cmd, args)
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.readParts(); err != nil {
				return err
			}
			if o.parts != nil {
				return o.promoteParts(cmd, to)
			}
			if from == "" {
				return errors.New("--from is required: the channel to promote from")
			}
			if err := o.lintGate(); err != nil {
				return err
			}
			p, v, err := o.releaseVersion()
			if err != nil {
				return err
			}
			if err := p.Scheme.Validate(args[0]); err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			if c, err := p.Scheme.Compare(v, args[0]); err != nil {
				return err
			} else if c != 0 {
				return fmt.Errorf("the tree is at %s, not %s: check out the release's commit to promote it", v, args[0])
			}
			for _, ch := range []string{from, to} {
				if _, ok := p.Spec.Channels[ch]; !ok {
					return fmt.Errorf("channel %q is not declared (%s)", ch, strings.Join(p.Spec.ChannelNames(), ", "))
				}
			}
			pub, err := o.publisher(cmd.Context(), p, writeAccess)
			if err != nil {
				return err
			}
			r, err := pub.Promote(cmd.Context(), v, from, to, revision)
			return o.shipped(p, pub, r, err)
		},
	}
	c.Flags().StringVar(&from, "from", "", "source channel (required without --parts)")
	c.Flags().StringVar(&to, "to", "", "target channel (required)")
	c.Flags().IntVar(&revision, "revision", 1, "package revision")
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	o.partFlags(c)
	o.auditFlags(c)
	_ = c.MarkFlagRequired("to")
	return c
}

func yankCmd(o *options) *cobra.Command {
	var channel, reason string
	var revision int
	c := &cobra.Command{
		Use:   "yank <version> --reason <text>",
		Short: "Mark a release so consumers refuse to upgrade to it; its artifacts stay",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(reason) == "" {
				return errors.New("--reason is required")
			}
			_, pub, err := o.openPublisher(cmd.Context(), &channel, writeAccess)
			if err != nil {
				return err
			}
			wait := o.log().Spin("yanking " + args[0] + " on the registry")
			defer wait.Stop()
			pub.Log = wait
			return pub.Yank(cmd.Context(), channel, args[0], revision, reason)
		},
	}
	c.Flags().StringVar(&channel, "channel", "", "channel (default: the one that moves latest, else the first)")
	c.Flags().StringVar(&reason, "reason", "", "why (shown to operators)")
	c.Flags().IntVar(&revision, "revision", 1, "package revision")
	return c
}

func pruneCmd(o *options) *cobra.Command {
	var channel string
	var keep int
	c := &cobra.Command{
		Use:   "prune --channel <channel> [<version> | --keep N]",
		Short: "Delete a channel's releases: of a mutable one, one version or all but the pointer's; of any, with --keep, all but its N latest and the pointer's",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if channel == "" {
				return errors.New("--channel is required")
			}
			keeping := cmd.Flags().Changed("keep")
			if keeping && len(args) == 1 {
				return errors.New("--keep keeps the latest releases, a version prunes one: give one of them")
			}
			_, pub, err := o.openPublisher(cmd.Context(), &channel, pruneAccess)
			if err != nil {
				return err
			}
			v := ""
			if len(args) == 1 {
				v = args[0]
			}
			var pruned []string
			wait := o.log().Spin("pruning the channel " + channel + " on the registry")
			pub.Log = wait
			if keeping {
				pruned, err = pub.PruneKeep(cmd.Context(), channel, keep)
			} else {
				pruned, err = pub.Prune(cmd.Context(), channel, v)
			}
			wait.Stop()
			for _, t := range pruned {
				fmt.Fprintln(o.out, t)
			}
			return err
		},
	}
	c.Flags().StringVar(&channel, "channel", "", "the channel (required; mutable, unless --keep)")
	c.Flags().IntVar(&keep, "keep", 0, "keep the channel's N latest releases (and the pointer's), delete the older ones; on an immutable channel too")
	return c
}

func releasesCmd(o *options) *cobra.Command {
	var channel string
	c := &cobra.Command{
		Use:   "releases",
		Short: "List the published releases from their release manifests",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := o.open()
			if err != nil {
				return err
			}
			if channel != "" {
				if _, ok := p.Spec.Channels[channel]; !ok {
					return fmt.Errorf("channel %q is not declared (%s)", channel, strings.Join(p.Spec.ChannelNames(), ", "))
				}
			}
			pub, err := o.publisher(cmd.Context(), p, listAccess)
			if err != nil {
				return err
			}
			wait := o.log().Spin("reading the releases from the registry")
			pub.Log = wait
			rs, err := pub.Releases(cmd.Context(), channel)
			wait.Stop()
			if err != nil {
				return err
			}
			if o.json {
				out := []map[string]any{}
				for _, r := range rs {
					out = append(out, map[string]any{"digest": r.Digest.String(), "manifest": r.Manifest})
				}
				return o.emitJSON(out)
			}
			out := ui.New(o.out, false)
			var rows [][]string
			for _, r := range rs {
				m := r.Manifest
				y := ""
				if m.Yanked != nil {
					y = out.Warn(m.Yanked.Reason)
				}
				rows = append(rows, []string{m.Channel, m.ProjectVersion, strconv.Itoa(m.Revision), strconv.Itoa(m.ReleaseSeq), m.Tag, m.Date.Format("2006-01-02 15:04"), y})
			}
			return out.Table([]string{"CHANNEL", "VERSION", "REV", "SEQ", "TAG", "DATE", "YANKED"}, rows)
		},
	}
	c.Flags().StringVar(&channel, "channel", "", "only this channel")
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	return c
}

// released reports whether channel holds a release of version v, any revision.
func (o *options) released(ctx context.Context, pub *publish.Publisher, p *project.Project, channel, v string) (bool, error) {
	// Releases' order does not matter here: a release it could not order is still listed.
	refs, err := pub.Releases(ctx, channel)
	for _, r := range refs {
		if c, cerr := p.Scheme.Compare(r.Manifest.ProjectVersion, v); cerr == nil && c == 0 {
			return true, nil
		}
	}
	return false, err
}
