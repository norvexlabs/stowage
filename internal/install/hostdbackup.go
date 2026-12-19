package install

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"filippo.io/age"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/backup"
	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/providers"
)

// The VM's backups (a pg-age-rclone or volumes-age-rclone `backup`): the host daemon dumps the
// database inside its own service (pg_dump of the server's own version) and archives the volumes
// the backup lists, encrypts each to the operator's age recipients as it streams, and writes it
// to a store (hostdstore.go): the destination, through the backup runner (rclone, preloaded with
// the release), nothing written to the VM's disk; or, with keep_local and no destination, a
// directory of the install's on the host, which a tool reaching it over SSH pulls (hostdpull.go).
// The VM holds no key that decrypts a backup. Without a database (volumes-age-rclone), a manifest
// takes the dump's place as the backup's last object. The settings are the operator's, on the
// persistent partition; a systemd timer runs a backup on their schedule.
//
//	GET    /v1/backup/config  the settings, the rclone config only said to be set
//	POST   /v1/backup/config  {destination, rclone_config, recipients, retention_days, schedule,
//	                          profile, keep_local}: change them; a field left out keeps its value
//	DELETE /v1/backup/config  drop them: no backup runs
//	POST   /v1/backup         {profile, if_configured, output, recipients}: a backup job (202,
//	                          {job, target}); with if_configured, nothing (200, {skipped}) without
//	                          settings, before the install, or when the release runs no backup;
//	                          with output, one taken to be streamed out, settings or none
//	GET    /v1/backup/status  the settings, the timer's next run, the last backup
//	GET    /v1/backup/list    the destination's backups of this project, and those kept on the host
//	POST   /v1/backup/verify  write a probe to the destination: the settings reach it; a body of
//	                          /v1/backup/config's fields tries those over the saved settings (or
//	                          none), saving nothing

const (
	defaultBackupSchedule = kairos.BackupSchedule // the bundle's timer's
	defaultRetentionDays  = 30
	maxRetentionDays      = 3650
	maxRecipients         = 16
	maxRcloneConfig       = 32 << 10
	// maxBackupRequest bounds a request carrying backup settings or recipients: the rclone config
	// at its longest, JSON-escaped at its worst (6 bytes a byte: \u00XX), the recipients
	// (maxRecipientsBody), and the other fields' 64 KiB. A request within every field's limit is
	// never refused for its size; one past it is refused before it is read whole.
	maxBackupRequest = 6*maxRcloneConfig + maxRecipientsBody + 64<<10
	// backupTimeout bounds a backup (dump, upload, check and pruning); rcloneTimeout one of the
	// runner's short calls (list, verify).
	backupTimeout = time.Hour
	rcloneTimeout = time.Minute
	// scheduledBackupWait is how long, in Unit, the timer's run waits for a running job to end:
	// with the backup's own hour, within the unit's 75 minutes.
	scheduledBackupWait = 10 * 60
	// backupStopWait is how long the daemon's stop waits for a backup cut off to clean up and,
	// after it, a rollback stopped in its grace (its cancel journaled at once): the upload's runner
	// stopped with its grace then removed (runnerCutWait(runnerGrace)), then the deletion of what
	// it left and that of every object sent before it (cleanupContext), each bounded by rcloneTimeout and removed when cut (runnerCutWait(0)), then rollbackStopWait. The
	// hostd unit's TimeoutStopSec stays above it.
	backupStopWait = (runnerGrace + removeWait + pipeWait) + (pipeWait + removeWait + pipeWait) + 2*(rcloneTimeout+pipeWait+removeWait+pipeWait) + rollbackStopWait
	// rollbackStopWait is what a rollback stopped in its grace takes to journal its cancel.
	rollbackStopWait = 15 * time.Second
	// runnerGrace is how long a runner cut off has, after SIGTERM, to end (rclone aborting its
	// multipart upload) before Docker kills it.
	runnerGrace = 20 * time.Second
)

// BackupConfig is the backup settings file, root's alone.
type BackupConfig struct {
	// Destination is where backups go: an rclone remote of RcloneConfig, and a path in it.
	Destination  string `yaml:"destination"`
	RcloneConfig string `yaml:"rclone_config"`
	// operator: RcloneConfig is the one the request being served gives (only the operator's
	// socket takes one). A saved config is the operator's when its digest is BackupRcloneFile's.
	operator bool
	// Recipients are the age public keys a backup is encrypted to: any one's private key
	// decrypts it.
	Recipients []string `yaml:"recipients"`
	// RetentionDays: a backup of the same profile older than this is deleted after a backup; 0
	// keeps every one.
	RetentionDays int `yaml:"retention_days"`
	// Schedule is the timer's systemd calendar event.
	Schedule string `yaml:"schedule"`
	// Profile is the profile a scheduled backup takes.
	Profile string `yaml:"profile"`
	// KeepLocal, without a destination, keeps the profile's KeepLocal latest backups on the host
	// (LocalBackupsDir), which a tool reaching it over SSH pulls (`backup export`); 0 with one.
	KeepLocal int `yaml:"keep_local,omitempty"`
}

// BackupSettings is what GET /v1/backup/config answers: the settings, the rclone config's secrets
// left out.
type BackupSettings struct {
	Configured      bool   `json:"configured"`
	Destination     string `json:"destination,omitempty"`
	RcloneConfigSet bool   `json:"rclone_config_set"`
	// RcloneConfigFrom: operator (saved over the operator's socket), or unknown (never run until
	// the operator saves one).
	RcloneConfigFrom string   `json:"rclone_config_from,omitempty"`
	Recipients       []string `json:"recipients"`
	RetentionDays    int      `json:"retention_days"`
	Schedule         string   `json:"schedule"`
	Profile          string   `json:"profile"`
	// KeepLocal is how many of a profile's backups are kept on the host; 0: they go to the
	// destination.
	KeepLocal int `json:"keep_local,omitempty"`
	// Locked: the settings are the operator's; the app socket may not change them.
	Locked bool `json:"locked"`
	// Open: the operator lets the app socket change where the backups go, who decrypts them and
	// how long they are kept; without it, the app changes the schedule and the profile alone.
	Open bool `json:"open"`
	// Profiles are the ones the release declares.
	Profiles []string `json:"profiles"`
}

// BackupConfigRequest is POST /v1/backup/config's body: a field left out keeps its value
// (recipients: an empty list too).
type BackupConfigRequest struct {
	Destination   *string  `json:"destination,omitempty"`
	RcloneConfig  *string  `json:"rclone_config,omitempty"`
	Recipients    []string `json:"recipients,omitempty"`
	RetentionDays *int     `json:"retention_days,omitempty"`
	Schedule      *string  `json:"schedule,omitempty"`
	Profile       *string  `json:"profile,omitempty"`
	// KeepLocal above 0 keeps backups on the host, dropping the destination and its rclone config;
	// a destination given drops it.
	KeepLocal *int `json:"keep_local,omitempty"`
	// Lock locks (true) or unlocks the settings against the app socket; the operator's alone,
	// kept apart from the settings (BackupLockFile).
	Lock *bool `json:"lock,omitempty"`
	// Open opens (true) or closes to the app socket the settings that can lose the backups; the
	// operator's alone, kept apart from the settings (BackupOpenFile).
	Open *bool `json:"open,omitempty"`
}

// BackupRequest is POST /v1/backup's body.
type BackupRequest struct {
	Profile string `json:"profile,omitempty"` // default: the settings'
	// IfConfigured: without settings, do nothing rather than refuse (the timer's run).
	IfConfigured bool `json:"if_configured,omitempty"`
	// Metered runs the backup though the uplink in use is metered: the operator's alone.
	Metered bool `json:"metered,omitempty"`
	// Output takes the backup into the host's directory a single `GET /v1/backup/export?output=1`
	// then streams out (the operator's alone), settings or none: encrypted to Recipients, else
	// to the settings'.
	Output     bool     `json:"output,omitempty"`
	Recipients []string `json:"recipients,omitempty"`
}

// BackupRun is a backup that ran, the last one kept on the persistent partition.
type BackupRun struct {
	Object   string    `json:"object"`
	Profile  string    `json:"profile"`
	Release  Version   `json:"release"`
	Started  time.Time `json:"started"`
	Finished time.Time `json:"finished"`
	Bytes    int64     `json:"bytes,omitempty"`
	// Error is why it failed; empty when it succeeded. PruneError is why the pruning of older
	// backups failed, after a backup that succeeded.
	Error      string `json:"error,omitempty"`
	PruneError string `json:"prune_error,omitempty"`
}

// BackupStatus is what GET /v1/backup/status answers.
type BackupStatus struct {
	Settings BackupSettings `json:"settings"`
	// Next is the timer's next run, as systemd prints it; empty when it has none.
	Next    string     `json:"next,omitempty"`
	Running bool       `json:"running"`
	Last    *BackupRun `json:"last,omitempty"`
}

// BackupObject is one backup in the destination. DroppedProfile marks one of a profile the
// release's backup no longer declares: retention never prunes it.
type BackupObject struct {
	Name           string    `json:"name"`
	Size           int64     `json:"size"`
	Time           time.Time `json:"time"`
	DroppedProfile bool      `json:"dropped_profile,omitempty"`
	// Local: kept on the host (keep_local), not in the destination; `backup export` streams it.
	Local bool `json:"local,omitempty"`
}

// BackupFile and BackupLastFile hold the settings and the last backup, in the install's directory.
func BackupFile(dir string) string     { return filepath.Join(dir, "backup.yaml") }
func BackupLastFile(dir string) string { return filepath.Join(dir, "backup-last.json") }

// BackupLockFile marks the backup settings locked against the app socket. It is no part of the
// settings: removing them keeps it.
func BackupLockFile(dir string) string { return filepath.Join(dir, "backup-settings.lock") }

// BackupOpenFile marks the backup settings open: the app socket may also change the ones that can
// lose the backups (appGuarded). The lock wins over it; removing the settings keeps it.
func BackupOpenFile(dir string) string { return filepath.Join(dir, "backup-settings.open") }

// BackupRcloneFile holds the SHA-256 of the last rclone config the operator saved. rclone runs the
// programs its config names, as root: on the VM, a saved config whose digest is not this one (one
// an app saved through its socket before that was refused, or saved before the digest was kept)
// is never run. It is no part of the settings, which an older release decodes strictly.
func BackupRcloneFile(dir string) string { return filepath.Join(dir, "backup-rclone.sha256") }

// BackupDigestsFile holds the SHA-256 of each object this install's backups uploaded, as the
// destination held it once checked, by the object's path there (the destination, then its name:
// the same name in another destination is another object): a restore loads only an object whose
// bytes match its record (or, told to, one it finds no record of). Root's alone, on the
// persistent partition; it keeps the newest maxDigests objects, within maxDigestsBytes.
func BackupDigestsFile(dir string) string { return filepath.Join(dir, "backup-digests.json") }

// maxDigests bounds the objects BackupDigestsFile records (a daily backup of a dump and three
// volumes over two and a half years); maxDigestsBytes bounds the file, as written and as read.
const (
	maxDigests      = 4096
	maxDigestsBytes = 2 << 20
)

// backupDigest is one object's record: its ciphertext's SHA-256, hex, and when it was recorded.
type backupDigest struct {
	SHA256 string    `json:"sha256"`
	Time   time.Time `json:"time"`
}

// readDigests is BackupDigestsFile's records by object name (none: empty), strictly read; the
// caller holds backupMu.
func readDigests(dir string) (map[string]backupDigest, error) {
	path := BackupDigestsFile(dir)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]backupDigest{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxDigestsBytes+1))
	if err != nil {
		return nil, err
	}
	var rec map[string]backupDigest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) > maxDigestsBytes || dec.Decode(&rec) != nil || !trailingSpace(dec) {
		return nil, fmt.Errorf("%s is not the backups' digests: remove it (a restore of a backup it recorded then needs --unrecorded)", path)
	}
	if rec == nil { // `null`: none
		rec = map[string]backupDigest{}
	}
	return rec, nil
}

// recordDigests adds sums (an object's path in its destination to its SHA-256) to
// BackupDigestsFile, recorded at at, keeping the newest maxDigests within maxDigestsBytes: the
// oldest go first, so a file written always reads back (readDigests).
func (h *Hostd) recordDigests(sums map[string]string, at time.Time) error {
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	rec, err := readDigests(h.O.Dir)
	if err != nil {
		return err
	}
	for name, sum := range sums {
		rec[name] = backupDigest{SHA256: sum, Time: at.UTC()}
	}
	names := sortedKeys(rec)
	// Oldest first, by name within a time: the order is the file's, whatever the map's.
	sort.SliceStable(names, func(i, j int) bool { return rec[names[i]].Time.Before(rec[names[j]].Time) })
	// The file's size is each entry's ("name":{…}, a comma between two) within its braces.
	size := map[string]int{}
	total := 1
	for _, n := range names {
		k, err := json.Marshal(n)
		if err != nil {
			return err
		}
		v, err := json.Marshal(rec[n])
		if err != nil {
			return err
		}
		size[n] = len(k) + 1 + len(v) + 1
		total += size[n]
	}
	for len(names) > 0 && (len(names) > maxDigests || total > maxDigestsBytes) {
		total -= size[names[0]]
		delete(rec, names[0])
		names = names[1:]
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if len(raw) > maxDigestsBytes {
		return fmt.Errorf("the backups' digests take %d bytes, over %d", len(raw), maxDigestsBytes)
	}
	return writePrivate(BackupDigestsFile(h.O.Dir), raw)
}

// rcloneOperator and rcloneUnknown are BackupSettings.RcloneConfigFrom's values.
const (
	rcloneOperator = "operator"
	rcloneUnknown  = "unknown"
)

// remoteName is an rclone remote's name: a section of its config.
var remoteName = regexp.MustCompile(`^[A-Za-z0-9_+@][A-Za-z0-9_.+@ -]{0,63}$`)

// pgBackup is the release's pg-age-rclone or volumes-age-rclone backup; a 409 when it declares
// none, when the OS carries no runner, or when a pg-age-rclone backup has no database to dump.
func (h *Hostd) pgBackup() (*providers.AgeRclone, error) {
	s := h.R.Spec
	if !providers.RunsBackups(s) {
		return nil, fail(http.StatusConflict, "%s declares no %s or %s backup: the install runs none", s.Name, providers.VMBackup, providers.VolumesBackup)
	}
	pg, err := providers.DecodeBackup(s.Backup)
	if err != nil {
		return nil, err
	}
	if pg.Dump && !s.HasDatabase() {
		return nil, fail(http.StatusConflict, "%s %s has no database: its %s backup has nothing to dump", s.Name, h.R.Manifest.ProjectVersion, providers.VMBackup)
	}
	if h.R.Manifest.Artifacts.Images[backup.Key] == "" {
		return nil, fail(http.StatusConflict, "this release carries no backup runner")
	}
	return pg, nil
}

// readBackup strictly decodes the settings and checks them; none is nil.
func (h *Hostd) readBackup(pg *providers.AgeRclone) (*BackupConfig, error) {
	c, err := h.decodeBackup()
	if err != nil || c == nil {
		return c, err
	}
	if _, err := validBackup(*c, pg); err != nil {
		return nil, fmt.Errorf("%s: %w (`%s backup config` changes it)", BackupFile(h.O.Dir), err, h.R.Ctl())
	}
	return c, nil
}

// decodeBackup strictly decodes the settings, unchecked: a change starts from them though a
// newer release no longer has their profile.
func (h *Hostd) decodeBackup() (*BackupConfig, error) {
	path := BackupFile(h.O.Dir)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c BackupConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w (`%s backup config --remove` drops it)", path, err, h.R.Ctl())
	}
	return &c, nil
}

// writeBackup records c, root's alone.
func (h *Hostd) writeBackup(c BackupConfig) error {
	raw, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	head := fmt.Sprintf("# %s's backup settings, which `%s backup config` changes. The rclone config holds the destination's credentials.\n", h.R.Spec.Name, h.R.Ctl())
	return writePrivate(BackupFile(h.O.Dir), append([]byte(head), raw...))
}

// validBackup checks settings complete and well-formed, and returns their recipients. The
// schedule's syntax is systemd's to judge (checkSchedule).
func validBackup(c BackupConfig, pg *providers.AgeRclone) ([]age.Recipient, error) {
	if err := validTarget(c); err != nil {
		return nil, err
	}
	if err := validSchedule(c.Schedule); err != nil {
		return nil, err
	}
	if _, ok := pg.Profiles[c.Profile]; !ok {
		return nil, fmt.Errorf("profile %q is not one of the release's: %s", c.Profile, strings.Join(sortedKeys(pg.Profiles), ", "))
	}
	return parseRecipients(c.Recipients, maxRecipients)
}

// validTarget checks where the settings put backups: a destination and its rclone config, or the
// host (keep_local), never both.
func validTarget(c BackupConfig) error {
	if c.KeepLocal != 0 {
		switch {
		case c.KeepLocal < 0 || c.KeepLocal > maxKeepLocal:
			return fmt.Errorf("keep_local %d: 1 to %d backups kept on the host", c.KeepLocal, maxKeepLocal)
		case c.Destination != "" || c.RcloneConfig != "":
			return errors.New("keep_local keeps the backups on the host, without a destination: drop the destination and its rclone config, or keep_local")
		}
		return nil
	}
	remote, path, ok := strings.Cut(c.Destination, ":")
	sections := rcloneSections(c.RcloneConfig)
	local := localTarget(sections, remote, map[string]bool{})
	switch {
	case c.Destination == "":
		return errors.New("a destination is required, an rclone remote and a path (remote:path), or keep_local, which keeps the backups on the host")
	case !ok || !remoteName.MatchString(remote):
		return fmt.Errorf("destination %q must be an rclone remote of the rclone config and a path, remote:path", c.Destination)
	case len(c.Destination) > 1024 || strings.ContainsFunc(path, isControl):
		return errors.New("destination: at most 1024 bytes, no control character")
	case c.RcloneConfig == "":
		return errors.New("the rclone config is required: it defines the destination's remote and its credentials")
	case len(c.RcloneConfig) > maxRcloneConfig || strings.ContainsRune(c.RcloneConfig, 0):
		return fmt.Errorf("the rclone config: at most %d bytes, no NUL", maxRcloneConfig)
	case sections[remote] == nil:
		return fmt.Errorf("the rclone config defines no remote %q (its sections: %s)", remote, strings.Join(sortedKeys(sections), ", "))
	case local != "":
		return fmt.Errorf("the remote %s writes to %s: rclone runs in a container removed after each run, so a backup there would be lost; give a destination reachable from outside the host's containers (SFTP, S3, …), or keep the backups on the host with keep_local", remote, local)
	case c.RetentionDays < 0 || c.RetentionDays > maxRetentionDays:
		return fmt.Errorf("retention_days %d: 0 (keep every backup) to %d", c.RetentionDays, maxRetentionDays)
	}
	return nil
}

// validSchedule refuses a schedule a unit file cannot hold as it is; its syntax is systemd's to
// judge (checkSchedule).
func validSchedule(s string) error {
	if s == "" || len(s) > 256 || strings.ContainsFunc(s, isControl) || strings.ContainsAny(s, `%\`) {
		return fmt.Errorf("schedule %q: a systemd calendar event (e.g. %q), at most 256 bytes, without %% or \\", s, defaultBackupSchedule)
	}
	return nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// rcloneSections is an rclone config's sections, its remotes, by name: each one's keys and values.
func rcloneSections(conf string) map[string]map[string]string {
	out := map[string]map[string]string{}
	var cur map[string]string
	for _, l := range strings.Split(conf, "\n") {
		l = strings.TrimSpace(l)
		if len(l) > 2 && l[0] == '[' && l[len(l)-1] == ']' {
			cur = map[string]string{}
			out[strings.TrimSpace(l[1:len(l)-1])] = cur
			continue
		}
		if k, v, ok := strings.Cut(l, "="); ok && cur != nil && !strings.HasPrefix(l, "#") && !strings.HasPrefix(l, ";") {
			cur[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// localTarget says what an rclone remote of sections writes to on the filesystem of the
// container rclone runs in (or its memory): a `local` or `memory` remote (on the fly too), a bare
// path, or a remote leading to one through
// the remotes wrapping another (alias, crypt, chunker, compress, hasher… by `remote`) or several
// (union, combine, by `upstreams`); "" for none. seen holds the remotes followed.
func localTarget(sections map[string]map[string]string, remote string, seen map[string]bool) string {
	s, ok := sections[remote]
	if !ok || seen[remote] {
		return ""
	}
	seen[remote] = true
	if t := s["type"]; t == "local" || t == "memory" {
		return "the " + t + " remote " + remote
	}
	targets := []string{s["remote"]}
	for _, u := range strings.Fields(s["upstreams"]) {
		if s["type"] == "combine" {
			_, u, _ = strings.Cut(u, "=")
		}
		for _, mode := range []string{":ro", ":nc", ":writeback"} {
			u = strings.TrimSuffix(u, mode)
		}
		targets = append(targets, u)
	}
	for _, t := range targets {
		name, _, colon := strings.Cut(t, ":")
		switch {
		case t == "":
		case strings.HasPrefix(t, ":"):
			// An on-the-fly remote, :backend[,options]:path.
			if b, _, _ := strings.Cut(strings.TrimPrefix(t, ":"), ":"); slices.Contains([]string{"local", "memory"}, strings.SplitN(b, ",", 2)[0]) {
				return "the path " + t
			}
		case !colon || strings.ContainsAny(name, "/\\"):
			return "the path " + t
		default:
			if l := localTarget(sections, name, seen); l != "" {
				return l
			}
		}
	}
	return ""
}

// backupSettings is what GET /v1/backup/config shows of c (nil: none).
func (h *Hostd) backupSettings(c *BackupConfig, pg *providers.AgeRclone) BackupSettings {
	locked, open, from := h.settingsLocked(), h.settingsOpen(), h.rcloneFrom(c)
	s := BackupSettings{Recipients: []string{}, RetentionDays: defaultRetentionDays, Schedule: defaultBackupSchedule, Profile: pg.Default, Profiles: sortedKeys(pg.Profiles), Locked: locked, Open: open}
	if c != nil {
		s = BackupSettings{Configured: true, Destination: c.Destination, RcloneConfigSet: c.RcloneConfig != "", RcloneConfigFrom: from, Recipients: c.Recipients,
			RetentionDays: c.RetentionDays, Schedule: c.Schedule, Profile: c.Profile, KeepLocal: c.KeepLocal, Profiles: s.Profiles, Locked: locked, Open: open}
	}
	return s
}

// rcloneFrom says who saved c's rclone config: the operator, when the request gives it or its
// digest is the one the operator's last save kept; on Docker always, as it has no app socket.
func (h *Hostd) rcloneFrom(c *BackupConfig) string {
	switch {
	case c == nil || c.RcloneConfig == "":
		return ""
	case c.operator || h.Docker:
		return rcloneOperator
	}
	raw, err := os.ReadFile(BackupRcloneFile(h.O.Dir))
	if err == nil && strings.TrimSpace(string(raw)) == rcloneDigest(c.RcloneConfig) {
		return rcloneOperator
	}
	return rcloneUnknown
}

func rcloneDigest(conf string) string {
	sum := sha256.Sum256([]byte(conf))
	return hex.EncodeToString(sum[:])
}

// settingsLocked is whether the operator locked the settings (BackupLockFile): a lock it
// cannot read counts as one.
func (h *Hostd) settingsLocked() bool {
	_, err := os.Stat(BackupLockFile(h.O.Dir))
	return !errors.Is(err, os.ErrNotExist)
}

// settingsOpen is whether the operator opened the settings (BackupOpenFile): a mark that cannot be
// read as a file is none.
func (h *Hostd) settingsOpen() bool {
	fi, err := os.Stat(BackupOpenFile(h.O.Dir))
	return err == nil && fi.Mode().IsRegular()
}

// setLock sets the lock, or removes it.
func (h *Hostd) setLock(on bool) error {
	return setMark(BackupLockFile(h.O.Dir), on, "the backup settings are the operator's: `backup config --unlock` takes the lock off\n")
}

// setOpen opens the settings, or closes them.
func (h *Hostd) setOpen(on bool) error {
	return setMark(BackupOpenFile(h.O.Dir), on, "the app socket may change the backups' destination, recipients and retention too: `backup config --close` leaves it the schedule and the profile\n")
}

// setMark makes the file path, holding text, or removes it.
func setMark(path string, on bool, text string) error {
	if !on {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeAtomic(path, strings.NewReader(text), 0o600, nil)
}

// setMarks applies what req asks of the marks that keep the app from the settings: before a save,
// those that keep it from more; after it (or alone), those that let it change more. A request
// refused or cut halfway so leaves the app no more than it had.
func (h *Hostd) setMarks(req BackupConfigRequest, tighter bool) error {
	if req.Lock != nil && *req.Lock == tighter {
		if err := h.setLock(*req.Lock); err != nil {
			return err
		}
	}
	if req.Open != nil && *req.Open != tighter {
		return h.setOpen(*req.Open)
	}
	return nil
}

// appAllowed are the settings the app socket changes when the operator opened no more: every
// other one can lose the backups, or hand them to another. Kept on the host, a backup more deletes
// the oldest, so when they run is guarded too (and a run itself: appRuns).
func appAllowed(was BackupConfig) []string {
	if was.KeepLocal > 0 {
		return []string{"profile"}
	}
	return []string{"schedule", "profile"}
}

// appRuns refuses the app a backup while the backups are kept on the host (keep_local), unless the
// operator opened the settings: each one deletes the oldest.
func (h *Hostd) appRuns() error {
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	cur, err := h.decodeBackup()
	if err != nil || cur == nil || cur.KeepLocal == 0 || h.settingsOpen() && !h.settingsLocked() {
		return err
	}
	return refuseAs(http.StatusForbidden, "", "the backups are kept on the host, the %d latest: one more deletes the oldest, so it is the operator's, backup run over SSH (or backup config --open)", cur.KeepLocal)
}

// appRefused is why the app may not make of was the settings c (nil: it may): locked, no change at
// all; not open, no change but appAllowed's.
func (h *Hostd) appRefused(was, c BackupConfig) error {
	changed := backupChanges(was, c)
	if len(changed) == 0 {
		return nil
	}
	if h.settingsLocked() {
		return fail(http.StatusForbidden, "the backup settings are locked: the operator changes them, backup config over SSH")
	}
	if h.settingsOpen() {
		return nil
	}
	changed = slices.DeleteFunc(changed, func(s string) bool { return slices.Contains(appAllowed(was), s) })
	if len(changed) == 0 {
		return nil
	}
	return fail(http.StatusForbidden, "%s: the operator's to change, backup config over SSH (backup config --open lets the app change the destination, the recipients and the retention too)", strings.Join(changed, ", "))
}

// setsAny is whether req changes a setting (Lock and Open are none).
func (req BackupConfigRequest) setsAny() bool {
	return req.Destination != nil || req.RcloneConfig != nil || len(req.Recipients) > 0 || req.RetentionDays != nil || req.Schedule != nil || req.Profile != nil || req.KeepLocal != nil
}

// sameRecipients is whether a and b are one set of keys, whatever their order.
func sameRecipients(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

func (h *Hostd) backupConfig(w http.ResponseWriter, r *http.Request) {
	pg, err := h.pgBackup()
	if err != nil {
		replyErr(w, err)
		return
	}
	c, err := h.readBackup(pg)
	if err != nil {
		replyErr(w, err)
		return
	}
	reply(w, http.StatusOK, h.backupSettings(c, pg))
}

func (h *Hostd) setBackupConfig(w http.ResponseWriter, r *http.Request) {
	var req BackupConfigRequest
	if err := decodeBodyUpTo(w, r, &req, maxBackupRequest); err != nil {
		replyErr(w, err)
		return
	}
	pg, err := h.pgBackup()
	if err != nil {
		replyErr(w, err)
		return
	}
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	cur, err := h.decodeBackup()
	if err != nil {
		replyErr(w, err)
		return
	}
	// Through the app socket, a setting the app may not change stays as it is (a console saving its
	// whole form unchanged passes): what it may change is the operator's to say.
	app := fromApp(r)
	if app && (req.Lock != nil || req.Open != nil) {
		replyErr(w, fail(http.StatusForbidden, "what the app may change of the backup settings is the operator's to say: backup config --lock, --unlock, --open or --close over SSH"))
		return
	}
	if err := appRclone(app, req); err != nil {
		replyErr(w, err)
		return
	}
	was, c := mergeBackup(cur, BackupConfigRequest{}, pg), mergeBackup(cur, req, pg)
	if app {
		if err := h.appRefused(was, c); err != nil {
			replyErr(w, err)
			return
		}
	}
	if (req.Lock != nil || req.Open != nil) && !req.setsAny() {
		for _, tighter := range []bool{true, false} {
			if err := h.setMarks(req, tighter); err != nil {
				replyErr(w, err)
				return
			}
		}
		reply(w, http.StatusOK, h.backupSettings(cur, pg))
		return
	}
	if _, err := validBackup(c, pg); err != nil {
		replyErr(w, refuseRequest(err))
		return
	}
	if err := h.checkSchedule(r.Context(), c.Schedule); err != nil {
		replyErr(w, err)
		return
	}
	if err := h.setMarks(req, true); err != nil {
		replyErr(w, err)
		return
	}
	// The digest is written before the settings: a save cut between them leaves a config whose
	// digest is not the one kept, which is never run.
	if c.operator {
		if err := writeAtomic(BackupRcloneFile(h.O.Dir), strings.NewReader(rcloneDigest(c.RcloneConfig)+"\n"), 0o600, nil); err != nil {
			replyErr(w, err)
			return
		}
	}
	if err := h.writeBackup(c); err != nil {
		replyErr(w, err)
		return
	}
	if changed := backupChanges(was, c); app && len(changed) > 0 {
		// The operator reads what the app changed in the journal (`events`).
		if _, err := h.event(originOf(r).change(Event{Kind: evBackupConfig, Reason: "changed through the app socket: " + strings.Join(changed, ", ")})); err != nil {
			h.O.logf("backup settings: the event: %v", err)
		}
	}
	if err := h.applySchedule(r.Context(), &c); err != nil {
		replyErr(w, fmt.Errorf("the settings are saved, but the timer did not take the schedule: %w", err))
		return
	}
	if err := h.setMarks(req, false); err != nil {
		replyErr(w, fmt.Errorf("the settings are saved and applied, but the app may change no more of them than before: %w", err))
		return
	}
	reply(w, http.StatusOK, h.backupSettings(&c, pg))
}

// mergeBackup is the settings req makes of cur (nil: none yet, the defaults): a field req leaves
// out keeps its value.
func mergeBackup(cur *BackupConfig, req BackupConfigRequest, pg *providers.AgeRclone) BackupConfig {
	c := BackupConfig{RetentionDays: defaultRetentionDays, Schedule: defaultBackupSchedule, Profile: pg.Default}
	if cur != nil {
		c = *cur
	}
	// One target at a time: a destination given drops keep_local, keep_local given drops the
	// destination and its rclone config.
	if req.Destination != nil {
		c.Destination, c.KeepLocal = *req.Destination, 0
	}
	if req.RcloneConfig != nil {
		c.RcloneConfig, c.operator = *req.RcloneConfig, true
	}
	if req.KeepLocal != nil {
		c.KeepLocal = *req.KeepLocal
		if c.KeepLocal != 0 && req.Destination == nil && req.RcloneConfig == nil {
			c.Destination, c.RcloneConfig = "", ""
		}
	}
	if len(req.Recipients) > 0 {
		c.Recipients = req.Recipients
	}
	if req.RetentionDays != nil {
		c.RetentionDays = *req.RetentionDays
	}
	if req.Schedule != nil {
		c.Schedule = *req.Schedule
	}
	if req.Profile != nil {
		c.Profile = *req.Profile
	}
	return c
}

// backupChanges names the settings c changes of was (the defaults when none are saved yet), the
// secrets by name only.
func backupChanges(was, c BackupConfig) []string {
	var out []string
	for _, f := range []struct {
		name    string
		changed bool
	}{
		{"destination", was.Destination != c.Destination}, {"rclone_config", was.RcloneConfig != c.RcloneConfig},
		{"recipients", !sameRecipients(was.Recipients, c.Recipients)}, {"retention_days", was.RetentionDays != c.RetentionDays},
		{"schedule", was.Schedule != c.Schedule}, {"profile", was.Profile != c.Profile}, {"keep_local", was.KeepLocal != c.KeepLocal},
	} {
		if f.changed {
			out = append(out, f.name)
		}
	}
	return out
}

func (h *Hostd) removeBackupConfig(w http.ResponseWriter, r *http.Request) {
	pg, err := h.pgBackup()
	if err != nil {
		replyErr(w, err)
		return
	}
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	for _, path := range []string{BackupFile(h.O.Dir), BackupRcloneFile(h.O.Dir)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			replyErr(w, err)
			return
		}
	}
	if err := h.applySchedule(r.Context(), nil); err != nil {
		replyErr(w, err)
		return
	}
	reply(w, http.StatusOK, h.backupSettings(nil, pg))
}

// checkSchedule asks systemd whether s is a calendar event it reads.
func (h *Hostd) checkSchedule(ctx context.Context, s string) error {
	if h.Docker && !h.systemdHost() {
		return nil // no timer takes it: kept, unchecked
	}
	if _, err := h.Host.Run(ctx, Cmd{Args: []string{"systemd-analyze", "calendar", "--iterations", "1", "--", s}}); err != nil {
		// systemd judged it (it exited saying it cannot parse it): refused; the check that did not
		// run, that a signal cut (ExitCode -1) or that failed otherwise (an option an older
		// systemd-analyze lacks), a failure.
		if ec := (interface{ ExitCode() int })(nil); errors.As(err, &ec) && ec.ExitCode() > 0 && strings.Contains(err.Error(), "Failed to parse calendar specification") {
			return refuseAs(http.StatusBadRequest, "", "schedule %q is not a systemd calendar event (e.g. %q): %v", s, defaultBackupSchedule, err)
		}
		return fail(http.StatusInternalServerError, "schedule %q: systemd-analyze could not check it: %v", s, err)
	}
	return nil
}

// backupTimer is the timer that runs the scheduled backup.
func (h *Hostd) backupTimer() string {
	if h.Docker {
		return installUnit(h.R.Spec.Name, "backup", h.O.Dir) + ".timer"
	}
	return h.R.Spec.Name + "-backup.timer"
}

// applySchedule runs the timer on c's schedule, or stops it (nil). The timer is never enabled:
// the daemon starts it, at each start and change, once the schedule's runtime drop-in is
// written (the bundle's unit has the default), so no boot runs it on a schedule not the
// operator's.
func (h *Hostd) applySchedule(ctx context.Context, c *BackupConfig) error {
	if h.Docker {
		return h.dockerSchedule(ctx, c)
	}
	// A host without the timer (the daemon off the VM) has none to run.
	if st, err := unitState(ctx, h.Host, h.backupTimer()); err != nil {
		return err
	} else if st == noBootUnit {
		return nil
	}
	dir := filepath.Join(cmp.Or(h.Systemd, "/run/systemd/system"), h.backupTimer()+".d")
	file := filepath.Join(dir, "schedule.conf")
	if c == nil || c.Schedule == defaultBackupSchedule {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte("[Timer]\nOnCalendar=\nOnCalendar="+c.Schedule+"\n"), 0o644); err != nil {
			return err
		}
	}
	if _, err := h.Host.Run(ctx, Cmd{Args: []string{"systemctl", "daemon-reload"}}); err != nil {
		return err
	}
	verb := "restart"
	if c == nil {
		verb = "stop"
	}
	_, err := h.Host.Run(ctx, Cmd{Args: []string{"systemctl", verb, h.backupTimer()}})
	return err
}

// backupResume starts the timer on the settings' schedule as the daemon starts; without
// settings, the timer is left stopped.
func (h *Hostd) backupResume() {
	if _, err := h.pgBackup(); err != nil {
		return
	}
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	// Settings this release no longer reads still start the timer: its runs then fail, and say
	// why, rather than stop unseen.
	c, err := h.decodeBackup()
	if err != nil {
		h.O.logf("backup settings: %v", err)
		c = &BackupConfig{Schedule: defaultBackupSchedule}
	}
	if c != nil && c.Schedule != defaultBackupSchedule {
		// A schedule judged wrong falls back to the default; one the check could not judge (it
		// did not run, a signal cut it) is kept, as its config was checked when it was saved.
		err, judged := validSchedule(c.Schedule), true
		if err == nil {
			err = h.checkSchedule(h.ctx, c.Schedule)
			_, judged = Refusal(err)
		}
		switch {
		case err != nil && judged:
			h.O.logf("backup schedule: %v: the timer runs on the default, %s", err, defaultBackupSchedule)
			c = &BackupConfig{Schedule: defaultBackupSchedule}
		case err != nil:
			h.O.logf("backup schedule: %v: the timer keeps it, unchecked", err)
		}
	}
	if c != nil {
		if err := h.applySchedule(h.ctx, c); err != nil {
			h.O.logf("backup schedule: %v", err)
		}
	}
}

// A backup's last object, which names it: a pg-age-rclone backup's dump, a volumes-age-rclone
// backup's manifest. ownSuffixes matches both, as rclone's filter does.
const (
	dumpSuffix     = ".pgdump.age"
	manifestSuffix = ".manifest.age"
	ownSuffixes    = `{{\.(pgdump|manifest)\.age}}`
)

// lastSuffix is the suffix of pg's backups' last object.
func lastSuffix(pg *providers.AgeRclone) string {
	if pg.Dump {
		return dumpSuffix
	}
	return manifestSuffix
}

// backupProvider names pg's provider.
func backupProvider(pg *providers.AgeRclone) string {
	if pg.Dump {
		return providers.VMBackup
	}
	return providers.VolumesBackup
}

// backupBase is a backup's name without its last object's suffix, and whether name is a backup's
// last object.
func backupBase(name string) (string, bool) {
	if base, ok := strings.CutSuffix(name, dumpSuffix); ok {
		return base, true
	}
	return strings.CutSuffix(name, manifestSuffix)
}

// backupObject names a backup: the project, the profile, when (UTC) and the release it was taken
// from, which a restore needs, then pg's last object's suffix.
func backupObject(name, profile string, at time.Time, v Version, pg *providers.AgeRclone) string {
	return fmt.Sprintf("%s-%s-%s-%s-r%d%s", name, profile, at.UTC().Format("20060102T150405Z"), v.Version, v.Revision, lastSuffix(pg))
}

// BackupManifest is a volumes-age-rclone backup's last object, encrypted as its archives are: the
// project, the release it was taken from and the volumes archived beside it. A restore decrypts it
// first, before anything stops.
type BackupManifest struct {
	Project string   `json:"project"`
	Release Version  `json:"release"`
	Volumes []string `json:"volumes"`
}

// ownBackups is the rclone filter of a profile's backups: the project's, by their name's
// timestamp (a profile is letters and digits, so another project's name never matches).
// anyProfile is every profile's, those a later release dropped included.
const anyProfile = `{{[a-z0-9]+}}` // no "}}" inside: rclone ends a regexp at the first

func ownBackups(name, profile string) string {
	return name + "-" + profile + `-{{\d{8}T\d{6}Z}}-*` + ownSuffixes
}

// backupProfile is the profile in the name of one of the project name's backups (ownBackups):
// letters and digits between the project's name and the time.
func backupProfile(name, obj string) string {
	profile, _, _ := strings.Cut(strings.TrimPrefix(obj, name+"-"), "-")
	return profile
}

// composeKV is a compose mapping as key=value entries: a mapping's sorted by key, a list's as
// listed.
func composeKV(v any) []string {
	var out []string
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			out = append(out, k+"="+fmt.Sprint(cmp.Or(v[k], any(""))))
		}
	case []any:
		for _, e := range v {
			out = append(out, fmt.Sprint(e))
		}
	}
	return out
}

// archiveSuffix ends the name of a volume's archive (volumeObject) and of the front's.
const archiveSuffix = ".tar.age"

// isPart reports whether name is an object a backup has beside its last one: an archive, or its
// seal. It goes with its backup: listed never, pruned once the last object is gone.
func isPart(name string) bool {
	return strings.HasSuffix(name, archiveSuffix) || strings.HasSuffix(name, sealSuffix)
}

// ownParts is the rclone filter of a profile's backups' parts (isPart).
func ownParts(name, profile string) string {
	return name + "-" + profile + `-{{\d{8}T\d{6}Z}}-*{{\.(tar|seal)\.age}}`
}

// volumeObject names the archive of the volume vol beside the backup obj: obj's name, the volume
// in place of the dump or the manifest.
func volumeObject(obj, vol string) string {
	base, _ := backupBase(obj)
	return base + "." + vol + archiveSuffix
}

// frontObject names the archive of the front's ACME account and certificates beside the backup
// obj, as a volume's: its data volume's name in the volume's place. Lint keeps names starting
// stowage- from the project's volumes, so it is never a volume's archive.
func frontObject(obj string) string { return volumeObject(obj, FrontDataVolume) }

// frontACME reports whether the install's backups take its front's ACME account and certificates
// (frontObject): its release runs backups, and its front gets its certificates from an ACME CA
// (acme, dns-cloudflare). In another mode they hold nothing a restore needs: the internal mode's
// local CA travels in the secrets export.
func (in *Installer) frontACME(env *EnvFile) bool {
	mode, _ := env.Get("STOWAGE_TLS_MODE")
	return in.R.Spec.HasFront() && acmeMode(mode) && providers.RunsBackups(in.R.Spec)
}

// stackVolume is the Docker volume of the stack's compose volume key: the one Compose labelled as
// the project's, else the one named as Compose names it, when it exists and is the stack's. When
// there is none it is "", unless create: then it is made as the compose file declares it.
func (in *Installer) stackVolume(ctx context.Context, env *EnvFile, key string, create bool) (string, error) {
	project, _ := env.Get("COMPOSE_PROJECT_NAME")
	if project == "" {
		return "", fmt.Errorf("%s records no COMPOSE_PROJECT_NAME: its volumes cannot be found", in.path(envName))
	}
	labels := []string{"com.docker.compose.project=" + project, "com.docker.compose.volume=" + key}
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"volume", "ls", "--filter", "label=" + labels[0], "--filter", "label=" + labels[1], "--format", "{{.Name}}"}})
	if err != nil {
		return "", fmt.Errorf("listing the volumes: %w", err)
	}
	switch names := strings.Fields(string(out)); len(names) {
	case 0:
	case 1:
		return names[0], nil
	default:
		return "", fmt.Errorf("the volume %s is %d Docker volumes (%s): remove those the stack no longer mounts", key, len(names), strings.Join(names, ", "))
	}
	var doc struct {
		Volumes map[string]yaml.Node `yaml:"volumes"`
	}
	if err := yaml.Unmarshal(in.R.Compose, &doc); err != nil {
		return "", fmt.Errorf("the release's compose file: %w", err)
	}
	// Only this volume's declaration is read; its labels and driver_opts a mapping or a list of
	// key=value, as Compose takes them.
	var decl struct {
		Name       string `yaml:"name"`
		Driver     string `yaml:"driver"`
		DriverOpts any    `yaml:"driver_opts"`
		Labels     any    `yaml:"labels"`
	}
	if n, ok := doc.Volumes[key]; ok {
		if err := n.Decode(&decl); err != nil {
			return "", fmt.Errorf("the release's compose file: volumes.%s: %w", key, err)
		}
	}
	vol := cmp.Or(decl.Name, project+"_"+key)
	// A volume found by its name alone is the stack's when it carries no project's labels (one
	// Compose adopted) or this project's.
	owner, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"volume", "inspect", "--format", `{{index .Labels "com.docker.compose.project"}}`, vol}})
	switch {
	case err == nil:
		if o := strings.TrimSpace(string(owner)); o != "" && o != "<no value>" && o != project {
			return "", fmt.Errorf("volume %s belongs to the Compose project %s, not %s", vol, o, project)
		}
		return vol, nil
	case !noSuchVolume(err):
		return "", fmt.Errorf("volume %s: %w", vol, err)
	case !create:
		return "", nil
	}
	// Made as Compose would make it: its driver, options and labels, and Compose's own labels.
	args := []string{"volume", "create", "--label", labels[0], "--label", labels[1]}
	if decl.Driver != "" {
		args = append(args, "--driver", decl.Driver)
	}
	for _, kv := range composeKV(decl.DriverOpts) {
		args = append(args, "--opt", kv)
	}
	for _, kv := range composeKV(decl.Labels) {
		args = append(args, "--label", kv)
	}
	for _, a := range args {
		if strings.Contains(a, "$") {
			return "", fmt.Errorf("volume %s: its declaration holds %q, which Compose interpolates: up the stack once, then restore again", vol, a)
		}
	}
	if _, err := in.O.Docker.Run(ctx, Cmd{Args: append(args, vol)}); err != nil {
		return "", fmt.Errorf("creating the volume %s: %w", vol, err)
	}
	return vol, nil
}

// within joins a destination and a name in it.
func within(dest, name string) string {
	if strings.HasSuffix(dest, ":") || strings.HasSuffix(dest, "/") {
		return dest + name
	}
	return dest + "/" + name
}

func (h *Hostd) startBackup(w http.ResponseWriter, r *http.Request) {
	var req BackupRequest
	if err := decodeBodyUpTo(w, r, &req, maxBackupRequest); err != nil {
		replyErr(w, err)
		return
	}
	switch {
	case req.Output && fromApp(r):
		replyErr(w, refuseAs(http.StatusForbidden, "", "a backup streamed out is the operator's: backup run --output over SSH"))
		return
	case req.Metered && fromApp(r):
		replyErr(w, meteredOperators("backup run"))
		return
	case req.Output && req.IfConfigured:
		replyErr(w, refuseAs(http.StatusBadRequest, "", "output and if_configured: a backup streamed out is asked for, never the timer's"))
		return
	case len(req.Recipients) > 0 && !req.Output:
		replyErr(w, refuseAs(http.StatusBadRequest, "", "recipients are a backup streamed out's (output): the others are encrypted to the settings'"))
		return
	}
	// The timer's run waits for a job running (a backup verify, a restore…) to end rather than
	// lose the day's backup; asked by hand, a busy daemon refuses at once. Everything the backup
	// reads is read again once the slot is free: a job that ran meanwhile (a secrets rotate) or a
	// change of the backup's settings is what the backup sees.
	wait := time.Duration(0)
	if req.IfConfigured {
		wait = scheduledBackupWait * cmp.Or(h.Unit, time.Second)
	}
	var p *backupPlan
	j, err := h.startJobWhenFree(r.Context(), wait, "backup", func() (string, error) {
		if fromApp(r) {
			if err := h.appRuns(); err != nil {
				return "", err
			}
		}
		var err error
		p, err = h.planBackup(r.Context(), req)
		if err != nil {
			return "", err
		}
		return p.obj, nil
	})
	// The timer's run (if_configured) skips a release without a backup, an install not made yet
	// and a backup not configured rather than fail; every other refusal fails it.
	if s := (backupSkipped{}); req.IfConfigured && errors.As(err, &s) {
		reply(w, http.StatusOK, map[string]string{"skipped": s.reason})
		return
	}
	if err != nil {
		replyErr(w, err)
		return
	}
	if !req.Output {
		h.backupWaitOver()
	}
	h.backups.Add(1)
	go func() {
		defer h.backups.Done()
		run := h.takeBackup(p.in, p.env, p.t, p.pg, p.profile, p.obj, func(format string, a ...any) { h.logf(j, format, a...) })
		var err error
		if run.Error != "" {
			err = errors.New(run.Error)
		} else if p.t.output {
			// The follower streams it out by this name (GET /v1/backup/export?output=1).
			h.mu.Lock()
			j.Result = p.obj
			h.mu.Unlock()
		}
		h.finish(j, err)
	}()
	accepted(w, j)
}

// backupPlan is what a backup asked for runs with, read as its job starts.
type backupPlan struct {
	in      *Installer
	env     *EnvFile
	t       backupTarget
	pg      *providers.AgeRclone
	profile string
	obj     string
}

// backupSkipped is a refusal the timer's run skips rather than fails, reason being what it
// answers.
type backupSkipped struct {
	err    error
	reason string
}

func (e backupSkipped) Error() string { return e.err.Error() }
func (e backupSkipped) Unwrap() error { return e.err }

// skippable is err, which the timer's run skips, answering why.
func skippable(err error, reason string) error {
	return backupSkipped{err: err, reason: cmp.Or(reason, err.Error())}
}

// planBackup reads what a backup asked for by req runs with — the release's backup, the install,
// its settings, the profile — and refuses as the backup would: a refusal the timer's run skips is
// a backupSkipped.
func (h *Hostd) planBackup(ctx context.Context, req BackupRequest) (*backupPlan, error) {
	pg, err := h.pgBackup()
	if err != nil {
		return nil, skippable(err, "")
	}
	in, _ := h.run()
	env, err := h.installed(in)
	if r, ok := Refusal(err); ok && r.Absent {
		return nil, skippable(err, "") // the timer's run skips a VM not installed yet
	}
	if err != nil {
		return nil, err
	}
	// A backup of volumes half restored would pass for a whole one; one of an install made again,
	// before its data is loaded, would store an empty machine beside the old one's backups.
	if err := in.volumesSplit(); err != nil {
		return nil, failAs(http.StatusConflict, err)
	}
	// Refused, the timer's run too: an install made again and never restored is seen to take no
	// backup (its unit fails), never skipped quietly while its data grows.
	if err := in.awaitingData(); err != nil {
		return nil, failAs(http.StatusConflict, err)
	}
	h.backupMu.Lock()
	c, err := h.readBackup(pg)
	h.backupMu.Unlock()
	t := backupTarget{c: c, output: req.Output}
	switch {
	case req.Output:
		// Settings are not needed: given recipients, those that do not read are left alone;
		// without, theirs are the ones, so they must read.
		if err != nil && len(req.Recipients) == 0 {
			return nil, err
		}
		if err != nil {
			c, t.c = nil, nil
		}
		list := req.Recipients
		if len(list) == 0 && c != nil {
			list = c.Recipients
		}
		if len(list) == 0 {
			return nil, refuseAs(http.StatusConflict, "", "no recipient to encrypt the backup to: give one or more (recipients, --recipient age1…), or set them with `%s backup config --recipient`", h.R.Ctl())
		}
		if t.recips, err = parseRecipients(list, maxRecipients); err != nil {
			return nil, refuseRequest(err)
		}
		t.given = list
	case err != nil:
		return nil, err
	case c == nil:
		return nil, skippable(fail(http.StatusConflict, "no backup is configured: `%s backup config` sets the destination, or keep_local", h.R.Ctl()), "no backup is configured")
	}
	profile := req.Profile
	if profile == "" && c != nil {
		profile = c.Profile
	}
	profile = cmp.Or(profile, pg.Default)
	if _, ok := pg.Profiles[profile]; !ok {
		return nil, fail(http.StatusBadRequest, "profile %q is not one of the release's: %s", profile, strings.Join(sortedKeys(pg.Profiles), ", "))
	}
	if err := h.booting(ctx); err != nil {
		return nil, err
	}
	if !req.Metered && !req.Output && c.Destination != "" {
		if err := h.notMetered(ctx, "backup", "backup run"); err != nil {
			if !req.IfConfigured {
				return nil, err
			}
			return nil, h.backupWaits(err)
		}
	}
	m := h.R.Manifest
	obj := backupObject(h.R.Spec.Name, profile, time.Now(), Version{m.ProjectVersion, m.Revision}, pg)
	return &backupPlan{in: in, env: env, t: t, pg: pg, profile: profile, obj: obj}, nil
}

// backupFirstOf is what an upgrade's backup first takes on in, or why it takes none: the release
// running no backup (no reason), settings that do not read or none configured, an install that
// does not open, or one awaiting its data. The upgrade (preflightBackup) and its dry run
// (backupFirst) decide by it alone.
func (h *Hostd) backupFirstOf(in *Installer) (pg *providers.AgeRclone, c *BackupConfig, env *EnvFile, why string, ok bool) {
	pg, err := h.pgBackup()
	if err != nil {
		if !providers.RunsBackups(h.R.Spec) {
			return nil, nil, nil, "", false // a release that takes none: nothing to say
		}
		return nil, nil, nil, err.Error(), false
	}
	h.backupMu.Lock()
	c, err = h.readBackup(pg)
	h.backupMu.Unlock()
	switch {
	case err != nil:
		return nil, nil, nil, err.Error(), false
	case c == nil:
		return nil, nil, nil, "none is configured", false
	}
	if env, err = in.open(); err != nil {
		return nil, nil, nil, err.Error(), false
	}
	if err := in.awaitingData(); err != nil {
		return nil, nil, nil, err.Error(), false
	}
	return pg, c, env, "", true
}

// backupFirst says whether preflightBackup would take a backup.
func (h *Hostd) backupFirst() bool {
	in, _ := h.run()
	_, _, _, _, ok := h.backupFirstOf(in)
	return ok
}

// preflightBackup takes a backup before an upgrade, when one is configured: one that fails is
// logged, and the upgrade goes on (the boot still dumps the database before it migrates).
func (h *Hostd) preflightBackup(in *Installer, logf func(string, ...any)) {
	pg, c, env, why, ok := h.backupFirstOf(in)
	if !ok {
		if why != "" {
			logf("no backup first: %s", why)
		}
		return
	}
	m := h.R.Manifest
	obj := backupObject(h.R.Spec.Name, c.Profile, time.Now(), Version{m.ProjectVersion, m.Revision}, pg)
	logf("a backup first: %s", obj)
	h.backingUp.Store(true)
	defer h.backingUp.Store(false)
	h.backups.Add(1)
	defer h.backups.Done()
	if run := h.takeBackup(in, env, backupTarget{c: c}, pg, c.Profile, obj, logf); run.Error != "" {
		logf("the backup failed, the upgrade goes on: %s", run.Error)
	}
}

// takeBackup runs one backup and records it as the last.
func (h *Hostd) takeBackup(in *Installer, env *EnvFile, t backupTarget, pg *providers.AgeRclone, profile, obj string, logf func(string, ...any)) BackupRun {
	m := h.R.Manifest
	run := BackupRun{Object: obj, Profile: profile, Release: Version{m.ProjectVersion, m.Revision}, Started: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(h.ctx, backupTimeout)
	defer cancel()
	var n int64
	var prune error
	st, done, err := h.backupStore(in, t, obj)
	if err == nil {
		defer done()
		n, prune, err = h.dumpUpload(ctx, in, env, st, t, pg, profile, obj, logf)
	}
	run.Finished, run.Bytes = time.Now().UTC(), n
	if err != nil {
		run.Error = err.Error()
	} else {
		logf("backed up: %s (%d bytes)", st.shown(obj), n)
		if prune != nil {
			run.PruneError = prune.Error()
			logf("the older backups were not pruned: %v", prune)
		}
	}
	// The last backup is the settings' (scheduled, an upgrade's, run by hand): one streamed out,
	// asked for apart, would hide how they go.
	if raw, err := json.Marshal(run); err == nil && !t.output {
		if err := writePrivate(BackupLastFile(h.O.Dir), raw); err != nil {
			logf("the backup's record: %v", err)
		}
	}
	return run
}

// backupTarget is where a backup goes: the settings' destination or the host (keep_local), or,
// output, the host's directory `backup export` streams it out of, encrypted to recips.
type backupTarget struct {
	c      *BackupConfig
	output bool
	recips []age.Recipient
	given  []string // the keys recips was read from (a --output run's, given or the settings')
}

// backupStore opens t's store for the backup obj, and what closes it.
func (h *Hostd) backupStore(in *Installer, t backupTarget, obj string) (backupStore, func(), error) {
	name := h.R.Spec.Name
	switch {
	case t.output:
		// The one an earlier run left goes, unless it is streaming out (one job at a time: none
		// is being written): never waited for, as the job holds the slot meanwhile.
		if err := os.MkdirAll(LocalBackupsDir(h.O.Dir), 0o700); err != nil {
			return nil, nil, err
		}
		unlock, err := lockFile(exportLock(LocalBackupsDir(h.O.Dir)))
		if errors.Is(err, errLocked) {
			return nil, nil, errors.New("a backup is streaming out now (backup export): back up again once it is done")
		}
		if err != nil {
			return nil, nil, err
		}
		err = os.RemoveAll(outputBackups(h.O.Dir))
		unlock()
		if err != nil {
			return nil, nil, err
		}
		return localStore{name: name, dir: outputOf(h.O.Dir, obj), disk: h.diskAt}, func() {}, nil
	case t.c.KeepLocal > 0:
		dir := LocalBackupsDir(h.O.Dir)
		sweepPartial(dir) // one job at a time: what is half written was cut off
		return localStore{name: name, dir: dir, keep: t.c.KeepLocal, disk: h.diskAt}, func() {}, nil
	}
	conf, done, err := h.rcloneConf(*t.c)
	if err != nil {
		return nil, nil, err
	}
	return rcloneStore{h: h, in: in, conf: conf, dest: t.c.Destination, retention: t.c.RetentionDays}, done, nil
}

// dumpUpload streams each volume's encrypted archive, then the front's ACME account and
// certificates' (frontACME), then the encrypted dump (a volumes-age-rclone
// backup's manifest), then the backup's seal, to the store (the destination, checking the size each reached, or the host),
// then prunes the profile's backups the settings no longer keep (none for a backup streamed out);
// it returns the bytes written and the pruning's error
// apart. The dump or the manifest is the last object holding data, the one a backup is listed and
// kept by: one that failed leaves none of them.
func (h *Hostd) dumpUpload(ctx context.Context, in *Installer, env *EnvFile, st backupStore, t backupTarget, pg *providers.AgeRclone, profile, obj string, logf func(string, ...any)) (int64, error, error) {
	recips, keys := t.recips, t.given
	if recips == nil {
		var err error
		if recips, err = validBackup(*t.c, pg); err != nil {
			return 0, nil, err
		}
		keys = t.c.Recipients
	}
	// A backup of volumes half restored would pass for a whole one (an upgrade's first too).
	if err := in.volumesSplit(); err != nil {
		return 0, nil, err
	}
	var dump []string
	if pg.Dump {
		d := h.R.Spec.DB()
		dump = []string{"exec", "-T", d.Service, "pg_dump", "-U", d.Roles.Migrate, "-d", d.Name, "--format=custom", "--compress=9"}
	}
	if tables := pg.Profiles[profile]; pg.Dump && tables != nil {
		ex, missing, err := excludedData(ctx, in, env, tables)
		if err != nil {
			return 0, nil, err
		}
		for _, t := range missing {
			logf("profile %s lists the table %s, which the database lacks", profile, t)
		}
		for _, t := range ex {
			dump = append(dump, "--exclude-table-data="+t)
		}
	}
	// The profile's own patterns: pg_dump matches them, leaving each table's structure in.
	for _, t := range pg.Exclude[profile] {
		dump = append(dump, "--exclude-table-data="+t)
	}
	var sent []string
	// The last sent first: the dump, which lists a backup, before the archives it needs, so a
	// cleanup that does not end leaves parts a later pruning removes, never a backup lacking some:
	// it stops at an object it could not delete.
	// All within one cleanupContext, which the daemon's stop waits for (backupStopWait).
	discard := func() {
		clean, cancel := cleanupContext(ctx)
		defer cancel()
		for _, o := range slices.Backward(sent) {
			if !st.discard(clean, o, logf) {
				return
			}
		}
	}
	var total int64
	sums := map[string]string{}
	// What each object holds, for the backup's seal, as it is encrypted.
	sealed := map[string]string{}
	encrypt := func(o string, produce func(io.Writer) error) func(io.Writer) error {
		return ageEncrypt(recips, func(w io.Writer) error {
			sum := sha256.New()
			err := produce(io.MultiWriter(w, sum))
			sealed[o] = hex.EncodeToString(sum.Sum(nil))
			return err
		})
	}
	front := in.frontACME(env)
	var image string
	if len(pg.Volumes) > 0 || front {
		var err error
		if image, err = h.runnerImage(ctx, in); err != nil {
			return 0, nil, err
		}
	}
	for _, v := range pg.Volumes {
		vol, err := in.stackVolume(ctx, env, v, false)
		if err != nil {
			discard()
			return 0, nil, err
		}
		o := volumeObject(obj, v)
		logf("archiving the volume %s, encrypted to %d recipient(s), to %s", v, len(recips), st.shown(o))
		n, sum, err := st.put(ctx, o, encrypt(o, func(w io.Writer) error {
			if vol == "" {
				// Never created (no service of it ran): an archive of nothing.
				return tar.NewWriter(w).Close()
			}
			_, err := h.runnerShell(ctx, in, image, vol, true, nil, w, archiveScript)
			if err != nil {
				err = fmt.Errorf("the archive of the volume %s: %w", v, err)
			}
			return err
		}), logf)
		if err != nil {
			discard()
			return 0, nil, err
		}
		sent, total = append(sent, o), total+n
		sums[st.key(o)] = sum
	}
	// The front's ACME account and certificates, after the volumes: a machine made again from this
	// backup gets them back before its front first starts, and asks its CA for none of them.
	if front {
		vol, err := in.stackVolume(ctx, env, FrontDataVolume, false)
		if err != nil {
			discard()
			return 0, nil, err
		}
		o := frontObject(obj)
		logf("archiving the front's ACME account and certificates, encrypted to %d recipient(s), to %s", len(recips), st.shown(o))
		n, sum, err := st.put(ctx, o, encrypt(o, func(w io.Writer) error {
			if vol == "" {
				// Never created (the front never ran): an archive of nothing.
				return tar.NewWriter(w).Close()
			}
			_, err := h.runnerShell(ctx, in, image, vol, true, nil, w, frontArchiveScript)
			if err != nil {
				err = fmt.Errorf("the archive of the front's certificates: %w", err)
			}
			return err
		}), logf)
		if err != nil {
			discard()
			return 0, nil, err
		}
		sent, total = append(sent, o), total+n
		sums[st.key(o)] = sum
	}
	produce := func(w io.Writer) error {
		_, err := in.O.Docker.Run(ctx, Cmd{Args: append(in.composeBase(), dump...), Env: env.Environ(in.O.environ()), Stdout: w})
		if err != nil {
			err = fmt.Errorf("the dump: %w", err)
		}
		return err
	}
	if pg.Dump {
		logf("dumping %s's database (profile %s), encrypted to %d recipient(s), to %s", h.R.Spec.Name, profile, len(recips), st.shown(obj))
	} else {
		m := h.R.Manifest
		raw, err := json.Marshal(BackupManifest{Project: h.R.Spec.Name, Release: Version{m.ProjectVersion, m.Revision}, Volumes: pg.Volumes})
		if err != nil {
			discard()
			return 0, nil, err
		}
		logf("writing the backup's manifest, encrypted to %d recipient(s), to %s", len(recips), st.shown(obj))
		produce = func(w io.Writer) error {
			_, err := w.Write(append(raw, '\n'))
			return err
		}
	}
	// Sent whether or not it ends well: what a failed upload may have left goes before the archives.
	sent = append(sent, obj)
	n, sum, err := st.put(ctx, obj, encrypt(obj, produce), logf)
	if err != nil {
		discard()
		return 0, nil, err
	}
	total += n
	sums[st.key(obj)] = sum
	// The seal, once every object it names is there: what proves the backup to a machine that
	// replaces this one.
	if key := backupKey(env); key == nil {
		logf("%s holds no %s: the backup has no seal, and another machine restores it only with --unrecorded", in.path(envName), BackupKeyVar)
	} else {
		raw, err := sealBackup(key, sealed)
		if err != nil {
			discard()
			return 0, nil, err
		}
		o := sealObject(obj)
		n, _, err := st.put(ctx, o, ageEncrypt(recips, func(w io.Writer) error { _, err := w.Write(raw); return err }), logf)
		if err != nil {
			discard()
			return 0, nil, fmt.Errorf("the backup's seal: %w", err)
		}
		sent, total = append(sent, o), total+n
	}
	// A backup whose digests are not recorded would restore only unchecked: it is no backup.
	if err := h.recordDigests(sums, time.Now()); err != nil {
		discard()
		return 0, nil, fmt.Errorf("recording the backup's digests: %w", err)
	}
	// In the job's log once the backup is whole (a failed one warns of nothing): the operator's
	// run and the timer's journal both show it.
	if w := classicRecipientsWarning(keys, "this backup is"); w != "" {
		logf("%s", w)
	}
	if t.output {
		return total, nil, nil // streamed out, kept until the next one or the daemon's start: nothing to prune
	}
	return total, st.prune(ctx, profile), nil
}

// pruneParts deletes the profile's archives and seals whose dump is gone: retention goes by the
// dump's age, as an archive, uploaded before its dump, is older than it. One younger than
// a backup's limit may be a backup's still running (another install's, in a shared
// destination): it stays.
func (h *Hostd) pruneParts(ctx context.Context, in *Installer, conf, dest, profile string) error {
	name := h.R.Spec.Name
	out, err := h.rclone(ctx, in, conf, nil, "lsjson", "--files-only", "--no-mimetype", "--max-depth", "1", "--include", ownBackups(name, profile), "--include", ownParts(name, profile), dest)
	if err != nil {
		return err
	}
	var found []struct {
		Name    string
		ModTime time.Time
	}
	if err := json.Unmarshal(out, &found); err != nil {
		return fmt.Errorf("the destination's list: %w", err)
	}
	var dumps []string
	for _, f := range found {
		if base, ok := backupBase(f.Name); ok {
			dumps = append(dumps, base+".")
		}
	}
	var errs []error
	for _, f := range found {
		if !isPart(f.Name) || time.Since(f.ModTime) < 2*backupTimeout ||
			slices.ContainsFunc(dumps, func(d string) bool { return strings.HasPrefix(f.Name, d) }) {
			continue
		}
		if _, err := h.rclone(ctx, in, conf, nil, "deletefile", within(dest, f.Name)); err != nil && !rcloneNotFound(err) {
			errs = append(errs, fmt.Errorf("%s: %w", f.Name, err))
		}
	}
	return errors.Join(errs...)
}

// cleanupContext is what a failed backup's cleanup runs under, rcloneTimeout for the whole of it:
// the run's own context may be over (the backup's timeout, the daemon stopping).
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), rcloneTimeout)
}

// discard deletes dest, an object a failed backup sent, under ctx, a cleanupContext; one already
// over deletes nothing, said. It reports whether dest is gone.
func (h *Hostd) discard(ctx context.Context, in *Installer, conf, dest string, logf func(string, ...any)) bool {
	err := ctx.Err()
	if err == nil {
		_, err = h.rclone(ctx, in, conf, nil, "deletefile", dest)
	}
	if err != nil && !rcloneNotFound(err) {
		logf("%s may be left incomplete: deleting it failed (%v)", dest, err)
		return false
	}
	return true
}

// errUploadEnded is what the dump meets when the upload stopped first.
var errUploadEnded = errors.New("the upload ended")

// pipeWatch notes a write refused because the upload ended.
type pipeWatch struct {
	w     io.Writer
	ended atomic.Bool
}

func (p *pipeWatch) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if errors.Is(err, errUploadEnded) {
		p.ended.Store(true)
	}
	return n, err
}

// rcloneNotFound reports an rclone exit for a file or directory not found (3, 4): nothing to
// delete.
func rcloneNotFound(err error) bool {
	var ec interface{ ExitCode() int }
	return errors.As(err, &ec) && (ec.ExitCode() == 3 || ec.ExitCode() == 4)
}

// counter counts what is read through it.
type counter struct {
	r io.Reader
	n atomic.Int64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// excludedData lists the tables, quoted as pg_dump patterns, whose data a profile listing tables
// leaves out: every one it does not name ("table" in any schema, or "schema.table"). It also
// returns the names that match no table.
func excludedData(ctx context.Context, in *Installer, env *EnvFile, tables []string) ([]string, []string, error) {
	d := in.R.Spec.DB()
	q := "SELECT schemaname, tablename FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema') ORDER BY 1, 2"
	out, err := in.O.Docker.Run(ctx, Cmd{Args: append(in.composeBase(), "exec", "-T", d.Service, "psql", "-U", d.Roles.Migrate, "-d", d.Name, "-AtX", "-F", "\x1f", "-R", "\x1e", "-c", q), Env: env.Environ(in.O.environ())})
	if err != nil {
		return nil, nil, fmt.Errorf("the database's tables: %w", err)
	}
	used := map[string]bool{}
	var ex []string
	for _, row := range strings.Split(strings.TrimRight(string(out), "\n"), "\x1e") {
		schema, table, ok := strings.Cut(row, "\x1f")
		if !ok {
			continue
		}
		kept := false
		for _, t := range tables {
			if t == table || t == schema+"."+table {
				used[t], kept = true, true
			}
		}
		if !kept {
			ex = append(ex, pgQuote(schema)+"."+pgQuote(table))
		}
	}
	var missing []string
	for _, t := range tables {
		if !used[t] {
			missing = append(missing, t)
		}
	}
	return ex, missing, nil
}

// pgQuote quotes a name for a pg_dump pattern: taken literally, case kept.
func pgQuote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// rcloneConf writes c's rclone config where the runner mounts it, root's alone; done removes it.
func (h *Hostd) rcloneConf(c BackupConfig) (string, func(), error) {
	if h.rcloneFrom(&c) != rcloneOperator {
		return "", nil, fail(http.StatusConflict, "the saved rclone config is not known to be the operator's (it may have been saved through the app socket, and rclone runs the programs it names as root): it is not run until the operator saves one over SSH, `%s backup config --rclone-config FILE`", h.R.Ctl())
	}
	// The daemon's private directory alone holds the destination's credentials: never the
	// system's temporary directory, which other users list.
	if h.Run == "" {
		return "", nil, errors.New("the host daemon has no private directory for the rclone config")
	}
	if err := os.MkdirAll(h.Run, 0o700); err != nil {
		return "", nil, err
	}
	sweepRclone(h.Run, staleRclone)
	dir, err := os.MkdirTemp(h.Run, "backup-")
	if err != nil {
		return "", nil, err
	}
	done := func() { os.RemoveAll(dir) }
	if err := os.WriteFile(filepath.Join(dir, "rclone.conf"), []byte(c.RcloneConfig), 0o600); err != nil {
		done()
		return "", nil, err
	}
	return dir, done, nil
}

// staleRclone is how long an rclone config's directory may outlive its making: the longest run
// reading it (a backup's or a restore's, backupTimeout), with a margin. One older was left by a
// run killed before it removed it.
const staleRclone = backupTimeout + 10*time.Minute

// sweepRclone removes the rclone configs' directories in run made more than older ago (0: all):
// those of runs killed before they removed theirs, which hold a destination's credentials.
func sweepRclone(run string, older time.Duration) {
	left, err := filepath.Glob(filepath.Join(run, "backup-*"))
	if err != nil {
		return
	}
	for _, d := range left {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() && time.Since(fi.ModTime()) >= older {
			_ = os.RemoveAll(d)
		}
	}
}

// rclone runs the backup runner with the config in dir, stdin given when not nil.
func (h *Hostd) rclone(ctx context.Context, in *Installer, dir string, stdin io.Reader, args ...string) ([]byte, error) {
	return h.rcloneNamed(ctx, in, dir, h.runnerName(), stdin, args...)
}

// runnerName names a runner's container: one of its own, removed by name when its run is cut off.
func (h *Hostd) runnerName() string {
	return h.R.Spec.Name + "-backup-" + strings.ToLower(rand.Text()[:12])
}

// rcloneNamed runs the runner as the container name.
func (h *Hostd) rcloneNamed(ctx context.Context, in *Installer, dir, name string, stdin io.Reader, args ...string) ([]byte, error) {
	return h.rcloneTo(ctx, in, dir, name, stdin, nil, args...)
}

// rcloneTo runs the runner as the container name, its output streamed to stdout when not nil.
func (h *Hostd) rcloneTo(ctx context.Context, in *Installer, dir, name string, stdin io.Reader, stdout io.Writer, args ...string) ([]byte, error) {
	// On the host's network: the destination is reached, and named, as the host reaches it, over
	// IPv6 too.
	// Root with what reading and writing its configuration needs alone, whoever owns it (root on the
	// VM, the operator running the Docker install's backup): DAC_READ_SEARCH and DAC_OVERRIDE.
	a := []string{"run", "--rm", "--pull", "never", "--network", "host", "--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--cap-add", "DAC_READ_SEARCH",
		"--security-opt", "no-new-privileges:true", "--name", name, "-v", dir + ":/config/rclone"}
	if stdin != nil {
		a = append(a, "-i")
	}
	image, err := h.runnerImage(ctx, in)
	if err != nil {
		return nil, err
	}
	a = append(append(a, image, "--config", "/config/rclone/rclone.conf"), args...)
	// An upload (its stream on stdin) cut off gets runnerGrace for rclone to abort its multipart
	// upload, whose parts a forced removal would leave in the destination.
	grace := time.Duration(0)
	if stdin != nil {
		grace = runnerGrace
	}
	return h.runRunner(ctx, in, name, Cmd{Args: a, Stdin: stdin, Stdout: stdout}, grace)
}

// runnerImage is the backup runner's image reference. A Docker install pulls it again when the
// engine lost it (an image prune): with its images, as the install pulls them.
func (h *Hostd) runnerImage(ctx context.Context, in *Installer) (string, error) {
	env, err := in.open()
	if err != nil {
		return in.imageRef("", backup.Key), nil
	}
	prefix, _ := env.Get("STOWAGE_REGISTRY")
	ref := in.imageRef(prefix, backup.Key)
	if h.Docker {
		if _, ierr := in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format", "{{.Id}}", ref}}); ierr != nil {
			if err := in.fetchImages(ctx, env); err != nil {
				return "", fmt.Errorf("the backup runner: %w", err)
			}
		}
	}
	return ref, nil
}

// runRunner runs c, a runner container named name, stopped with grace then removed by its name
// when the run is cut off (runNamedGrace).
func (h *Hostd) runRunner(ctx context.Context, in *Installer, name string, c Cmd, grace time.Duration) ([]byte, error) {
	return in.runNamedGrace(ctx, name, c, grace)
}

// runnerShell runs script in the runner's shell (image, the reference runnerImage resolved), off any network, with the Docker volume vol
// mounted at /v (read-only when ro), stdin given when not nil and its output streamed to stdout.
func (h *Hostd) runnerShell(ctx context.Context, in *Installer, image, vol string, ro bool, stdin io.Reader, stdout io.Writer, script string) ([]byte, error) {
	mount := vol + ":/v"
	if ro {
		mount += ":ro"
	}
	name := h.runnerName()
	// Root with what archiving and restoring files of every owner needs alone: reading any
	// (DAC_READ_SEARCH), writing into any directory (DAC_OVERRIDE), giving back their owners
	// (CHOWN), modes and times (FOWNER) and set-id bits (FSETID), and device nodes (MKNOD).
	a := []string{"run", "--rm", "--pull", "never", "--network", "none", "--cap-drop", "ALL",
		"--cap-add", "CHOWN", "--cap-add", "DAC_OVERRIDE", "--cap-add", "DAC_READ_SEARCH", "--cap-add", "FOWNER", "--cap-add", "FSETID", "--cap-add", "MKNOD",
		"--security-opt", "no-new-privileges:true", "--name", name, "-v", mount}
	if stdin != nil {
		a = append(a, "-i")
	}
	a = append(a, "--entrypoint", "sh", image, "-euc", script)
	// The shell (PID 1) ignores SIGTERM and uploads nothing: a run cut off is removed at once.
	return h.runRunner(ctx, in, name, Cmd{Args: a, Stdin: stdin, Stdout: stdout}, 0)
}

// runnerCall is a short call of the runner with the settings: list and verify.
func (h *Hostd) runnerCall(r *http.Request) (*Installer, *BackupConfig, error) {
	in, c, _, err := h.runnerCallBackup(r)
	return in, c, err
}

// runnerCallBackup is runnerCall, with the release's backup it read.
func (h *Hostd) runnerCallBackup(r *http.Request) (*Installer, *BackupConfig, *providers.AgeRclone, error) {
	pg, err := h.pgBackup()
	if err != nil {
		return nil, nil, nil, err
	}
	in, _ := h.run()
	if _, err := h.installed(in); err != nil {
		return nil, nil, nil, err
	}
	h.backupMu.Lock()
	c, err := h.readBackup(pg)
	h.backupMu.Unlock()
	if err != nil {
		return nil, nil, nil, err
	}
	if c == nil {
		return nil, nil, nil, fail(http.StatusConflict, "no backup is configured: `%s backup config` sets the destination", h.R.Ctl())
	}
	return in, c, pg, nil
}

// appRclone refuses an rclone config from the app socket (app): the daemon runs rclone as root on
// the host's network, and rclone's options include programs it runs (sftp's ssh, a *_command,
// S3's credential_process through a credentials file), so the config, the remotes and their
// credentials, is the operator's to give, over SSH. Even the saved one is refused: answering
// whether a config is it would let the app test guesses of its secrets (GET never shows it).
func appRclone(app bool, req BackupConfigRequest) error {
	switch {
	case !app:
		return nil
	case req.RcloneConfig != nil:
		return fail(http.StatusForbidden, "rclone_config is the operator's: rclone runs the programs its options name, as root on the host; backup config over SSH")
	case req.KeepLocal != nil:
		// It drops the destination and its rclone config, which the app could not give back.
		return fail(http.StatusForbidden, "keep_local is the operator's: it drops the destination and the rclone config; backup config over SSH")
	}
	return nil
}

// proposedBackup is verify's run with settings proposed over the saved ones (or none), checked
// as a change would be, never saved; from the app socket (app), its rclone
// config checked by appRclone.
func (h *Hostd) proposedBackup(req BackupConfigRequest, app bool) (*Installer, *BackupConfig, error) {
	pg, err := h.pgBackup()
	if err != nil {
		return nil, nil, err
	}
	in, _ := h.run()
	if _, err := h.installed(in); err != nil {
		return nil, nil, err
	}
	h.backupMu.Lock()
	cur, err := h.decodeBackup()
	h.backupMu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	if err := appRclone(app, req); err != nil {
		return nil, nil, err
	}
	c := mergeBackup(cur, req, pg)
	if _, err := validBackup(c, pg); err != nil {
		return nil, nil, refuseRequest(err)
	}
	return in, &c, nil
}

func (h *Hostd) listBackups(w http.ResponseWriter, r *http.Request) {
	pg, err := h.pgBackup()
	if err != nil {
		replyErr(w, err)
		return
	}
	in, _ := h.run()
	if _, err := h.installed(in); err != nil {
		replyErr(w, err)
		return
	}
	h.backupMu.Lock()
	c, err := h.readBackup(pg)
	h.backupMu.Unlock()
	if err != nil {
		replyErr(w, err)
		return
	}
	// The backups kept on the host are listed whatever the settings: they may predate them.
	list, err := localStore{name: h.R.Spec.Name, dir: LocalBackupsDir(h.O.Dir)}.list(r.Context())
	if err != nil {
		replyErr(w, err)
		return
	}
	if c != nil && c.KeepLocal == 0 {
		conf, done, err := h.rcloneConf(*c)
		if err != nil {
			replyErr(w, err)
			return
		}
		defer done()
		ctx, cancel := context.WithTimeout(r.Context(), rcloneTimeout)
		defer cancel()
		remote, err := rcloneStore{h: h, in: in, conf: conf, dest: c.Destination}.list(ctx)
		if err != nil {
			replyErr(w, failAs(http.StatusBadGateway, err))
			return
		}
		list = append(list, remote...)
	}
	for i := range list {
		_, kept := pg.Profiles[backupProfile(h.R.Spec.Name, list[i].Name)]
		list[i].DroppedProfile = !kept
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	if list == nil {
		list = []BackupObject{}
	}
	reply(w, http.StatusOK, list)
}

// appVerifies refuses the app the proposed settings it may not save (appRefused).
func (h *Hostd) appVerifies(req BackupConfigRequest) error {
	pg, err := h.pgBackup()
	if err != nil {
		return err
	}
	h.backupMu.Lock()
	defer h.backupMu.Unlock()
	cur, err := h.decodeBackup()
	if err != nil {
		return err
	}
	if err := appRclone(true, req); err != nil {
		return err
	}
	if err := h.appRefused(mergeBackup(cur, BackupConfigRequest{}, pg), mergeBackup(cur, req, pg)); err != nil {
		return fail(http.StatusForbidden, "%v: verify the saved settings (a request without any), or the operator verifies others over SSH", err)
	}
	return nil
}

// verifyProbe is the file `backup verify` writes, again each time.
func verifyProbe(name string) string { return name + "-verify.txt" }

// verifyBackup checks the settings — the saved ones, or those proposed over them — synchronously,
// then writes and reads back the probe as a backup-verify job: done, the destination is reachable
// and writable (the job's result says so); failed, its error says why.
func (h *Hostd) verifyBackup(w http.ResponseWriter, r *http.Request) {
	var req BackupConfigRequest
	if err := decodeBodyUpTo(w, r, &req, maxBackupRequest); err != nil {
		replyErr(w, err)
		return
	}
	if req.Lock != nil || req.Open != nil {
		replyErr(w, fail(http.StatusBadRequest, "lock and open are to save (POST /v1/backup/config), not settings verify tries"))
		return
	}
	proposed := req.setsAny()
	// The app verifies the settings it could save: another destination would have the daemon write
	// where the operator did not say.
	if proposed && fromApp(r) {
		if err := h.appVerifies(req); err != nil {
			replyErr(w, err)
			return
		}
	}
	var in *Installer
	var c *BackupConfig
	var err error
	if proposed {
		in, c, err = h.proposedBackup(req, fromApp(r))
	} else {
		in, c, err = h.runnerCall(r)
	}
	if err != nil {
		replyErr(w, err)
		return
	}
	if c.KeepLocal > 0 {
		replyErr(w, refuseAs(http.StatusConflict, "", "the backups are kept on the host (keep_local): there is no destination to verify"))
		return
	}
	j, err := h.startJob("backup-verify", c.Destination, nil)
	if err != nil {
		replyErr(w, err)
		return
	}
	h.backups.Add(1)
	go func() {
		defer h.backups.Done()
		msg, err := h.probeDestination(in, *c, func(format string, a ...any) { h.logf(j, format, a...) })
		if err == nil {
			if proposed {
				msg += " (the settings proposed, not saved)"
			}
			h.logf(j, "%s", msg)
			h.mu.Lock()
			j.Result = msg
			h.mu.Unlock()
		}
		h.finish(j, err)
	}()
	accepted(w, j)
}

// probeDestination writes the probe to c's destination and reads it back, each within
// rcloneTimeout: what it found, or why the destination fails.
func (h *Hostd) probeDestination(in *Installer, c BackupConfig, logf func(string, ...any)) (string, error) {
	conf, done, err := h.rcloneConf(c)
	if err != nil {
		return "", err
	}
	defer done()
	ctx, cancel := context.WithTimeout(h.ctx, 2*rcloneTimeout)
	defer cancel()
	probe := within(c.Destination, verifyProbe(h.R.Spec.Name))
	body := fmt.Sprintf("written by %s backup verify at %s\n", h.R.Ctl(), time.Now().UTC().Format(time.RFC3339))
	logf("writing %s", probe)
	wctx, wcancel := context.WithTimeout(ctx, rcloneTimeout)
	_, err = h.rclone(wctx, in, conf, strings.NewReader(body), "rcat", probe)
	wcancel()
	if err != nil {
		return "", fmt.Errorf("writing %s: %v", probe, err)
	}
	logf("reading %s back", probe)
	rctx, rcancel := context.WithTimeout(ctx, rcloneTimeout)
	out, err := h.rclone(rctx, in, conf, nil, "lsjson", "--files-only", "--no-mimetype", probe)
	rcancel()
	var found []struct{ Size int64 }
	if err != nil || json.Unmarshal(out, &found) != nil || len(found) != 1 || found[0].Size != int64(len(body)) {
		return "", fmt.Errorf("%s was written but does not read back: %v %s", probe, err, strings.TrimSpace(string(out)))
	}
	return fmt.Sprintf("%s is reachable and writable: %s was written", c.Destination, probe), nil
}

func (h *Hostd) backupStatus(w http.ResponseWriter, r *http.Request) {
	pg, err := h.pgBackup()
	if err != nil {
		replyErr(w, err)
		return
	}
	h.backupMu.Lock()
	c, err := h.readBackup(pg)
	h.backupMu.Unlock()
	if err != nil {
		replyErr(w, err)
		return
	}
	st := BackupStatus{Settings: h.backupSettings(c, pg)}
	if out, err := h.Host.Run(r.Context(), Cmd{Args: []string{"systemctl", "show", "--property", "NextElapseUSecRealtime", "--value", h.backupTimer()}}); err == nil {
		if next := strings.TrimSpace(string(out)); next != "" && next != "n/a" {
			st.Next = next
		}
	}
	if raw, err := os.ReadFile(BackupLastFile(h.O.Dir)); err == nil {
		var last BackupRun
		if json.Unmarshal(raw, &last) == nil {
			st.Last = &last
		}
	}
	h.mu.Lock()
	st.Running = h.job != nil && h.job.State == "running" && (h.job.Kind == "backup" || h.backingUp.Load())
	h.mu.Unlock()
	// A Docker install's reads are answered beside the process running its jobs.
	if h.Docker && h.Run == "" && !st.Running {
		st.Running = hostBusy(h.O.Dir)
	}
	reply(w, http.StatusOK, st)
}
