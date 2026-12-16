package install

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/sbom"
)

// The plain text of the run log, the listings and the verdicts the terminal styles: a writer that
// is no terminal gets it byte for byte as before.

func TestPlainDockerRunLogIsUnchanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	plainGolden(t, "docker-install-log", e.log.String())
	plainGolden(t, "docker-install-out", e.out.String())
	// Plain, ps is Compose's own table, written by Compose.
	var out, log bytes.Buffer
	if err := e.installer(func(o *Options) { o.Out, o.Log = &out, &log }).Ps(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	last := e.docker.calls[len(e.docker.calls)-1]
	if a := strings.Join(last.Args, " "); !strings.HasSuffix(a, " ps --all") || last.Stdout != &out {
		t.Errorf("ps ran %q, its table to %v", a, last.Stdout)
	}
}

func TestPlainTuneReportIsUnchanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	dockerInfo(e.docker, `27.3.1|Ubuntu 24.04 LTS|["name=apparmor","name=seccomp,profile=builtin"]`)
	root := tuneRoot(t)
	// The host's CPUs come from its online list, else from the machine running the test: pinned,
	// so the report is the same on every machine.
	if err := os.MkdirAll(filepath.Join(root, "sys/devices/system/cpu"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sys/devices/system/cpu/online"), []byte("0-23\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	in := e.installer(func(o *Options) { o.Tune = fakeTune(root, 0) })
	if err := in.Tune(context.Background(), TuneOptions{}); err != nil {
		t.Fatal(err)
	}
	plainGolden(t, "docker-tune", e.out.String()+"--- log\n"+e.log.String())
}

func TestPlainUpdatesAreUnchanged(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	for _, u := range []Update{
		{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"1.1.0", 2}, Available: true, Changelog: "## 1.1.0\n- a fix\n"},
		{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"1.0.0", 1}},
		{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"1.1.0", 1}, NoInstaller: true, Follows: "1.0"},
		{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"2.0.0", 1}, LeftByRollback: true},
		{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"1.0.0", 1}, Available: true, Rewrite: true, Passive: true},
		{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"1.0.0", 1}, Passive: true, Installed: &Version{"2.0.0", 1}},
	} {
		printUpdateOf(&b, u, "the install", "upgrade")
		b.WriteString("---\n")
		printUpdate(&b, u)
		b.WriteString("===\n")
	}
	plainGolden(t, "updates", b.String())
}

func TestPlainKitVerdictsAreUnchanged(t *testing.T) {
	t.Parallel()
	run := func(f *fakeVerbs, args ...string) string {
		var out, errb bytes.Buffer
		c := kitCommand(kitRelease(), &out, &errb, func(bool) Prompter { return nil }, f.verbs())
		c.SetArgs(args)
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		err := c.ExecuteContext(context.Background())
		return out.String() + "--- stderr\n" + errb.String() + "--- " + errString(err) + "\n"
	}
	var b strings.Builder
	file := filepath.Join(t.TempDir(), "a.kit")
	b.WriteString(run(&fakeVerbs{issued: &IssuedKit{Kit: "SEALED\n", Code: "the-code", Log: "issued for site-1\n"}}, "create", "client", "--name", "site-1", "--set", "SITE=x", "-o", file))
	for _, f := range []*fakeVerbs{{code: KitProven}, {code: KitUnknown}, {code: 5}, {code: -1}, {err: errors.New("the cluster is gone")}} {
		b.WriteString(run(f, "check", "client", "site-1"))
	}
	b.WriteString(run(&fakeVerbs{}, "check", "client"))
	plainGolden(t, "kit", b.String())
}

// runStamps are what differs per run in a backup's log: its time and its object's digest.
var runStamps = regexp.MustCompile(`\d{8}T\d{6}Z|sha256 [0-9a-f]{64}`)

func errString(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}

func TestPlainVMPsAndJobLogAreUnchanged(t *testing.T) {
	t.Parallel()
	e, d, _, key := backupVM(t)
	st := &stackOf{}
	st.set(`{"ID":"c1","Service":"api","State":"running","Health":"healthy","Image":"ghcr.io/acme/notes/notes-api@sha256:11"}`+"\n"+
		`{"ID":"c2","Service":"a-service-with-a-long-name","State":"exited","ExitCode":1,"Image":"ghcr.io/acme/notes/notes-web@sha256:22"}`+"\n"+
		`{"ID":"c3","Service":"seed","State":"exited","ExitCode":0,"Image":"ghcr.io/acme/notes/notes-api@sha256:11"}`+"\n", "")
	e.docker.answer = st.answer
	sock := served(t, d)
	out, err := ctl(e, sock, "ps")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	plainGolden(t, "vm-ps", out)
	conf := filepath.Join(t.TempDir(), "rclone.conf")
	if err := os.WriteFile(conf, []byte(rcloneConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := ctl(e, sock, "backup", "config", "--destination", "store:backups/notes", "--rclone-config", conf, "--recipient", key.Recipient().String()); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err = ctl(e, sock, "backup", "run", "--output", filepath.Join(t.TempDir(), "b.tar"))
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	plainGolden(t, "vm-backup-run", runStamps.ReplaceAllString(out, "<stamp>"))
}

func TestPlainWarningsAndNotesAreUnchanged(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	in := &Installer{O: Options{Out: &out}}
	in.printCert(&CertStatus{Subject: "CN=notes.example.org", NotAfter: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), DaysLeft: 9, Warning: "the certificate expires in 9 day(s), on 2027-01-02: renew it"})
	sshSourceWarning(&out, "192.0.2.9 51000 192.0.2.1 22", []string{"198.51.100.0/24"}, "notes-stow")
	if err := printHostKey(&out, &errb, &VMHostKey{HostKeys: []HostKey{{PublicKey: "ecdsa-sha2-nistp384 AAAA"}}, Note: "the name holds a space"}, nil, false); err != nil {
		t.Fatal(err)
	}
	plainGolden(t, "warnings", out.String()+"--- stderr\n"+errb.String())
}

// sbom export's lines, through the printer of a writer that is no terminal: a name shorter than
// the column, one longer, one not in ASCII, with and without a VEX, and an artifact not written.
func TestPlainSBOMExportIsUnchanged(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	out := runPrinter(&b)
	for _, a := range []sbom.Exported{
		{Name: "api", Digest: "sha256:aaaa", File: "api.spdx.json", VEX: "api.openvex.json"},
		{Name: "installer-linux-amd64", Digest: "sha256:bbbb", File: "installer.spdx.json"},
		{Name: "dé", Digest: "sha256:cccc", File: "d.spdx.json", VEXError: "unreadable"},
		{Name: "skipped", Digest: "sha256:dddd", Error: "gone"},
	} {
		if a.File != "" {
			sbom.ExportLine(out, "out dir", a)
		}
	}
	plainGolden(t, "sbom-export", b.String())
}

// vm create's download, on a log that is no terminal: a line at each tenth reached.
func TestPlainVMCreateDownloadIsUnchanged(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	p := downloadProgress((&Options{Log: &b}).logWriter())
	for _, done := range []int64{0, 1 << 20, 3<<20 + 7, 5 << 20, 9<<20 + 1, 10 << 20} {
		p(done, 10<<20)
	}
	plainGolden(t, "vm-create-download", b.String())
}
