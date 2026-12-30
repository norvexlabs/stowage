package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/spf13/cobra"
)

const (
	oldBackup  = "notes-full-20261010T030000Z-1.0.0-r1"
	newBackup  = "notes-full-20261011T030000Z-1.0.0-r1"
	goneBackup = "notes-diag-20261009T030000Z-1.0.0-r1" // of a profile the release does not declare
	remoteDest = "store:backups/notes"
)

// removable is a VM install whose backups are seeded in the settings' destination, or on the host
// (local), each recorded: names of objects, an object's content being its name.
type removable struct {
	d     *Hostd
	f     *fakeRclone
	local bool
}

func removableVM(t *testing.T, local bool, objs ...string) *removable {
	t.Helper()
	_, d, f, key := backupVM(t)
	req := validConfig(key)
	if local {
		req = BackupConfigRequest{KeepLocal: ptr(3), Recipients: req.Recipients}
	}
	configure(t, d, req)
	r := &removable{d, f, local}
	for _, o := range objs {
		r.put(t, o)
		r.record(t, o)
	}
	return r
}

func (r *removable) dir() string { return LocalBackupsDir(r.d.O.Dir) }

func (r *removable) where() string {
	if r.local {
		return r.dir()
	}
	return remoteDest
}

func (r *removable) put(t *testing.T, o string) {
	t.Helper()
	if !r.local {
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		r.f.objects[remoteDest+"/"+o] = []byte(o)
		return
	}
	if err := os.MkdirAll(r.dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir(), o), []byte(o), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *removable) record(t *testing.T, o string) {
	t.Helper()
	key := localPrefix + o
	if !r.local {
		key = remoteDest + "/" + o
	}
	if err := r.d.recordDigests(map[string]string{key: "00"}, time.Now()); err != nil {
		t.Fatal(err)
	}
}

// held is what the store holds, sorted.
func (r *removable) held(t *testing.T) []string {
	t.Helper()
	var out []string
	if !r.local {
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		for k := range r.f.objects {
			out = append(out, strings.TrimPrefix(k, remoteDest+"/"))
		}
		slices.Sort(out)
		return out
	}
	des, err := os.ReadDir(r.dir())
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range des {
		if !strings.HasPrefix(de.Name(), ".") {
			out = append(out, de.Name())
		}
	}
	return out
}

// recorded is the objects recorded, sorted.
func (r *removable) recorded(t *testing.T) []string {
	t.Helper()
	rec, err := readDigests(r.d.O.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for k := range rec {
		out = append(out, strings.TrimPrefix(strings.TrimPrefix(k, localPrefix), remoteDest+"/"))
	}
	slices.Sort(out)
	return out
}

func (r *removable) deleted() []string {
	var out []string
	for _, c := range r.f.calls() {
		if c[0] == "deletefile" {
			out = append(out, strings.TrimPrefix(c[len(c)-1], remoteDest+"/"))
		}
	}
	return out
}

type refusedBody struct {
	Error, Fix string
	Refused    bool
}

// cli runs `backup remove` with the terminal p (nil: none).
func (r *removable) cli(p Prompter, args ...string) (stdout, stderr string, err error) {
	var out, errb bytes.Buffer
	c := &hostClient{ctl: "notes-stow", out: &out, unit: time.Millisecond, http: &http.Client{Transport: handlerTransport{r.d.Handler()}}}
	cmd := backupCommand(c, "notes", &out, &errb, func(bool) Prompter { return p })
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetOut(io.Discard)
	cmd.SetArgs(append([]string{"remove"}, args...))
	err = cmd.ExecuteContext(context.Background())
	return out.String(), errb.String(), err
}

func parts(base string) []string {
	return []string{base + ".pgdump.age", base + ".data.tar.age", base + ".seal.age"}
}

// A backup goes with its archives, its seal and its records, its dump first, from the destination
// or the host, and nothing of another backup does.
func TestBackupRemoveTakesOneBackupWhole(t *testing.T) {
	t.Parallel()
	for _, local := range []bool{false, true} {
		r := removableVM(t, local, slices.Concat(parts(oldBackup), parts(newBackup), parts(goneBackup))...)
		for _, base := range []string{oldBackup, goneBackup} {
			obj := base + ".pgdump.age"
			// The dry run names what goes and takes nothing.
			before, rec := r.held(t), r.recorded(t)
			out, _, err := r.cli(nil, obj, "--dry-run")
			want := "backup     " + obj + "\nfrom       " + r.where() + "\n"
			if err != nil || !strings.HasPrefix(out, want) || !strings.HasSuffix(out, "dry run: nothing removed\n") || strings.Contains(out, "warning: ") != local {
				t.Fatalf("local %v: %v\n%s", local, err, out)
			}
			for _, o := range parts(base) {
				if !strings.Contains(out, "\n"+o+"  ") {
					t.Errorf("local %v: %s is not named:\n%s", local, o, out)
				}
			}
			if !slices.Equal(r.held(t), before) || !slices.Equal(r.recorded(t), rec) {
				t.Fatalf("local %v: the dry run removed something", local)
			}
			out, log, err := r.cli(nil, obj, "--yes", "--json")
			var p BackupRemoval
			if err != nil {
				t.Fatalf("local %v: %v\n%s", local, err, log)
			}
			if err := json.Unmarshal([]byte(out), &p); err != nil {
				t.Fatal(err)
			}
			if !p.Removed || p.Local != local || p.Where != r.where() || !p.Recorded || p.Last || len(p.Objects) != 3 || p.Objects[0].Name != obj || p.Bytes != int64(len(strings.Join(parts(base), ""))) {
				t.Errorf("local %v: %+v", local, p)
			}
			if i, j := strings.Index(log, "removed: "+r.shown(obj)), strings.Index(log, "removed: "+r.shown(base+".data")); i < 0 || j < i {
				t.Errorf("local %v: the dump first:\n%s", local, log)
			}
		}
		want := parts(newBackup)
		slices.Sort(want)
		if got := r.held(t); !slices.Equal(got, want) {
			t.Errorf("local %v: held %q", local, got)
		}
		if got := r.recorded(t); !slices.Equal(got, want) {
			t.Errorf("local %v: recorded %q", local, got)
		}
		if _, _, err := r.cli(nil, oldBackup+".pgdump.age", "--yes"); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "is not in "+r.where()) && !strings.Contains(err.Error(), "or in "+r.where()) {
			t.Errorf("local %v: again: %v", local, err)
		}
	}
}

// shown is how messages name obj.
func (r *removable) shown(obj string) string {
	if r.local {
		return filepath.Join(r.dir(), obj)
	}
	return remoteDest + "/" + obj
}

// A backup is the last unless another left is one this install restores as surely: recorded by it,
// of the release it runs, keeping every row. A seal alone (another install's, in a shared
// destination, has one), another release's or a lean one is not.
func TestBackupRemoveOfTheLastThatRestores(t *testing.T) {
	t.Parallel()
	const (
		full     = "notes-full-20261010T030000Z-1.0.0-r1"
		full2    = "notes-full-20261011T030000Z-1.0.0-r1"
		older    = "notes-full-20261001T030000Z-0.9.0-r1"
		older2   = "notes-full-20261002T030000Z-0.9.0-r1"
		revision = "notes-full-20261012T030000Z-1.0.0-r2"
		lean     = "notes-lean-20261012T030000Z-1.0.0-r1"
		lean2    = "notes-lean-20261013T030000Z-1.0.0-r1"
	)
	for name, c := range map[string]struct {
		others   []string // each recorded, but one marked: "?" with nothing, "+" with its seal alone
		obj      string
		unproven bool // obj has neither record nor seal
		last     bool // it is refused without --last
	}{
		"another that restores":            {others: []string{full2}, obj: full},
		"a lean one left":                  {others: []string{lean}, obj: full, last: true},
		"another release's left":           {others: []string{older}, obj: full, last: true},
		"another revision's left":          {others: []string{revision}, obj: full, last: true},
		"one nothing proves left":          {others: []string{"?" + full2}, obj: full, last: true},
		"one with its seal alone left":     {others: []string{"+" + full2}, obj: full, last: true},
		"unproven, another release's left": {others: []string{older}, obj: full, unproven: true, last: true},
		"unproven, one that restores left": {others: []string{full2}, obj: full, unproven: true},
		"another release's, one restores":  {others: []string{full}, obj: older},
		"another release's, another's":     {others: []string{older2}, obj: older, last: true},
		"a lean one, the full left":        {others: []string{full}, obj: lean},
		"a lean one, a lean left":          {others: []string{lean2}, obj: lean, last: true},
		"a lean one alone":                 {obj: lean, last: true},
		"a dropped profile's, a lean left": {others: []string{lean}, obj: goneBackup, last: true},
		"a dropped profile's, a full left": {others: []string{full}, obj: goneBackup},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, local := range []bool{false, true} {
				r := removableVM(t, local)
				r.d.R.Spec.Backup = &spec.Provider{Name: "pg-age-rclone", Config: map[string]any{"volumes": []any{"uploads"}, "default_profile": "full",
					"profiles": map[string]any{"full": "all", "lean": []any{"notes"}}}}
				for _, o := range c.others {
					base := strings.TrimLeft(o, "?+")
					r.put(t, base+".pgdump.age")
					switch o[0] {
					case '?':
					case '+':
						r.put(t, base+".seal.age")
					default:
						r.record(t, base+".pgdump.age")
					}
				}
				obj := c.obj + ".pgdump.age"
				r.put(t, obj)
				if !c.unproven {
					r.record(t, obj)
				}
				_, _, err := r.cli(nil, obj, "--yes")
				if !c.last {
					if err != nil || slices.Contains(r.held(t), obj) {
						t.Errorf("local %v: %v: held %q", local, err, r.held(t))
					}
					continue
				}
				if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "no other this install recorded restores onto notes 1.0.0") || !slices.Contains(r.held(t), obj) {
					t.Errorf("local %v: %v: held %q", local, err, r.held(t))
				}
				if _, _, err = r.cli(nil, obj, "--yes", "--last"); err != nil || slices.Contains(r.held(t), obj) {
					t.Errorf("local %v: --last: %v: held %q", local, err, r.held(t))
				}
			}
		})
	}
}

// A backup taken to be streamed out keeps its digests while it is there; one kept on the host says
// what its exported copy loses.
func TestBackupRemoveKeepsTheDigestsOfAStreamedBackup(t *testing.T) {
	t.Parallel()
	obj := oldBackup + ".pgdump.age"
	r := removableVM(t, true)
	r.record(t, obj)
	streamed := outputOf(r.d.O.Dir, obj)
	if err := os.MkdirAll(streamed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(streamed, obj), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := r.cli(nil, obj, "--yes")
	var ref Refused
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), "was taken to be streamed out") || !strings.Contains(ref.Fix, "backup run --output") || len(r.recorded(t)) != 1 || !fileExists(filepath.Join(streamed, obj)) {
		t.Errorf("%v (fix %q), recorded %q", err, ref.Fix, r.recorded(t))
	}
	if err := os.RemoveAll(streamed); err != nil {
		t.Fatal(err)
	}
	const warning = "warning: a copy of it exported restores from then on by its seal alone, or with --unrecorded"
	if out, _, err := r.cli(nil, obj, "--yes"); err != nil || len(r.recorded(t)) != 0 || !strings.Contains(out, warning) {
		t.Errorf("%v, recorded %q\n%s", err, r.recorded(t), out)
	}
	r.put(t, obj)
	r.record(t, obj)
	if out, _, err := r.cli(nil, obj, "--dry-run", "--last"); err != nil || !strings.Contains(out, warning) {
		t.Errorf("kept: %v\n%s", err, out)
	}
}

// A removal cut anywhere leaves nothing listed as a backup, and the same command finishes it; a
// dump that cannot be deleted keeps everything beside it.
func TestBackupRemoveCutIsFinishedByTheSameCommand(t *testing.T) {
	t.Parallel()
	obj := oldBackup + ".pgdump.age"
	all := slices.Concat(parts(oldBackup), parts(newBackup))
	r := removableVM(t, false, all...)
	fails := func(o ...string) {
		r.f.mu.Lock()
		defer r.f.mu.Unlock()
		r.f.delFails = map[string]bool{}
		for _, o := range o {
			r.f.delFails[remoteDest+"/"+o] = true
		}
	}
	fails(obj)
	_, _, err := r.cli(nil, obj, "--yes")
	if err == nil || errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "nothing else was removed: access denied") || len(r.held(t)) != 6 || len(r.recorded(t)) != 6 {
		t.Fatalf("the dump stays: %v, held %q", err, r.held(t))
	}
	// The archive stays, the seal after it goes, the records stay.
	fails(oldBackup + ".data.tar.age")
	_, _, err = r.cli(nil, obj, "--yes")
	if err == nil || !strings.Contains(err.Error(), "is no backup any more, but 1 of its objects could not be deleted") || !strings.Contains(err.Error(), "`notes-stow backup remove "+obj+"` again") {
		t.Fatalf("the archive stays: %v", err)
	}
	want := slices.Sorted(slices.Values(append(parts(newBackup), oldBackup+".data.tar.age")))
	if got := r.held(t); !slices.Equal(got, want) || len(r.recorded(t)) != 6 {
		t.Fatalf("held %q, recorded %q", got, r.recorded(t))
	}
	var list []BackupObject
	if call(t, r.d.Handler(), "GET", "/v1/backup/list", nil, &list); len(list) != 1 || list[0].Name != newBackup+".pgdump.age" {
		t.Errorf("listed: %+v", list)
	}
	fails()
	out, _, err := r.cli(nil, obj, "--yes")
	if err != nil || !strings.Contains(out, "left       no backup any more") || strings.Contains(out, "warning") {
		t.Fatalf("again: %v\n%s", err, out)
	}
	if got := r.recorded(t); len(r.held(t)) != 3 || len(got) != 3 {
		t.Errorf("held %q, recorded %q", r.held(t), got)
	}
	// Cut before the records: they are what the same command finds.
	r.record(t, obj)
	if out, _, err = r.cli(nil, obj, "--yes"); err != nil || !strings.Contains(out, "left       its recorded digests alone\n") || len(r.recorded(t)) != 3 {
		t.Errorf("the records alone: %v\n%s%q", err, out, r.recorded(t))
	}
}

// What is refused, each before anything goes.
func TestBackupRemoveRefusals(t *testing.T) {
	t.Parallel()
	obj := newBackup + ".pgdump.age"
	other := oldBackup + ".pgdump.age"
	for name, c := range map[string]struct {
		local bool
		objs  []string
		edit  func(*testing.T, *removable)
		args  []string
		want  string
		fix   string
	}{
		"no backup's name":       {objs: parts(newBackup), args: []string{newBackup + ".data.tar.age", "--yes"}, want: "is not a backup of notes"},
		"another project's":      {objs: parts(newBackup), args: []string{"other-full-20261010T030000Z-1.0.0-r1.pgdump.age", "--yes"}, want: "is not a backup of notes"},
		"a path":                 {objs: parts(newBackup), args: []string{"notes-full-20261010T030000Z-../x-r1.pgdump.age", "--yes"}, want: "is not a backup of notes"},
		"none of that name":      {objs: parts(newBackup), args: []string{other, "--yes"}, want: " or in " + remoteDest},
		"none on the host":       {local: true, objs: parts(newBackup), args: []string{other, "--yes"}, want: "is not in "},
		"no terminal":            {objs: []string{obj, other}, args: []string{obj}, want: "no terminal to confirm on", fix: "give --yes, which removes without asking"},
		"the last":               {objs: parts(newBackup), args: []string{obj, "--yes"}, want: "no other this install recorded restores onto notes 1.0.0 (revision 1) (one taken from it, of a profile keeping every row) on the host or in the destination", fix: "give --last, which removes the last backup too"},
		"the last, dry run":      {objs: parts(newBackup), args: []string{obj, "--dry-run"}, want: "(--last removes it all the same)", fix: "give --last, which removes the last backup too"},
		"the last on the host":   {local: true, objs: parts(newBackup), args: []string{obj, "--yes"}, want: "no other this install recorded restores", fix: "give --last, which removes the last backup too"},
		"the last but a dropped": {objs: []string{obj, goneBackup + ".pgdump.age"}, args: []string{obj, "--yes"}, want: "may be the last backup", fix: "give --last, which removes the last backup too"},
		// A manifest is no backup of a release taking dumps: it restores none of them.
		"the last but a manifest": {objs: []string{obj, oldBackup + ".manifest.age"}, args: []string{obj, "--yes"}, want: "may be the last backup", fix: "give --last, which removes the last backup too"},
		"an export streaming": {local: true, objs: []string{obj, other}, args: []string{obj, "--yes"}, want: "is streaming out", fix: "wait for the export to end, then run it again", edit: func(t *testing.T, r *removable) {
			unlock, err := flockWait(context.Background(), exportLock(r.dir()), false)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
		}},
		"a job running": {objs: []string{obj, other}, args: []string{obj, "--yes"}, want: "a job (restore) is running", fix: "wait for the job to end, then run again", edit: func(t *testing.T, r *removable) {
			if _, err := r.d.startJob("restore", "x", nil); err != nil {
				t.Fatal(err)
			}
		}},
		"another install's running": {objs: []string{other}, args: []string{obj, "--yes"}, want: "another install's backup may be running", fix: "run it again after ", edit: func(t *testing.T, r *removable) {
			r.put(t, newBackup+".data.tar.age")
			r.f.mu.Lock()
			defer r.f.mu.Unlock()
			r.f.modTimes = map[string]time.Time{remoteDest + "/" + newBackup + ".data.tar.age": time.Now()}
		}},
		"records that do not read": {objs: []string{obj, other}, args: []string{obj, "--yes"}, want: "is not the backups' digests", edit: func(t *testing.T, r *removable) {
			if err := os.WriteFile(BackupDigestsFile(r.d.O.Dir), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := removableVM(t, c.local, c.objs...)
			if c.edit != nil {
				c.edit(t, r)
			}
			before := r.held(t)
			_, _, err := r.cli(nil, c.args...)
			var ref Refused
			if !errors.As(err, &ref) && name != "records that do not read" || err == nil || !strings.Contains(err.Error(), c.want) || c.fix == "" != (ref.Fix == "") || !strings.HasPrefix(ref.Fix, c.fix) {
				t.Errorf("%v (fix %q)", err, ref.Fix)
			}
			if got := r.held(t); !slices.Equal(got, before) || len(r.deleted()) > 0 {
				t.Errorf("held %q, deleted %q", got, r.deleted())
			}
		})
	}
}

// The last backup goes with --last, said; and one the host keeps when the destination does not
// answer is never taken for one of several.
func TestBackupRemoveOfTheLast(t *testing.T) {
	t.Parallel()
	r := removableVM(t, false, parts(newBackup)...)
	out, _, err := r.cli(nil, newBackup+".pgdump.age", "--yes", "--last")
	if err != nil || len(r.held(t)) != 0 || len(r.recorded(t)) != 0 || !strings.Contains(out, "warning: no other backup of notes that replaces it is known to be left\n") {
		t.Errorf("%v: held %q\n%s", err, r.held(t), out)
	}

	r = removableVM(t, false, oldBackup+".pgdump.age")
	r.f.mu.Lock()
	r.f.listErr = errors.New("connection refused")
	r.f.mu.Unlock()
	kept := &removable{r.d, r.f, true}
	kept.put(t, newBackup+".pgdump.age")
	_, _, err = r.cli(nil, newBackup+".pgdump.age", "--yes")
	if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "the destination's are not known: the destination: connection refused") {
		t.Errorf("%v", err)
	}
	// One in the destination alone cannot be found at all: an error, never "not there".
	if _, _, err = r.cli(nil, oldBackup+".pgdump.age", "--yes", "--last"); err == nil || errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("%v", err)
	}
	// Kept by settings changed since: removed from the host; never recorded: said.
	out, _, err = r.cli(nil, newBackup+".pgdump.age", "--yes", "--last")
	if err != nil || len(kept.held(t)) != 0 || !strings.Contains(out, "warning: this install has no record of taking it") {
		t.Errorf("%v: held %q\n%s", err, kept.held(t), out)
	}
}

// answering answers a confirmation, and keeps what it asked.
type answering struct{ answer, asked string }

func (a *answering) Ask(_ context.Context, f Form) (map[string]string, error) {
	a.asked = f.Questions[0].Title
	return map[string]string{f.Questions[0].Key: a.answer}, nil
}

// The question names what goes; no, or leaving, removes nothing.
func TestBackupRemoveAsks(t *testing.T) {
	t.Parallel()
	obj := oldBackup + ".pgdump.age"
	r := removableVM(t, false, slices.Concat(parts(oldBackup), parts(newBackup))...)
	no := &answering{"no", ""}
	if _, _, err := r.cli(no, obj); !errors.Is(err, ErrAborted) || len(r.deleted()) != 0 {
		t.Errorf("no: %v, deleted %q", err, r.deleted())
	}
	yes := &answering{"yes", ""}
	out, _, err := r.cli(yes, obj)
	if err != nil || !strings.HasSuffix(out, obj+" is removed from "+remoteDest+"\n") || !slices.Equal(r.deleted(), parts(oldBackup)) {
		t.Errorf("yes: %v, deleted %q\n%s", err, r.deleted(), out)
	}
	if want := "Delete the backup " + obj + ", taken 2026-10-10 03:00 UTC, from " + remoteDest + " (3 objects, 141 bytes) for good?"; yes.asked != want {
		t.Errorf("asked %q, want %q", yes.asked, want)
	}
}

// The API removes what was confirmed and nothing else, for the operator alone.
func TestBackupRemoveAPIConfirms(t *testing.T) {
	t.Parallel()
	obj := oldBackup + ".pgdump.age"
	e, d, f, key := backupVM(t)
	configure(t, d, validConfig(key))
	r := &removable{d, f, false}
	for _, o := range slices.Concat(parts(oldBackup), parts(newBackup)) {
		r.put(t, o)
	}
	r.record(t, newBackup+".pgdump.age")
	for name, c := range map[string]struct {
		req  BackupRemoveRequest
		code int
		want string
	}{
		"nothing confirmed": {BackupRemoveRequest{Object: obj}, 400, "confirm what GET /v1/backup/remove"},
		"another place":     {BackupRemoveRequest{Object: obj, Where: "store:old", Objects: parts(oldBackup)}, 409, "not from store:old, which was confirmed"},
		"an object more":    {BackupRemoveRequest{Object: obj, Where: remoteDest, Objects: parts(oldBackup)[:2]}, 409, "seal.age in " + remoteDest + ", which was not confirmed"},
	} {
		var b refusedBody
		if code := call(t, d.Handler(), "POST", "/v1/backup/remove", c.req, &b); code != c.code || !b.Refused || !strings.Contains(b.Error, c.want) {
			t.Errorf("%s: %d %+v", name, code, b)
		}
	}
	// A busy daemon says so first: what a running job leaves half done is not judged.
	j, err := d.startJob("backup", "x", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{{"GET", "/v1/backup/remove?object=" + goneBackup + ".pgdump.age", nil}, {"POST", "/v1/backup/remove", BackupRemoveRequest{Object: goneBackup + ".pgdump.age", Where: remoteDest}}} {
		var b refusedBody
		if code := call(t, d.Handler(), c.method, c.path, c.body, &b); code != 409 || !strings.Contains(b.Error, "a job (backup) is running") {
			t.Errorf("%s: %d %+v", c.method, code, b)
		}
	}
	d.finish(j, nil)
	app := asApp(t, e)
	if code := call(t, app, "GET", "/v1/backup/remove?object="+obj, nil, nil); code != 403 {
		t.Errorf("the app's GET: %d", code)
	}
	if code := call(t, app, "POST", "/v1/backup/remove", BackupRemoveRequest{Object: obj, Where: remoteDest, Objects: parts(oldBackup)}, nil); code != 403 {
		t.Errorf("the app's POST: %d", code)
	}
	if got := r.deleted(); len(got) != 0 {
		t.Fatalf("deleted %q", got)
	}
	// An object gone since is not missed.
	var s JobStarted
	req := BackupRemoveRequest{Object: obj, Where: remoteDest, Objects: append(parts(oldBackup), oldBackup+".more.tar.age")}
	if code := call(t, d.Handler(), "POST", "/v1/backup/remove", req, &s); code != 202 || s.Job != "backup-remove" || s.Target != obj {
		t.Fatalf("%d %+v", code, s)
	}
	if j := waitJob(t, d.Handler()); j.State != "done" || !slices.Equal(r.deleted(), parts(oldBackup)) {
		t.Errorf("%+v, deleted %q", j, r.deleted())
	}
}

// An export starting between the check and the job keeps the backup it streams.
func TestBackupRemoveYieldsToAnExport(t *testing.T) {
	t.Parallel()
	obj := oldBackup + ".pgdump.age"
	r := removableVM(t, true, obj)
	p, err := r.d.planRemoval(context.Background(), obj, true)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := flockWait(context.Background(), exportLock(r.dir()), false)
	if err != nil {
		t.Fatal(err)
	}
	err = r.d.runRemoval(p, t.Logf)
	if err == nil || !strings.Contains(err.Error(), "nothing removed: a backup kept on the host is streaming out") || len(r.held(t)) != 1 {
		t.Errorf("%v: held %q", err, r.held(t))
	}
	unlock()
	if err := r.d.runRemoval(p, t.Logf); err != nil || len(r.held(t)) != 0 {
		t.Errorf("%v: held %q", err, r.held(t))
	}
}

// On Docker the removal runs in this process under the lock another backup or restore holds.
func TestADockerInstallRemovesABackup(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	withRunner(e)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	dir := LocalBackupsDir(e.dir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	held := map[string]bool{}
	for _, o := range slices.Concat(parts(oldBackup), parts(newBackup)) {
		held[o] = true
		if err := os.WriteFile(filepath.Join(dir, o), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !startsJob(&http.Request{Method: "POST", URL: &url.URL{Path: "/v1/backup/remove"}}) || startsJob(&http.Request{Method: "GET", URL: &url.URL{Path: "/v1/backup/remove"}}) {
		t.Error("the removal takes the install's lock, and its check does not")
	}
	in := e.installer(func(o *Options) { o.Systemd, o.Host = t.TempDir(), &fakeHost{} })
	(&removable{d: &Hostd{O: in.O, R: in.R}, local: true}).record(t, newBackup+".pgdump.age")
	var out, errb bytes.Buffer
	for _, c := range dockerHostCommands(in, func() error { return nil }, func(*cobra.Command) {}, &out, &errb, func(bool) Prompter { return nil }) {
		if c.Name() != "backup" {
			continue
		}
		c.SilenceUsage, c.SilenceErrors = true, true
		c.SetArgs([]string{"remove", oldBackup + ".pgdump.age", "--yes"})
		if err := c.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("%v\n%s", err, errb.String())
		}
	}
	for _, o := range parts(oldBackup) {
		delete(held, o)
	}
	des, _ := os.ReadDir(dir)
	got := map[string]bool{}
	for _, de := range des {
		if !strings.HasPrefix(de.Name(), ".") {
			got[de.Name()] = true
		}
	}
	if !maps.Equal(got, held) {
		t.Errorf("held %v\n%s%s", got, out.String(), errb.String())
	}
}
