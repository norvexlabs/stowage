package install

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/spec"
)

const dumpSQL = "--\n-- PostgreSQL database dump\n--\nCREATE TABLE notes ();\n"

func gz(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	if _, err := io.WriteString(w, s); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func ageKey(t *testing.T) *age.X25519Identity {
	t.Helper()
	k, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func sealTo(t *testing.T, k *age.X25519Identity, raw []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := ageEncrypt([]age.Recipient{k.Recipient()}, func(w io.Writer) error { _, err := w.Write(raw); return err })(&b); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// dumpsOf are the names in e's dumps directory.
func dumpsOf(t *testing.T, e *env) []string {
	t.Helper()
	des, err := os.ReadDir(filepath.Join(e.dir, SnapshotsDir))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range des {
		out = append(out, d.Name())
	}
	return out
}

func backupSettingsOf(t *testing.T, e *env, body string) {
	t.Helper()
	if err := os.WriteFile(BackupFile(e.dir), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// With backup recipients, an upgrade's dump is encrypted to them as it is written, and nothing
// plain is left; without, it is plain, and a warning says so and how to set them.
func TestAnUpgradesDumpIsEncryptedToTheBackupRecipients(t *testing.T) {
	t.Parallel()
	for _, sealed := range []bool{true, false} {
		e, key := installed(t), ageKey(t)
		e.docker.dump = dumpSQL
		if sealed {
			backupSettingsOf(t, e, "recipients: ["+key.Recipient().String()+"]\n")
		}
		e.to("2.0.0", nil)
		if err := e.upgrade(nil); err != nil {
			t.Fatal(err)
		}
		names := dumpsOf(t, e)
		if len(names) != 1 || strings.HasSuffix(names[0], ".sql.gz.age") != sealed || !dumpFile.MatchString(names[0]) {
			t.Fatalf("sealed %v: %v", sealed, names)
		}
		file := filepath.Join(e.dir, SnapshotsDir, names[0])
		raw := []byte(read(t, file))
		if fi, _ := os.Stat(file); fi.Mode().Perm() != 0o600 {
			t.Errorf("%v", fi.Mode())
		}
		if fi, _ := os.Stat(filepath.Dir(file)); fi.Mode().Perm() != 0o700 {
			t.Errorf("%v", fi.Mode())
		}
		sum := sha256.Sum256(raw)
		if rec, err := readDumps(e.dir); err != nil || rec[names[0]] != (dumpEntry{SHA256: hex.EncodeToString(sum[:]), Release: Version{"1.0.0", 1}, Baseline: rec[names[0]].Baseline}) {
			t.Errorf("recorded %+v, %v", rec, err)
		}
		var plain io.Reader = bytes.NewReader(raw)
		if sealed {
			var err error
			if plain, err = age.Decrypt(plain, key); err != nil {
				t.Fatal(err)
			}
		}
		zr, err := gzip.NewReader(plain)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(zr); err != nil || string(got) != dumpSQL {
			t.Errorf("the dump: %q %v", got, err)
		}
		if warned := strings.Contains(e.log.String(), "warning: the dump of the database is not encrypted"); warned == sealed {
			t.Errorf("sealed %v, warned %v:\n%s", sealed, warned, e.log)
		}
		if !strings.Contains(e.log.String(), "dumped the database: "+file+", ") || !strings.Contains(e.log.String(), "holds 1 dump(s), ") {
			t.Errorf("sizes not logged:\n%s", e.log)
		}
	}
}

// Recipients set but not readable stop the upgrade before anything changes, its dry run too: never
// a plain dump in their place.
func TestAnUpgradeStopsOnRecipientsItCannotRead(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{
		"not YAML":        "recipients: [",
		"an unknown key":  "recipient: [age1x]\n",
		"not a recipient": "recipients: [age1x]\n",
		"empty":           "",
	} {
		for _, dry := range []bool{false, true} {
			e := installed(t)
			backupSettingsOf(t, e, body)
			before := read(t, filepath.Join(e.dir, ".env"))
			e.to("2.0.0", nil)
			e.docker.calls = nil
			err := e.upgrade(func(o *Options) { o.DryRun = dry })
			if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "backup recipients, which do not read, so nothing was changed") {
				t.Fatalf("%s, dry run %v: %v", name, dry, err)
			}
			if read(t, filepath.Join(e.dir, ".env")) != before || fileExists(filepath.Join(e.dir, SnapshotsDir)) || fileExists(filepath.Join(e.dir, PrevDir)) || len(e.docker.ran("pull")) != 0 {
				t.Errorf("%s, dry run %v: something changed", name, dry)
			}
			// The fix it names, followed: the upgrade goes on.
			if dry {
				continue
			}
			r, _ := Refusal(err)
			m := regexp.MustCompile("`rm ([^`]+)`").FindStringSubmatch(r.Fix)
			if m == nil || os.Remove(m[1]) != nil {
				t.Fatalf("%s: the fix %q", name, r.Fix)
			}
			if err := e.upgrade(nil); err != nil {
				t.Errorf("%s: once fixed: %v", name, err)
			}
		}
	}
}

// The VM's daemon refuses the same before it writes the release's OS, whose boot would.
func TestTheVMsUpgradeRefusesRecipientsItsBootCannotRead(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.releaseOf("2.0.0", func(*spec.Spec) {})
	backupSettingsOf(t, p.env, "recipients: [age1x]\n")
	host := &fakeHost{}
	h := daemon(p.env, host).Handler()
	no := false
	var e errOf
	code := call(t, h, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Reboot: &no}, &e)
	said := e.Error
	if code == http.StatusAccepted {
		said = waitJob(t, h).Error
	}
	if !strings.Contains(said, "backup recipients, which do not read") || strings.Contains(fmt.Sprint(host.calls()), "kairos-agent upgrade") {
		t.Errorf("%d %q %v", code, said, host.calls())
	}
}

// listedOnly runs f while the directory dir lists but nothing in it can be reached, so removed.
func listedOnly(t *testing.T, dir string, f func()) {
	t.Helper()
	was, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o600); err != nil {
		t.Fatal(err)
	}
	f()
	if err := os.Chmod(dir, was.Mode()); err != nil {
		t.Fatal(err)
	}
}

// The newest dumps are kept, plain and encrypted together, with the one the kept release's state
// names; what an interrupted dump left goes, an earlier Stowage's (.partial-<digits>) included; a file that is no dump stays.
func TestTheOlderDumpsArePruned(t *testing.T) {
	t.Parallel()
	e := installed(t)
	dir := filepath.Join(e.dir, SnapshotsDir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const named = "2026-01-01T00-00-00Z.sql.gz"
	foreign := []string{".partial-", ".partial-12x", "x.partial-12", "2026-01-01T00-00-00Z.sql.gz.bak", "a 2026-01-01T00-00-00Z.sql.gz", "notes.txt"}
	for _, n := range append([]string{named, "2026-01-02T00-00-00Z.sql.gz", "2026-01-03T00-00-00Z.sql.gz.age", "2026-01-04T00-00-00Z.sql.gz", "2026-01-05T00-00-00Z.sql.gz.age", "2026-01-06T00-00-00Z.sql.gz", "2026-01-07T00-00-00Z.sql.gz.age.partial", ".partial-1234567890"}, foreign...) {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("0123456789"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeDumps(e.dir, map[string]dumpEntry{"2026-01-02T00-00-00Z.sql.gz": {SHA256: "gone"}, "2026-01-06T00-00-00Z.sql.gz": {SHA256: "kept"}}); err != nil {
		t.Fatal(err)
	}
	in := e.installer(nil)
	all := len(dumpsOf(t, e))
	// No kept release names a dump: nothing goes.
	in.pruneDumps()
	if n := len(dumpsOf(t, e)); n != all || !strings.Contains(e.log.String(), "warning: the older dumps in "+dir+" are not pruned") {
		t.Fatalf("%d of %d left\n%s", n, all, e.log)
	}
	if err := os.Mkdir(filepath.Join(e.dir, PrevDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, PrevDir, prevState), fmt.Appendf(nil, `{"project_version": "1.0.0", "revision": 1, "snapshot": %q}`, filepath.Join(dir, named)), 0o600); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 { // root deletes whatever the mode says
		listedOnly(t, dir, in.pruneDumps)
		if n := len(dumpsOf(t, e)); n != all || strings.Count(e.log.String(), "warning: an older dump stays: ") != 4 {
			t.Errorf("a dump that cannot be deleted: %d of %d left\n%s", n, all, e.log)
		}
	}
	in.pruneDumps()
	want := append([]string{named, "2026-01-04T00-00-00Z.sql.gz", "2026-01-05T00-00-00Z.sql.gz.age", "2026-01-06T00-00-00Z.sql.gz"}, foreign...)
	slices.Sort(want)
	if got := dumpsOf(t, e); !slices.Equal(got, want) {
		t.Errorf("left %v\nwant %v", got, want)
	}
	if !strings.Contains(e.log.String(), dir+" holds 4 dump(s), 40 B in all (the newest 3 are kept)") {
		t.Errorf("%s", e.log)
	}
	if rec, err := readDumps(e.dir); err != nil || len(rec) != 1 || rec["2026-01-06T00-00-00Z.sql.gz"].SHA256 != "kept" {
		t.Errorf("recorded %v, %v", rec, err)
	}
}

// An upgrade prunes once its own dump is named by the kept release's state: the new dump and the
// two before it are left.
func TestAnUpgradePrunesTheOlderDumps(t *testing.T) {
	t.Parallel()
	e := installed(t)
	dir := filepath.Join(e.dir, SnapshotsDir)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("2026-01-0%dT00-00-00Z.sql.gz", i+1)), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e.to("2.0.0", nil)
	if err := e.upgrade(nil); err != nil {
		t.Fatal(err)
	}
	got := dumpsOf(t, e)
	if len(got) != keepDumps || got[0] != "2026-01-03T00-00-00Z.sql.gz" || got[1] != "2026-01-04T00-00-00Z.sql.gz" {
		t.Fatalf("left %v", got)
	}
	if raw := read(t, filepath.Join(e.dir, PrevDir, prevState)); !strings.Contains(raw, got[2]) {
		t.Errorf("the kept release's state does not name %s: %s", got[2], raw)
	}
}

// dockerCtl runs one of the Docker shape's host verbs on e's install.
func dockerCtl(e *env, stdin io.Reader, args ...string) (string, error) {
	var out, errb bytes.Buffer
	in := e.installer(nil)
	in.O.Log = &errb
	root := &cobra.Command{Use: "notes-stow", SilenceUsage: true, SilenceErrors: true}
	root.AddCommand(dockerHostCommands(in, func() error { return nil }, func(c *cobra.Command) { c.Flags().StringVar(&in.O.Dir, "dir", in.O.Dir, "") }, &out, &errb, func(bool) Prompter { return nil })...)
	root.SetArgs(args)
	if stdin != nil {
		root.SetIn(stdin)
	}
	err := root.ExecuteContext(context.Background())
	return out.String() + errb.String(), err
}

// A rollback refused names the command that loads the dump: run as printed, it does, plain or
// encrypted, and on a release that declares no backup too; the volumes stay as they are.
func TestTheRefusedRollbacksHintLoadsTheDump(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name             string
		sealed, noBackup bool
		unrecorded       bool
	}{{"plain", false, false, false}, {"encrypted", true, false, false}, {"no backup declared", false, true, false}, {"an earlier Stowage's", false, false, true}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e, key := installed(t), ageKey(t)
			e.docker.dump = dumpSQL
			if c.sealed {
				backupSettingsOf(t, e, "recipients: ["+key.Recipient().String()+"]\n")
			}
			e.to("2.0.0", func(s *spec.Spec) {
				if c.noBackup {
					s.Backup = nil
				}
			})
			if err := e.upgrade(nil); err != nil {
				t.Fatal(err)
			}
			if c.unrecorded {
				if err := os.Remove(filepath.Join(e.dir, dumpsRecord)); err != nil {
					t.Fatal(err)
				}
			}
			e.schemaAt("7", []string{"7 (drop x)"}, true)
			err := e.rollback(nil)
			if err == nil {
				t.Fatal("went back")
			}
			m := regexp.MustCompile("`[^` ]*notes-stow (restore --input [^`]+)`").FindStringSubmatch(err.Error())
			if m == nil {
				t.Fatalf("no command in %v", err)
			}
			id := filepath.Join(t.TempDir(), "key.txt")
			if err := os.WriteFile(id, []byte(key.String()+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			args := strings.Fields(strings.Replace(m[1], "FILE", id, 1))
			e.docker.answer = func(a string) ([]byte, bool, error) {
				return []byte("api\nweb\npostgres\n"), strings.HasSuffix(a, "config --services"), nil
			}
			if slices.Contains(args, "--unrecorded") != c.unrecorded || slices.Contains(args, "--identity") != c.sealed {
				t.Errorf("%v", args)
			}
			n := len(e.docker.ran("compose"))
			out, err := dockerCtl(e, nil, append(args, "--yes")...)
			if err != nil || !swapped(e, n) || e.docker.restored != dumpSQL {
				t.Fatalf("%v: %v, loaded %q\n%s", args, err, e.docker.restored, out)
			}
			if !strings.Contains(out, "the dump holds the database alone: the volumes stay as they are") {
				t.Errorf("%s", out)
			}
			for _, call := range e.docker.ran("compose")[n:] {
				if a := strings.Join(call.Args, " "); strings.Contains(a, "pg_restore") {
					t.Errorf("loaded by pg_restore: %s", a)
				}
			}
		})
	}
}

// On the VM a dump loads as on Docker. One nothing recorded, of a later release or another
// baseline, cut short, not a dump, or under another identity loads nothing, and stops nothing.
func TestARestoreOfADumpKeepsTheBackupsChecks(t *testing.T) {
	t.Parallel()
	key, other := ageKey(t), ageKey(t)
	plain := gz(t, dumpSQL)
	const name = "2026-01-01T00-00-00Z.sql.gz"
	for _, c := range []struct {
		name string
		body []byte
		id   *age.X25519Identity
		rec  *dumpEntry // the record of the dump (its digest filled in)
		as   string     // its recorded name (empty: name)
		args []string
		want string // "" = loaded
	}{
		{"recorded", plain, nil, &dumpEntry{Release: Version{"1.0.0", 1}}, "", nil, ""},
		{"of an earlier release", plain, nil, &dumpEntry{Release: Version{"0.9.0", 4}}, "", nil, ""},
		{"encrypted", sealTo(t, key, plain), key, &dumpEntry{Release: Version{"1.0.0", 1}}, name + ".age", nil, ""},
		{"of a later release", plain, nil, &dumpEntry{Release: Version{"1.0.1", 1}}, "", []string{"--unrecorded"}, "after 1.0.0 (revision 1), which the install runs"},
		{"of a later revision", plain, nil, &dumpEntry{Release: Version{"1.0.0", 2}}, "", nil, "after 1.0.0 (revision 1), which the install runs"},
		{"of another baseline", plain, nil, &dumpEntry{Release: Version{"0.9.0", 1}, Baseline: 9}, "", nil, "of schema baseline 9"},
		{"another identity", sealTo(t, key, plain), other, &dumpEntry{Release: Version{"1.0.0", 1}}, name + ".age", nil, "is the identity one of"},
		{"not recorded", plain, nil, nil, "", nil, "recorded no digest of the dump given"},
		{"not recorded, vouched for", plain, nil, nil, "", []string{"--unrecorded"}, ""},
		{"encrypted, not recorded, vouched for", sealTo(t, key, plain), key, nil, "", []string{"--unrecorded"}, ""},
		{"cut short", plain[:len(plain)-9], nil, nil, "", []string{"--unrecorded"}, "does not read whole"},
		{"encrypted, cut short", sealTo(t, key, plain)[:len(sealTo(t, key, plain))-9], key, nil, "", []string{"--unrecorded"}, "nothing restored"},
		{"another gzip", gz(t, "some text"), nil, nil, "", []string{"--unrecorded"}, "is no dump an upgrade took"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e, d, _, _ := backupVM(t)
			e.docker.answer = func(a string) ([]byte, bool, error) {
				return []byte("api\nweb\npostgres\n"), strings.HasSuffix(a, "config --services"), nil
			}
			if c.rec != nil {
				sum := sha256.Sum256(c.body)
				c.rec.SHA256 = hex.EncodeToString(sum[:])
				as := name
				if c.as != "" {
					as = c.as
				}
				if err := writeDumps(d.O.Dir, map[string]dumpEntry{as: *c.rec}); err != nil {
					t.Fatal(err)
				}
			}
			sock, tmp := served(t, d), t.TempDir()
			// Told by its content: its name says nothing.
			file, id := filepath.Join(tmp, "given.tar"), filepath.Join(tmp, "key.txt")
			if err := os.WriteFile(file, c.body, 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"restore", "--input", file, "--yes"}, c.args...)
			if c.id != nil {
				if err := os.WriteFile(id, []byte(c.id.String()+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--identity", id)
			}
			n := len(e.docker.ran("compose"))
			out, err := ctl(e, sock, args...)
			if c.want == "" {
				if err != nil || !swapped(e, n) || e.docker.restored != dumpSQL {
					t.Fatalf("%v, loaded %q\n%s", err, e.docker.restored, out)
				}
			} else if err == nil || !strings.Contains(err.Error(), c.want) || swapped(e, n) || e.docker.restored != "" || slices.Contains(composeCalls(e, n), "stop") {
				t.Errorf("%v\n%s\nwant %q", err, out, c.want)
			}
			if _, err := os.Stat(filepath.Join(d.O.Dir, restoreInput)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the dump given is left: %v", err)
			}
		})
	}
}

// A dump holds the database alone: it never ends a restore that left the volumes half restored.
func TestADumpEndsNoRestoreHalfDone(t *testing.T) {
	t.Parallel()
	e, d, _, _ := backupVM(t)
	if err := os.WriteFile(filepath.Join(d.O.Dir, volumesSplitFile), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "d")
	if err := os.WriteFile(file, gz(t, dumpSQL), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl(e, served(t, d), "restore", "--input", file, "--yes", "--unrecorded"); err == nil || !strings.Contains(err.Error(), "half restored") || e.docker.restored != "" {
		t.Errorf("%v", err)
	}
	if !fileExists(filepath.Join(d.O.Dir, volumesSplitFile)) {
		t.Error("the mark of the half restore is gone")
	}
}

// The confirmation of a dump says what it replaces, and what it does not.
func TestTheConfirmationOfADumpSaysItHoldsTheDatabaseAlone(t *testing.T) {
	t.Parallel()
	e, d, _, _ := backupVM(t)
	file := filepath.Join(t.TempDir(), "d")
	if err := os.WriteFile(file, gz(t, dumpSQL), 0o600); err != nil {
		t.Fatal(err)
	}
	var asked []string
	cmd := vmCommand(e.r, e.self, io.Discard, io.Discard, func(bool) Prompter { return titles{&asked} }, clientTimes{})
	cmd.SetArgs([]string{"restore", "--input", file, "--socket", served(t, d)})
	if err := cmd.ExecuteContext(context.Background()); !errors.Is(err, ErrAborted) {
		t.Fatal(err)
	}
	if len(asked) != 1 || !strings.Contains(asked[0], "It holds the database alone: the volumes stay as they are.") {
		t.Errorf("asked %q", asked)
	}
}

// A dump holds the database alone: an install made again that awaits more (its backup's volumes,
// its front's certificates) refuses it before anything stops, and still awaits its restore; where
// the database is all a backup holds, the dump ends the wait.
func TestADumpEndsNoWaitForMoreThanItHolds(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		volumes bool
		tls     string
		backup  bool
		want    string // what still waits; "": loaded
	}{
		{"volumes", true, "internal", true, "its volumes uploads"},
		{"the front's certificates", false, "acme", true, "its front's certificates"},
		{"both", true, "acme", true, "its volumes uploads and its front's certificates"},
		{"the database alone", false, "internal", true, ""},
		{"no backup declared", false, "acme", false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e, d, _, _ := localVM(t)
			if !c.backup {
				e.r.Spec.Backup = nil
			} else if !c.volumes {
				delete(e.r.Spec.Backup.Config, "volumes")
			}
			setTLSMode(t, e.dir, c.tls)
			marker := filepath.Join(e.dir, restoreAwaitedFile)
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			tmp := t.TempDir()
			const name = "2026-01-01T00-00-00Z.sql.gz"
			if err := os.WriteFile(filepath.Join(tmp, name), gz(t, dumpSQL), 0o600); err != nil {
				t.Fatal(err)
			}
			n := len(e.docker.ran("compose"))
			_, asked := ctl(e, served(t, d), "restore", "--input", filepath.Join(tmp, name), "--yes", "--unrecorded")
			if c.want == "" {
				if asked != nil || e.docker.restored != dumpSQL || fileExists(marker) {
					t.Fatalf("%v, loaded %q, still awaits: %v", asked, e.docker.restored, fileExists(marker))
				}
				return
			}
			// The wait may begin once the request passed: the job judges it again, under the lock.
			in, _ := d.run()
			job := d.runRestore(in, tmp, name, nil, true, t.Logf)
			for what, err := range map[string]error{"asked": asked, "in the job": job} {
				if err == nil || !strings.Contains(err.Error(), "still awaits "+c.want+",") {
					t.Errorf("%s: %v", what, err)
				}
				if r, ok := Refusal(err); !ok || !strings.Contains(r.Fix, "restore OBJECT` loads a backup of it") {
					t.Errorf("%s: the fix %q", what, r.Fix)
				}
			}
			if e.docker.restored != "" || !fileExists(marker) || slices.Contains(composeCalls(e, n), "stop") || swapped(e, n) {
				t.Errorf("loaded %q, still awaits: %v, %v", e.docker.restored, fileExists(marker), composeCalls(e, n))
			}
		})
	}
}

// Settings another user holds are not unreadable recipients: nothing says to remove them, and the
// fix gives them to the user of the upgrade. Removing broken ones says what goes with them.
func TestTheRecipientsRefusalLosesNoSettingsUnsaid(t *testing.T) {
	t.Parallel()
	e := installed(t)
	in := e.installer(nil)
	file := BackupFile(e.dir)
	denied := fmt.Errorf("open: %w", fs.ErrPermission)
	if os.Geteuid() != 0 { // root reads whatever the mode says
		backupSettingsOf(t, e, "recipients: ["+ageKey(t).Recipient().String()+"]\n")
		if err := os.Chmod(file, 0); err != nil {
			t.Fatal(err)
		}
		if _, denied = in.dumpRecipients(); denied == nil {
			t.Fatal("read")
		}
	} else {
		denied = in.recipientsRefusal(denied)
	}
	r, ok := Refusal(denied)
	if !ok || !errors.Is(denied, fs.ErrPermission) || strings.Contains(r.Fix, "rm ") || strings.Contains(r.Fix, "remove") ||
		!strings.Contains(r.Fix, fmt.Sprintf("`sudo chown %d %s`", os.Getuid(), file)) {
		t.Errorf("denied: %v (fix %q)", denied, r.Fix)
	}
	if r, _ := Refusal(in.recipientsRefusal(errors.New("bad"))); !strings.Contains(r.Fix, "`rm "+file+"`") || !strings.Contains(r.Fix, "destination, its credentials and the schedule") {
		t.Errorf("broken: %q", r.Fix)
	}
}

// On a VM whose OS went back, the rollback its boot refuses names what works there, in order: the
// installed release's OS again, then the dump, which the older OS's daemon refuses.
func TestTheDumpHintOfAVMOnItsOlderOSIsFollowed(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.releaseOf("2.0.0", func(*spec.Spec) {})
	e := p.env
	e.docker.dump = dumpSQL
	// A VM's install runs the images its OS loaded.
	env := e.readEnv()
	for _, k := range env.Keys() {
		if v := get(env, k); strings.Contains(v, "@sha256:") {
			ref := strings.Replace(v, "@sha256:", ":sha256-", 1)
			e.docker.loaded[ref] = digest
			env.Set(k, ref)
		}
	}
	if err := env.WriteFile(filepath.Join(e.dir, envName)); err != nil {
		t.Fatal(err)
	}
	oldR, oldSelf := e.r, e.self
	e.r, e.self = bundledInstaller(t, "2.0.0", 1, p.spec)
	newR, newSelf := e.r, e.self
	e.schemaAt("6", nil, true)
	boot := e.installer(vm)
	boot.O.Exec = inProcess(e, vm, nil)
	if err := boot.Boot(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	e.schemaAt("7", []string{"7 (drop x)"}, true)
	// On the OS of the release the install runs, the dump loads at once: no OS is named.
	if err := e.installer(vm).Rollback(context.Background()); err == nil || strings.Contains(err.Error(), "notes-stow upgrade") {
		t.Errorf("on its own OS: %v", err)
	}
	err := e.installer(vm).BootRollback(context.Background())
	if err == nil {
		t.Fatal("went back")
	}
	cmds := regexp.MustCompile("`sudo notes-stow ([^`]+)`").FindAllStringSubmatch(err.Error(), -1)
	if len(cmds) != 2 || !strings.HasPrefix(cmds[0][1], "upgrade ") || !strings.HasPrefix(cmds[1][1], "restore --input ") {
		t.Fatalf("commands %q in %v", cmds, err)
	}
	e.docker.answer = func(a string) ([]byte, bool, error) {
		return []byte("api\nweb\npostgres\n"), strings.HasSuffix(a, "config --services"), nil
	}
	// The install follows no channel: the command leaves it to be given.
	upgrade, restore := append(strings.Fields(strings.Replace(cmds[0][1], "CHANNEL", "stable", 1)), "--yes", "--no-reboot"), append(strings.Fields(cmds[1][1]), "--yes")

	e.r, e.self = oldR, oldSelf
	host := &fakeHost{}
	old := daemon(e, host)
	boots(t, old, "passive", nil)
	sock := served(t, old)
	if out, err := ctl(e, sock, restore...); err == nil || !strings.Contains(err.Error(), "not this OS's") {
		t.Fatalf("the restore on the older OS: %v\n%s", err, out)
	}
	if out, err := ctl(e, sock, upgrade...); err != nil || !strings.Contains(fmt.Sprint(host.calls()), "kairos-agent upgrade") {
		t.Fatalf("%v: %v\n%s", upgrade, err, out)
	}
	// The reboot runs the release's OS: its daemon.
	e.r, e.self = newR, newSelf
	n := len(e.docker.ran("compose"))
	if out, err := ctl(e, served(t, daemon(e, &fakeHost{})), restore...); err != nil || !swapped(e, n) || e.docker.restored != dumpSQL {
		t.Fatalf("%v: %v, loaded %q\n%s", restore, err, e.docker.restored, out)
	}
}

// One that follows a channel names none.
func TestTheOlderOSHintUsesTheInstallsChannel(t *testing.T) {
	t.Parallel()
	env := NewEnvFile()
	if args, on := osAgain(env, "2.0.0"); args != "upgrade --channel CHANNEL --version 2.0.0" || !strings.Contains(on, "CHANNEL") {
		t.Errorf("none followed: %q%s", args, on)
	}
	env.Set(ChannelVar, "stable")
	if args, on := osAgain(env, "2.0.0"); args != "upgrade --version 2.0.0" || on != "" {
		t.Errorf("stable followed: %q%s", args, on)
	}
}

// An operator whose only copy is the dump follows the refusal's other way: provision ends the wait,
// then the dump loads, on Docker and on the VM.
func TestTheDumpRefusedByAWaitLoadsAfterProvision(t *testing.T) {
	t.Parallel()
	for _, onVM := range []bool{false, true} {
		t.Run(fmt.Sprintf("VM %v", onVM), func(t *testing.T) {
			t.Parallel()
			var e *env
			var run func(args ...string) (string, error)
			ours := regexp.MustCompile("With no backup to restore, `(?:sudo )?[^` ]*notes-stow (provision[^`]*)`")
			if onVM {
				var d *Hostd
				e, d, _, _ = localVM(t)
				sock := served(t, d)
				run = func(args ...string) (string, error) { return ctl(e, sock, args...) }
			} else {
				e = installed(t)
				e.docker.answer = func(a string) ([]byte, bool, error) {
					return []byte("api\nweb\npostgres\n"), strings.HasSuffix(a, "config --services"), nil
				}
				run = func(args ...string) (string, error) {
					if args[0] == "provision" {
						return "", e.installer(nil).Provision(context.Background())
					}
					return dockerCtl(e, nil, args...)
				}
			}
			setTLSMode(t, e.dir, "acme")
			marker := filepath.Join(e.dir, restoreAwaitedFile)
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "only-copy")
			if err := os.WriteFile(file, gz(t, dumpSQL), 0o600); err != nil {
				t.Fatal(err)
			}
			restore := []string{"restore", "--input", file, "--yes", "--unrecorded"}
			_, err := run(restore...)
			r, ok := ExitRefusal(err)
			if !ok {
				t.Fatalf("%v", err)
			}
			m := ours.FindStringSubmatch(r.Fix)
			if m == nil || !strings.Contains(r.Fix, "the volumes uploads start empty") || !strings.Contains(r.Fix, "the front asks its CA for new certificates") {
				t.Fatalf("the fix %q", r.Fix)
			}
			if out, err := run(strings.Fields(m[1])...); err != nil || fileExists(marker) {
				t.Fatalf("%s: %v, still awaits: %v\n%s", m[1], err, fileExists(marker), out)
			}
			if out, err := run(restore...); err != nil || e.docker.restored != dumpSQL {
				t.Fatalf("%v, loaded %q\n%s", err, e.docker.restored, out)
			}
		})
	}
}

// provision ends the wait, then fails on the empty database (the start judged not ready, or the
// hook): the install no longer waits, and the dump loads all the same, on the VM whatever the boot
// was judged since, a reboot into the failing stack included.
func TestTheDumpLoadsAfterAProvisionThatFailed(t *testing.T) {
	t.Parallel()
	for _, fails := range []string{"start", "hook"} {
		for _, judged := range []string{"docker", "active", "failed", "inactive"} {
			t.Run(fails+" "+judged, func(t *testing.T) {
				t.Parallel()
				var e *env
				var run func(args ...string) (string, error)
				if judged == "docker" {
					e = installed(t)
					e.docker.answer = func(a string) ([]byte, bool, error) {
						return []byte("api\nweb\npostgres\n"), strings.HasSuffix(a, "config --services"), nil
					}
					run = func(args ...string) (string, error) {
						if args[0] == "provision" {
							return "", e.installer(nil).Provision(context.Background())
						}
						return dockerCtl(e, nil, args...)
					}
				} else {
					var d *Hostd
					e, d, _, _ = localVM(t)
					sock := served(t, d)
					run = func(args ...string) (string, error) {
						if args[0] == "restore" {
							h := d.Host.(*fakeHost)
							h.mu.Lock() // the daemon's service watch reads them
							h.boot, h.judge = judged, judged
							h.mu.Unlock()
						}
						return ctl(e, sock, args...)
					}
				}
				setTLSMode(t, e.dir, "acme")
				marker := filepath.Join(e.dir, restoreAwaitedFile)
				if err := os.WriteFile(marker, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				file := filepath.Join(t.TempDir(), "only-copy")
				if err := os.WriteFile(file, gz(t, dumpSQL), 0o600); err != nil {
					t.Fatal(err)
				}
				bad := errors.New("the empty database")
				if fails == "start" {
					e.docker.upErr = bad
				} else {
					e.docker.hookErr = bad
				}
				if out, err := run("provision"); err == nil || fileExists(marker) {
					t.Fatalf("%v, still awaits: %v\n%s", err, fileExists(marker), out)
				}
				e.docker.upErr, e.docker.hookErr = nil, nil
				if out, err := run("restore", "--input", file, "--yes", "--unrecorded"); err != nil || e.docker.restored != dumpSQL {
					t.Fatalf("%v, loaded %q\n%s", err, e.docker.restored, out)
				}
			})
		}
	}
}

// A file under the name of a recorded dump, with another content, is refused whatever
// --unrecorded says; the name is a hint: a client that sends none, a file renamed, are judged by
// the digest alone, and a name that is no dump's is refused as no request.
func TestAnAlteredRecordedDumpIsRefused(t *testing.T) {
	t.Parallel()
	const name, other = "2026-01-01T00-00-00Z.sql.gz", "2026-01-02T00-00-00Z.sql.gz"
	good, bad := gz(t, dumpSQL), gz(t, dumpSQL+"DROP TABLE notes;\n")
	digest := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	for _, c := range []struct {
		name, file string // the file given; empty: sent by a client that names none
		body       []byte
		unrecorded bool
		want       string // "" = loaded
	}{
		{"altered", name, bad, true, "differs from the record"},
		{"altered, not vouched for", name, bad, false, "differs from the record"},
		{"another recorded dump's content", other, good, true, "differs from the record"},
		{"as recorded", name, good, false, ""},
		{"as recorded, renamed", "mine", good, false, ""},
		{"altered and renamed", "mine", bad, true, ""},
		{"no name sent", "", bad, true, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e, d, _, _ := localVM(t)
			if err := writeDumps(e.dir, map[string]dumpEntry{name: {SHA256: digest(good), Release: Version{"1.0.0", 1}}, other: {SHA256: digest([]byte("x")), Release: Version{"1.0.0", 1}}}); err != nil {
				t.Fatal(err)
			}
			n := len(e.docker.ran("compose"))
			var err error
			if c.file == "" {
				h := d.Handler()
				if code, said := inputCall(h, fmt.Sprintf(`{"identity":"","confirm":{"version":"1.0.0","revision":1},"unrecorded":%v}`, c.unrecorded), c.body); code != http.StatusAccepted {
					err = errors.New(said)
				} else if j := waitJob(t, h); j.State != "done" {
					err = errors.New(j.Error)
				}
			} else {
				file := filepath.Join(t.TempDir(), c.file)
				if err := os.WriteFile(file, c.body, 0o600); err != nil {
					t.Fatal(err)
				}
				args := []string{"restore", "--input", file, "--yes"}
				if c.unrecorded {
					args = append(args, "--unrecorded")
				}
				_, err = ctl(e, served(t, d), args...)
			}
			if c.want == "" {
				if err != nil || e.docker.restored == "" {
					t.Fatalf("%v, loaded %q", err, e.docker.restored)
				}
				return
			}
			if r, ok := ExitRefusal(err); !ok || !strings.Contains(r.Reason, c.want) || e.docker.restored != "" || len(composeCalls(e, n)) != 0 || fileExists(filepath.Join(e.dir, restoreInput)) {
				t.Errorf("%v (refused %v), loaded %q", err, ok, e.docker.restored)
			}
		})
	}
	_, d, _, _ := localVM(t)
	for _, bad := range []string{"../" + name, "/etc/passwd", "mine", name + "/x", name + ".partial"} {
		if code, said := inputCall(d.Handler(), fmt.Sprintf(`{"identity":"","confirm":{"version":"1.0.0","revision":1},"unrecorded":true,"name":%q}`, bad), good); code != http.StatusBadRequest || !strings.Contains(said, "no name of a dump") {
			t.Errorf("%s: %d %s", bad, code, said)
		}
	}
}

// inputCall posts a restore of what body holds, its request the JSON line.
func inputCall(h http.Handler, line string, body []byte) (int, string) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/restore/input", io.MultiReader(strings.NewReader(line+"\n"), bytes.NewReader(body))))
	return w.Code, w.Body.String()
}
