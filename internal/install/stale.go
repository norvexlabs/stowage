package install

import (
	"context"
	"fmt"
	"io"
	"os"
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

// guardStale makes every verb of root check first, on a bootstrap run (Release.Bootstrap), that
// no later release than this installer's is the latest of its channel (staleRefusal): a verb
// given --version runs whatever it finds, and --offline reads no registry. Under --json or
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

// staleRegistry is the registry the stale check reads for cmd: the one --registry or
// --image-registry names, else the one the install records — the Docker install in --dir
// (STOWAGE_REGISTRY), the Kubernetes release's values for a `k8s` verb but install — else the
// release's own.
func (g *Installer) staleRegistry(ctx context.Context, cmd *cobra.Command) string {
	for _, f := range []string{"registry", "image-registry"} {
		if v := strings.TrimSuffix(flagValue(cmd, f), "/"); v != "" {
			return v
		}
	}
	if d := flagValue(cmd, "dir"); d != "" {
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
	// The floating tag when it holds that release's installer (the channel sets latest), else the
	// release's own tag when it does, else its digest (a mirror may hold it by digest alone).
	image := repo + "@" + latest.Artifacts.Installer
	for _, tag := range []string{latest.Tag, latestInstallerTag} {
		if t, err := c.Tag(repo, tag); err == nil {
			if d, err := c.Head(ctx, t); err == nil && d != nil && d.Digest.String() == latest.Artifacts.Installer {
				image = repo + ":" + tag
			}
		}
	}
	return fmt.Errorf("this installer carries %s %s (revision %d), and the channel %s's latest release is %s (revision %d): fetch its installer, `docker run --rm --pull always %s > %s.sh`, and run that one; %s runs this one anyway",
		own.Name, own.ProjectVersion, own.Revision, own.Channel, latest.ProjectVersion, latest.Revision, image, own.Name, anyway)
}

// latestInstallerTag is the installer tag the bootstrap one-liner pulls (publish.LatestTag).
const latestInstallerTag = "latest"
