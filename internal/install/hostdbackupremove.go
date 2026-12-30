package install

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A backup removed by name (`backup remove`), kept on the host or in the settings' destination:
//
//	GET  /v1/backup/remove?object=O     what removing O takes (BackupRemoval), every check done and
//	                                    nothing changed; last=1 agrees to the last backup going
//	POST /v1/backup/remove              a BackupRemoveRequest, confirming what GET answered: a
//	                                    backup-remove job (202, JobStarted)
//
// What makes it a backup, its dump or its manifest, goes first, so a removal cut anywhere leaves
// nothing a restore takes for one; then its archives and its seal; then its digests' records, by
// which a second run finds what is left.

// BackupRemoval is what removing a backup takes.
type BackupRemoval struct {
	Object string `json:"object"`
	// Where is the destination, or the host's directory of backups when Local.
	Where string `json:"where"`
	Local bool   `json:"local,omitempty"`
	// Objects are what goes, in the order it goes: the dump or the manifest, unless an earlier
	// removal took it, then the archives and the seal. None: the digests' records alone are left.
	Objects []RemovedObject `json:"objects"`
	Bytes   int64           `json:"bytes"`
	// Last: no other backup known to be left is one this install restores for certain: one it
	// recorded, taken from the release it runs, keeping every row (ownBackup).
	Last bool `json:"last"`
	// Recorded: this install recorded the backup's digests, so it took it.
	Recorded bool `json:"recorded"`
	Removed  bool `json:"removed"`
}

// RemovedObject is one object of a backup removed.
type RemovedObject struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// BackupRemoveRequest removes Object from Where: Where and Objects are the GET's answer, as
// confirmed; one that would take anything else is refused. Last agrees to the last backup going.
type BackupRemoveRequest struct {
	Object  string   `json:"object"`
	Where   string   `json:"where"`
	Objects []string `json:"objects"`
	Last    bool     `json:"last,omitempty"`
}

// removableStore is a store a backup is removed from.
type removableStore interface {
	backupStore
	// objects lists the project's objects: its backups' last ones, and their parts.
	objects(ctx context.Context) (last, parts []storeEntry, err error)
	// remove deletes obj for good; one already gone is no error.
	remove(ctx context.Context, obj string) error
}

func (s localStore) objects(context.Context) ([]storeEntry, []storeEntry, error) { return s.entries() }

func (s localStore) remove(_ context.Context, obj string) error {
	if err := os.Remove(s.shown(obj)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Durable before the next object goes: a host that crashes never keeps the dump without what
	// was to go after it.
	return syncDir(s.dir)
}

func (s rcloneStore) objects(ctx context.Context) (last, parts []storeEntry, err error) {
	found, err := s.entries(ctx, anyProfile)
	if err != nil {
		return nil, nil, fmt.Errorf("the destination: %w", err)
	}
	for _, f := range found {
		switch {
		case matchesOwnBackup(s.h.R.Spec.Name, f.name):
			last = append(last, f)
		case isPart(f.name):
			parts = append(parts, f)
		}
	}
	return last, parts, nil
}

func (s rcloneStore) remove(ctx context.Context, obj string) error {
	ctx, cancel := context.WithTimeout(ctx, rcloneTimeout)
	defer cancel()
	if _, err := s.h.rclone(ctx, s.in, s.conf, nil, "deletefile", s.shown(obj)); err != nil && !rcloneNotFound(err) {
		return err
	}
	return nil
}

// removalPlan is a removal checked, the store it is from open until done.
type removalPlan struct {
	BackupRemoval
	st   removableStore
	done func()
}

// planRemoval checks the removal of the backup obj, last agreeing to the last one going, and finds
// what goes: from the host when it holds anything of obj, as a restore reads it, else from the
// settings' destination.
func (h *Hostd) planRemoval(ctx context.Context, obj string, last bool) (_ *removalPlan, err error) {
	name := h.R.Spec.Name
	pg, err := h.pgBackup()
	if err != nil {
		return nil, err
	}
	in, _ := h.run()
	env, err := h.installed(in)
	if err != nil {
		return nil, err
	}
	_, version, revision := runs(env)
	rev, _ := strconv.Atoi(revision)
	onto := Version{Version: version, Revision: rev}
	base, _ := backupBase(obj)
	if !matchesOwnBackup(name, obj) {
		return nil, refuseAs(http.StatusBadRequest, "", "%q is not a backup of %s (`backup list` shows them)", obj, name)
	}
	h.backupMu.Lock()
	c, err := h.readBackup(pg)
	var records map[string]backupDigest
	if err == nil {
		// Read before anything goes: a file that does not read refuses the removal whole.
		records, err = readDigests(h.O.Dir)
	}
	h.backupMu.Unlock()
	if err != nil {
		return nil, err
	}
	p := &removalPlan{done: func() {}}
	defer func() {
		if err != nil {
			p.done()
		}
	}()
	of := func(e storeEntry) bool { return e.name == obj || isPart(e.name) && strings.HasPrefix(e.name, base+".") }
	if held, err := os.ReadDir(outputOf(h.O.Dir, obj)); err == nil && len(held) > 0 {
		return nil, refuseAs(http.StatusConflict, "run it again after the next `backup run --output`, which removes it", "%s was taken to be streamed out (backup run --output) and is still in %s: `backup export` streams it, and its recorded digests prove it", obj, outputOf(h.O.Dir, obj))
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// what of obj the store st holds, and whether another backup is one this install restores for
	// certain. A seal alone proves none: another install's backups in a shared destination have one.
	var mine []storeEntry
	restores := false
	read := func(st removableStore) error {
		l, parts, err := st.objects(ctx)
		if err != nil {
			return err
		}
		held := p.st != nil
		for _, e := range l {
			if !held && of(e) {
				p.st, mine = st, append(mine, e)
			} else if _, recorded := records[st.key(e.name)]; recorded && ownBackup(name, e.name, onto, pg) == nil {
				restores = true
			}
		}
		for _, e := range parts {
			if !held && of(e) {
				p.st, mine = st, append(mine, e)
			}
		}
		return nil
	}
	kept := localStore{name: name, dir: LocalBackupsDir(h.O.Dir)}
	if err := read(kept); err != nil {
		return nil, err
	}
	stores := []removableStore{kept}
	var unread error // why the destination's backups are not known
	if c != nil && c.KeepLocal == 0 {
		conf, done, err := h.rcloneConf(*c)
		if err == nil {
			p.done = done
			st := rcloneStore{h: h, in: in, conf: conf, dest: c.Destination}
			stores = append(stores, st)
			if err = read(st); err != nil {
				err = failAs(http.StatusBadGateway, err)
			}
		}
		if err != nil && p.st == nil {
			return nil, err
		}
		unread = err
	}
	recorded := func(st removableStore) bool {
		for k := range records {
			if removedKey(st, k, obj, base) {
				return true
			}
		}
		return false
	}
	if p.st == nil {
		// Its records alone: what a removal cut before its last step leaves.
		i := slices.IndexFunc(stores, recorded)
		if i < 0 {
			where := kept.dir
			if len(stores) > 1 {
				where += " or in " + stores[1].where()
			}
			return nil, refuseAs(http.StatusNotFound, "", "%s is not in %s (`backup list` shows the backups)", obj, where)
		}
		p.st = stores[i]
	}
	_, local := p.st.(localStore)
	p.BackupRemoval = BackupRemoval{Object: obj, Where: p.st.where(), Local: local, Objects: []RemovedObject{}, Recorded: recorded(p.st)}
	slices.SortFunc(mine, func(a, b storeEntry) int {
		if a.name == obj || b.name == obj {
			return cmp.Compare(btoi(b.name == obj), btoi(a.name == obj))
		}
		return cmp.Compare(a.name, b.name)
	})
	var newest time.Time
	for _, e := range mine {
		p.Objects = append(p.Objects, RemovedObject{e.name, e.size})
		p.Bytes += e.size
		if e.at.After(newest) {
			newest = e.at
		}
	}
	whole := len(mine) > 0 && mine[0].name == obj
	if len(mine) > 0 && !whole && !local && !p.Recorded && time.Since(newest) < 2*backupTimeout {
		// As pruneParts: another install sharing the destination may be sending it now.
		return nil, refuseAs(http.StatusConflict, "run it again after "+newest.Add(2*backupTimeout).UTC().Format(time.RFC3339), "%s has archives in %s and no %s yet, sent less than %s ago, and this install has no record of it: another install's backup may be running", obj, p.Where, strings.TrimPrefix(obj, base), 2*backupTimeout)
	}
	if local && len(mine) > 0 && lockHeld(exportLock(kept.dir)) {
		return nil, refuseAs(http.StatusConflict, "wait for the export to end, then run it again", exportStreams)
	}
	if p.Last = whole && !restores; p.Last && !last {
		why := fmt.Sprintf("no other this install recorded restores onto %s %s (one taken from it, of a profile keeping every row) on the host or in the destination", name, onto)
		if unread != nil {
			why = fmt.Sprintf("no other this install recorded restores onto %s %s on the host, and the destination's are not known: %v", name, onto, unread)
		}
		return nil, refuseAs(http.StatusConflict, "give --last, which removes the last backup too", "%s may be the last backup of %s: %s (--last removes it all the same)", obj, name, why)
	}
	return p, nil
}

// exportStreams is why a backup kept on the host is not removed now.
const exportStreams = "a backup kept on the host is streaming out (backup export)"

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// removedKey reports whether k is the record, in BackupDigestsFile, of an object of the backup obj
// (base: its name without its suffix) in st.
func removedKey(st backupStore, k, obj, base string) bool {
	return k == st.key(obj) || isPart(k) && strings.HasPrefix(k, st.key(base+"."))
}

func (h *Hostd) backupRemoval(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	err := h.slotFree(nil)
	var p *removalPlan
	if err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), rcloneTimeout)
		defer cancel()
		p, err = h.planRemoval(ctx, q.Get("object"), q.Get("last") == "1")
	}
	if err != nil {
		replyErr(w, err)
		return
	}
	p.done()
	reply(w, http.StatusOK, p.BackupRemoval)
}

func (h *Hostd) removeBackup(w http.ResponseWriter, r *http.Request) {
	var req BackupRemoveRequest
	if err := decodeBodyUpTo(w, r, &req, maxBackupRequest); err != nil {
		replyErr(w, err)
		return
	}
	if req.Where == "" {
		replyErr(w, refuseAs(http.StatusBadRequest, "", "a removal deletes data: confirm what GET /v1/backup/remove?object=… answered (\"where\", \"objects\")"))
		return
	}
	var p *removalPlan
	j, err := h.startJobWhenFree(r.Context(), 0, "backup-remove", func() (string, error) {
		if p != nil { // planned before another job claimed the slot
			p.done()
			p = nil
		}
		// A busy daemon says so, whatever the backups are meanwhile.
		if err := h.slotFree(nil); err != nil {
			return "", err
		}
		ctx, cancel := context.WithTimeout(r.Context(), rcloneTimeout)
		defer cancel()
		var err error
		if p, err = h.planRemoval(ctx, req.Object, req.Last); err != nil {
			return "", err
		}
		if p.Where != req.Where {
			return "", refuseAs(http.StatusConflict, "look again, then remove it", "%s is now removed from %s, not from %s, which was confirmed", req.Object, p.Where, req.Where)
		}
		for _, o := range p.Objects {
			if !slices.Contains(req.Objects, o.Name) {
				return "", refuseAs(http.StatusConflict, "look again, then remove it", "%s now has %s in %s, which was not confirmed", req.Object, o.Name, p.Where)
			}
		}
		return req.Object, nil
	})
	if err != nil {
		if p != nil {
			p.done()
		}
		replyErr(w, err)
		return
	}
	h.backups.Add(1)
	go func() {
		defer h.backups.Done()
		defer p.done()
		err := h.runRemoval(p, func(format string, a ...any) { h.logf(j, format, a...) })
		if err == nil {
			h.mu.Lock()
			j.Result = fmt.Sprintf("%s is removed from %s", p.Object, p.Where)
			h.mu.Unlock()
		}
		h.finish(j, err)
	}()
	accepted(w, j)
}

// runRemoval deletes what p names, in its order, then the backup's records.
func (h *Hostd) runRemoval(p *removalPlan, logf func(string, ...any)) error {
	ctx, cancel := context.WithTimeout(h.ctx, backupTimeout)
	defer cancel()
	if p.Local && len(p.Objects) > 0 {
		// Exclusive, without waiting: an export reads the objects it streams under the shared one.
		unlock, err := lockFile(exportLock(p.Where))
		if errors.Is(err, errLocked) {
			err = errors.New(exportStreams)
		}
		if err != nil {
			return fmt.Errorf("nothing removed: %w", err)
		}
		defer unlock()
	}
	again := fmt.Sprintf("`%s backup remove %s` again removes what is left", h.R.Ctl(), p.Object)
	var left []error
	for _, o := range p.Objects {
		err := p.st.remove(ctx, o.Name)
		switch {
		case err == nil:
			logf("removed: %s", p.st.shown(o.Name))
		case o.Name == p.Object:
			// It is what makes the others a backup: they stay with it.
			return fmt.Errorf("deleting %s failed, and nothing else was removed: %w", p.st.shown(o.Name), err)
		default:
			left = append(left, fmt.Errorf("%s: %w", p.st.shown(o.Name), err))
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("%s is no backup any more, but %d of its objects could not be deleted (%s): %w", p.Object, len(left), again, errors.Join(left...))
	}
	if err := h.forgetDigests(p.st, p.Object); err != nil {
		return fmt.Errorf("%s is removed, but its digests' records stay (%s): %w", p.Object, again, err)
	}
	return nil
}

// forgetDigests removes the backup obj's records, as st keys them, from BackupDigestsFile.
func (h *Hostd) forgetDigests(st backupStore, obj string) error {
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	rec, err := readDigests(h.O.Dir)
	if err != nil {
		return err
	}
	base, _ := backupBase(obj)
	n := len(rec)
	for k := range rec {
		if removedKey(st, k, obj, base) {
			delete(rec, k)
		}
	}
	if len(rec) == n {
		return nil
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writePrivate(BackupDigestsFile(h.O.Dir), raw)
}
