package install

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"filippo.io/age"

	"github.com/norvexlabs/stowage/internal/providers"
)

// The host daemon's side of the install's secrets:
//
//	POST /v1/secrets/export  {recipients}: {file}, the install's SecretsFile encrypted to those age
//	                         public keys, ASCII-armored
//	POST /v1/secrets/rotate  {key, pass}: one pass (stage, swap, finish) of a rotated secret's
//	                         rotation, or another secret's replace, as a job (202, {job, target}):
//	                         the install's .env changes, then the stack comes up again with it
//	POST /v1/secrets/set     {key, value}: a settable secret's value recorded, as a job (202, {job,
//	                         target}): the install's .env changes, then the stack comes up again
//	                         with it
//	POST /v1/secrets/show    {key}: {value}, a settable secret's value as the install's .env records
//	                         it; never logged
//	POST /v1/restore         {object, identity, confirm, unrecorded}: a backup of the release the install runs
//	                         loaded into its database, as a job (202, {job, target})

// SecretsExportRequest is POST /v1/secrets/export's body, and SecretsExport its answer.
type SecretsExportRequest struct {
	Recipients []string `json:"recipients"`
}

type SecretsExport struct {
	File string `json:"file"`
	// Log is what the export said (a front CA it could not read), for the operator.
	Log string `json:"log,omitempty"`
}

func (h *Hostd) exportSecrets(w http.ResponseWriter, r *http.Request) {
	var req SecretsExportRequest
	if err := decodeBodyUpTo(w, r, &req, maxRecipientsBody+64<<10); err != nil {
		replyErr(w, err)
		return
	}
	in, log := h.run()
	env, err := h.installed(in)
	if err != nil {
		replyErr(w, err)
		return
	}
	if _, err := parseRecipients(req.Recipients, maxRecipients); err != nil {
		replyErr(w, refuseRequest(err))
		return
	}
	// The secrets are the ones the install's release names: those of another release (after a
	// rollback the OS carries a later one) would leave some out.
	if err := h.osRelease(env, "secrets export"); err != nil {
		replyErr(w, err)
		return
	}
	f, err := in.exportSecrets(r.Context(), env)
	if err != nil {
		replyErr(w, err)
		return
	}
	raw, err := encryptSecrets(f, in.R.Ctl(), req.Recipients, in.exportShrink())
	if err != nil {
		replyErr(w, err)
		return
	}
	reply(w, http.StatusOK, SecretsExport{File: string(raw), Log: log.String()})
}

// osRelease refuses (409) an install running another release than the OS's, whose spec the
// daemon reads: what runs names the verb.
func (h *Hostd) osRelease(env *EnvFile, verb string) error {
	m := h.R.Manifest
	if name, v, rev := runs(env); name != m.Name || !isAt(m.ProjectVersion, m.Revision, v, rev) {
		return refuseAs(http.StatusConflict, "", "the install runs %s %s (revision %s), not this OS's %s %s: %s runs on the release the OS carries", name, v, rev, m.Name, Version{m.ProjectVersion, m.Revision}, verb)
	}
	return nil
}

// SecretRotateRequest is POST /v1/secrets/rotate's body.
type SecretRotateRequest struct {
	Key  string `json:"key"`
	Pass string `json:"pass"` // RotateStage, RotateSwap or RotateFinish; RotateReplace without rotation: true
}

func (h *Hostd) rotateSecret(w http.ResponseWriter, r *http.Request) {
	var req SecretRotateRequest
	if err := decodeBody(r, &req); err != nil {
		replyErr(w, err)
		return
	}
	if !slices.Contains([]string{RotateStage, RotateSwap, RotateFinish, RotateReplace}, req.Pass) {
		replyErr(w, refusal("", fail(http.StatusBadRequest, "pass %q: %s, %s, %s or %s", req.Pass, RotateStage, RotateSwap, RotateFinish, RotateReplace)))
		return
	}
	in, _ := h.run()
	env, err := h.installed(in)
	if err != nil {
		replyErr(w, err)
		return
	}
	// The secrets and how each rotates are the ones the install's release names, the OS's spec the
	// daemon reads.
	if err := h.osRelease(env, "secrets rotate"); err != nil {
		replyErr(w, err)
		return
	}
	if _, err := in.rotation(onVM, req.Key, req.Pass); err != nil {
		replyErr(w, failAs(http.StatusBadRequest, err))
		return
	}
	// Not while the health gate judges the boot: the restarts could fail its deadline.
	if err := h.judged(r.Context()); err != nil {
		replyErr(w, err)
		return
	}
	j, err := h.startJob("rotate", req.Key, nil)
	if err != nil {
		replyErr(w, err)
		return
	}
	go func() {
		jw := &jobWriter{h: h, j: j}
		in.O.Out, in.O.Log = jw, jw
		err := in.RotateSecret(h.ctx, req.Key, req.Pass)
		jw.flush()
		h.finish(j, err)
	}()
	accepted(w, j)
}

// SecretSetRequest is POST /v1/secrets/set's body.
type SecretSetRequest struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (h *Hostd) setSecret(w http.ResponseWriter, r *http.Request) {
	var req SecretSetRequest
	if err := decodeBody(r, &req); err != nil {
		replyErr(w, err)
		return
	}
	in, _ := h.run()
	env, err := h.installed(in)
	if err != nil {
		replyErr(w, err)
		return
	}
	// The settable secrets are the ones the install's release names, the OS's spec the daemon reads.
	if err := h.osRelease(env, "secrets set"); err != nil {
		replyErr(w, err)
		return
	}
	if _, err := in.settable(req.Key); err != nil {
		replyErr(w, failAs(http.StatusBadRequest, err))
		return
	}
	if err := in.checkSetValue(req.Key, req.Value); err != nil {
		replyErr(w, failAs(http.StatusBadRequest, err))
		return
	}
	// Not while the health gate judges the boot: the restarts could fail its deadline.
	if err := h.judged(r.Context()); err != nil {
		replyErr(w, err)
		return
	}
	j, err := h.startJob("secret", req.Key, nil)
	if err != nil {
		replyErr(w, err)
		return
	}
	go func() {
		jw := &jobWriter{h: h, j: j}
		in.O.Out, in.O.Log = jw, jw
		err := in.SetSecret(h.ctx, req.Key, req.Value)
		jw.flush()
		h.finish(j, err)
	}()
	accepted(w, j)
}

// SecretShowRequest is POST /v1/secrets/show's body, and SecretShown its answer.
type SecretShowRequest struct {
	Key string `json:"key"`
}

type SecretShown struct {
	Value string `json:"value"`
}

func (h *Hostd) showSecret(w http.ResponseWriter, r *http.Request) {
	var req SecretShowRequest
	if err := decodeBody(r, &req); err != nil {
		replyErr(w, err)
		return
	}
	in, _ := h.run()
	env, err := h.installed(in)
	if err != nil {
		replyErr(w, err)
		return
	}
	// The settable secrets are the ones the install's release names, the OS's spec the daemon reads.
	if err := h.osRelease(env, "secrets show"); err != nil {
		replyErr(w, err)
		return
	}
	if _, err := in.settable(req.Key); err != nil {
		replyErr(w, failAs(http.StatusBadRequest, err))
		return
	}
	v, err := recordedSecret(env.Get, req.Key, "the install")
	if err != nil {
		replyErr(w, failAs(http.StatusNotFound, err))
		return
	}
	reply(w, http.StatusOK, SecretShown{Value: v})
}

// RestoreRequest is POST /v1/restore's body.
type RestoreRequest struct {
	// Object is a backup of this project in the destination (`backup list`), taken from the
	// release the install runs.
	Object string `json:"object"`
	// Identity is the age identity that decrypts it (AGE-SECRET-KEY-…): used for this restore,
	// never kept.
	Identity string `json:"identity"`
	// Confirm is the release the operator confirmed restoring over: required, and another is
	// refused.
	Confirm *Version `json:"confirm"`
	// Unrecorded loads an object this install recorded no digest of (a machine made again, its
	// records gone) unchecked; an object whose digest differs from its record is refused whatever
	// it says.
	Unrecorded bool `json:"unrecorded,omitempty"`
}

// RestoreInputRequest is the request line of POST /v1/restore/input.
type RestoreInputRequest struct {
	RestoreRequest
	// Name is the base name of the file given, sent for a dump named as an upgrade names one
	// (dumpName): it is told from the record of that name. Empty: not told.
	Name string `json:"name,omitempty"`
}

// restoreBackup loads a backup into the install's database as a job: the services but the database
// stop, the backup is downloaded, decrypted as it streams, and restored by pg_restore in one
// transaction into a new database swapped in once it loaded whole, then the stack comes up
// again and the provision hook runs on the restored data.
func (h *Hostd) restoreBackup(w http.ResponseWriter, r *http.Request) {
	var req RestoreRequest
	if err := decodeBody(r, &req); err != nil {
		replyErr(w, err)
		return
	}
	in, pg, target, ids, err := h.restoreChecks(r, req, formArchive)
	if err != nil {
		replyErr(w, err)
		return
	}
	if err := ownBackup(h.R.Spec.Name, req.Object, target, pg); err != nil {
		replyErr(w, err)
		return
	}
	// A backup kept on the host needs no settings; any other is the destination's.
	if _, err := (localStore{name: h.R.Spec.Name, dir: LocalBackupsDir(h.O.Dir)}).size(r.Context(), req.Object); errors.Is(err, errObjectAbsent) {
		_, c, err := h.runnerCall(r)
		if err == nil && c.KeepLocal > 0 {
			err = refuseAs(http.StatusNotFound, "", "%s is not among the backups kept on the host (`backup list` lists them)", req.Object)
		}
		if err != nil {
			replyErr(w, err)
			return
		}
	} else if err != nil {
		replyErr(w, err)
		return
	}
	if err := h.judged(r.Context()); err != nil {
		replyErr(w, err)
		return
	}
	h.startRestore(w, in, pg, req, ids, "", nil)
}

// restoreChecks refuses a restore before its job, whatever its backup: the install, the release
// confirmed, the identity. It answers the install, the release's backup, the release and the
// identity's keys. form is what is restored: a dump needs a database, not a backup the release
// declares, and a plain one no identity.
func (h *Hostd) restoreChecks(r *http.Request, req RestoreRequest, form restoreForm) (*Installer, *providers.AgeRclone, Version, []age.Identity, error) {
	if req.Confirm == nil {
		return nil, nil, Version{}, nil, refuseAs(http.StatusBadRequest, "", "restore replaces the install's data: confirm the release it runs (\"confirm\": {\"version\", \"revision\"})")
	}
	takes := h.pgBackup
	if form != formArchive {
		takes = h.dumpBackup
	}
	pg, err := takes()
	if err != nil {
		return nil, nil, Version{}, nil, err
	}
	in, _ := h.run()
	env, err := h.installed(in)
	if err != nil {
		return nil, nil, Version{}, nil, err
	}
	m := h.R.Manifest
	target := Version{m.ProjectVersion, m.Revision}
	if err := h.osRelease(env, "restore"); err != nil {
		return nil, nil, Version{}, nil, err
	}
	if form != formArchive {
		if err := h.dumpAwaited(in, env); err != nil {
			return nil, nil, Version{}, nil, err
		}
	}
	if *req.Confirm != target {
		return nil, nil, Version{}, nil, refuseAs(http.StatusConflict, "", "the install runs %s %s, not %s, which was confirmed: look again", m.Name, target, *req.Confirm)
	}
	if form == formDump && req.Identity == "" {
		return in, pg, target, nil, nil
	}
	ids, err := age.ParseIdentities(strings.NewReader(req.Identity))
	if err != nil {
		return nil, nil, Version{}, nil, refuseAs(http.StatusBadRequest, "", "the identity is not an age identity (AGE-SECRET-KEY-…)")
	}
	return in, pg, target, ids, nil
}

// startRestore starts the restore job of req.Object, from the directory input (an archive given;
// empty: a backup kept on the host or the destination's), and answers it; done, when set, runs
// as the job ends, or at once when it does not start.
func (h *Hostd) startRestore(w http.ResponseWriter, in *Installer, pg *providers.AgeRclone, req RestoreRequest, ids []age.Identity, input string, done func()) {
	// Not while an upgrade waits in the passive slot: a restore that left the volumes half
	// restored would strand it, its boot refusing them.
	j, err := h.startJob("restore", req.Object, func() error {
		if err := h.osWritten(); len(pg.Volumes) > 0 && err != nil {
			return sameKind(err, fail(http.StatusConflict, "%v: reboot first, then restore", err))
		}
		return nil
	})
	if err != nil {
		if done != nil {
			done()
		}
		replyErr(w, err)
		return
	}
	h.backups.Add(1)
	go func() {
		defer h.backups.Done()
		// done (the input's removal) runs before the job is seen to end: a client that reads it
		// ended finds nothing of it left. Once, a panic included.
		var once sync.Once
		release := func() {
			if done != nil {
				once.Do(done)
			}
		}
		defer release()
		jw := &jobWriter{h: h, j: j}
		in.O.Out, in.O.Log = jw, jw
		err := h.runRestore(in, input, req.Object, ids, req.Unrecorded, func(format string, a ...any) { h.logf(j, format, a...) })
		jw.flush()
		release()
		h.finish(j, err)
	}()
	accepted(w, j)
}

// restoreStore is where the restore of object reads it: the directory input when given, else
// the backups kept on the host when they hold it, else the settings' destination.
func (h *Hostd) restoreStore(ctx context.Context, in *Installer, input, object string, pg *providers.AgeRclone) (backupStore, func(), error) {
	name := h.R.Spec.Name
	if input != "" {
		return localStore{name: name, dir: input}, func() {}, nil
	}
	kept := localStore{name: name, dir: LocalBackupsDir(h.O.Dir)}
	if _, err := kept.size(ctx, object); err == nil {
		return kept, func() {}, nil
	} else if !errors.Is(err, errObjectAbsent) {
		return nil, nil, err
	}
	h.backupMu.Lock()
	c, err := h.readBackup(pg)
	h.backupMu.Unlock()
	switch {
	case err != nil:
		return nil, nil, err
	case c == nil:
		return nil, nil, fmt.Errorf("%s is not among the backups kept on the host, and the backup settings were removed meanwhile: nothing restored", object)
	case c.KeepLocal > 0:
		return nil, nil, fmt.Errorf("%s is not among the backups kept on the host (%s): nothing restored", object, kept.dir)
	}
	conf, done, err := h.rcloneConf(*c)
	if err != nil {
		return nil, nil, err
	}
	return rcloneStore{h: h, in: in, conf: conf, dest: c.Destination}, done, nil
}

// ownBackup refuses an object that is not a complete backup of name (completeBackup) taken from the
// release v: a backup restores onto the release whose schema it holds.
func ownBackup(name, object string, v Version, pg *providers.AgeRclone) error {
	if err := completeBackup(name, object, pg); err != nil {
		return err
	}
	if want := fmt.Sprintf("-%s-r%d%s", v.Version, v.Revision, lastSuffix(pg)); !strings.HasSuffix(object, want) {
		return refuseAs(http.StatusConflict, "", "%s was not taken from %s %s, which the install runs: a backup restores onto the release it was taken from", object, name, v)
	}
	return nil
}

// completeBackup refuses an object that is not a backup of name, of any release, or not of a profile
// keeping every table's rows: the restore replaces the whole database, and a partial profile's dump
// holds every table's structure, so the rows it left out would be lost.
func completeBackup(name, object string, pg *providers.AgeRclone) error {
	if !matchesOwnBackup(name, object) {
		return refuseAs(http.StatusBadRequest, "", "%q is not a backup of %s (`backup list` shows them)", object, name)
	}
	if !strings.HasSuffix(object, lastSuffix(pg)) {
		return refuseAs(http.StatusConflict, "", "%s is not a %s backup, which %s takes: its backups end in %s", object, backupProvider(pg), name, lastSuffix(pg))
	}
	profile, _, _ := strings.Cut(strings.TrimPrefix(object, name+"-"), "-")
	if _, ok := pg.Profiles[profile]; !ok && !pg.Dump {
		return refuseAs(http.StatusConflict, "", "%s is a backup of the profile %s: a %s backup's profile is %s", object, profile, providers.VolumesBackup, providers.VolumesProfile)
	}
	if tables, ok := pg.Profiles[profile]; !ok || tables != nil || len(pg.Exclude[profile]) > 0 {
		return refuseAs(http.StatusConflict, "", "%s is a backup of the profile %s, which does not keep every table's rows: restoring it would empty the others (restore a backup of a profile `all`: %s)", object, profile, strings.Join(fullProfiles(pg), ", "))
	}
	return nil
}

// fullProfiles are the profiles keeping every table's rows.
func fullProfiles(pg *providers.AgeRclone) []string {
	var out []string
	for _, p := range sortedKeys(pg.Profiles) {
		if pg.Profiles[p] == nil && len(pg.Exclude[p]) == 0 {
			out = append(out, p)
		}
	}
	return out
}

// matchesOwnBackup reports whether object is named as backupObject names name's backups: the
// project, a profile, a UTC time, then the release.
func matchesOwnBackup(name, object string) bool {
	rest, ok := strings.CutPrefix(object, name+"-")
	return ok && ownBackupRest.MatchString(rest)
}

// ownBackupRest is a backup's name after its project's: a profile, a UTC time, the release.
var ownBackupRest = regexp.MustCompile(`^[a-z0-9]+-\d{8}T\d{6}Z-[^/\\]+-r\d+\.(pgdump|manifest)\.age$`)

// The restore's scripts, run in the database's container as role $1 for database $2, through
// the maintenance database $3 (postgres, or template1 for a database named postgres): a database
// cannot be renamed by a session connected to it.
//
// loadScript loads a pg_dump archive (stdin) beside $2, never into it: a new database,
// stowage_restore (a fixed name, so no cut to 63 bytes can make it $2's), made as the stack's own
// Postgres made $2 — from template0, with its owner, encoding and libc locale; nothing set at the
// database's level is carried, as a stack keeps its configuration in its schemas — takes the
// archive in one transaction, owners and privileges kept (every role they name must exist). A
// load that fails drops it. $2 is never touched, whatever ends the script: the swap is
// swapScript's, which the job runs only once the load succeeded and while it still waits — so no
// load the job stopped waiting for is ever swapped in under a running stack. A database named as
// one of the two the restore keeps for itself, or a template, is refused.
const loadScript = loadBegin + `pg_restore -U "$u" -d stowage_restore --single-transaction --exit-on-error` + loadEnd

// loadSQLScript is loadScript of an upgrade's dump: pg_dump's SQL (stdin), run by psql in one
// transaction (which psql takes with -f alone), its first error ending it.
const loadSQLScript = loadBegin + `psql -X -q -o /dev/null -v ON_ERROR_STOP=1 -U "$u" -d stowage_restore --single-transaction -f -` + loadEnd

const loadBegin = `u=$1 db=$2 maint=$3
case $db in stowage_restore|stowage_replaced|template0|template1) echo "the database is named $db, which a restore cannot replace: nothing restored" >&2; exit 3 ;; esac
sql() { psql -X -q -o /dev/null -v ON_ERROR_STOP=1 -U "$u" -d "$maint" -v db="$db"; }
sql <<'SQL' || exit 3
SET client_min_messages = warning;
SELECT EXISTS (SELECT FROM pg_database WHERE datname = 'stowage_replaced') AS replaced_left,
  EXISTS (SELECT FROM pg_database WHERE datname = 'stowage_restore') AS load_left \gset
\if :replaced_left
\echo 'dropping stowage_replaced, the database an earlier restore replaced and could not drop'
\endif
\if :load_left
\echo 'dropping stowage_restore, the database an earlier restore loaded and did not swap in'
\endif
DROP DATABASE IF EXISTS stowage_restore WITH (FORCE);
DROP DATABASE IF EXISTS stowage_replaced WITH (FORCE);
SELECT format('CREATE DATABASE stowage_restore OWNER %I TEMPLATE template0 ENCODING %L LC_COLLATE %L LC_CTYPE %L', pg_get_userbyid(datdba), pg_encoding_to_char(encoding), datcollate, datctype) FROM pg_database WHERE datname = :'db' \gexec
SQL
if ! `

const loadEnd = `; then
  echo 'DROP DATABASE IF EXISTS stowage_restore WITH (FORCE);' | sql
  echo "the backup was not loaded" >&2; exit 3
fi
`

// swapScript puts the loaded stowage_restore in $2's place: $2's sessions the role may end are
// ended (Postgres's own rule: a role it has the privileges of, a superuser's only by a superuser),
// then the two renamed in one transaction; if that fails, the load is dropped and it exits 4.
// Postgres bounds every psql it runs (sql: a 5 s connect, 15 s for a lock, 20 s a statement; about
// 90 s across both legs) inside the job's three minutes for it: when the job reads the outcome,
// nothing of the swap still runs. A failure may follow a commit the client did not see, so the
// job reads any end but 0 by swappedCheck. Dropping the replaced database is dropScript's.
const swapScript = `u=$1 db=$2 maint=$3
sql() { PGCONNECT_TIMEOUT=5 PGOPTIONS='-c lock_timeout=15s -c statement_timeout=20s' psql -X -q -o /dev/null -v ON_ERROR_STOP=1 -U "$u" -d "$maint" -v db="$db"; }
sql <<'SQL' && exit 0
SET client_min_messages = warning;
SELECT pg_terminate_backend(a.pid) FROM pg_stat_activity a JOIN pg_roles r ON r.oid = a.usesysid
  WHERE a.datname = :'db' AND a.pid <> pg_backend_pid()
    AND ((SELECT rolsuper FROM pg_roles WHERE rolname = current_user) OR (NOT r.rolsuper AND pg_has_role(current_user, r.oid, 'USAGE')));
BEGIN;
ALTER DATABASE :"db" RENAME TO stowage_replaced;
ALTER DATABASE stowage_restore RENAME TO :"db";
COMMIT;
SQL
echo 'DROP DATABASE IF EXISTS stowage_restore WITH (FORCE);' | sql
echo "the backup loaded but was not swapped in" >&2; exit 4
`

// dropScript drops the database a swap replaced, bounded by Postgres inside the job's ten minutes
// for it; one it cannot drop is told by the job, and the next restore drops it.
const dropScript = `echo 'DROP DATABASE IF EXISTS stowage_replaced WITH (FORCE);' |
  PGCONNECT_TIMEOUT=5 PGOPTIONS='-c lock_timeout=30s -c statement_timeout=8min' psql -X -q -o /dev/null -v ON_ERROR_STOP=1 -U "$1" -d "$3"
`

// swappedCheck prints how many databases are named stowage_replaced: 1 once a swap committed —
// only its rename makes one, the load having dropped any an earlier restore left.
const swappedCheck = `PGCONNECT_TIMEOUT=5 PGOPTIONS='-c statement_timeout=10s' psql -X -tA -v ON_ERROR_STOP=1 -U "$1" -d "$3" -c "SELECT count(*) FROM pg_database WHERE datname = 'stowage_replaced'"`

// maintenanceDB is the database the restore's scripts connect through: postgres, or template1
// for a database named postgres.
func maintenanceDB(name string) string {
	if name == "postgres" {
		return "template1"
	}
	return "postgres"
}

// provisionRestored runs the provision hook on the data a restore loaded. Without a hook it does
// nothing. again is the command its failure names: the installer's re-run after a restore that
// ended the install's wait for its data (its start and hook end the change the unjudged starts
// left, which provision alone does not), provision otherwise.
func (h *Hostd) provisionRestored(ctx context.Context, in *Installer, env *EnvFile, object, again string, logf func(string, ...any)) error {
	hook, err := in.hook()
	if err != nil {
		return fmt.Errorf("restored %s, but the provision hook cannot be read: %w", object, err)
	}
	if hook == nil {
		return nil
	}
	logf("provisioning %s on the restored data", in.R.Spec.Name)
	if err := in.provisionNow(ctx, env, hook); err != nil {
		return fmt.Errorf("restored %s, but the provision hook failed: %w (`%s` runs it again)", object, err, again)
	}
	return nil
}

// runRestore stops the services but the database, streams the backup into pg_restore, and brings
// the stack up again whatever happened.
func (h *Hostd) runRestore(in *Installer, input, object string, ids []age.Identity, unrecorded bool, logf func(string, ...any)) (err error) {
	ctx, cancel := context.WithTimeout(h.ctx, backupTimeout)
	defer cancel()
	unlock, err := in.lockNow()
	if errors.Is(err, errLocked) {
		return errors.New("an install, upgrade, rollback, provision or reset-db is running: restore again once it is done")
	}
	if err != nil {
		return err
	}
	defer unlock()
	// The install and the backup settings as they are under the lock: a run before it may have
	// changed them.
	env, err := in.open()
	if err != nil {
		return err
	}
	// The hook runs after the data is replaced: a container an earlier run left would fail it then.
	if err := in.leftovers(ctx, env); err != nil {
		return err
	}
	if err := h.osRelease(env, "restore"); err != nil {
		return err
	}
	dump, takes := isDump(object), h.pgBackup
	if dump {
		takes = h.dumpBackup
		// The database alone would end what an earlier restore left half done in the volumes, or
		// the wait of an install for more than it.
		if err := cmp.Or(in.volumesSplit(), h.dumpAwaited(in, env)); err != nil {
			return err
		}
	}
	pg, err := takes()
	if err != nil {
		return err
	}
	st, done, err := h.restoreStore(ctx, in, input, object, pg)
	if err != nil {
		return err
	}
	defer done()
	// Each object is downloaded once, as stored, into this directory, root's alone, checked, then
	// used from there: what loads is what was checked. One a killed restore left goes first.
	stage := in.path(restoreObjects)
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	d := in.R.Spec.DB()
	out, err := in.Compose(ctx, env, nil, "config", "--services")
	if err != nil {
		return err
	}
	var others []string
	for _, s := range strings.Fields(string(out)) {
		if s != d.Service {
			others = append(others, s)
		}
	}
	// Every volume's archive is there before anything stops, and its size known.
	objects := []string{object}
	largest, largestName := int64(-1), ""
	names := []string{object}
	for _, v := range pg.Volumes {
		names = append(names, volumeObject(object, v))
	}
	for i, name := range names {
		size, err := st.size(ctx, name)
		switch {
		case err != nil && i == 0:
			return fmt.Errorf("%s is not in %s (%v): nothing restored", object, st.where(), err)
		case err != nil:
			return fmt.Errorf("%s has no archive of the volume %s to restore with it (%s: %v): nothing restored", object, pg.Volumes[i-1], st.shown(name), err)
		}
		if i > 0 {
			objects = append(objects, name)
		}
		if size > largest {
			largest, largestName = size, name
		}
	}
	// The front's ACME account and certificates come back only into a front the install's wait
	// holds (frontWaits), which never ran: a front that has run holds its own, newer than any
	// backup's, and keeps them. A backup without them (taken in another TLS mode, or by a
	// Stowage that took none) puts nothing back.
	front, absent := "", "" // absent: the archive of it st does not hold
	if in.frontWaits(env) && !dump {
		front = frontObject(object)
		switch size, err := st.size(ctx, front); {
		case errors.Is(err, errObjectAbsent):
			absent, front = front, ""
		case err != nil:
			return fmt.Errorf("the archive of the front's certificates, %s: %w: nothing restored", st.shown(front), err)
		default:
			objects = append(objects, front)
			if size > largest {
				largest, largestName = size, front
			}
		}
	}
	// The digest of each object, recorded or sealed, before anything stops: one without either is
	// refused unless unrecorded.
	var sums map[string]objectDigest
	if dump {
		var sum objectDigest
		sum, err = h.checkDump(ctx, st, stage, object, ids, unrecorded, d.Roles.Migrate, logf)
		sums = map[string]objectDigest{object: sum}
	} else {
		sums, err = h.checkDigests(ctx, st, stage, object, objects, absent, backupKey(env), ids, unrecorded, restoreTrust(pg, object, d.Roles.Migrate), logf)
	}
	if err != nil {
		return fmt.Errorf("%w: nothing restored", err)
	}
	// One object at a time is held: the disk holds the largest, or nothing stops.
	if dk := h.diskAt(stage); st.copies() && dk != nil && largest > 0 && uint64(largest) > dk.Available {
		return fmt.Errorf("restoring %s holds each of its objects in %s while it loads, and the largest, %s, is %d bytes: the disk has %d available (free space or grow the disk): nothing restored", object, stage, largestName, largest, dk.Available)
	}
	// A volumes-age-rclone backup's manifest is read before anything stops: the identity decrypts
	// it, and it is a whole backup of this release's volumes.
	if !pg.Dump {
		if err := h.checkManifest(ctx, st, stage, object, sums[object], ids, pg); err != nil {
			return fmt.Errorf("%w: nothing restored", err)
		}
	}
	// Registered first: a stop that fails part-way leaves services stopped too. Once the stack is
	// up on restored data, the provision hook runs on it: its values belong to that data.
	// An earlier restore that left the volumes half restored keeps the stack down until this one
	// finishes, whatever ends it.
	hadSplit := in.volumesSplit() != nil
	swapped, halfSwapped := false, hadSplit
	// asWas says what a failure before the swap left: what was, or volumes an earlier restore
	// left half restored (whose staging this one's replaced).
	asWas := func(what string) string {
		if hadSplit {
			return "(the volumes are still half restored: restore again)"
		}
		return "(the " + what + " is as it was)"
	}
	dropReplaced := func() {}
	// ended: the data is in and the install's wait for it is over: the start below ends it, judged.
	ended := false
	defer func() {
		// A volume left half swapped keeps the services stopped: they would run, and be backed
		// up, on data of two times.
		if halfSwapped {
			// Their containers go too: a restart policy would start them at a reboot.
			if len(others) > 0 {
				rctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), 2*time.Minute)
				defer cancel()
				if _, rerr := in.Compose(rctx, env, in.O.Log, append([]string{"rm", "--stop", "--force"}, others...)...); rerr != nil {
					logf("the stopped services' containers were not removed (%v): a restart policy may start them at a reboot", rerr)
				}
			}
			return
		}
		// A context of its own: the restore's may be what ran out.
		up, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), 10*time.Minute)
		defer cancel()
		start := in.up
		if ended {
			start = in.endWaitStart
		}
		if uerr := start(up, env); uerr != nil {
			if swapped {
				uerr = fmt.Errorf("restored %s, but %w: `%s` starts the stack again and judges it, then `%s` provisions it", object, uerr, in.rerunHint(), in.verbHint("provision"))
			}
			err = errors.Join(err, uerr)
		}
		if err == nil {
			// Its own context: bringing the stack up may have taken most of up's.
			again := in.verbHint("provision")
			if ended {
				again = in.rerunHint()
			}
			err = h.provisionRestored(context.WithoutCancel(h.ctx), in, env, object, again, logf)
		}
		// The change the unjudged starts left came up once judged and provisioned.
		if ended && err == nil {
			in.changeCameUp()
		}
		// Only a restore that is done gives up the database it replaced: one that failed after
		// the swap leaves it (the next restore drops it) and its lock free at once.
		if swapped && err == nil {
			dropReplaced()
		}
	}()
	// The runner is there before anything stops: a Docker install pulls it again here, never
	// inside a step bounded after the swap.
	var image string
	if len(pg.Volumes) > 0 || front != "" {
		if image, err = h.runnerImage(ctx, in); err != nil {
			return err
		}
	}
	// The front's state first, before anything stops: the front is held, so its volume is written
	// beside a stack that runs on, and a restore that fails after it leaves the front held, which
	// the restore again writes anew. The front starts with it once the wait ends (the up below).
	if front != "" {
		if err := h.restoreFront(ctx, in, env, st, stage, front, sums[front], ids, image, logf); err != nil {
			return fmt.Errorf("%w: nothing restored", err)
		}
	}
	// The database alone comes up when an earlier restore left the stack down: the load runs in
	// its service.
	if hadSplit && pg.Dump {
		if _, err := in.onNetworks(ctx, Cmd{Args: append(in.composeBase(), "up", "--detach", "--wait", "--no-deps", d.Service), Env: env.Environ(in.O.environ()), Stream: in.O.Log}); err != nil {
			return fmt.Errorf("starting the database: %w (the volumes are still half restored: restore again)", err)
		}
	}
	// Without a service to name, `stop` would stop them all, the database included.
	if len(others) > 0 {
		if pg.Dump {
			logf("stopping %s but its database: %s", in.R.Spec.Name, strings.Join(others, ", "))
		} else {
			logf("stopping %s: %s", in.R.Spec.Name, strings.Join(others, ", "))
		}
		if _, err := in.Compose(ctx, env, in.O.Log, append([]string{"stop", "--timeout", "30"}, others...)...); err != nil {
			return fmt.Errorf("stopping the services: %w", err)
		}
	}
	// The volumes are staged first, each in a directory of its own beside its data, which a
	// restore that ends before the swap removes.
	staged := map[string]string{}
	step := volumeStepWait * cmp.Or(h.Unit, time.Second)
	unstage := func() {
		for _, v := range sortedKeys(staged) {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), step)
			if _, err := h.runnerShell(clean, in, image, staged[v], false, nil, nil, unstageScript); err != nil {
				logf("the volume %s keeps the restore's staging directory %s (%v): the next restore removes it", v, restoreStage, err)
			}
			cancel()
		}
	}
	for _, v := range pg.Volumes {
		vol, err := in.stackVolume(ctx, env, v, true)
		if err != nil {
			unstage()
			return fmt.Errorf("%w %s", err, asWas("data"))
		}
		staged[v] = vol
		logf("restoring %s into the volume %s", st.shown(volumeObject(object, v)), v)
		if err := h.fetchVerified(ctx, st, stage, volumeObject(object, v), sums[volumeObject(object, v)], ids, func(plain io.Reader) error {
			_, err := h.runnerShell(ctx, in, image, vol, false, plain, nil, stageScript)
			return err
		}); err != nil {
			unstage()
			return fmt.Errorf("the volume %s: %w %s", v, err, asWas("data"))
		}
	}
	if pg.Dump {
		logf("restoring %s into %s's database", st.shown(object), in.R.Spec.Name)
		fetch, script := h.fetchVerified, loadScript
		if dump {
			fetch, script = h.fetchDump, loadSQLScript
			logf("the dump holds the database alone: the volumes stay as they are")
		}
		if err := fetch(ctx, st, stage, object, sums[object], ids, func(plain io.Reader) error {
			load := []string{"exec", "-T", d.Service, "sh", "-c", script, "restore", d.Roles.Migrate, d.Name, maintenanceDB(d.Name)}
			if _, err := in.O.Docker.Run(ctx, Cmd{Args: append(in.composeBase(), load...), Env: env.Environ(in.O.environ()), Stdin: plain, Stream: in.O.Log}); err != nil {
				return fmt.Errorf("loading %s: %w", object, err)
			}
			return nil
		}); err != nil {
			unstage()
			// The load writes only its own database: whatever ended it, the install's is as it was.
			return fmt.Errorf("%w %s", err, asWas("database"))
		}
	}
	inDB := func(base context.Context, timeout time.Duration, script, verb string, stream bool) ([]byte, error) {
		cctx, cancel := context.WithTimeout(base, timeout)
		defer cancel()
		cmd := Cmd{Args: append(in.composeBase(), "exec", "-T", d.Service, "sh", "-c", script, verb, d.Roles.Migrate, d.Name, maintenanceDB(d.Name)), Env: env.Environ(in.O.environ())}
		if stream {
			cmd.Stream = in.O.Log
		}
		return in.O.Docker.Run(cctx, cmd)
	}
	// The swap is short and never left half done: a context of its own, which neither the job's
	// deadline nor the daemon's stop cuts while it commits.
	firm := context.WithoutCancel(h.ctx)
	// From the database's swap until every volume is swapped in, the data is of two times: the
	// mark keeps the stack down and backups off, across a reboot too, until a restore finishes.
	split := in.path(volumesSplitFile)
	if len(staged) > 0 {
		if err := writePrivate(split, []byte(object+"\n")); err != nil {
			// A write that failed after its rename leaves it: one that cannot go keeps the
			// stack down, as it says.
			if rerr := os.Remove(split); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				halfSwapped = true
			}
			unstage()
			return fmt.Errorf("%w %s", err, asWas("data"))
		}
	}
	// A volumes-age-rclone backup has no database to swap in: its volumes are the whole of it.
	swapDB := func() error {
		if !pg.Dump {
			return nil
		}
		_, err := inDB(firm, 3*time.Minute, swapScript, "swap", true)
		return err
	}
	if err := swapDB(); err != nil {
		// The swap's one transaction either committed or not, whatever the exit: stowage_replaced,
		// which only its rename makes, tells which.
		out, qerr := inDB(firm, 30*time.Second, swappedCheck, "check", false)
		switch {
		case qerr != nil:
			// Committed or not, a restore again does it all (its load drops what this one
			// left). With volumes, the database may be the backup's beside volumes that are not:
			// the stack stays down, marked, until then.
			halfSwapped = halfSwapped || len(staged) > 0
			if !halfSwapped {
				return fmt.Errorf("swapping %s in: %w; whether it committed could not be read (%v): a database named stowage_replaced in %s's Postgres means it did — then `sudo %s provision` finishes the restore", object, err, qerr, in.R.Spec.Name, in.R.Ctl())
			}
			return fmt.Errorf("swapping %s in: %w; whether it committed could not be read (%v): a database named stowage_replaced in %s's Postgres means it did, and holds the data from before the restore, which a restore again drops — restore again to bring the backup back whole, its volumes included", object, err, qerr, in.R.Spec.Name)
		case strings.TrimSpace(string(out)) != "1":
			unstage()
			if hadSplit {
				// The volumes are still as an earlier restore left them.
				halfSwapped = true
				return fmt.Errorf("swapping %s in: %w (the database is as it was; the volumes still half restored: restore again)", object, err)
			}
			if err := os.Remove(split); err != nil && !errors.Is(err, os.ErrNotExist) {
				halfSwapped = true
				return fmt.Errorf("swapping %s in: the data is as it was, but %w: remove it, then a re-run of the installer brings the stack up", object, err)
			}
			return fmt.Errorf("swapping %s in: %w (the database is as it was)", object, err)
		}
		logf("the swap ended with %v, but committed: the backup is in place", err)
	}
	swapped = true
	dropReplaced = func() {
		// Optional, once the stack is up and provisioned: never holding either back, and with a
		// context of its own, which the load's long hour cannot have used up.
		if pg.Dump {
			if _, err := inDB(firm, 10*time.Minute, dropScript, "drop", true); err != nil {
				logf("the replaced database was not dropped (%v): the next restore drops stowage_replaced", err)
			}
		}
		// Bounded, and cut by the daemon's stop: the install's lock is held until it ends. One
		// left is removed by the next restore's staging.
		for _, v := range sortedKeys(staged) {
			dctx, cancel := context.WithTimeout(h.ctx, 6*step)
			if _, err := h.runnerShell(dctx, in, image, staged[v], false, nil, nil, dropVolumeScript); err != nil {
				logf("the volume %s keeps its data from before the restore in %s (%v): the next restore removes it", v, restoreReplaced, err)
			}
			cancel()
		}
	}
	// Each volume is swapped in by renames alone, its data moved aside rather than deleted, each
	// bounded (a hung runner never holds the install's lock), every one tried: one that fails
	// keeps what it holds, split between its root, its staging and its former data, and the
	// services stay stopped until a restore again.
	var failed []error
	for _, v := range sortedKeys(staged) {
		sctx, cancel := context.WithTimeout(firm, step)
		_, err := h.runnerShell(sctx, in, image, staged[v], false, nil, nil, swapVolumeScript)
		cancel()
		if err != nil {
			failed = append(failed, fmt.Errorf("the volume %s: %w", v, err))
		}
	}
	if len(failed) > 0 {
		halfSwapped = true
		what := "restored " + object + "'s database, but not"
		if !pg.Dump {
			what = "restoring " + object + ": not"
		}
		return fmt.Errorf("%s every volume was swapped in (%w; its files are split between its root, %s — the backup's — and %s — its own): the services stay stopped, restore again", what, errors.Join(failed...), restoreStage, restoreReplaced)
	}
	if err := os.Remove(split); err != nil && !errors.Is(err, os.ErrNotExist) {
		halfSwapped = true
		return fmt.Errorf("restored %s whole, but %w: remove it, then restore again", object, err)
	}
	halfSwapped = false
	// The data is loaded whole: what a --secrets install waited for is here, whatever comes next.
	// A marker that stays would leave the stack unjudged and the hook unrun: the restore fails.
	if in.restoreAwaited() {
		if err := in.removeAwaited(); err != nil {
			return fmt.Errorf("restored %s whole, but %w: the install still counts as awaiting its data, so its stack is neither judged nor provisioned; remove it, then `%s` starts the stack and judges it, then `%s` provisions it", object, err, in.rerunHint(), in.verbHint("provision"))
		}
		ended = true
	}
	logf("restored %s", object)
	return nil
}

// restoreFront puts the front's ACME account and certificates from the archive obj (its SHA-256
// sum when not empty) in the front's data volume, for the front a wait holds: a front container
// there (one started by hand) is removed first, as it would serve on from what it holds. A front
// volume not there yet gets nothing: the front asks its CA.
func (h *Hostd) restoreFront(ctx context.Context, in *Installer, env *EnvFile, st backupStore, stage, obj string, want objectDigest, ids []age.Identity, image string, logf func(string, ...any)) error {
	vol, err := in.stackVolume(ctx, env, FrontDataVolume, false)
	if err != nil {
		return fmt.Errorf("the front's certificates: %w", err)
	}
	if vol == "" {
		logf("the front's volume is not there: its certificates are not put back, the front asks its CA for them")
		return nil
	}
	if _, err := in.Compose(ctx, env, in.O.Log, "rm", "--stop", "--force", FrontService); err != nil {
		return fmt.Errorf("the front's certificates: %w", err)
	}
	logf("putting the front's ACME account and certificates back from %s", st.shown(obj))
	if err := h.fetchVerified(ctx, st, stage, obj, want, ids, func(plain io.Reader) error {
		_, err := h.runnerShell(ctx, in, image, vol, false, plain, nil, frontRestoreScript)
		return err
	}); err != nil {
		return fmt.Errorf("the front's certificates: %w", err)
	}
	return nil
}

// maxManifest bounds a backup's manifest: a project, a release and volume keys.
const maxManifest = 64 << 10

// checkManifest reads the volumes-age-rclone backup's manifest src, decrypted by ids (proven
// by want), and refuses one that is not of this release's project, release and volumes.
func (h *Hostd) checkManifest(ctx context.Context, st backupStore, stage, obj string, want objectDigest, ids []age.Identity, pg *providers.AgeRclone) error {
	src := st.shown(obj)
	var raw []byte
	if err := h.fetchVerified(ctx, st, stage, obj, want, ids, func(plain io.Reader) error {
		var err error
		raw, err = io.ReadAll(io.LimitReader(plain, maxManifest+1))
		return err
	}); err != nil {
		return err
	}
	var mf BackupManifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) > maxManifest || dec.Decode(&mf) != nil || !trailingSpace(dec) {
		return fmt.Errorf("%s is not a backup's manifest", src)
	}
	m := h.R.Manifest
	if v := (Version{m.ProjectVersion, m.Revision}); mf.Project != h.R.Spec.Name || mf.Release != v || !slices.Equal(mf.Volumes, pg.Volumes) {
		return fmt.Errorf("%s is the manifest of the volumes %s of %s %s, not of the volumes %s of %s %s", src, strings.Join(mf.Volumes, ", "), mf.Project, mf.Release, strings.Join(pg.Volumes, ", "), h.R.Spec.Name, v)
	}
	return nil
}

// trailingSpace reports whether dec has nothing left but white space.
func trailingSpace(dec *json.Decoder) bool {
	_, err := dec.Token()
	return err == io.EOF
}

// restoreStage is the directory, at a volume's root, a restore extracts the volume's archive into;
// restoreReplaced the one its swap moves the volume's former data into, deleted once the restore
// is done. volumeStepWait bounds, in Unit, a volume's swap (renames) and its staging's removal.
const (
	restoreStage    = ".stowage-restore"
	restoreReplaced = ".stowage-replaced"
	volumeStepWait  = 10 * 60
)

// archiveScript writes the volume's archive, a restore's two directories left out; stageScript
// removes what an earlier restore left of them, then extracts one archive (stdin) into the
// staging directory, made with the root's owner and mode (an archive's own root entry then sets
// them), the two names never extracted; unstageScript removes it; swapVolumeScript, renames
// alone, moves the volume's entries into the replaced directory, then the staging's into the
// root, which takes the archive's owner and mode; dropVolumeScript deletes the replaced data.
const (
	archiveScript = "tar -c -f - -C /v --exclude ./" + restoreStage + " --exclude ./" + restoreReplaced + " ."
	stageScript   = "rm -rf /v/" + restoreStage + " /v/" + restoreReplaced + " && mkdir /v/" + restoreStage +
		` && chown "$(stat -c %u:%g /v)" /v/` + restoreStage + ` && chmod "$(stat -c %a /v)" /v/` + restoreStage +
		" && tar -x -f - -C /v/" + restoreStage + " --exclude ./" + restoreStage + " --exclude ./" + restoreReplaced
	unstageScript    = "rm -rf /v/" + restoreStage
	swapVolumeScript = "cd /v && mkdir " + restoreReplaced + " && " +
		`for f in ./* ./.[!.]* ./..?*; do case "$f" in ./` + restoreStage + "|./" + restoreReplaced + `) continue ;; esac; if [ -e "$f" ] || [ -L "$f" ]; then mv -- "$f" ` + restoreReplaced + `/ || exit 1; fi; done && ` +
		"for f in ./" + restoreStage + "/* ./" + restoreStage + "/.[!.]* ./" + restoreStage + `/..?*; do if [ -e "$f" ] || [ -L "$f" ]; then mv -- "$f" . || exit 1; fi; done && ` +
		`chown "$(stat -c %u:%g ` + restoreStage + `)" . && chmod "$(stat -c %a ` + restoreStage + `)" . && rmdir ` + restoreStage
	dropVolumeScript = "rm -rf /v/" + restoreReplaced
)

// The front's ACME state is the two directories of Caddy's storage (its data volume's caddy/) that
// hold its ACME account and the certificates it was issued: acme/ and certificates/. Its locks
// and OCSP staples are fetched again, and pki/ is the internal mode's local CA, which the secrets
// export carries. frontArchiveScript writes the archive of those present (an archive of nothing,
// a tar's end alone, when neither is); frontRestoreScript extracts one (stdin) into a staging
// directory of its own, then replaces each directory the archive holds by its, given to the
// volume root's owner (the front's user), caddy/ made as that user's when absent, so Caddy writes
// in it as it would; whatever else the archive holds is dropped with the staging.
const (
	frontStage         = ".stowage-restore-front"
	frontArchiveScript = `cd /v && set -- && for d in caddy/acme caddy/certificates; do if [ -d "$d" ]; then set -- "$@" "./$d"; fi; done && ` +
		`if [ $# -eq 0 ]; then head -c 1024 /dev/zero; else tar -c -f - "$@"; fi`
	frontRestoreScript = `s=/v/` + frontStage + ` && rm -rf "$s" && mkdir "$s" && tar -x -f - -C "$s" && o="$(stat -c %u:%g /v)" && ` +
		`if [ ! -d /v/caddy ]; then mkdir /v/caddy && chown "$o" /v/caddy && chmod 700 /v/caddy; fi && ` +
		`for d in acme certificates; do if [ -d "$s/caddy/$d" ]; then chown -hR "$o" "$s/caddy/$d" && rm -rf "/v/caddy/$d" && mv "$s/caddy/$d" /v/caddy/ || exit 1; fi; done && rm -rf "$s"`
)

// restoreObjects is the directory, in the install's, a restore downloads each object into before it
// uses it (fetchVerified): root's alone, removed as the restore ends, and as the next one starts.
const restoreObjects = ".stowage-restore-objects"

// objectDigest is what proves an object a restore reads, SHA-256 in hex: stored is its bytes as
// stored (the install's record), holds what it holds once decrypted (the backup's seal). Both empty:
// nothing does (an object --unrecorded loads).
type objectDigest struct{ stored, holds string }

// fetchVerified downloads obj once, as stored (encrypted), into a file of its own in stage (0600),
// compares it with want, then decrypts that copy into use: what use reads is the copy that was
// checked, never a second download, and it reads none of one that differs. The copy is removed
// once use is done; a failure says whether the download, the digest or the identity was why.
func (h *Hostd) fetchVerified(ctx context.Context, st backupStore, stage, obj string, want objectDigest, ids []age.Identity, use func(io.Reader) error) error {
	f, got, done, err := st.fetch(ctx, stage, obj)
	if err != nil {
		return err
	}
	defer done()
	if want.stored != "" && got != want.stored {
		return changedObject(st.shown(obj), got, want.stored)
	}
	decrypt := func() (io.Reader, error) {
		plain, err := age.Decrypt(bufio.NewReader(f), ids...)
		if err != nil {
			return nil, fmt.Errorf("decrypting %s: %w (is the identity one of the backup's recipients?)", st.shown(obj), err)
		}
		return plain, nil
	}
	plain, err := decrypt()
	if err != nil {
		return err
	}
	if want.holds != "" {
		// Read whole before use reads any of it.
		sum := sha256.New()
		if _, err := io.Copy(sum, plain); err != nil {
			return fmt.Errorf("decrypting %s: %w", st.shown(obj), err)
		}
		if got := hex.EncodeToString(sum.Sum(nil)); got != want.holds {
			return changedObject(st.shown(obj), got, want.holds)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if plain, err = decrypt(); err != nil {
			return err
		}
	}
	return use(plain)
}

// changedObject is the refusal of src, whose SHA-256 is got, where the backup's record or its seal
// says want.
func changedObject(src, got, want string) error {
	return fmt.Errorf("%s is not the object this install's backup uploaded (its SHA-256 is %s, the backup recorded %s): whoever can write the destination changed it", src, got, want)
}

// checkDigests is what proves each of objects, the ones a restore of the backup object reads
// (names in st), by name, which fetchVerified compares each download with: the digest this
// install's backup recorded, else the one in the backup's seal (opened by ids, made under key, the install's backup key: the backup
// is this install's, or the one's whose secrets it was made with). An object a seal that proves the
// backup does not name is no part of it: refused. One with neither is refused, unless unrecorded:
// then it is loaded unchecked (said in the log, absent from the result). The refusal and the log
// say what --unrecorded vouches for in that object: trust's sentence of it. absent, when not empty,
// is the front's archive the restore would read and st does not hold: the log says whether the
// backup had it.
func (h *Hostd) checkDigests(ctx context.Context, st backupStore, stage, object string, objects []string, absent string, key []byte, ids []age.Identity, unrecorded bool, trust func(object string) string, logf func(string, ...any)) (map[string]objectDigest, error) {
	h.backupMu.Lock()
	rec, err := readDigests(h.O.Dir)
	h.backupMu.Unlock()
	if err != nil {
		return nil, err
	}
	// lost says what the restore goes on without: absent, which the backup had or never took. Not a
	// refusal: nothing unproven loads, and its way on would be --unrecorded, which lets the rest
	// load unproven too.
	lost := func(had bool) {
		switch {
		case absent == "":
		case had:
			logf("warning: %s is gone, and the backup had it: whoever can write the destination removed it, or a copy left it behind; the front asks its CA for its certificates again", st.shown(absent))
		default:
			logf("%s holds no archive of the front's certificates (%s): the front asks its CA for them", object, st.shown(absent))
		}
	}
	sums := map[string]objectDigest{}
	var unknown []string
	for _, o := range objects {
		if d, ok := rec[st.key(o)]; ok {
			sums[o] = objectDigest{stored: d.SHA256}
		} else {
			unknown = append(unknown, o)
		}
	}
	if len(unknown) == 0 {
		_, had := rec[st.key(absent)]
		lost(had)
		return sums, nil
	}
	sealed, why, err := h.readSeal(ctx, st, stage, object, key, ids, unrecorded)
	if err != nil {
		return nil, err
	}
	for _, o := range unknown {
		src := st.shown(o)
		sum, ok := sealed[o]
		switch {
		case ok:
			sums[o] = objectDigest{holds: sum}
		case sealed != nil:
			return nil, fmt.Errorf("%s is no part of the backup: its seal (%s) does not name it, so whoever can write the destination put it there", src, st.shown(sealObject(object)))
		case !unrecorded:
			return nil, fmt.Errorf("%s: this install recorded no digest of it, and %s, so nothing proves it is what one of its backups uploaded: with restore --unrecorded, %s; give it only for a backup you made", src, why, trust(o))
		default:
			logf("%s: no digest recorded (--unrecorded), and %s: %s", src, why, trust(o))
		}
	}
	if sealed != nil {
		logf("%s is proven by its seal, made under this install's backup key", st.shown(object))
	}
	_, had := sealed[absent]
	lost(had)
	return sums, nil
}

// restoreTrust is, for each object a restore of backup object of pg reads, what restore
// --unrecorded makes the operator vouch for in it when it has no digest, migrate being the role a
// dump loads as: a dump's statements, and the code it defines, run with that role's rights (a
// superuser in many stacks) through the load, the hook and the migrations after it; a volume's
// archive's files, owners and modes included, replace the volume's; the front's archive holds the
// ACME account and certificates the front then serves with; a volumes-age-rclone
// backup's manifest only names the release and the volumes, which the restore checks.
func restoreTrust(pg *providers.AgeRclone, object, migrate string) func(string) string {
	return func(o string) string {
		switch {
		case o == object && pg.Dump:
			return fmt.Sprintf("the dump is loaded unchecked, its statements running with the role %s's rights", migrate)
		case o == object:
			return "its manifest is read unchecked (the release and volumes it names are checked against this install's)"
		}
		for _, v := range pg.Volumes {
			if o == volumeObject(object, v) {
				return fmt.Sprintf("the archive is unpacked unchecked, its files, owners and modes included, replacing the volume %s's as they are", v)
			}
		}
		if o == frontObject(object) {
			return "the archive is unpacked unchecked into the front's volume: the ACME account and certificates it holds are the ones the front serves with"
		}
		return "it is read unchecked"
	}
}
