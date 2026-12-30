package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// bootstrapRun runs r's command line with args as the bootstrap script starts it, and returns
// what it printed on standard error and its error.
func bootstrapRun(r *Release, args ...string) (string, error) {
	b := *r
	b.Bootstrap = true
	var out, log bytes.Buffer
	cmd := newCommand(&b, "notes-stow", &out, &log, K8sOptions{}, nil)
	cmd.SetArgs(args)
	cmd.SetErr(&log)
	err := cmd.ExecuteContext(context.Background())
	return log.String(), err
}

// A bootstrap run refuses when its channel's latest release comes after the one it carries, naming
// the command that fetches the current installer: the release's own tag, which names its revision,
// when it holds that installer, else its digest; never a floating tag. A command given --version or
// --offline runs, as does one acting on the release an install runs, and an installer the channel
// has nothing later than; an unreachable registry is said, and the run goes on.
func TestBootstrapRefusesAnInstallerOlderThanItsChannel(t *testing.T) {
	t.Parallel()
	p := published(t, spec.Provider{Name: "none"}, nil)
	point(t, p.prefix, "stable", "1.0.0-1")
	if log, err := bootstrapRun(p.r, "describe"); err != nil || log != "" {
		t.Fatalf("the channel's own release: %v %q", err, log)
	}
	p.publish("0.9.0", 1, nil, nil)
	point(t, p.prefix, "stable", "0.9.0-1")
	if log, err := bootstrapRun(p.r, "describe"); err != nil || log != "" {
		t.Fatalf("a later release than the channel's: %v %q", err, log)
	}
	// A `command` scheme orders no two versions here: said, and the run goes on.
	p.publish("0.9.5", 1, func(m *release.Manifest) { m.Scheme = release.Scheme{Provider: "command"} }, nil)
	point(t, p.prefix, "stable", "0.9.5-1")
	if log, err := bootstrapRun(p.r, "describe"); err != nil || !strings.Contains(log, "warning: could not check ") || !strings.HasSuffix(log, "the two versions are not ordered; `[sudo] env STOWAGE_PINNED=1 sh notes.sh <arguments>` skips the check\n") {
		t.Fatalf("a command scheme: %v %q", err, log)
	}
	// Boundary: a later revision of the same version is a later release.
	p.publish("1.0.0", 2, nil, nil)
	point(t, p.prefix, "stable", "1.0.0-2")
	c := registry.New(authn.NewMultiKeychain())
	m2, _, err := readRelease(context.Background(), c, p.prefix+"/notes-release", "1.0.0-2")
	if err != nil || m2 == nil {
		t.Fatal(err)
	}
	d, err := c.Digest(p.prefix+"/notes-installer", m2.Artifacts.Installer)
	if err != nil {
		t.Fatal(err)
	}
	retag := func(tag string) {
		t.Helper()
		lt, err := c.Tag(p.prefix+"/notes-installer", tag)
		if err == nil {
			err = c.Retag(context.Background(), d, lt)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err = bootstrapRun(p.r, "describe")
	// No tag holds the release's installer (a mirror may hold it by digest alone): its digest.
	want := "this installer carries notes 1.0.0 (revision 1), and the channel stable's latest release is 1.0.0 (revision 2): fetch its installer, `docker run --rm --pull always " + p.prefix + "/notes-installer@" + m2.Artifacts.Installer + " > notes.sh`, and run that one; `[sudo] env STOWAGE_PINNED=1 sh notes.sh <arguments>` runs this one anyway"
	if err == nil || err.Error() != want {
		t.Fatalf("a later revision: %v, want %s", err, want)
	}
	if _, refused := Refusal(err); refused {
		t.Fatal("refused with exit 3, not 1")
	}
	// Under --json the machine interface's output is kept: the refusal is a warning, the verb runs.
	if log, err := bootstrapRun(p.r, "describe", "--json"); err != nil || log != "warning: "+want+"\n" {
		t.Fatalf("--json: %v %q", err, log)
	}
	// The floating tag holding it is never named, a later release moves it; the release's own tag
	// holding it is.
	retag("latest")
	if _, err := bootstrapRun(p.r, "describe"); err == nil || err.Error() != want {
		t.Fatalf("the latest tag alone: %v", err)
	}
	retag("1.0.0-2")
	if _, err := bootstrapRun(p.r, "describe"); err == nil || !strings.Contains(err.Error(), "`docker run --rm --pull always "+p.prefix+"/notes-installer:1.0.0-2 > notes.sh`") {
		t.Fatalf("the release's tag: %v", err)
	}
	// A verb acting on the release an install runs is the installer of that release: no check.
	if log, err := bootstrapRun(p.r, "status", "--dir", t.TempDir()); log != "" || err != nil && strings.Contains(err.Error(), "this installer carries") {
		t.Fatalf("status: %v %q", err, log)
	}
	// Without the bootstrap mark, nothing is checked.
	var out bytes.Buffer
	cmd := newCommand(p.r, "notes-stow", &out, &out, K8sOptions{}, nil)
	cmd.SetArgs([]string{"describe"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("a kept installer: %v", err)
	}

	// A verb given --version or --offline runs this installer; --registry and --image-registry
	// name the registry read, one that cannot be reached is said, and the run goes on. Each fake
	// verb is named after the flag it takes, under a choosing verb's path (`upgrade`, `audit`); `k8s
	// provision` acts on the running release.
	path := map[string][]string{"registry": {"upgrade"}, "image-registry": {"audit"}, "provision": {"k8s", "provision"}}
	verbs := func(r *Release, args ...string) (ran bool, log string, err error) {
		var buf bytes.Buffer
		o := Options{Log: &buf, Out: &buf}
		root := &cobra.Command{Use: "notes-stow", SilenceErrors: true, SilenceUsage: true}
		k8s := &cobra.Command{Use: "k8s"}
		root.AddCommand(k8s)
		for _, f := range []string{"registry", "image-registry", "provision"} {
			v := &cobra.Command{Use: path[f][len(path[f])-1], RunE: func(*cobra.Command, []string) error { ran = true; return nil }}
			v.Flags().StringVar(new(string), f, "", "")
			v.Flags().StringVar(new(string), "version", "", "")
			v.Flags().BoolVar(new(bool), "offline", false, "")
			v.Flags().StringVar(new(string), "dir", "", "")
			v.Flags().BoolVar(new(bool), "sarif", false, "")
			if len(path[f]) == 2 {
				k8s.AddCommand(v)
			} else {
				root.AddCommand(v)
			}
		}
		guardStale(root, r, &o)
		if len(args) > 0 {
			args = append(slices.Clone(path[args[0]]), args[1:]...)
		}
		root.SetArgs(args)
		err = root.Execute()
		return ran, buf.String(), err
	}
	b := *p.r
	b.Bootstrap = true
	for _, args := range [][]string{{"registry", "--version", "1.0.0"}, {"registry", "--offline"}} {
		if ran, log, err := verbs(&b, args...); !ran || err != nil || log != "" {
			t.Errorf("%v: ran %v, %v %q", args, ran, err, log)
		}
	}
	if ran, _, err := verbs(&b, "registry", "--offline=false"); ran || err == nil {
		t.Errorf("--offline=false: ran %v, %v", ran, err)
	}
	if ran, log, err := verbs(&b, "registry", "--sarif"); !ran || err != nil || !strings.HasPrefix(log, "warning: this installer carries ") {
		t.Errorf("--sarif: ran %v, %v %q", ran, err, log)
	}
	for _, f := range []string{"registry", "image-registry"} {
		unreachable := "127.0.0.1:1/acme/notes"
		ran, log, err := verbs(&b, f, "--"+f, unreachable+"/")
		if !ran || err != nil || !strings.HasPrefix(log, "warning: could not check "+unreachable+" for a later installer of notes than this one (1.0.0, revision 1): ") || strings.Count(log, "\n") != 1 {
			t.Errorf("--%s unreachable: ran %v, %v %q", f, ran, err, log)
		}
	}
	// The install in --dir names the registry its record holds (a mirror), --registry over it; a
	// record of another project is passed over.
	dir := t.TempDir()
	rec := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("STOWAGE_NAME='"+name+"'\nSTOWAGE_REGISTRY='127.0.0.1:1/mirror/notes'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rec("notes")
	if ran, log, err := verbs(&b, "registry", "--dir", dir); !ran || err != nil || !strings.HasPrefix(log, "warning: could not check 127.0.0.1:1/mirror/notes for ") {
		t.Errorf("--dir's recorded registry: ran %v, %v %q", ran, err, log)
	}
	if ran, log, err := verbs(&b, "registry", "--dir", dir, "--registry", "127.0.0.1:1/other"); !ran || err != nil || !strings.HasPrefix(log, "warning: could not check 127.0.0.1:1/other for ") {
		t.Errorf("--registry over --dir's: ran %v, %v %q", ran, err, log)
	}
	rec("atlas")
	if ran, _, err := verbs(&b, "registry", "--dir", dir); ran || err == nil {
		t.Errorf("another project's record: ran %v, %v", ran, err)
	}
	// A verb acting on the running release: no check.
	if ran, log, err := verbs(&b, "provision"); !ran || err != nil || log != "" {
		t.Errorf("k8s provision: ran %v, %v %q", ran, err, log)
	}
	// Not a bootstrap run: no check.
	if ran, log, err := verbs(p.r, "registry"); !ran || err != nil || log != "" {
		t.Errorf("not a bootstrap run: ran %v, %v %q", ran, err, log)
	}
}

// Only the file the bootstrap script names, run as itself, takes itself for a bootstrap run, and
// never when the caller pinned it; the mark is removed for the programs the run starts.
func TestFromBootstrapIsTheExtractedFileAlone(t *testing.T) {
	dir := t.TempDir()
	exe, other := filepath.Join(dir, "notes-stow"), filepath.Join(dir, "other")
	for _, f := range []string{exe, other} {
		if err := testutil.WriteExecutable(f, []byte("#!/bin/sh\n")); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		mark, pinned string
		want         bool
	}{
		{exe, "", true},
		{other, "", false},
		{"", "", false},
		{filepath.Join(dir, "missing"), "", false},
		{exe, "1", false},
	} {
		t.Setenv(BootstrapEnv, c.mark)
		t.Setenv(PinnedEnv, c.pinned)
		if got := FromBootstrap(exe); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
		if _, set := os.LookupEnv(BootstrapEnv); set {
			t.Errorf("%+v: the mark is left for the programs it starts", c)
		}
	}
}

// `k8s upgrade` reads the registry the release's values record (a mirror), unless --image-registry
// names one; `k8s install` the release's own.
func TestBootstrapK8sReadsTheRecordedRegistry(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.runs("1.0.0", 1)
	e.f.values["stowage"].(map[string]any)["registry"] = "127.0.0.1:1/mirror/notes"
	in := e.installer(nil)
	root := &cobra.Command{Use: "notes-stow"}
	k8s := &cobra.Command{Use: "k8s"}
	status, install := &cobra.Command{Use: "upgrade"}, &cobra.Command{Use: "install"}
	for _, c := range []*cobra.Command{status, install} {
		c.Flags().StringVar(new(string), "image-registry", "", "")
		k8s.AddCommand(c)
	}
	root.AddCommand(k8s)
	if got := in.staleRegistry(context.Background(), status); got != "127.0.0.1:1/mirror/notes" {
		t.Fatalf("k8s upgrade: %s", got)
	}
	if got := in.staleRegistry(context.Background(), install); got != in.R.Spec.Registry.Prefix {
		t.Fatalf("k8s install: %s", got)
	}
	if err := status.Flags().Set("image-registry", "127.0.0.1:2/other/"); err != nil {
		t.Fatal(err)
	}
	if got := in.staleRegistry(context.Background(), status); got != "127.0.0.1:2/other" {
		t.Fatalf("--image-registry: %s", got)
	}
}

// The check reads the registry silently: a token pull account with no token set logs nothing of
// its own, the check's one line (here none: the channel's latest is this release) alone.
func TestBootstrapCheckLogsNothingOfItsOwn(t *testing.T) {
	t.Parallel()
	p := published(t, spec.Provider{Name: "token", Config: map[string]any{"user": "reader", "token_env": "NOTES_PULL_TOKEN_UNSET"}}, nil)
	point(t, p.prefix, "stable", "1.0.0-1")
	if log, err := bootstrapRun(p.r, "describe"); err != nil || log != "" {
		t.Fatalf("%v %q", err, log)
	}
}

// The verbs that choose a release are checked, by their path; every other one acts on the release
// an install runs. `k8s upgrade` given a change to the running release is one of those.
func TestChoosesReleaseByPath(t *testing.T) {
	t.Parallel()
	root := &cobra.Command{Use: "notes-stow"}
	add := func(parent *cobra.Command, names ...string) map[string]*cobra.Command {
		got := map[string]*cobra.Command{}
		for _, n := range names {
			c := &cobra.Command{Use: n}
			for _, f := range runningChange {
				c.Flags().String(f, "", "")
			}
			parent.AddCommand(c)
			got[n] = c
		}
		return got
	}
	top := add(root, "upgrade", "describe", "status", "provision", "k8s", "vm", "sbom", "mirror", "secrets")
	k8s := add(top["k8s"], "install", "upgrade", "provision", "status", "reset-db", "tune")
	vm := add(top["vm"], "create", "seed", "upgrade", "status")
	sbom, mirror := add(top["sbom"], "export"), add(top["mirror"], "export", "import")
	secrets := add(top["secrets"], "rotate")
	for c, want := range map[*cobra.Command]bool{
		root: true, top["upgrade"]: true, top["describe"]: true, k8s["install"]: true, k8s["upgrade"]: true, k8s["tune"]: true,
		vm["create"]: true, vm["seed"]: true, sbom["export"]: true, mirror["export"]: true,
		top["status"]: false, top["provision"]: false, k8s["provision"]: false, k8s["status"]: false, k8s["reset-db"]: false,
		vm["upgrade"]: false, vm["status"]: false, mirror["import"]: false, secrets["rotate"]: false,
	} {
		if got := choosesRelease(c, &Options{}, nil); got != want {
			t.Errorf("%s: %v", c.CommandPath(), got)
		}
	}
	for _, f := range []string{"values", "given", "kit", "unsafe-sysctls", "registry-login-file", "image-pull-login", "image-registry"} {
		up := add(top["k8s"], "upgrade")["upgrade"]
		if err := up.Flags().Set(f, "x"); err != nil {
			t.Fatal(err)
		}
		if choosesRelease(up, &Options{}, nil) {
			t.Errorf("k8s upgrade --%s chooses", f)
		}
		top["k8s"].RemoveCommand(up)
		// Given its default value, the flag changes nothing: the upgrade chooses.
		up = add(top["k8s"], "upgrade")["upgrade"]
		if err := up.Flags().Set(f, ""); err != nil {
			t.Fatal(err)
		}
		if !choosesRelease(up, &Options{}, nil) {
			t.Errorf("k8s upgrade --%s= does not choose", f)
		}
		top["k8s"].RemoveCommand(up)
	}
	// reset-db chooses with --new-baseline alone, which installs this installer's release.
	for _, parent := range []*cobra.Command{root, top["k8s"]} {
		reset := &cobra.Command{Use: "reset-db"}
		reset.Flags().Bool("new-baseline", false, "")
		parent.AddCommand(reset)
		if choosesRelease(reset, &Options{}, nil) {
			t.Errorf("%s chooses", reset.CommandPath())
		}
		if err := reset.Flags().Set("new-baseline", "true"); err != nil {
			t.Fatal(err)
		}
		if !choosesRelease(reset, &Options{}, nil) {
			t.Errorf("%s --new-baseline does not choose", reset.CommandPath())
		}
	}
}

// A refusal for the installer of the release that runs names the command fetching it by the digest
// the release records, from the registry the run reads; without one recorded, its version alone.
func TestRunningInstallerNamesItsDigest(t *testing.T) {
	t.Parallel()
	in := &Installer{}
	cur := &deployed{Registry: "reg.example/acme/notes/"}
	cur.Release.Name, cur.Release.Version, cur.Release.Revision = "notes", "0.9.0", 2
	if got := in.runningInstaller(cur); got != "the installer of 0.9.0 (revision 2)" {
		t.Errorf("none recorded: %s", got)
	}
	cur.Release.Installer, cur.Release.InstallerRelease = "reg.example/acme/notes/notes-installer@sha256:ab", installerOf("0.9.0", 1)
	if got := in.runningInstaller(cur); got != "the installer of 0.9.0 (revision 2)" {
		t.Errorf("recorded for another revision: %s", got)
	}
	cur.Release.InstallerRelease = installerOf("0.9.0", 2)
	if got := in.runningInstaller(&deployed{Release: cur.Release}); got != "the installer of 0.9.0 (revision 2)" {
		t.Errorf("no registry recorded: %s", got)
	}
	if got := in.runningInstaller(cur); got != "the installer of 0.9.0 (revision 2), `docker run --rm reg.example/acme/notes/notes-installer@sha256:ab > notes.sh`" {
		t.Errorf("recorded: %s", got)
	}
	in.O.K8s.Registry = "mirror.example/notes"
	if got := in.runningInstaller(cur); got != "the installer of 0.9.0 (revision 2), `docker run --rm mirror.example/notes/notes-installer@sha256:ab > notes.sh`" {
		t.Errorf("--image-registry: %s", got)
	}
}

// A bootstrap run's `k8s upgrade` given a change to the release that runs (here --values) refuses
// to move it to its own release on the way, naming the running release's installer and --version;
// an installer run otherwise, chosen, moves it, and the same release takes the change.
func TestBootstrapK8sUpgradeKeepsTheRunningRelease(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	values := filepath.Join(t.TempDir(), "restore.yaml")
	if err := os.WriteFile(values, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	upgrade := func(bootstrap bool, change ...func(*Installer)) error {
		in := e.installer(nil)
		b := *in.R
		b.Bootstrap = bootstrap
		in.R = &b
		in.O.K8s.Values = []string{values}
		for _, f := range change {
			f(in)
		}
		return in.K8sUpgrade(context.Background())
	}
	e.runs("0.9.0", 1)
	err := upgrade(true)
	if _, refused := Refusal(err); !refused || !strings.Contains(err.Error(), "an upgrade with --values would move it to 1.0.0 as well. To change the release that runs, run the installer of 0.9.0 (revision 1) with the same arguments; to move it to 1.0.0 with the change, add --version 1.0.0") {
		t.Fatalf("bootstrap: %v", err)
	}
	// Given material does not pass on with --version: the move first, then the change.
	err = upgrade(true, func(in *Installer) { in.O.K8s.Values, in.O.Given = nil, &Given{} })
	if _, refused := Refusal(err); !refused || !strings.Contains(err.Error(), "an upgrade with --given (or --kit) would move it") || !strings.HasSuffix(err.Error(), "to move it to 1.0.0 with the change, run `notes-stow k8s upgrade --namespace notes --release notes --version 1.0.0` first, then this command again with the installer of the release it then runs (`notes-stow k8s status --namespace notes --release notes --json` names it by digest)") {
		t.Fatalf("--given: %v", err)
	}
	err = upgrade(true, func(in *Installer) { in.O.K8s.Values, in.O.K8s.Registry = nil, "127.0.0.1:1/mirror/notes" })
	if _, refused := Refusal(err); !refused || !strings.Contains(err.Error(), "an upgrade with --image-registry would move it") {
		t.Fatalf("--image-registry: %v", err)
	}
	// The move named for given material keeps the flags this run reads the registry with.
	err = upgrade(true, func(in *Installer) {
		in.O.K8s.Values, in.O.Given, in.O.K8s.Registry, in.O.RegistryCA, in.O.K8s.PullLogin = nil, &Given{}, "127.0.0.1:1/mirror/notes", "ca.pem", true
	})
	if _, refused := Refusal(err); !refused || !strings.Contains(err.Error(), "--version 1.0.0` with this command's --image-registry, --registry-ca, --image-pull-login first, then this command again") {
		t.Fatalf("--given from a mirror: %v", err)
	}
	// The registry the release records, and the pod settings it gives, repeated: no change.
	off := false
	if err := upgrade(true, func(in *Installer) {
		in.O.K8s.Values, in.O.K8s.Registry, in.O.K8s.UnsafeSysctls = nil, e.prefix+"/", &off
	}); err != nil && strings.Contains(err.Error(), "would move it") {
		t.Fatalf("the recorded registry and settings: %v", err)
	}
	if err := upgrade(true, func(in *Installer) { in.O.K8s.Values, in.O.K8s.UnsafeSysctls = nil, new(bool) }); err != nil && strings.Contains(err.Error(), "would move it") {
		t.Fatalf("the recorded settings: %v", err)
	}
	on := true
	if err := upgrade(true, func(in *Installer) { in.O.K8s.Values, in.O.K8s.UnsafeSysctls = nil, &on }); err == nil || !strings.Contains(err.Error(), "an upgrade with --unsafe-sysctls would move it") {
		t.Fatalf("other settings: %v", err)
	}
	if err := upgrade(false); err != nil && strings.Contains(err.Error(), "would move it") {
		t.Fatalf("not a bootstrap run: %v", err)
	}
	// A recorded value --set or --answers replaces is a change to the release that runs, which
	// --version passes on; an input this release adds is not, nor is what --given joined to the
	// answers a flag of its own.
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p"}, ours)
	email := map[string]string{"ADMIN_EMAIL": "b@example.org"}
	for want, give := range map[string]func(*Installer){
		"--set (or --set-file)":            func(in *Installer) { in.O.Set = email },
		"--answers":                        func(in *Installer) { in.O.Answers = email },
		"--set (or --set-file), --answers": func(in *Installer) { in.O.Set, in.O.Answers = email, email },
		"--given (or --kit)":               func(in *Installer) { in.O.Given, in.O.Answers = &Given{Inputs: email}, email },
		"--values, --set (or --set-file)":  func(in *Installer) { in.O.K8s.Values, in.O.Set = []string{values}, email },
	} {
		err := upgrade(true, func(in *Installer) { in.O.K8s.Values = nil; give(in) })
		if _, refused := Refusal(err); !refused || !strings.Contains(err.Error(), "an upgrade with "+want+" would move it to 1.0.0 as well") || !strings.Contains(want, "given") && !strings.HasSuffix(err.Error(), "add --version 1.0.0") {
			t.Errorf("%s: %v", want, err)
		}
	}
	for _, key := range []string{"NEW_INPUT", "SESSION_SECRET"} { // k8sEnv takes the one, refuses the other
		if err := upgrade(true, func(in *Installer) { in.O.K8s.Values, in.O.Set = nil, map[string]string{key: "x"} }); err == nil || strings.Contains(err.Error(), "would move it") {
			t.Errorf("--set %s: %v", key, err)
		}
	}
	e.runs("1.0.0", 1)
	if err := upgrade(true); err != nil && strings.Contains(err.Error(), "would move it") {
		t.Fatalf("the same release: %v", err)
	}
	if err := upgrade(true, func(in *Installer) { in.O.K8s.Values, in.O.Set = nil, email }); err != nil && strings.Contains(err.Error(), "would move it") {
		t.Fatalf("--set on the same release: %v", err)
	}
}

// A flag naming what the release already has (its recorded registry, its pod settings) is no
// change to it; anything else given is, and with the release unread each one given is.
func TestK8sChangesComparesWithTheRelease(t *testing.T) {
	t.Parallel()
	on := true
	o := &Options{K8s: K8sOptions{Registry: "m.example/notes/", UnsafeSysctls: &on}}
	all := func(string) bool { return true }
	cur := &deployed{Registry: "m.example/notes", Sysctls: []byte(`["net.core.somaxconn=1024"]`)}
	if got := k8sChanges(o, cur, all); slices.Contains(got, "image-registry") || slices.Contains(got, "unsafe-sysctls") || len(got) != len(runningChange)-2 {
		t.Errorf("the release's own: %v", got)
	}
	if got := k8sChanges(o, nil, all); len(got) != len(runningChange) {
		t.Errorf("unread: %v", got)
	}
	cur.Registry, cur.Sysctls = "other.example/notes", nil
	if got := k8sChanges(o, cur, all); len(got) != len(runningChange) {
		t.Errorf("other values: %v", got)
	}
	if got := k8sChanges(o, cur, func(string) bool { return false }); len(got) != 0 {
		t.Errorf("none given: %v", got)
	}
}

// A bootstrap run's `k8s upgrade` naming the registry the release records changes nothing: it is
// checked as the upgrade it is (here the check cannot be made, said); naming another one is a
// change to the running release, not checked.
func TestBootstrapK8sUpgradeReadsTheRelease(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.runs("1.0.0", 1)
	run := func(args ...string) (ran bool, log string) {
		in := e.installer(nil)
		var buf bytes.Buffer
		o := in.O
		o.Log, o.Out = &buf, &buf
		r := *in.R
		r.Bootstrap = true
		root := &cobra.Command{Use: "notes-stow", SilenceErrors: true, SilenceUsage: true}
		k8s := &cobra.Command{Use: "k8s"}
		up := &cobra.Command{Use: "upgrade", RunE: func(*cobra.Command, []string) error { ran = true; return nil }}
		up.Flags().StringVar(&o.K8s.Registry, "image-registry", "", "")
		for _, f := range []string{"set", "set-file", "answers"} {
			up.Flags().String(f, "", "")
		}
		k8s.AddCommand(up)
		root.AddCommand(k8s)
		guardStale(root, &r, &o)
		root.SetArgs(append([]string{"k8s", "upgrade", "--image-registry"}, args...))
		_ = root.Execute()
		return ran, buf.String()
	}
	if ran, log := run("127.0.0.1:1/recorded/"); !ran || log != "" {
		t.Fatalf("another registry: ran %v, %q", ran, log)
	}
	e.f.values["stowage"].(map[string]any)["registry"] = "127.0.0.1:1/recorded"
	if ran, log := run("127.0.0.1:1/recorded/"); !ran || !strings.HasPrefix(log, "warning: could not check 127.0.0.1:1/recorded for ") {
		t.Fatalf("the recorded registry: ran %v, %q", ran, log)
	}
	// An input given on this very release changes it: not checked; on another release it is.
	for _, f := range []string{"--set", "--set-file", "--answers"} {
		if ran, log := run("127.0.0.1:1/recorded/", f, "x"); !ran || log != "" {
			t.Errorf("%s: ran %v, %q", f, ran, log)
		}
	}
	e.runs("0.9.0", 1)
	e.f.values["stowage"].(map[string]any)["registry"] = "127.0.0.1:1/recorded"
	if ran, log := run("127.0.0.1:1/recorded/", "--set", "x"); !ran || !strings.HasPrefix(log, "warning: could not check ") {
		t.Errorf("--set on another release: ran %v, %q", ran, log)
	}
}
