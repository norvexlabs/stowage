package install

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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
// the command that fetches the current installer: the floating tag when it holds that installer,
// else the release's own tag. A command given --version or --offline runs, and so does an
// installer the channel has nothing later than; an unreachable registry is said, and the run goes on.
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
	// The release's own tag holding it, then the floating tag holding it, is the one named.
	retag("1.0.0-2")
	if _, err := bootstrapRun(p.r, "describe"); err == nil || !strings.Contains(err.Error(), "/notes-installer:1.0.0-2 > notes.sh`") {
		t.Fatalf("the release's tag: %v", err)
	}
	retag("latest")
	if _, err := bootstrapRun(p.r, "describe"); err == nil || !strings.Contains(err.Error(), "/notes-installer:latest > notes.sh`") {
		t.Fatalf("the latest tag: %v", err)
	}
	// Without the bootstrap mark, nothing is checked.
	var out bytes.Buffer
	cmd := newCommand(p.r, "notes-stow", &out, &out, K8sOptions{}, nil)
	cmd.SetArgs([]string{"describe"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("a kept installer: %v", err)
	}

	// A verb given --version or --offline runs this installer; --registry and --image-registry
	// name the registry read, one that cannot be reached is said, and the run goes on.
	verbs := func(r *Release, args ...string) (ran bool, log string, err error) {
		var buf bytes.Buffer
		o := Options{Log: &buf, Out: &buf}
		root := &cobra.Command{Use: "notes-stow", SilenceErrors: true, SilenceUsage: true}
		for _, f := range []string{"registry", "image-registry"} {
			v := &cobra.Command{Use: f, RunE: func(*cobra.Command, []string) error { ran = true; return nil }}
			v.Flags().StringVar(new(string), f, "", "")
			v.Flags().StringVar(new(string), "version", "", "")
			v.Flags().BoolVar(new(bool), "offline", false, "")
			v.Flags().StringVar(new(string), "dir", "", "")
			v.Flags().BoolVar(new(bool), "sarif", false, "")
			root.AddCommand(v)
		}
		guardStale(root, r, &o)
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

// A `k8s` verb but install reads the registry the release's values record (a mirror), unless
// --image-registry names one.
func TestBootstrapK8sReadsTheRecordedRegistry(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.runs("1.0.0", 1)
	e.f.values["stowage"].(map[string]any)["registry"] = "127.0.0.1:1/mirror/notes"
	in := e.installer(nil)
	root := &cobra.Command{Use: "notes-stow"}
	k8s := &cobra.Command{Use: "k8s"}
	status, install := &cobra.Command{Use: "status"}, &cobra.Command{Use: "install"}
	for _, c := range []*cobra.Command{status, install} {
		c.Flags().StringVar(new(string), "image-registry", "", "")
		k8s.AddCommand(c)
	}
	root.AddCommand(k8s)
	if got := in.staleRegistry(context.Background(), status); got != "127.0.0.1:1/mirror/notes" {
		t.Fatalf("k8s status: %s", got)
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
