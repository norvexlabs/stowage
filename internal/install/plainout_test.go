package install

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

var updatePlain = flag.Bool("update-plain", false, "rewrite testdata/plain/*.golden")

// tempPaths are the test's own directories, which differ per run.
var tempPaths = regexp.MustCompile(`/tmp/[^\s'"` + "`" + `)]+`)

// plainGolden compares out, the output a command printed on a writer that is no terminal, with
// testdata/plain/<name>.golden: the plain output stays byte-identical whatever styling a terminal
// gets.
func plainGolden(t *testing.T, name, out string) {
	t.Helper()
	got := tempPaths.ReplaceAllString(out, "<tmp>")
	file := filepath.Join("testdata", "plain", name+".golden")
	if *updatePlain {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (-update-plain writes it)", err)
	}
	if got != string(want) {
		t.Errorf("%s:\n%s\nwant (%s; -update-plain rewrites it):\n%s", name, got, file, want)
	}
}

func TestPlainDockerStatusIsUnchanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := e.installer(func(o *Options) { o.Out = &out }).Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	plainGolden(t, "docker-status", out.String())
	// A warning line: the client CA on a curve below the front's.
	writeClientCA(t, e.dir, elliptic.P256())
	out.Reset()
	if err := e.installer(func(o *Options) { o.Out = &out }).Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	plainGolden(t, "docker-status-warning", out.String())
}

func TestPlainVMStatusAndBackupListAreUnchanged(t *testing.T) {
	t.Parallel()
	e, d, f, key := backupVM(t)
	sock := served(t, d)
	out, err := ctl(e, sock, "status")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	plainGolden(t, "vm-status", out)
	conf := filepath.Join(t.TempDir(), "rclone.conf")
	if err := os.WriteFile(conf, []byte(rcloneConf), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := ctl(e, sock, "backup", "config", "--destination", "store:backups/notes", "--rclone-config", conf, "--recipient", key.Recipient().String()); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	f.objects["store:backups/notes/notes-full-20261009T030000Z-1.0.0-r1.pgdump.age"] = []byte("abc")
	f.objects["store:backups/notes/notes-lite-20261008T030000Z-0.9.0-r1.pgdump.age"] = []byte("a profile gone")
	if out, err = ctl(e, sock, "backup", "list"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	plainGolden(t, "vm-backup-list", out)
}
