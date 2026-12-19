package install

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
)

// setBackupKey gives d's install the backup key key, "" removing it.
func setBackupKey(t *testing.T, d *Hostd, key string) {
	t.Helper()
	path := filepath.Join(d.O.Dir, envName)
	env, err := ReadEnvFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if key == "" {
		env.Delete(BackupKeyVar)
	} else {
		env.Set(BackupKeyVar, key)
	}
	if err := env.WriteFile(path); err != nil {
		t.Fatal(err)
	}
}

// encryptedTo is plain encrypted to r.
func encryptedTo(t *testing.T, r age.Recipient, plain []byte) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := age.Encrypt(&b, r)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(plain)
	w.Close()
	return b.Bytes()
}

// opened is raw decrypted by id.
func opened(t *testing.T, id age.Identity, raw []byte) []byte {
	t.Helper()
	r, err := age.Decrypt(bytes.NewReader(raw), id)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// A machine made again holds the backup key of the one it replaces and none of its records: the
// seal proves the old one's backups to it, whatever keys they are encrypted to now, and a changed
// object, one the backup never had, or another backup's seal is refused whatever is asked.
func TestASealProvesABackupToAMachineMadeAgain(t *testing.T) {
	t.Parallel()
	e, d, f, key, obj := restoreVM(t)
	h := d.Handler()
	const at = "store:backups/notes/"
	archive, seal := volumeObject(obj, "uploads"), sealObject(obj)
	if err := os.Remove(BackupDigestsFile(d.O.Dir)); err != nil {
		t.Fatal(err)
	}
	restore := func(id *age.X25519Identity, unrecorded bool) (JobStatus, bool, []string) {
		t.Helper()
		n := len(e.docker.ran("compose"))
		call(t, h, "POST", "/v1/restore", RestoreRequest{Object: obj, Identity: id.String(), Confirm: &Version{"1.0.0", 1}, Unrecorded: unrecorded}, nil)
		return waitJob(t, h), swapped(e, n), composeCalls(e, n)
	}
	good := maps.Clone(f.objects)
	env, err := ReadEnvFile(filepath.Join(d.O.Dir, envName))
	if err != nil {
		t.Fatal(err)
	}
	mine := get(env, BackupKeyVar)
	objects, ok := openSeal([]byte(mine), opened(t, key, good[at+seal]))
	if !ok || len(objects) != 2 {
		t.Fatalf("sealed %v %v", ok, objects)
	}

	if j, done, _ := restore(key, false); j.State != "done" || !done || !strings.Contains(strings.Join(j.Log, "\n"), obj+" is proven by its seal") {
		t.Errorf("%+v", j)
	}
	// Encrypted again for another key, as a tool taking the backup over does.
	other, _ := age.GenerateX25519Identity()
	for n, raw := range good {
		f.objects[n] = encryptedTo(t, other.Recipient(), opened(t, key, raw))
	}
	if j, done, _ := restore(other, false); j.State != "done" || !done {
		t.Errorf("encrypted again: %+v", j)
	}

	for _, c := range []struct {
		name, want string
		change     func()
		id         *age.X25519Identity
		vouched    bool // --unrecorded loads it
		untouched  bool // refused before anything stops
	}{
		{"the dump changed", "is not the object this install's backup uploaded", func() { f.objects[at+obj] = encryptedTo(t, key.Recipient(), []byte("PGDMP planted")) }, key, false, false},
		{"an archive changed", "is not the object this install's backup uploaded", func() { f.objects[at+archive] = encryptedTo(t, key.Recipient(), []byte("planted")) }, key, false, false},
		{"another backup's seal", "is no part of the backup", func() {
			raw, _ := sealBackup([]byte(mine), map[string]string{"notes-full-20260101T000000Z-1.0.0-r1.pgdump.age": objects[obj]})
			f.objects[at+seal] = encryptedTo(t, key.Recipient(), raw)
		}, key, false, true},
		{"an archive the seal lacks", volumeObject(obj, "uploads") + " is no part of the backup", func() {
			raw, _ := sealBackup([]byte(mine), map[string]string{obj: objects[obj]})
			f.objects[at+seal] = encryptedTo(t, key.Recipient(), raw)
		}, key, false, true},
		{"another install's key", "was not made under this install's backup key", func() { setBackupKey(t, d, strings.Repeat("0", 64)) }, key, true, true},
		{"no key", "this install has no backup key", func() { setBackupKey(t, d, "") }, key, true, true},
		{"no seal", "the backup has no seal", func() { delete(f.objects, at+seal) }, key, true, true},
		{"a seal cut short", "does not decrypt whole", func() { f.objects[at+seal] = good[at+seal][:len(good[at+seal])-20] }, key, true, true},
		{"no age file", "does not open", func() { f.objects[at+seal] = []byte("{}") }, key, true, true},
		{"another identity", "is the identity one of the backup's recipients?", func() {}, other, false, true},
		{"a seal for another key", "is the identity one of the backup's recipients?", func() {
			f.objects[at+seal] = encryptedTo(t, other.Recipient(), opened(t, key, good[at+seal]))
		}, key, true, true},
		{"too long", "was not made under this install's backup key", func() { f.objects[at+seal] = make([]byte, maxSeal+1) }, key, true, true},
	} {
		f.objects = maps.Clone(good)
		setBackupKey(t, d, mine)
		c.change()
		j, done, calls := restore(c.id, false)
		if j.State != "failed" || !strings.Contains(j.Error, c.want) || done || c.untouched && (len(calls) != 0 || !strings.Contains(j.Error, "nothing restored")) {
			t.Errorf("%s: ran %v, %+v", c.name, calls, j)
		}
		if j, done, _ := restore(c.id, true); done != c.vouched {
			t.Errorf("%s, --unrecorded: %+v", c.name, j)
		}
	}
	// A seal the destination lists and does not give: a failure, which --unrecorded goes past.
	f.objects = maps.Clone(good)
	setBackupKey(t, d, mine)
	e.docker.runner = func(c Cmd) ([]byte, error) {
		if slices.Contains(c.Args, "cat") && strings.HasSuffix(c.Args[len(c.Args)-1], sealSuffix) {
			return nil, errors.New("403 Forbidden")
		}
		return f.run(c)
	}
	if j, done, calls := restore(key, false); done || len(calls) != 0 || !strings.Contains(j.Error, "does not read: ") || !strings.Contains(j.Error, "--unrecorded") {
		t.Errorf("unreadable: %+v", j)
	}
	if j, done, _ := restore(key, true); !done || j.State != "done" {
		t.Errorf("unreadable, --unrecorded: %+v", j)
	}
	e.docker.runner = f.run
	// Positive control: as it was.
	f.objects = good
	if j, done, _ := restore(key, false); j.State != "done" || !done {
		t.Errorf("%+v", j)
	}
}

// A seal is believed only whole, made by this algorithm, under this key, for this purpose.
func TestASealIsBelievedUnderItsKeyAlone(t *testing.T) {
	t.Parallel()
	key, objects := []byte(strings.Repeat("k", minBackupKey)), map[string]string{"a.pgdump.age": "00"}
	raw, err := sealBackup(key, objects)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := openSeal(key, raw); !ok || !maps.Equal(got, objects) {
		t.Fatalf("%v %v", got, ok)
	}
	with := func(change func(*backupSeal)) []byte {
		var s backupSeal
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatal(err)
		}
		change(&s)
		out, _ := json.Marshal(s)
		return out
	}
	payload := func(p string) []byte {
		return with(func(s *backupSeal) { s.Payload, s.MAC = []byte(p), macOf(key, []byte(p)) })
	}
	for name, c := range map[string]struct{ key, raw []byte }{
		"another key":       {[]byte(strings.Repeat("x", minBackupKey)), raw},
		"a key too short":   {key[1:], func() []byte { r, _ := sealBackup(key[1:], objects); return r }()},
		"an empty key":      {nil, func() []byte { r, _ := sealBackup(nil, objects); return r }()},
		"a changed payload": {key, with(func(s *backupSeal) { s.Payload = []byte(`{"objects":{"a.pgdump.age":"01"}}`) })},
		"another algorithm": {key, with(func(s *backupSeal) { s.Algorithm = "none" })},
		"no context": {key, with(func(s *backupSeal) {
			m := hmac.New(sha512.New384, key)
			m.Write(s.Payload)
			s.MAC = m.Sum(nil)
		})},
		"a MAC cut short":      {key, with(func(s *backupSeal) { s.MAC = s.MAC[:16] })},
		"no object":            {key, payload(`{"objects":{}}`)},
		"an unknown field":     {key, payload(`{"objects":{"a":"00"},"x":1}`)},
		"something after":      {key, append(slices.Clone(raw), "{}"...)},
		"no seal":              {key, []byte("PGDMP")},
		"its unknown envelope": {key, bytes.Replace(raw, []byte(`{"algorithm"`), []byte(`{"x":1,"algorithm"`), 1)},
	} {
		if got, ok := openSeal(c.key, c.raw); ok {
			t.Errorf("%s: believed %v", name, got)
		}
	}
}

// rcatFails is a destination refusing the upload of one object.
func rcatFails(f *fakeRclone, suffix string) func(Cmd) ([]byte, error) {
	return func(c Cmd) ([]byte, error) {
		if slices.Contains(c.Args, "rcat") && strings.HasSuffix(c.Args[len(c.Args)-1], suffix) {
			io.Copy(io.Discard, c.Stdin)
			return nil, errors.New("quota exceeded")
		}
		return f.run(c)
	}
}

// A backup whose seal is not stored is no backup: nothing of it is left, nor recorded. One taken
// without a key says it has no seal.
func TestABackupIsStoredWithItsSealOrNotAtAll(t *testing.T) {
	t.Parallel()
	e, d, f, key := backupVM(t)
	configure(t, d, validConfig(key))
	h := d.Handler()
	e.docker.runner = rcatFails(f, sealSuffix)
	call(t, h, "POST", "/v1/backup", BackupRequest{}, nil)
	if j := waitJob(t, h); j.State != "failed" || !strings.Contains(j.Error, "the backup's seal: ") || len(f.objects) != 0 {
		t.Errorf("%+v, left %v", j, slices.Collect(maps.Keys(f.objects)))
	}
	// The dump, which lists a backup, goes before the archive it needs.
	var gone []string
	for _, c := range f.calls() {
		if c[0] == "deletefile" {
			gone = append(gone, c[1][strings.LastIndex(c[1], "-r1.")+4:])
		}
	}
	if want := []string{"seal.age", "pgdump.age", "uploads.tar.age"}; !slices.Equal(gone, want) {
		t.Errorf("deleted %v, not %v", gone, want)
	}
	if rec, err := readDigests(d.O.Dir); err != nil || len(rec) != 0 {
		t.Errorf("recorded %v %v", rec, err)
	}
	e.docker.runner = f.run
	setBackupKey(t, d, "")
	call(t, h, "POST", "/v1/backup", BackupRequest{}, nil)
	if j := waitJob(t, h); j.State != "done" || !strings.Contains(strings.Join(j.Log, "\n"), "holds no "+BackupKeyVar+": the backup has no seal") || len(f.objects) != 2 {
		t.Errorf("%+v", j)
	}
}

// A failed backup whose dump cannot be deleted keeps the archives it needs: what is listed is whole.
func TestAFailedBackupsDumpLeftKeepsItsArchives(t *testing.T) {
	t.Parallel()
	for _, failed := range []string{sealSuffix, dumpSuffix} {
		e, d, f, key := backupVM(t)
		configure(t, d, validConfig(key))
		h := d.Handler()
		e.docker.runner = func(c Cmd) ([]byte, error) {
			last := c.Args[len(c.Args)-1]
			if slices.Contains(c.Args, "deletefile") && strings.HasSuffix(last, dumpSuffix) {
				return nil, errors.New("unreachable")
			}
			out, err := f.run(c)
			if slices.Contains(c.Args, "rcat") && strings.HasSuffix(last, failed) {
				return nil, errors.New("quota exceeded") // stored all the same
			}
			return out, err
		}
		call(t, h, "POST", "/v1/backup", BackupRequest{}, nil)
		j := waitJob(t, h)
		left := strings.Join(slices.Collect(maps.Keys(f.objects)), " ")
		if j.State != "failed" || len(f.objects) != 2 || !strings.Contains(left, dumpSuffix) || !strings.Contains(left, archiveSuffix) {
			t.Errorf("%s: left %s, %+v", failed, left, j)
		}
	}
}

// A cleanup whose time is over starts no other deletion: the daemon's stop waits for one deadline,
// however many objects were sent.
func TestACleanupPastItsTimeDeletesNothingMore(t *testing.T) {
	t.Parallel()
	e, d, f, _ := backupVM(t)
	ctx, cancel := context.WithCancel(t.Context())
	var log []string
	logf := func(format string, a ...any) { log = append(log, fmt.Sprintf(format, a...)) }
	f.objects["store:x"] = []byte("x")
	clean, stop := cleanupContext(ctx)
	defer stop()
	cancel() // the run's own end is not the cleanup's
	d.discard(clean, e.installer(vm), t.TempDir(), "store:y", logf)
	if n := len(f.calls()); n != 0 || len(log) != 1 { // the runner's config is not there: tried, said
		t.Fatalf("%d calls, %v", n, log)
	}
	stop()
	ran := len(e.docker.calls)
	d.discard(clean, e.installer(vm), t.TempDir(), "store:x", logf)
	if len(e.docker.calls) != ran || len(log) != 2 || !strings.Contains(log[1], "store:x may be left incomplete") {
		t.Errorf("ran %d more, %v", len(e.docker.calls)-ran, log)
	}
}

// A seal whose dump is gone goes with it, once too old to be a backup's still running; another
// profile's and a live backup's stay.
func TestASealIsPrunedWithItsBackup(t *testing.T) {
	t.Parallel()
	_, d, f, key := backupVM(t)
	configure(t, d, validConfig(key))
	const at = "store:backups/notes/"
	gone, young, live, others := at+"notes-full-20260101T000000Z-1.0.0-r1.seal.age", at+"notes-full-20260102T000000Z-1.0.0-r1.seal.age",
		at+"notes-full-20260103T000000Z-1.0.0-r1.seal.age", at+"notes-data-20260101T000000Z-1.0.0-r1.seal.age"
	for _, o := range []string{gone, young, live, others, strings.TrimSuffix(live, ".seal.age") + ".pgdump.age"} {
		f.objects[o] = []byte("x")
	}
	f.modTimes = map[string]time.Time{young: time.Now()}
	h := d.Handler()
	call(t, h, "POST", "/v1/backup", BackupRequest{}, nil)
	if j := waitJob(t, h); j.State != "done" {
		t.Fatalf("%+v", j)
	}
	if f.objects[gone] != nil || f.objects[young] == nil || f.objects[live] == nil || f.objects[others] == nil {
		t.Errorf("left %v", slices.Sorted(maps.Keys(f.objects)))
	}
	// Never listed as a backup.
	raw := call2(t, h, "GET", "/v1/backup/list")
	if strings.Contains(raw, ".seal.age") || !strings.Contains(raw, ".pgdump.age") {
		t.Errorf("listed %s", raw)
	}
}

// The backup key is generated by an install and by the upgrade of one made before it, kept by the
// next; a release that runs no backups, and Kubernetes, have none.
func TestTheBackupKeyIsGenerated(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	if k := get(e.readEnv(), BackupKeyVar); len(k) != 64 {
		t.Fatalf("%q", k)
	}
	was := e.readEnv()
	was.Delete(BackupKeyVar)
	if err := was.WriteFile(filepath.Join(e.dir, envName)); err != nil {
		t.Fatal(err)
	}
	var key string
	for _, v := range []string{"2.0.0", "3.0.0"} {
		e.r, e.self = bundledInstaller(t, v, 1, nil)
		if err := e.installer(vm).Upgrade(t.Context()); err != nil {
			t.Fatalf("%v\n%s", err, e.log)
		}
		k := get(e.readEnv(), BackupKeyVar)
		if len(k) != 64 || key != "" && k != key {
			t.Errorf("%s: %q after %q", v, k, key)
		}
		key = k
	}
	in := e.installer(vm)
	in.kube = true
	if got := in.backupSecret(); got != nil {
		t.Errorf("on Kubernetes: %v", got)
	}
	in.kube = false
	in.R.Spec.Backup = nil
	if got := in.backupSecret(); got != nil {
		t.Errorf("without backups: %v", got)
	}
}
