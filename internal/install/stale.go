package install

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/ui"
)

// BootstrapEnv is set by the bootstrap script (internal/payload) for the installer it extracted
// and starts: the path of that file. Only that file, checked to be the running one, takes itself
// for a bootstrap run (FromBootstrap), and the variable is removed before anything else runs.
const BootstrapEnv = "STOWAGE_BOOTSTRAP"

// PinnedEnv, set to any value, says the caller runs this release on purpose (a tool that chose it
// by digest): a bootstrap run then never checks the channel's latest release.
const PinnedEnv = "STOWAGE_PINNED"

// staleTimeout bounds the check of the channel's latest release; tests shorten it.
var staleTimeout = 20 * time.Second

// FromBootstrap reports whether exe was started by the bootstrap script as the installer it
// extracted (BootstrapEnv names that very file), and the caller did not pin it (PinnedEnv). It
// removes BootstrapEnv from the environment, so no program this run starts — an install's kept
// installer, a fetched one — takes itself for a bootstrap run.
func FromBootstrap(exe string) bool {
	path, set := os.LookupEnv(BootstrapEnv)
	_ = os.Unsetenv(BootstrapEnv)
	if !set || path == "" || os.Getenv(PinnedEnv) != "" {
		return false
	}
	a, err := os.Stat(path)
	if err != nil {
		return false
	}
	b, err := os.Stat(exe)
	return err == nil && os.SameFile(a, b)
}

// guardStale makes each verb of root that chooses a release (choosesRelease) check first, on a
// bootstrap run (Release.Bootstrap), that no later release than this installer's is the latest of
// its channel (staleRefusal): a verb given --version runs whatever it finds, and --offline reads no
// registry. A verb acting on the release an install runs never checks: its installer is the one
// of that release, whatever the channel has since. Under --json or
// --sarif the refusal is a warning on standard error and the verb runs: its output stays the
// machine interface's. The registry read is the one --registry or --image-registry names (a
// mirror), else the one the install records (staleRegistry), else the release's.
func guardStale(root *cobra.Command, r *Release, o *Options) {
	if !r.Bootstrap {
		return
	}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			walk(sub)
		}
		run := c.RunE
		if run == nil {
			return
		}
		c.RunE = func(cmd *cobra.Command, args []string) error {
			if flagSet(cmd, "version") || flagValue(cmd, "offline") == "true" {
				return run(cmd, args)
			}
			// The check reads the registry silently: its one line is its warning or its refusal.
			g := &Installer{R: r, O: *o}
			g.O.Log, g.O.term = io.Discard, nil
			g.O.RegistryCA = expandHome(g.O.RegistryCA)
			ctx, cancel := context.WithTimeout(cmd.Context(), staleTimeout)
			defer cancel()
			var cur *deployed // the release `k8s upgrade` changes, which k8sChanges compares with
			if verbPath(cmd) == "k8s upgrade" {
				cur, _ = g.k8sCurrent(ctx)
			}
			// An input given on the release that runs changes it; on another, whether the release
			// records it is read once the verb runs (k8sMoving).
			if cur != nil && g.carries(cur) && slices.ContainsFunc([]string{"set", "set-file", "answers"}, func(f string) bool { return flagSet(cmd, f) }) {
				return run(cmd, args)
			}
			if !choosesRelease(cmd, &g.O, cur) {
				return run(cmd, args)
			}
			err := g.staleRefusal(ctx, g.staleRegistry(ctx, cmd), o.Log)
			if err != nil && flagValue(cmd, "json") != "true" && flagValue(cmd, "sarif") != "true" {
				return err
			}
			if err != nil {
				ui.New(o.Log, true).Warning(err.Error())
			}
			return run(cmd, args)
		}
	}
	walk(root)
}

// choosing are the verbs, by their path under the root, whose subject is the release this installer
// carries or the one its channel names: a first install (the root, `k8s install`, `vm create`,
// `vm seed`), an upgrade to it, what it offers (`describe`, `schema`, `tune`), its audit and its
// export. Every other verb acts on the release an install runs, but `reset-db --new-baseline`
// (choosesRelease), which wipes the install and installs this installer's release.
var choosing = map[string]bool{
	"": true, "upgrade": true, "describe": true, "schema": true, "tune": true, "audit": true,
	"sbom export": true, "mirror export": true,
	"k8s install": true, "k8s upgrade": true, "k8s tune": true,
	"vm create": true, "vm seed": true,
}

// runningChange are `k8s upgrade`'s flags that change the release the cluster runs (its values,
// its given material, its pods' settings, its pull Secret, the registry it pulls from) rather
// than choose another one: given
// one that changes something (k8sChanges), the verb acts on the running release (k8sMoving, which
// reads the same changes, refuses moving it on the way).
var runningChange = []string{"values", "given", "kit", "unsafe-sysctls", "registry-login-file", "image-pull-login", "image-registry"}

// k8sChanges are the runningChange flags given (given reports each) that change the release cur
// as o sets them: --image-registry naming another registry than the one cur records, and
// --unsafe-sysctls other settings than cur's (either, when cur is nil: unread), each other one
// given at all.
func k8sChanges(o *Options, cur *deployed, given func(flag string) bool) []string {
	var out []string
	for _, f := range runningChange {
		switch {
		case !given(f):
		case f == "image-registry" && cur != nil && strings.TrimSuffix(o.K8s.Registry, "/") == strings.TrimSuffix(cur.Registry, "/"):
		case f == "unsafe-sysctls" && cur != nil && o.K8s.UnsafeSysctls != nil && *o.K8s.UnsafeSysctls == cur.givesSysctls():
		default:
			out = append(out, f)
		}
	}
	return out
}

// verbPath is cmd's path under its root, its names joined by spaces: "" for the root.
func verbPath(cmd *cobra.Command) string {
	var path []string
	for c := cmd; c.HasParent(); c = c.Parent() {
		path = append([]string{c.Name()}, path...)
	}
	return strings.Join(path, " ")
}

// choosesRelease reports whether cmd chooses a release (choosing): `k8s upgrade` but when it is
// given a change to the release cur (k8sChanges, read with o's values and the flags given with
// another value than their default), and `reset-db` or `k8s reset-db` given --new-baseline too.
func choosesRelease(cmd *cobra.Command, o *Options, cur *deployed) bool {
	switch p := verbPath(cmd); {
	case p == "k8s upgrade" && len(k8sChanges(o, cur, func(f string) bool { return givenValue(cmd, f) })) > 0:
		return false
	case p == "reset-db" || p == "k8s reset-db":
		return flagValue(cmd, "new-baseline") == "true"
	default:
		return choosing[p]
	}
}

// givenValue reports whether cmd was given its flag name with another value than its default: a
// flag given its default (--image-pull-login=false, --image-registry=) changes nothing.
func givenValue(cmd *cobra.Command, name string) bool {
	f := cmd.Flags().Lookup(name)
	return f != nil && f.Changed && f.Value.String() != f.DefValue
}

// staleRegistry is the registry the stale check reads for cmd: the one --registry or
// --image-registry names, else the one the install records — the Docker install in --dir, or the
// one a run without it acts on (STOWAGE_REGISTRY), the Kubernetes release's values for a `k8s`
// verb but install — else the release's own.
func (g *Installer) staleRegistry(ctx context.Context, cmd *cobra.Command) string {
	for _, f := range []string{"registry", "image-registry"} {
		if v := strings.TrimSuffix(flagValue(cmd, f), "/"); v != "" {
			return v
		}
	}
	d := flagValue(cmd, "dir")
	if f := cmd.Flags().Lookup("dir"); f != nil && !f.Changed {
		d, _ = defaultDir(g.R.Spec.Name, g.R.Ctl(), g.O.Self, workDir()) // a refused one: the run refuses it
	}
	if d != "" {
		g.O.Dir = expandHome(d)
		if rec, err := readRecord(g.path(envName)); err == nil {
			if name, _ := rec.Get(recordKey); name == g.R.Manifest.Name {
				if v, _ := rec.Get("STOWAGE_REGISTRY"); v != "" {
					return v
				}
			}
		}
	}
	if verbOf(cmd.Root(), cmd) == "k8s" && cmd.Name() != "install" {
		if cur, err := g.k8sCurrent(ctx); err == nil && cur.Registry != "" {
			return cur.Registry
		}
	}
	return g.R.Spec.Registry.Prefix
}

// flagSet reports whether cmd was given its flag name.
func flagSet(cmd *cobra.Command, name string) bool {
	f := cmd.Flags().Lookup(name)
	return f != nil && f.Changed
}

// flagValue is the value of cmd's flag name; "" when cmd has none.
func flagValue(cmd *cobra.Command, name string) string {
	if f := cmd.Flags().Lookup(name); f != nil {
		return f.Value.String()
	}
	return ""
}

// staleRefusal fails (exit 1) when the latest release of this installer's channel, read from the
// registry at prefix (with the release's pull account, else the Docker client's login) and signed
// by a key this release carries, comes after this installer's own release and has an installer: it
// names the command that fetches the current one, and how to run this one anyway. A check that
// cannot be made (the registry unreachable, the pointer unread, yanked or unsigned, the versions
// not ordered, as two of a `command` scheme are not) says so in one warning on warn, and the run
// goes on.
func (in *Installer) staleRefusal(ctx context.Context, prefix string, warn io.Writer) error {
	own := in.R.Manifest
	anyway := "`[sudo] env STOWAGE_PINNED=1 sh " + own.Name + ".sh <arguments>`"
	cant := func(err error) error {
		ui.New(warn, false).Warning(fmt.Sprintf("could not check %s for a later installer of %s than this one (%s, revision %d): %v; %s skips the check", prefix, own.Name, own.ProjectVersion, own.Revision, err, anyway))
		return nil
	}
	trust, err := trusted("this installer", in.R.Keys)
	if err != nil {
		return cant(err)
	}
	c, err := in.registryClient(prefix)
	if err != nil {
		return cant(err)
	}
	latest, err := channelTarget(ctx, c, prefix, own.Name, own.Channel, "", trust, func(string, ...any) {})
	if err != nil {
		return cant(err)
	}
	// A `command` scheme orders no two versions here (laterRelease calls any other one later).
	if s, err := scheme(latest); err == nil && s == nil && latest.ProjectVersion != own.ProjectVersion {
		return cant(fmt.Errorf("the channel's latest release is %s (revision %d), and its version scheme is a program this installer does not run: the two versions are not ordered", latest.ProjectVersion, latest.Revision))
	}
	later, err := laterRelease(latest, own.ProjectVersion, own.Revision)
	if err != nil {
		return cant(err)
	}
	if !later || latest.Artifacts.Installer == "" {
		return nil
	}
	repo := prefix + "/" + own.Name + installerSuffix
	// The release's own tag, which names its revision, when it holds that release's installer, else
	// its digest (a mirror may hold it by digest alone); never a floating tag, which a later release
	// moves.
	image := repo + "@" + latest.Artifacts.Installer
	if t, err := c.Tag(repo, latest.Tag); err == nil {
		if d, err := c.Head(ctx, t); err == nil && d != nil && d.Digest.String() == latest.Artifacts.Installer {
			image = repo + ":" + latest.Tag
		}
	}
	return fmt.Errorf("this installer carries %s %s (revision %d), and the channel %s's latest release is %s (revision %d): fetch its installer, `docker run --rm --pull always %s > %s.sh`, and run that one; %s runs this one anyway",
		own.Name, own.ProjectVersion, own.Revision, own.Channel, latest.ProjectVersion, latest.Revision, image, own.Name, anyway)
}

// runningInstaller names the installer of the release cur records, for a verb only that installer
// runs: "the installer of V (revision N)", and the command that fetches it by the digest the
// release records, from the registry this run reads (--image-registry, else the release's), when
// it records one.
func (in *Installer) runningInstaller(cur *deployed) string {
	r := cur.Release
	s := fmt.Sprintf("the installer of %s (revision %d)", r.Version, r.Revision)
	ref := installerFor(r.Installer, r.InstallerRelease, r.Version, r.Revision)
	_, d, ok := strings.Cut(ref, "@")
	prefix := cmp.Or(in.O.K8s.Registry, cur.Registry)
	if !ok || prefix == "" {
		return s
	}
	return fmt.Sprintf("%s, `docker run --rm %s/%s%s@%s > %s.sh`", s, strings.TrimSuffix(prefix, "/"), r.Name, installerSuffix, d, r.Name)
}
