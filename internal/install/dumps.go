package install

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"filippo.io/age"

	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/ui"
)

// The dumps an upgrade takes of the database before it changes anything: SnapshotsDir (0700) holds
// each as <UTC time>.sql.gz, a gzip of pg_dump's SQL (0600), or <UTC time>.sql.gz.age, the same
// encrypted to the backup settings' recipients when the install has some. dumpsRecord, in the
// install directory, holds what an upgrade knew of each: its digest and the release it was taken
// from. `restore --input` loads one (importDump), told from a backup's archive by its content.

const (
	// keepDumps is how many of the dumps are kept, the newest, plain and encrypted ones together;
	// the one the kept previous release's state names stays besides (pruneDumps).
	keepDumps = 3
	// dumpsRecord is the record of the dumps, by file name (dumpEntry).
	dumpsRecord = ".stowage-dumps.json"

	dumpTime       = "2006-01-02T15-04-05Z"
	snapshotSuffix = ".sql.gz"
	ageSuffix      = ".age"
	// givenDump names a dump given to restore that the install's record does not know.
	givenDump = "given"
)

// dumpFile matches a dump's file name, and one still being written (partialSuffix) or left so by an
// upgrade cut off; oldPartial the name an earlier Stowage wrote a dump under, left so too: the only
// files of SnapshotsDir the pruning deletes.
var (
	dumpFile   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}-\d{2}-\d{2}Z\.sql\.gz(\.age)?(\.partial)?$`)
	oldPartial = regexp.MustCompile(`^\.partial-\d+$`)
)

// dumpName reports whether name is a whole dump's, as an upgrade names one.
func dumpName(name string) bool {
	return dumpFile.MatchString(name) && !strings.HasSuffix(name, partialSuffix)
}

// dumpEntry is a dump of dumpsRecord: the SHA-256 of its file, and the release, with its schema
// baseline (0: none known), whose data it holds.
type dumpEntry struct {
	SHA256   string  `json:"sha256"`
	Release  Version `json:"release"`
	Baseline int     `json:"baseline,omitempty"`
}

// readDumps reads the install's record of its dumps; none recorded is an empty one.
func readDumps(dir string) (map[string]dumpEntry, error) {
	path := filepath.Join(dir, dumpsRecord)
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]dumpEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	rec := map[string]dumpEntry{}
	if err := json.Unmarshal(raw, &rec); err != nil || rec == nil {
		return nil, fmt.Errorf("%s is not the record of the dumps: remove it (a restore of a dump it recorded then needs --unrecorded)", path)
	}
	return rec, nil
}

// writeDumps replaces the record of the dumps.
func writeDumps(dir string, rec map[string]dumpEntry) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(dir, dumpsRecord), raw)
}

// dumpRecipients are the age recipients the dump of an upgrade is encrypted to: the backup
// settings', none when the install has no settings or the release no database. Settings that do
// not read, or whose recipients do not, are a refusal: never a plain dump without a word.
func (in *Installer) dumpRecipients() ([]age.Recipient, error) {
	if !in.R.Spec.HasDatabase() {
		return nil, nil
	}
	c, err := (&Hostd{R: in.R, O: in.O}).decodeBackup()
	if err == nil && (c == nil || len(c.Recipients) == 0) {
		return nil, nil
	}
	var recips []age.Recipient
	if err == nil {
		if recips, err = parseRecipients(c.Recipients, maxRecipients); err != nil {
			err = fmt.Errorf("%s: %w", BackupFile(in.O.Dir), err)
		}
	}
	if err != nil {
		return nil, in.recipientsRefusal(err)
	}
	return recips, nil
}

// recipientsRefusal is the refusal of an upgrade whose backup recipients err keeps from reading.
// Settings this user may not read (written through sudo, 0600) are given to it, which root's
// timers still read: an upgrade through sudo would leave the install's own files root's instead.
func (in *Installer) recipientsRefusal(err error) error {
	file, sudo := BackupFile(in.O.Dir), ""
	if errors.Is(err, fs.ErrPermission) {
		return refuse(fmt.Sprintf("let this user read the backup settings, `sudo chown %d %s`, then upgrade again", os.Getuid(), file),
			"the upgrade encrypts its dump of the database to the backup recipients, which this user may not read, so nothing was changed: %w", err)
	}
	if in.O.Preloaded {
		sudo = "sudo "
	}
	return refuse(fmt.Sprintf("fix the recipients in %s, then upgrade again; or remove it with `%srm %s`, which loses the backups' destination, its credentials and the schedule (no backup runs until `backup config` sets them again) and leaves the dump plain", file, sudo, file),
		"the upgrade encrypts its dump of the database to the backup recipients, which do not read, so nothing was changed: %w", err)
}

// plainDumpWarning says a dump is written plain, and what encrypts the next ones.
func (in *Installer) plainDumpWarning() string {
	const plain = "the dump of the database is not encrypted: "
	if !providers.RunsBackups(in.R.Spec) {
		return plain + "the release declares no backup, whose recipients would encrypt it"
	}
	return plain + fmt.Sprintf("no backup recipient is set; `%s` sets them, with where the backups go (--destination and --rclone-config, or --keep-local N), and the next upgrade encrypts its dump to them", in.verbHint("backup config --recipient AGE_PUBLIC_KEY"))
}

// snapshot dumps the database of the running stack, whose release is from, into SnapshotsDir,
// readable by the operator only, encrypted as it is written when recipients are set
// (dumpRecipients), records it (dumpsRecord) and returns the file; "" when the release has no
// database. A dump that fails leaves no file.
func (in *Installer) snapshot(ctx context.Context, env *EnvFile, from Version) (string, error) {
	d := in.R.Spec.DB()
	if d.Service == "" {
		return "", nil
	}
	recips, err := in.dumpRecipients()
	if err != nil {
		return "", err
	}
	write := func(w io.Writer) error {
		gz := gzip.NewWriter(w)
		_, err := in.O.Docker.Run(ctx, Cmd{
			Args:   append(in.composeBase(), "exec", "-T", d.Service, "pg_dump", "-U", d.Roles.Migrate, d.Name),
			Env:    env.Environ(in.O.environ()),
			Stdout: gz,
		})
		return errors.Join(err, gz.Close())
	}
	name, how := time.Now().UTC().Format(dumpTime)+snapshotSuffix, ""
	if len(recips) > 0 {
		name, how, write = name+ageSuffix, fmt.Sprintf(", encrypted to %d recipient(s)", len(recips)), ageEncrypt(recips, write)
	} else {
		in.O.logf("warning: %s", in.plainDumpWarning())
	}
	st := localStore{name: in.R.Spec.Name, dir: in.path(SnapshotsDir)}
	final := st.shown(name)
	in.O.logf("dumping the database to %s%s", final, how)
	size, sum, err := st.put(ctx, name, write, in.O.logf)
	if err == nil {
		if err = in.recordDump(name, sum, from); err != nil {
			st.discard(ctx, name, in.O.logf)
		}
	} else if cerr := ctx.Err(); cerr != nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("the database could not be dumped, so nothing was changed: %w", err)
	}
	in.O.logf("dumped the database: %s, %s", final, ui.ByteSize(size))
	return final, nil
}

// recordDump records the dump name, its file's digest sum, taken from the release from. The
// upgrade crosses no schema baseline: from's is this release's.
func (in *Installer) recordDump(name, sum string, from Version) error {
	rec, err := readDumps(in.O.Dir)
	if err != nil {
		in.O.logf("warning: %v; it is written again", err)
		rec = map[string]dumpEntry{}
	}
	e := dumpEntry{SHA256: sum, Release: from}
	if b, err := in.baseline(); err == nil {
		e.Baseline = b
	}
	rec[name] = e
	return writeDumps(in.O.Dir, rec)
}

// pruneDumps deletes the dumps past the newest keepDumps, and what a dump cut off left, then says
// what the others take. Run once an upgrade's own dump is whole and the kept previous release's
// state, which names it, is written: the dump that state names is never deleted, whatever its
// date. What fails is a warning: the next upgrade prunes again.
func (in *Installer) pruneDumps() {
	dir := in.path(SnapshotsDir)
	st, err := in.readPrevState()
	if err == nil && (st == nil || st.Snapshot == "") {
		err = fmt.Errorf("%s names no dump", in.path(PrevDir))
	}
	var entries []os.DirEntry
	if err == nil {
		entries, err = os.ReadDir(dir) // by name, so by time
	}
	if err != nil {
		in.O.logf("warning: the older dumps in %s are not pruned: %v", dir, err)
		return
	}
	remove := func(name string) bool {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			in.O.logf("warning: an older dump stays: %v", err)
			return false
		}
		return true
	}
	newest, held, total := 0, map[string]bool{}, int64(0)
	for _, e := range slices.Backward(entries) {
		name := e.Name()
		cut := oldPartial.MatchString(name)
		if !e.Type().IsRegular() || !cut && !dumpFile.MatchString(name) {
			continue
		}
		if cut || strings.HasSuffix(name, partialSuffix) {
			if remove(name) {
				continue
			}
		} else if newest++; newest > keepDumps && name != filepath.Base(st.Snapshot) && remove(name) {
			in.O.logf("removed the older dump %s", filepath.Join(dir, name))
			continue
		}
		held[name] = true
		if fi, err := e.Info(); err == nil {
			total += fi.Size()
		}
	}
	in.O.logf("%s holds %d dump(s), %s in all (the newest %d are kept)", dir, len(held), ui.ByteSize(total), keepDumps)
	rec, err := readDumps(in.O.Dir)
	if err == nil {
		n := len(rec)
		for name := range rec {
			if !held[name] {
				delete(rec, name)
			}
		}
		if len(rec) != n {
			err = writeDumps(in.O.Dir, rec)
		}
	}
	if err != nil {
		in.O.logf("warning: the record of the dumps: %v", err)
	}
}

// dumpHint is how the operator loads the dump file the refused rollback of the running release
// names: the command that does, on this shape. olderOS: the VM runs the previous release's OS,
// whose daemon loads nothing into an install of another release (osRelease): the installed
// release's OS is written again first.
func (in *Installer) dumpHint(env *EnvFile, file, from string, olderOS bool) string {
	m := in.R.Manifest
	cmdline, who := "restore --input "+file, ""
	if strings.HasSuffix(file, ageSuffix) {
		cmdline += " --identity FILE"
		who = " (FILE: the age identity of one of its recipients)"
	}
	if rec, err := readDumps(in.O.Dir); err != nil || rec[filepath.Base(file)].SHA256 == "" {
		cmdline += " --unrecorded" // one an earlier Stowage took
	}
	first := ""
	if olderOS {
		args, channel := osAgain(env, m.ProjectVersion)
		first = fmt.Sprintf("this VM runs %s's OS, on which no restore runs: `%s`%s writes the OS of %s again and reboots into it; then ", from, in.verbHint(args), channel, m.ProjectVersion)
	}
	return fmt.Sprintf("The dump taken before the upgrade, %s, holds the database as %s left it: %s`%s`%s replaces the database with it, what was written since lost, and %s %s runs on it, migrating it as the upgrade did.",
		file, from, first, in.verbHint(cmdline), who, m.Name, m.ProjectVersion)
}

// osAgain are the arguments that write the OS of version, the release env's install runs, on a VM
// whose OS went back to an earlier one: on the channel the install follows, or, when it follows
// none, on CHANNEL, which channel says how to fill in.
func osAgain(env *EnvFile, version string) (args, channel string) {
	if ch, _ := env.Get(ChannelVar); ch != "" {
		return "upgrade" + upgradeArgs("", version, false), ""
	}
	return "upgrade" + upgradeArgs("CHANNEL", version, false), " (CHANNEL: the one it was published on)"
}

// restoreForm is what `restore --input` was given, told by its first bytes.
type restoreForm int

const (
	formArchive restoreForm = iota // a backup's archive, or what is neither: importArchive judges it
	formDump                       // a plain dump: gzip
	formSealed                     // an encrypted dump: an age file
)

// ageHeader is an age file's first line.
const ageHeader = "age-encryption.org/v1\n"

// formOf tells what r holds by its first bytes, which stay to be read. An archive is a tar: it
// begins with its first object's name, the project's.
func formOf(r *bufio.Reader) restoreForm {
	head, _ := r.Peek(len(ageHeader))
	switch {
	case bytes.HasPrefix(head, []byte{0x1f, 0x8b}):
		return formDump
	case string(head) == ageHeader:
		return formSealed
	}
	return formArchive
}

// isDump reports whether the object of a restore is a dump an upgrade took (importDump named it),
// not a backup.
func isDump(object string) bool {
	return strings.HasSuffix(strings.TrimSuffix(object, ageSuffix), snapshotSuffix)
}

// dumpBackup is what a restore of a dump loads, as a backup's: the database alone.
func (h *Hostd) dumpBackup() (*providers.AgeRclone, error) {
	if !h.R.Spec.HasDatabase() {
		return nil, refuseAs(http.StatusConflict, "", "%s %s has no database: a dump has nothing to load into", h.R.Spec.Name, h.R.Manifest.ProjectVersion)
	}
	return &providers.AgeRclone{Dump: true}, nil
}

// dumpAwaited refuses a dump while the install, made again by --secrets, awaits more than its
// database: loading it would end the wait, and the volumes the release's backup holds and the
// front's certificates (frontWaits) would never come back, the next backup storing them as they
// are. Where the database is all a backup holds, or the release declares none, it ends the wait.
func (h *Hostd) dumpAwaited(in *Installer, env *EnvFile) error {
	if !in.restoreAwaited() || !providers.RunsBackups(h.R.Spec) {
		return nil
	}
	pg, err := providers.DecodeBackup(h.R.Spec.Backup)
	if err != nil {
		return err
	}
	var missing, without []string // what it awaits, and what going on without it means
	if len(pg.Volumes) > 0 {
		vols := strings.Join(pg.Volumes, ", ")
		missing, without = append(missing, "its volumes "+vols), append(without, "the volumes "+vols+" start empty")
	}
	if in.frontWaits(env) {
		missing, without = append(missing, "its front's certificates"), append(without, "the front asks its CA for new certificates")
	}
	if len(missing) == 0 {
		return nil
	}
	return refuseAs(http.StatusConflict, fmt.Sprintf("%s; the dump loads after it. With no backup to restore, `%s` ends the wait without one (%s), then the dump loads", in.awaitedHint(), in.verbHint("provision"), strings.Join(without, ", ")),
		"%s was made again by --secrets and still awaits %s, which a dump does not hold: nothing restored", h.R.Spec.Name, strings.Join(missing, " and "))
}

// importDump reads a dump from r into dir, made afresh (root's alone), as importArchive reads an
// archive, and answers its object: the name the install's record gives a file of its digest, else
// givenDump's. One recorded must be of a release this one's migrations carry on from (dumpFits).
// named is the name the client's file has, "" when it tells none or it is no dump's: a hint, never
// a path. A file under a recorded dump's name whose digest is not that dump's is refused, whatever
// the operator vouches for; under another name it is a dump nothing recorded.
func (h *Hostd) importDump(ctx context.Context, r io.Reader, dir string, form restoreForm, named string) (string, error) {
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	name := givenDump + snapshotSuffix
	if form == formSealed {
		name += ageSuffix
	}
	st := localStore{name: h.R.Spec.Name, dir: dir, disk: h.diskAt}
	_, sum, err := st.put(ctx, name, func(w io.Writer) error { _, err := io.Copy(w, r); return err }, h.O.logf)
	if err != nil {
		return "", refuseAs(http.StatusBadRequest, "", "the dump: %v: nothing restored", err)
	}
	rec, err := readDumps(h.O.Dir)
	if err != nil {
		return "", err
	}
	if was := rec[named].SHA256; was != "" && was != sum {
		return "", refuseAs(http.StatusConflict, "give the dump as the upgrade wrote it, or another one", "%s differs from the record of the dump this install took under that name (SHA-256 %s, recorded %s): it was altered or damaged since, and --unrecorded loads none that differs: nothing restored", named, sum, was)
	}
	for _, known := range sortedKeys(rec) {
		if rec[known].SHA256 != sum || !isDump(known) || filepath.Base(known) != known {
			continue
		}
		if err := h.dumpFits(known, rec[known]); err != nil {
			return "", err
		}
		return known, os.Rename(st.shown(name), st.shown(known))
	}
	return name, nil
}

// dumpFits refuses the recorded dump name when the release the install runs does not take its data:
// a dump of a later release, whose schema this one does not know, or of another schema baseline. One
// of this release, or of an earlier one (what an upgrade dumps), loads: the start migrates it. A
// `command` scheme's order is not known: nothing is refused by it (compareTo).
func (h *Hostd) dumpFits(name string, e dumpEntry) error {
	m := h.R.Manifest
	c, err := compareTo(m, e.Release.Version)
	if err != nil {
		return err
	}
	if cmp.Or(c, cmp.Compare(e.Release.Revision, m.Revision)) > 0 {
		return refuseAs(http.StatusConflict, "", "%s was taken from %s %s, after %s, which the install runs: a dump loads into its own release or a later one", name, m.Name, e.Release, Version{m.ProjectVersion, m.Revision})
	}
	if b, err := providers.SchemaBaseline(h.R.Spec.DB().SchemaCompat); err == nil && b != 0 && e.Baseline != 0 && b != e.Baseline {
		return refuseAs(http.StatusConflict, "", "%s is of schema baseline %d, and the install runs %s %s, of baseline %d: its data cannot carry over", name, e.Baseline, m.Name, m.ProjectVersion, b)
	}
	return nil
}

// checkDump proves the dump object of st as checkDigests proves a backup's: by the digest the
// upgrade that took it recorded; one without is refused unless unrecorded. It is then read whole,
// decrypted by ids, before anything stops: a wrong identity, a file cut short or one that is not a
// pg_dump is refused here.
func (h *Hostd) checkDump(ctx context.Context, st backupStore, stage, object string, ids []age.Identity, unrecorded bool, migrate string, logf func(string, ...any)) (objectDigest, error) {
	rec, err := readDumps(h.O.Dir)
	if err != nil {
		return objectDigest{}, err
	}
	want := objectDigest{stored: rec[object].SHA256}
	if want.stored == "" {
		trust := fmt.Sprintf("the dump is loaded unchecked, whatever release it was taken from: its statements run with the role %s's rights, and psql's own commands in it as the database container's user", migrate)
		if !unrecorded {
			return objectDigest{}, fmt.Errorf("this install recorded no digest of the dump given, so nothing proves one of its upgrades took it: with restore --unrecorded, %s; give it only for a dump you made", trust)
		}
		logf("no digest recorded of the dump given (--unrecorded): %s", trust)
	}
	return want, h.fetchDump(ctx, st, stage, object, want, ids, func(sql io.Reader) error {
		br := bufio.NewReader(sql)
		if head, _ := br.Peek(256); !bytes.Contains(head, []byte("PostgreSQL database dump")) {
			return errors.New("the file given is no dump an upgrade took (pg_dump's SQL, compressed)")
		}
		if _, err := io.Copy(io.Discard, br); err != nil {
			return fmt.Errorf("the dump given does not read whole: %w", err)
		}
		return nil
	})
}

// fetchDump gives use the SQL of the dump object of st, checked by want: decrypted by ids when it
// is encrypted (fetchVerified), as it is when plain.
func (h *Hostd) fetchDump(ctx context.Context, st backupStore, stage, object string, want objectDigest, ids []age.Identity, use func(io.Reader) error) error {
	unzip := func(r io.Reader) error {
		sql, err := gzip.NewReader(r)
		if err != nil {
			return fmt.Errorf("the dump given is no gzip of a database's dump: %w", err)
		}
		return use(sql)
	}
	if strings.HasSuffix(object, ageSuffix) {
		return h.fetchVerified(ctx, st, stage, object, want, ids, unzip)
	}
	f, got, done, err := st.fetch(ctx, stage, object)
	if err != nil {
		return err
	}
	defer done()
	if want.stored != "" && got != want.stored {
		return changedObject(st.shown(object), got, want.stored)
	}
	return unzip(f)
}
