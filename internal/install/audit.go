package install

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/sigverify"
)

// AuditOptions pick the release an audit or an SBOM export reads: the one this installer carries,
// or Version's (its latest revision not yanked, or Revision) on Channel ("" is the install's, else
// this installer's). DB is a grype database archive to scan with ("" fetches one).
type AuditOptions struct {
	Version  string
	Channel  string
	Revision int
	DB       string
	// Gate (--fail-on gate): the release must carry its gate record, read before any scan.
	Gate bool
	// OS (--os): the audit reads the VM's OS alone (the OS bundle and its disks), which it leaves
	// out otherwise; refused on a release that carries none.
	OS bool
}

// auditCache is the directory, in the install's, that keeps the scanner's database from one audit
// to the next.
const auditCache = ".stowage-grype"

// auditSource is what an audit or an export reads: the release, the registry it is read from
// (prefix, with its client), the keys its SBOMs must be attested by, and, for an install made
// offline (it pulls no image), the prefix its images were loaded under.
type auditSource struct {
	m       *release.Manifest
	prefix  string
	loaded  string
	c       *registry.Client
	trust   *sigverify.Verifier
	offline bool
	// gateNote is why the release's gate record is not read, when withInstaller found no
	// installer to read it from (sbom.Report's GateNote).
	gateNote string
}

// auditRelease is the release an audit or an export reads. In a directory holding this project's
// install: the release it runs (or --version's), from the registry it pulls from, with the keys it
// trusts (as for its upgrades); elsewhere (an operator's machine): this installer's release (or
// --version's), from --registry or this installer's registry, with this installer's keys.
func (in *Installer) auditRelease(ctx context.Context, o AuditOptions) (*auditSource, error) {
	src := &auditSource{m: in.R.Manifest, prefix: strings.TrimSuffix(in.R.Spec.Registry.Prefix, "/")}
	env, envErr := in.open()
	if envErr != nil && !isAbsent(envErr) {
		// An install there whose record does not read: its keys are not known, so none is assumed.
		return nil, fmt.Errorf("%s: %w", in.O.Dir, envErr)
	}
	channel := in.R.Manifest.Channel
	if envErr == nil {
		pname, cur, rev, err := in.sameProject(env, in.R.Manifest)
		if err != nil {
			return nil, err
		}
		if p, _ := env.Get("STOWAGE_REGISTRY"); p != "" {
			src.prefix = strings.TrimSuffix(p, "/")
			if _, err := registry.Repository(src.prefix); err != nil {
				return nil, fmt.Errorf("%s: STOWAGE_REGISTRY %q: %w", in.path(envName), p, err)
			}
		}
		// The install's keys decide, as for its upgrades: an older installer never brings back a
		// key a later release dropped; and the release audited is the one it runs.
		var kept *keptRelease
		if src.trust, kept, err = in.installTrust(ctx, pname, cur, rev, ""); err != nil {
			return nil, err
		}
		src.m, channel = kept.Manifest, kept.Manifest.Channel
		if ch, _ := env.Get(ChannelVar); ch != "" {
			channel = ch
		}
	}
	src.loaded = src.prefix
	if in.O.Registry != "" {
		src.prefix = strings.TrimSuffix(in.O.Registry, "/")
		if _, err := registry.Repository(src.prefix); err != nil {
			return nil, fmt.Errorf("--registry %q: %w", in.O.Registry, err)
		}
	}
	src.offline = in.auditOffline(env, envErr)
	var err error
	if src.trust == nil {
		if src.trust, err = trusted("this installer", in.R.Keys); err != nil {
			return nil, err
		}
	}
	if src.trust == nil {
		return nil, fmt.Errorf("%s does not sign its releases: they carry no SBOM", in.R.Spec.Name)
	}
	if src.c, err = in.registryClient(src.prefix); err != nil {
		return nil, err
	}
	if o.Version == "" {
		return src, in.withInstaller(ctx, src, o.Gate)
	}
	channel = cmp.Or(o.Channel, channel)
	if channel == "" {
		return nil, errors.New("--version: --channel is required: this installer's release names no channel")
	}
	if src.m, err = findRevision(ctx, src.c, src.prefix, in.R.Spec.Name, channel, o.Version, o.Revision, src.trust, in.O.logf); err != nil {
		return nil, err
	}
	return src, nil
}

// withInstaller gives src's release the digest of its installer when its copy names none: an
// installer carries its release's manifest less its own digest (as does an install's copy of
// it), and the installer's SBOM and the gate record are on that digest. It is read from the
// release's own tag (whatever channel the install follows now, and yanked or not: the audit is
// of the release it runs), signed by a key of src's trust, and taken only when that manifest is
// the same build (sameBuild, as an upgrade checks the installer it fetches). One that
// cannot be read or is another is logged, and the audit goes on without the installer — unless
// gate (--fail-on gate), which needs its record.
func (in *Installer) withInstaller(ctx context.Context, src *auditSource, gate bool) error {
	m := src.m
	if m.Artifacts.Installer != "" {
		return nil
	}
	installer, err := publishedInstaller(ctx, src)
	if err != nil {
		err = fmt.Errorf("%s %s (revision %d) as published in %s, which names its installer: %w", m.Name, m.ProjectVersion, m.Revision, src.prefix, err)
		if gate {
			return fmt.Errorf("--fail-on gate: %w", err)
		}
		in.O.logf("%v: the installer is not audited, and no gate record is read", err)
		src.gateNote = fmt.Sprintf("the installer, which carries its record, is not read (%v)", err)
		return nil
	}
	own := *m
	own.Artifacts.Installer = installer
	src.m = &own
	return nil
}

// publishedInstaller is the installer's digest the manifest under src's release tag names, once
// that manifest is signed by a key of src's trust and is src's release, the same build.
func publishedInstaller(ctx context.Context, src *auditSource) (string, error) {
	m := src.m
	repo, err := src.c.Repo(src.prefix + "/" + m.Name + "-release")
	if err != nil {
		return "", err
	}
	full, h, err := readRelease(ctx, src.c, repo.String(), m.Tag)
	switch {
	case err != nil:
		return "", err
	case full == nil:
		return "", fmt.Errorf("no release manifest under %s", m.Tag)
	}
	if err := src.trust.VerifyRelease(ctx, src.c, repo.Digest(h.String()), full.ProjectVersion, full.Revision); err != nil {
		return "", fmt.Errorf("its manifest under %s: %w", m.Tag, err)
	}
	switch same, err := sameBuild(m, full); {
	case err != nil:
		return "", err
	case !same:
		return "", fmt.Errorf("the manifest under %s is another build", m.Tag)
	}
	if full.Artifacts.Installer == "" {
		return "", fmt.Errorf("the manifest under %s names no installer", m.Tag)
	}
	return full.Artifacts.Installer, nil
}

// attested reads a target's SBOM, attested by a key of trust.
func attested(c *registry.Client, trust *sigverify.Verifier) sbom.Attested {
	return func(ctx context.Context, d name.Digest) ([]byte, error) {
		return trust.Attestation(ctx, c, d, sbom.PredicateType)
	}
}

// attestedGate reads the newest gate record attested by a key of trust on a release's installer:
// nil when it carries none.
func attestedGate(c *registry.Client, trust *sigverify.Verifier) sbom.AttestedGate {
	return func(ctx context.Context, d name.Digest) ([]byte, error) {
		doc, err := trust.Attestation(ctx, c, d, sbom.GatePredicateType)
		if errors.Is(err, sigverify.ErrNoAttestation) {
			return nil, nil
		}
		return doc, err
	}
}

// attestedVEX reads a target's newest VEX attested by a key of trust: nil when it carries none.
func attestedVEX(c *registry.Client, trust *sigverify.Verifier) sbom.AttestedVEX {
	return func(ctx context.Context, d name.Digest) ([]byte, error) {
		doc, err := trust.Attestation(ctx, c, d, sbom.VEXPredicateType)
		if errors.Is(err, sigverify.ErrNoAttestation) {
			return nil, nil
		}
		return doc, err
	}
}

// releaseTargets are the release's artifacts that carry an SBOM, each image of the installer's
// index with its own (an operator's machine runs one).
func releaseTargets(ctx context.Context, src *auditSource) ([]sbom.Target, error) {
	targets, err := sbom.Targets(src.prefix, src.m.Name, src.m.Artifacts)
	if err != nil {
		return nil, err
	}
	return sbom.WithEntries(ctx, targets, sbom.RegistryEntries(src.c)), nil
}

// mirror reports whether src reads a mirror, which may carry part of the release, rather than
// the project's own registry, which holds all of it.
func (in *Installer) mirror(src *auditSource) bool {
	return src.prefix != strings.TrimSuffix(in.R.Spec.Registry.Prefix, "/")
}

// holdsOS reports whether src's registry holds the VM's OS among targets: the project's own
// registry holds the whole release; a mirror holds it when its export carried the kairos shape
// (any of the OS bundle and its disks), which `audit --os` then reads there. It decides a note
// alone: a registry that does not answer is logged and read as holding none, never failing the
// audit it ends.
func (in *Installer) holdsOS(ctx context.Context, src *auditSource, targets []sbom.Target) bool {
	if !in.mirror(src) {
		return true
	}
	for _, t := range sbom.Scoped(targets, true) {
		d, err := src.c.Head(ctx, t.Digest)
		if err != nil {
			in.O.logf("whether %s holds the VM's OS is not known (%v): the audit does not say it left it out", src.prefix, err)
			return false
		}
		if d != nil {
			return true
		}
	}
	return false
}

// carried are targets less an optional one (the OS bundle, a disk) a mirror does not hold: a
// mirror carries only the shapes and the disk formats its export named, and what it left out is
// logged, not read. Any other artifact, and every one in the project's own registry, is read, its
// error reported, whether or not it is there.
func (in *Installer) carried(ctx context.Context, src *auditSource, targets []sbom.Target) ([]sbom.Target, error) {
	// The project's own registry holds the whole release: one missing there is reported.
	mirror := in.mirror(src)
	var out []sbom.Target
	for _, t := range targets {
		if t.Optional && mirror {
			d, err := src.c.Head(ctx, t.Digest)
			if err != nil {
				return nil, err
			}
			if d == nil {
				in.O.logf("%s %s is not in %s (a mirror carries the shapes and the disk formats its export named): not read", t.Name, registry.Short(t.Digest.DigestStr()), src.prefix)
				continue
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// Audit reads the SBOM each artifact of the release carries, attested by a key it trusts, and scans
// it on the local engine with the release's own scanner, read from the registry it reads.
func (in *Installer) Audit(ctx context.Context, o AuditOptions) (*sbom.Report, error) {
	// --offline pulls no image: another release's scanner never reaches the engine, and nothing
	// is read for it.
	if o.Version != "" && in.O.Offline {
		return nil, errors.New("--version: --offline pulls no image: audit the release the install runs, without --version")
	}
	src, err := in.auditRelease(ctx, o)
	if err != nil {
		return nil, err
	}
	// An install made offline pulls no image: another release's scanner never reaches it.
	if o.Version != "" && src.offline {
		return nil, errors.New("--version: this install was made offline and never pulls: audit the release it runs, without --version")
	}
	m := src.m
	if m.Artifacts.Images[sbom.Key] == "" {
		return nil, fmt.Errorf("%s %s (revision %d) carries no scanner: a release shipped before audit existed has no SBOM", m.Name, m.ProjectVersion, m.Revision)
	}
	all, err := releaseTargets(ctx, src)
	if err != nil {
		return nil, err
	}
	release := fmt.Sprintf("%s %s (revision %d)", m.Name, m.ProjectVersion, m.Revision)
	if o.OS && !sbom.HasOS(all) {
		no := &sbom.NoOSError{Release: release}
		return nil, Refused{Reason: no.Error(), Fix: no.Fix(), cause: no}
	}
	targets, err := in.carried(ctx, src, sbom.Scoped(all, o.OS))
	if err != nil {
		return nil, err
	}
	if o.OS && len(targets) == 0 {
		return nil, refuse("audit the VM's OS from the release's own registry, or a mirror exported with the kairos shape", "--os: %s holds none of %s's VM OS (its export left the kairos shape out)", src.prefix, release)
	}
	gate, note, err := sbom.GateOf(ctx, attestedGate(src.c, src.trust), all, o.Gate, release, m.StowageVersion, in.O.logf)
	if ng, ok := errors.AsType[*sbom.NoGateError](err); ok {
		return nil, Refused{Reason: ng.Error(), Fix: ng.Fix(), cause: err}
	}
	if err != nil {
		return nil, err
	}
	image, err := in.scannerImage(ctx, src)
	if err != nil {
		return nil, err
	}
	cache := filepath.Join(in.O.Dir, auditCache)
	if notInstalled(in) {
		dir, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		cache = filepath.Join(dir, "stowage", "grype")
	}
	s := sbom.Scanner{Docker: in.dockerRun, Image: image, Cache: cache, User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), DB: o.DB}
	rep, err := sbom.Audit(ctx, attested(src.c, src.trust), attestedVEX(src.c, src.trust), s, targets, in.O.logf)
	if err != nil {
		return nil, err
	}
	rep.Project, rep.Version, rep.Revision, rep.Channel, rep.Tag = m.Name, m.ProjectVersion, m.Revision, m.Channel, m.Tag
	rep.OS, rep.GateNote = o.OS, cmp.Or(src.gateNote, note)
	if !o.OS && sbom.HasOS(all) {
		rep.OSLeftOut = in.holdsOS(ctx, src, all)
	}
	if gate != nil {
		if err := sbom.ApplyGate(&rep, gate, time.Now()); err != nil {
			return nil, err
		}
	}
	return &rep, nil
}

// ExportSBOMs writes the SBOM each artifact of the release carries, attested by a key it trusts,
// into dir, with its index.
func (in *Installer) ExportSBOMs(ctx context.Context, o AuditOptions, dir string) (sbom.Index, error) {
	src, err := in.auditRelease(ctx, o)
	if err != nil {
		return sbom.Index{}, err
	}
	m := src.m
	all, err := releaseTargets(ctx, src)
	if err != nil {
		return sbom.Index{}, err
	}
	targets, err := in.carried(ctx, src, all)
	if err != nil {
		return sbom.Index{}, err
	}
	return sbom.Export(ctx, attested(src.c, src.trust), attestedVEX(src.c, src.trust), targets, dir, sbom.Index{Project: m.Name, Version: m.ProjectVersion, Revision: m.Revision, Channel: m.Channel, Tag: m.Tag})
}

// auditOffline: the audit pulls no image. An install made offline (--offline, or its images
// recorded by tag) has its images loaded. The SBOMs are read from the registry either way.
func (in *Installer) auditOffline(env *EnvFile, envErr error) bool {
	return in.O.Offline || envErr == nil && !pinnedImages(env)
}

// dockerRun runs the Docker CLI as the scanner does.
func (in *Installer) dockerRun(ctx context.Context, stdout io.Writer, args ...string) error {
	_, err := in.O.Docker.Run(ctx, Cmd{Args: args, Stdout: stdout})
	return err
}

// errLoadEnded closes the scanner's pipe once `docker load` returned: the writer's error is then
// docker's to explain.
var errLoadEnded = errors.New("docker load ended")

// scannerImage is the image ID the release's scanner runs by: the one loaded by tag when the
// install was made offline under the install's own prefix (it never pulls, and audits the release
// it runs alone), else the registry's by digest, read with the registry client (its pull account,
// the CA it trusts) and loaded into the engine under a local name: the engine's own trust is never
// changed for an audit. Whichever it is, it runs only when its image is the release's: its layers'
// diff IDs and how it starts are those of the config the signed release names (an engine's image
// ID is no config digest once it stores images in containerd); and it runs by the ID checked, so
// a tag moved meanwhile runs nothing else.
func (in *Installer) scannerImage(ctx context.Context, src *auditSource) (string, error) {
	m := src.m
	h, err := v1.NewHash(m.Artifacts.Images[sbom.Key])
	if err != nil {
		return "", fmt.Errorf("the scanner's digest: %w", err)
	}
	ref, err := src.c.Digest(src.prefix+"/"+m.Name+"-"+sbom.Key, h.String())
	if err != nil {
		return "", err
	}
	img, err := src.c.Image(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("the scanner: %w", err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return "", fmt.Errorf("the scanner: %w", err)
	}
	// What runs: the layers (an engine checks each against its diff ID), and how the image starts.
	// The engine's config is read whole: a field the image leaves out is absent there, which a
	// template naming it refuses.
	type startConfig struct {
		Entrypoint []string
		Cmd        []string
		Env        []string
		WorkingDir string
		User       string
	}
	type started struct {
		ID     string
		Layers []string
		Config startConfig
	}
	c := cf.Config
	want := started{Config: startConfig{c.Entrypoint, c.Cmd, c.Env, c.WorkingDir, c.User}}
	for _, d := range cf.RootFS.DiffIDs {
		want.Layers = append(want.Layers, d.String())
	}
	// is reads the image local names: its ID when it is the release's scanner, "" when the engine
	// holds none of the name.
	is := func(local string) (string, error) {
		out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format",
			`{"ID":{{json .Id}},"Layers":{{json .RootFS.Layers}},"Config":{{json .Config}}}`, local}})
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "no such image") {
				return "", nil
			}
			return "", fmt.Errorf("the scanner %s: %w", local, err)
		}
		var have started
		if err := json.Unmarshal(out, &have); err != nil || have.ID == "" || !slices.Equal(have.Layers, want.Layers) {
			return "", fmt.Errorf("%s is not the release's scanner: its layers are not %s's", local, ref)
		}
		h, w := have.Config, want.Config
		if !slices.Equal(h.Entrypoint, w.Entrypoint) || !slices.Equal(h.Cmd, w.Cmd) || !slices.Equal(h.Env, w.Env) || h.WorkingDir != w.WorkingDir || h.User != w.User {
			return "", fmt.Errorf("%s is not the release's scanner: its layers or how it starts are not %s's", local, ref)
		}
		return have.ID, nil
	}
	if src.offline {
		local := fmt.Sprintf("%s/%s-%s:%s", src.loaded, m.Name, sbom.Key, m.Tag)
		id, err := is(local)
		if err != nil || id != "" {
			return id, err
		}
		return "", fmt.Errorf("the install was made offline: the scanner %s is not loaded (docker load it, from the release's mirror export)", local)
	}
	local := scannerLocal(src.prefix, m.Name, h.Hex)
	// One tagged so by another image (another tool, a load that went wrong) is loaded over.
	if id, err := is(local); err == nil && id != "" {
		return id, nil
	}
	tag, err := name.NewTag(local)
	if err != nil {
		return "", err
	}
	in.O.logf("pulling %s as %s", ref, local)
	pr, pw := io.Pipe()
	wrote := make(chan error, 1)
	go func() {
		err := tarball.Write(tag, img, pw)
		pw.CloseWithError(err)
		wrote <- err
	}()
	_, err = in.O.Docker.Run(ctx, Cmd{Args: []string{"load", "--quiet"}, Stdin: pr})
	pr.CloseWithError(errLoadEnded)
	// The reading's own error first (docker's would be an unexpected end of its input), unless it
	// is only that docker stopped reading.
	if werr := <-wrote; werr != nil && !errors.Is(werr, errLoadEnded) {
		return "", fmt.Errorf("the scanner: %w", werr)
	}
	if err != nil {
		return "", fmt.Errorf("the scanner: docker load: %w", err)
	}
	id, err := is(local)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", fmt.Errorf("the scanner: docker load left no %s", local)
	}
	return id, nil
}

// releaseFlags pick the release, as AuditOptions; the registry's bind to o, which prepare copies.
func releaseFlags(c *cobra.Command, f *AuditOptions, o *Options) {
	c.Flags().StringVar(&f.Version, "version", "", "this version's latest revision (or --revision's), not the release this installer carries")
	c.Flags().StringVar(&f.Channel, "channel", "", "the channel to look on with --version (default: the install's, else this installer's)")
	c.Flags().IntVar(&f.Revision, "revision", 0, "this revision of --version")
	c.Flags().StringVar(&o.Registry, "registry", "", "the prefix to read from (a mirror); default: the install's, else this installer's")
	c.Flags().StringVar(&o.RegistryCA, "registry-ca", "", "the CA its certificate chains to, a PEM file")
}

// auditCommand is `audit`, run where the installer runs (a Docker host, an operator's machine): the
// scanner on the local engine.
func auditCommand(in *Installer, o *Options, prepare func() error, dirFlag func(*cobra.Command), stdout io.Writer) *cobra.Command {
	var f AuditOptions
	var failOn string
	var asJSON, all, sarif bool
	c := &cobra.Command{
		Use:   "audit",
		Short: "Check a release's SBOMs are attested by a trusted key and scan them for known vulnerabilities",
		Long:  sbom.AuditLong(in.R.Ctl()),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			f.Gate = failOn == sbom.FailOnGate
			min, on := sbom.Severity(0), false
			if !f.Gate {
				var err error
				if min, on, err = sbom.FailOn(failOn); err != nil {
					return err
				}
			}
			if err := prepare(); err != nil {
				return err
			}
			_, stop := in.O.wait(sbom.AuditWait)
			rep, err := in.Audit(cmd.Context(), f)
			stop()
			if err != nil {
				return err
			}
			verdict := rep.Verdict(min, on)
			if f.Gate {
				verdict = rep.GateVerdict()
			}
			rep.SetFails(verdict)
			rep.GateRun, rep.Again = f.Gate, AuditAgain(cmd, args)
			switch {
			case asJSON:
				err = rep.JSON(stdout)
			case sarif:
				err = rep.SARIF(stdout, StowageVersion)
			case all:
				err = rep.PrintAllTo(runPrinter(stdout))
			default:
				err = rep.PrintTo(runPrinter(stdout))
			}
			if err != nil {
				return err
			}
			return verdict
		},
	}
	releaseFlags(c, &f, o)
	c.Flags().StringVar(&f.DB, "db", "", "a grype database archive to scan with (grype's listing has them), for a host that does not reach grype's servers")
	c.Flags().StringVar(&failOn, "fail-on", "none", "exit non-zero on a vulnerability at or above this severity: none, negligible, low, medium, high, critical; or gate: where the release's audit gate, run now, refuses (its level, fixable findings alone when it counts those)")
	c.Flags().BoolVar(&o.Offline, "offline", false, "the images are loaded: take the scanner loaded by tag and pull no image (the SBOMs are still read from the registry)")
	c.Flags().BoolVar(&all, "all", false, "print every finding, each advisory in each file, not the verdict and what needs attention alone")
	c.Flags().BoolVar(&f.OS, "os", false, "audit the VM's OS alone (the OS bundle and its disks), which the audit leaves out without it")
	c.Flags().BoolVar(&asJSON, "json", false, "machine-readable output")
	c.Flags().BoolVar(&sarif, "sarif", false, sbom.SARIFUsage)
	c.MarkFlagsMutuallyExclusive("all", "json", "sarif")
	dirFlag(c)
	return c
}

// AuditAgain is the command line that ran an audit (cmd, given args), as its user can type it
// again: the command's path, its arguments, and each flag given but --all, --json, --sarif and --fail-on,
// each value quoted for a shell where it needs it.
func AuditAgain(cmd *cobra.Command, args []string) string {
	parts := strings.Fields(cmd.CommandPath())
	for _, a := range args {
		parts = append(parts, shellQuote(a))
	}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		switch {
		case f.Name == "all" || f.Name == "json" || f.Name == "sarif" || f.Name == "fail-on":
		case f.Value.Type() == "bool":
			if f.Value.String() == "true" {
				parts = append(parts, "--"+f.Name)
			} else {
				parts = append(parts, "--"+f.Name+"=false")
			}
		default:
			v := f.Value.String()
			if sv, ok := f.Value.(pflag.SliceValue); ok {
				v = strings.Join(sv.GetSlice(), ",")
			}
			parts = append(parts, "--"+f.Name+"="+shellQuote(v))
		}
	})
	return strings.Join(parts, " ")
}

// sbomCommand is `sbom export DIR`: the release's SBOMs, verified, as files for the operator's
// own tools.
func sbomCommand(in *Installer, o *Options, prepare func() error, dirFlag func(*cobra.Command), stdout io.Writer) *cobra.Command {
	root := &cobra.Command{Use: "sbom", Short: "The release's SBOMs (SPDX), attested by a trusted key"}
	var f AuditOptions
	export := &cobra.Command{
		Use:   "export DIR",
		Short: "Write each artifact's SBOM and VEX, verified, into DIR, with index.json naming them",
		Long:  sbom.ExportLong(in.R.Ctl()),
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := prepare(); err != nil {
				return err
			}
			_, stop := in.O.wait("exporting the release's SBOMs")
			idx, err := in.ExportSBOMs(cmd.Context(), f, args[0])
			stop()
			out := runPrinter(stdout)
			for _, a := range idx.Artifacts {
				if a.File != "" {
					sbom.ExportLine(out, args[0], a)
				}
			}
			return err
		},
	}
	releaseFlags(export, &f, o)
	dirFlag(export)
	root.AddCommand(export)
	return root
}

// scannerLocal is the name a scanner read from the registry prefix is loaded as: the prefix's
// hash in it, so a scanner of the same digest read from another registry is another image, and
// removing one never takes the other.
func scannerLocal(prefix, project, hex string) string {
	p := sha256.Sum256([]byte(prefix))
	return fmt.Sprintf("stowage.local/%x/%s-%s:%s", p[:4], project, sbom.Key, hex[:16])
}
