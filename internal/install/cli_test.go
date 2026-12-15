package install

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	"github.com/norvexlabs/stowage/internal/spec"
)

func TestATypedDirectoryExpandsHomeOnly(t *testing.T) {
	home, _ := os.UserHomeDir()
	for in, want := range map[string]string{"~/apps/x": filepath.Join(home, "apps/x"), "~": home, "./x": "./x", "a/~/b": "a/~/b", "~bob/x": "~bob/x"} {
		if got := expandHome(in); got != want {
			t.Errorf("%s → %s, want %s", in, got, want)
		}
	}
}

func TestIPv6IsOnOffOrLeftOut(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]string{"": "<nil>", "--ipv6": "true", "--ipv6=true": "true", "--ipv6=false": "false"} {
		fs := pflag.NewFlagSet("x", pflag.ContinueOnError)
		var v *bool
		ipv6Flag(fs, &v, "")
		if err := fs.Parse(strings.Fields(args)); err != nil {
			t.Fatal(err)
		}
		got := "<nil>"
		if v != nil {
			got = strconv.FormatBool(*v)
		}
		if got != want {
			t.Errorf("%q: %s, want %s", args, got, want)
		}
	}
}

// vm create and vm seed take --stack-ipv6 on, off or left out (following --ipv6), beside --ipv6.
func TestStackIPv6IsOnOffOrLeftOut(t *testing.T) {
	t.Parallel()
	s := &spec.Spec{}
	for args, want := range map[string]string{"": "<nil> false", "--stack-ipv6": "true false", "--stack-ipv6=false --ipv6": "false true", "--ipv6": "<nil> true"} {
		for _, seed := range []bool{false, true} {
			fs := pflag.NewFlagSet("x", pflag.ContinueOnError)
			var c VMCreate
			machineFlags(fs, &c, s, seed)
			if err := fs.Parse(strings.Fields(args)); err != nil {
				t.Fatal(err)
			}
			got := "<nil>"
			if c.StackIPv6 != nil {
				got = strconv.FormatBool(*c.StackIPv6)
			}
			if got += " " + strconv.FormatBool(c.IPv6); got != want {
				t.Errorf("%q (seed %v): %s, want %s", args, seed, got, want)
			}
		}
	}
}

func TestUpgradeVersionRefusesOffline(t *testing.T) {
	t.Parallel()
	r, self := testInstaller(t, "1.0.0")
	cmd := Command(r, self, io.Discard, io.Discard)
	cmd.SetArgs([]string{"upgrade", "--version", "2.0.0", "--offline", "--dir", t.TempDir()})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--version fetches the release from the registry") {
		t.Fatalf("%v", err)
	}
}

// install takes an answers file's tls section, the settings reaching the install as its flags do;
// a command taking an answers file but no TLS settings refuses the section, naming the fix.
func TestOnlyInstallTakesTheAnswersFilesTLSSection(t *testing.T) {
	t.Parallel()
	r, self := testInstallerWith(t, "1.0.0", func(s *spec.Spec) { s.Front.TLSModes = []string{"internal"} })
	dir := t.TempDir()
	file := filepath.Join(dir, "answers.yaml")
	if err := os.WriteFile(file, []byte("tls: {mode: dns-cloudflare}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"upgrade", "--dir", dir}, {"k8s", "install"}, {"k8s", "upgrade"}} {
		cmd := Command(r, self, io.Discard, io.Discard)
		cmd.SetArgs(append(args, "--answers", file, "--no-input"))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "only a Docker install, a VM's `install` or `vm create` takes") || !strings.Contains(err.Error(), "remove the section") {
			t.Errorf("%v: %v", args, err)
		}
	}
	cmd := Command(r, self, io.Discard, io.Discard)
	cmd.SetArgs([]string{"--answers", file, "--dir", dir, "--no-input"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--tls dns-cloudflare:") {
		t.Errorf("install: %v, want the section's mode judged as --tls is", err)
	}
	cmd = Command(r, self, io.Discard, io.Discard)
	cmd.SetArgs([]string{"vm", "create", "--answers", file, "--no-input"})
	if err := cmd.Execute(); err == nil || strings.Contains(err.Error(), "remove the section") {
		t.Errorf("vm create: %v, want the section taken", err)
	}
}

func TestK8sCommandOnlyWithTheKubernetesShape(t *testing.T) {
	t.Parallel()
	r, self := testInstallerWith(t, "1.0.0", func(s *spec.Spec) { s.Shapes.Kubernetes = nil })
	if c, _, err := Command(r, self, io.Discard, io.Discard).Find([]string{"k8s"}); err == nil && c.Name() == "k8s" {
		t.Error("k8s without the kubernetes shape")
	}
	r, self = testInstaller(t, "1.0.0")
	if c, _, err := Command(r, self, io.Discard, io.Discard).Find([]string{"k8s", "install"}); err != nil || c.Name() != "install" {
		t.Errorf("%v %v", c, err)
	}
}

func TestVMCreateOnlyWithTheKairosShape(t *testing.T) {
	t.Parallel()
	r, self := testInstallerWith(t, "1.0.0", func(s *spec.Spec) { s.Shapes.Kairos = nil })
	if c, _, err := Command(r, self, io.Discard, io.Discard).Find([]string{"vm"}); err == nil && c.Name() == "vm" {
		t.Error("vm without the kairos shape")
	}
	r, self = testInstaller(t, "1.0.0")
	c, _, err := Command(r, self, io.Discard, io.Discard).Find([]string{"vm", "create"})
	if err != nil || c.Name() != "create" {
		t.Fatalf("%v %v", c, err)
	}
	for _, f := range []string{"platform", "out", "hostname", "user", "ssh-key", "network", "address", "gateway", "dns", "tls", "domains", "http-port", "https-port", "set", "answers", "no-input", "accessible"} {
		if c.Flags().Lookup(f) == nil {
			t.Errorf("no --%s", f)
		}
	}
}

func TestDownloadProgressReportsEachTenth(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	p := downloadProgress(&b)
	for _, done := range []int64{0, 1 << 20, 5 << 20, 9<<20 + 1, 10 << 20, 10 << 20} {
		p(done, 10<<20)
	}
	p(1, 0)
	if want := "  0% of 10 MiB\n  10% of 10 MiB\n  50% of 10 MiB\n  90% of 10 MiB\n  100% of 10 MiB\n"; b.String() != want {
		t.Errorf("got %q", b.String())
	}
}

func TestK8sSubcommandsKeepTheirOwnDefaults(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	asker := &fakePrompter{answers: map[string]string{"ADMIN_EMAIL": "asked@example.org"}}
	run := func(args ...string) string {
		var out bytes.Buffer
		cmd := newCommand(e.release, "notes-stow", &out, io.Discard, e.tools(),
			func(bool) Prompter { return asker })
		cmd.SetArgs(args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%q: %v", args, err)
		}
		return out.String()
	}
	if out := run("k8s", "install", "--dry-run", "--set", "ADMIN_EMAIL=a@example.org", "--no-input"); !strings.Contains(out, " --timeout 10m0s ") || !strings.Contains(out, "--namespace notes") {
		t.Errorf("install:\n%s", out)
	}
	// On a terminal, an input nothing gave is asked.
	if out := run("k8s", "install", "--dry-run"); !strings.Contains(out, "ADMIN_EMAIL=asked@example.org") {
		t.Errorf("install on a terminal:\n%s", out)
	}
	e.runs("0.9.0", 1)
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p"}, ours)
	if out := run("k8s", "upgrade", "--dry-run", "--namespace", "other", "--no-input"); !strings.Contains(out, " --timeout 6m0s ") || !strings.Contains(out, "--namespace other") {
		t.Errorf("upgrade:\n%s", out)
	}
	e.f.history = []helmRevision{{Revision: 1, Status: "superseded", Chart: "notes-0.1.0"}, {Revision: 2, Status: "deployed", Chart: "notes-0.2.0"}}
	if run("k8s", "rollback", "--dry-run"); !slices.Contains(e.f.ran("helm rollback")[0], "6m0s") {
		t.Errorf("rollback %q", e.f.ran("helm rollback"))
	}
}

// Docker's exec passes this command's input on a terminal or with --stdin alone, as the VM's.
func TestExecReadsInputOnATerminalOrWithStdin(t *testing.T) {
	t.Parallel()
	in := strings.NewReader("x")
	for _, c := range []struct {
		terminal, asked, passed bool
	}{{false, false, false}, {false, true, true}, {true, false, true}, {true, true, true}} {
		if got := execInput(in, c.terminal, c.asked); (got != nil) != c.passed {
			t.Errorf("terminal %v, --stdin %v: passed %v", c.terminal, c.asked, got != nil)
		}
	}
}

// A pipe or a non-empty file is input a caller meant to pass, which exec warns it drops; an empty
// file or /dev/null is none.
func TestPipedInputIsAPipeOrAFile(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	full, empty := filepath.Join(t.TempDir(), "full"), filepath.Join(t.TempDir(), "empty")
	_ = os.WriteFile(full, []byte("x"), 0o644)
	_ = os.WriteFile(empty, nil, 0o644)
	open := func(p string) *os.File {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	for f, want := range map[*os.File]bool{r: true, open(full): true, open(empty): false, open(os.DevNull): false} {
		if got := pipedInput(f); got != want {
			t.Errorf("%s: %v", f.Name(), got)
		}
	}
}
