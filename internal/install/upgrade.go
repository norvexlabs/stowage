package install

import (
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
	"github.com/norvexlabs/stowage/internal/version"
)

const (
	// PrevDir keeps the release an upgrade replaced — its stack files, .env, installer and
	// prevState — for `rollback`. One level: the next upgrade replaces it.
	PrevDir = ".stowage-prev"
	// FailedDir keeps the release a rollback left, for a look at what failed.
	FailedDir = ".stowage-failed"
	// SnapshotsDir holds the database dumps taken before each upgrade.
	SnapshotsDir = "snapshots"
	prevState    = "state.json"
	// crossedFile records the releases a reset-db --new-baseline crossed from and to ("<from
	// version> <revision> <to version> <revision>"): the install keeps no release to go back to;
	// the next upgrade removes it.
	crossedFile = ".stowage-crossed"
)

// stackFiles are the files an install's release writes (writeStack): the project's compose file,
// the front, and the content labels of that compose file's services.
var stackFiles = []string{"compose.yaml", FrontCompose, Caddyfile, ContentCompose}

// stackFileMode is a stack file's mode wherever it is written: the Caddyfile 0600 (it holds the
// logins' hashes; each start copies it into the front's volume: prepareFront), the others 0644.
func stackFileMode(name string) os.FileMode {
	if name == Caddyfile {
		return 0o600
	}
	return 0o644
}

// restoreStack copies the stack files dir keeps over the install's; missingOK skips one dir lacks.
// The content labels go with the compose file they were written for: where dir keeps none, the
// install's are removed, never left naming services the restored compose file may not have.
func (in *Installer) restoreStack(dir string, missingOK bool) error {
	for _, f := range stackFiles {
		err := copyFile(filepath.Join(dir, f), in.path(f), stackFileMode(f))
		switch {
		case err == nil:
		case errors.Is(err, os.ErrNotExist) && f == ContentCompose:
			if err := os.Remove(in.path(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		case errors.Is(err, os.ErrNotExist) && missingOK:
		default:
			return err
		}
	}
	return nil
}

// state is what an upgrade records about the release it replaced.
type state struct {
	ProjectVersion string `json:"project_version"`
	Revision       int    `json:"revision"`
	// Schema is the database's migration number before the upgrade; empty when it was not read.
	Schema   string `json:"schema,omitempty"`
	Snapshot string `json:"snapshot,omitempty"` // the dump taken before the upgrade
}

// readPrevState is the state PrevDir keeps of the release `rollback` goes back to: nil when it
// keeps none; one that does not read or parse is an error naming its file. Every reader of the
// kept release reads it here.
func (in *Installer) readPrevState() (*state, error) {
	file := filepath.Join(in.path(PrevDir), prevState)
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return &st, nil
}

// open reads the install in O.Dir.
func (in *Installer) open() (*EnvFile, error) {
	dir, err := filepath.Abs(in.O.Dir)
	if err != nil {
		return nil, err
	}
	in.O.Dir = dir
	env, err := readRecord(in.path(envName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, in.noInstall(dir)
	}
	if isNotRecord(err) {
		return nil, absent(in.fixOn("give the --dir of the install", ""), "%s holds no install: %w", dir, err)
	}
	return env, err
}

// noInstall is the refusal of a run whose directory, dir, holds no install: absent, on Docker and
// on the VM, whose host daemon carries it to its client; each shape's words and fix (the VM's
// directory is its OS's own).
func (in *Installer) noInstall(dir string) error {
	if in.O.Preloaded {
		return absent(in.vmCtl()+" install", "%s is not installed yet: `%s install` installs it", in.R.Spec.Name, in.vmCtl())
	}
	return absent("install first, or give the --dir of the install", "%s holds no install", dir)
}

// ctl is the installer the install keeps.
func (in *Installer) ctl() string { return in.path(in.R.Ctl()) }

// sameProject refuses an install that is not one of the release m: another project's, or this project's
// under another installer name. The install keeps its installer as <short_name>-stow, and finds
// it again by the name of the release it runs, so short_name never changes over an install: a
// release that renames the installer is installed afresh.
// It returns which release the install runs (runs). The install is O.Dir's; on the VM, whose
// directory and installer are its OS's, its refusals carry no fix.
func (in *Installer) sameProject(env *EnvFile, m *release.Manifest) (name, version, revision string, err error) {
	dir := in.O.Dir
	name, version, revision = runs(env)
	if name != m.Name {
		return "", "", "", refuse(in.fixOn("give the --dir of an install of "+m.Name, ""), "%s holds an install of %q, not %q", dir, name, m.Name)
	}
	if short, _ := env.Get("STOWAGE_SHORT_NAME"); short != m.ShortName {
		kept := filepath.Join(dir, providers.Ctl(short))
		if short == "" {
			kept = "the installer the install keeps in " + dir
		}
		way := in.fixOn(": run the installer it keeps, or install this release afresh", "")
		return "", "", "", refuse(in.fixOn(sameArgs(kept, "it knows this install", "")+", for the release the install runs; or install this release afresh, "+providers.Ctl(m.ShortName)+" --dir <another directory>", ""),
			"%s holds an install of %s kept by %s, not %s (short_name %q, this release's %q)%s", dir, name, providers.Ctl(short), providers.Ctl(m.ShortName), short, m.ShortName, way)
	}
	return name, version, revision, nil
}

// runs reads which release an install runs.
func runs(env *EnvFile) (name, version, revision string) {
	name, _ = env.Get("STOWAGE_NAME")
	version, _ = env.Get("STOWAGE_PROJECT_VERSION")
	revision, _ = env.Get("STOWAGE_REVISION")
	return name, version, revision
}

// openLocked takes the install's lifecycle lock, then reads the install: everything a run decides
// from is read under the lock it holds until the returned func.
func (in *Installer) openLocked(ctx context.Context) (*EnvFile, func(), error) {
	env, err := in.open()
	if err != nil {
		return nil, nil, err
	}
	unlock, err := in.lockRun(ctx, env)
	if err != nil {
		return nil, nil, err
	}
	if env, err = in.reopen(env); err != nil {
		unlock()
		return nil, nil, err
	}
	return env, unlock, nil
}

// reopen reads the install again under its lock, read as before before it: one gone meanwhile
// (an uninstall ran before this run held the lock), or another project's made since (an
// uninstall, then an install: the lock checked the leftovers of the earlier project's container
// names), is refused, `run again`. The same project made again there is the install the run then
// reads: its containers' names, which the lock's check saw, are the same.
func (in *Installer) reopen(before *EnvFile) (*EnvFile, error) {
	env, err := in.open()
	if r := (Refused{}); errors.As(err, &r) && r.Absent || errors.Is(err, fs.ErrNotExist) {
		return nil, goneRefusal(in.O.Dir, err)
	}
	if err != nil {
		return nil, err
	}
	was, _ := before.Get("COMPOSE_PROJECT_NAME")
	if now, _ := env.Get("COMPOSE_PROJECT_NAME"); now != was {
		return nil, Refused{Reason: fmt.Sprintf("the install in %s was replaced by another before this run held its lock", in.O.Dir), Fix: "run again"}
	}
	return env, nil
}

// pinnedImages reports whether the install pulls its images by digest; one made with --offline
// runs loaded images by tag, and keeps doing so. Every reference recorded is one or the other;
// the first found says which, and with none recorded the install pulls.
func pinnedImages(env *EnvFile) bool {
	for _, k := range env.Keys() {
		if k == FrontImageVar || k == ChownImageVar || strings.HasPrefix(k, "STOWAGE_IMAGE_") {
			v, _ := env.Get(k)
			return strings.Contains(v, "@sha256:")
		}
	}
	return true
}

// Upgrade moves an install of an earlier release of the project to the one this installer
// carries. Every check runs, and every image is present, before anything changes; then the
// database is dumped, the running release is kept in PrevDir for `rollback`, and this one is
// written and started. Recorded values are kept; what the release adds — inputs, secrets, safe
// defaults — is decided as a first install decides it.
//
// Across a schema baseline it refuses, unless in.crossing (reset-db --new-baseline) names the
// release the install runs: the data is then wiped (wipeData) where the database would be dumped,
// and no release is kept to go back to.
func (in *Installer) Upgrade(ctx context.Context) (err error) {
	var mutated bool
	defer afterChange(&mutated, &err)
	o := &in.O
	in.givenNothing = o.Preloaded // the VM's is its boot's
	if err := in.R.checkFront(); err != nil {
		return err
	}
	env, unlock, err := in.openLocked(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	m := in.R.Manifest
	name, cur, rev, err := in.sameProject(env, m)
	if err != nil {
		return err
	}
	if isAt(m.ProjectVersion, m.Revision, cur, rev) {
		in.nothing = true
		fmt.Fprintf(o.Out, "%s already runs %s %s (revision %s): `%s --dir %s` brings it up again\n", o.Dir, name, cur, rev, cmp.Or(o.Self, in.ctl()), o.Dir)
		if pinnedImages(env) {
			fmt.Fprintf(o.Out, "`%s upgrade --version V --dir %s` moves it to version V\n", in.ctl(), o.Dir)
		}
		return nil
	}
	if c := in.crossing; c != nil && (c.version != cur || c.revision != rev) {
		// On the VM this runs in the boot into the crossed release (Boot → Upgrade), whose OS is
		// already the target's: a reset-db --new-baseline there does not hold, so no fix.
		return refuse(in.fixOn(cmp.Or(o.Self, in.ctl())+" reset-db --new-baseline --dir "+o.Dir, ""), "%s runs %s %s (revision %s) now, not %s (revision %s), which was confirmed: nothing was wiped; reset-db --new-baseline again", o.Dir, name, cur, rev, c.version, c.revision)
	}
	if err := in.newer(cur, rev); err != nil {
		return err
	}
	mode, pub, added, kept, err := in.upgradeRefusals(ctx, env, name, cur, rev)
	if err != nil {
		return err
	}
	o.Offline = !pinnedImages(env)
	in.recorded = map[string]string{}
	for _, k := range env.Keys() {
		in.recorded[k], _ = env.Get(k)
	}
	for _, i := range added {
		if v, rec := env.Get(i.Key); rec {
			o.logf("note: %s: %s: it is given, asked or defaulted again", i.Key, in.refusedRecord(i, v))
		}
	}
	values, err := in.inputs(ctx, added, false)
	if err != nil {
		return err
	}
	if kept.Release != nil {
		in.dropped = removedBy(kept.Release, in.R)
	} else {
		o.logf("the inputs and provision hook returns %s %s removes are not known (%s): kept", name, m.ProjectVersion, kept.foreign())
	}
	for _, k := range in.dropped.inputs {
		if _, ok := env.Get(k); ok {
			o.logf("input %s is not in %s %s: dropped", k, name, m.ProjectVersion)
		}
	}
	next, secrets, err := in.upgradeEnv(env, mode, added, values)
	if err != nil {
		return err
	}
	if err := in.upgradeRoutes(env, next, mode, pub); err != nil {
		return err
	}
	in.recordInputKeys(next, env) // before a dry run prints the changes: what the run writes
	if o.DryRun {
		changes, _ := in.envChanges(env, next, secrets)
		for _, c := range changes {
			fmt.Fprintf(o.Out, "%s=%s\n", c.key, c.now)
		}
		if in.R.Spec.HasDatabase() {
			o.logf("a run would dump the database to %s, keep %s %s in %s, then start %s", in.path(SnapshotsDir), name, cur, in.path(PrevDir), m.ProjectVersion)
		} else {
			o.logf("a run would keep %s %s in %s, then start %s", name, cur, in.path(PrevDir), m.ProjectVersion)
		}
		return nil
	}
	if err := in.fetchImages(ctx, next); err != nil {
		return err
	}
	in.recordInstaller(ctx, next)
	st := state{ProjectVersion: cur}
	st.Revision, _ = strconv.Atoi(rev)
	if in.schemaOn() && in.crossing == nil {
		st.Schema, err = (schema{in: in, stack: env}).current(ctx, next)
		if ctx.Err() == nil && err != nil {
			o.logf("the schema version could not be read (%v): a rollback will not be checked against it", err)
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped before anything changed: %w", err)
	}
	mutated = true // the data wiped or dumped, the release kept: changes from here
	// A recorded value the release asked again is said once nothing stops the upgrade before its
	// changes: for a table's input, the firewall the start loads changes.
	for _, i := range added {
		was, rec := env.Get(i.Key)
		if now, _ := next.Get(i.Key); rec && now != was {
			switch {
			case in.tablePick(i.Key) != nil:
				o.logf("warning: %s: %s, so it is now %q: the table it picks is the one the start loads", i.Key, in.refusedRecord(i, was), now)
			case in.imagePick(i.Key) != nil:
				o.logf("warning: %s: %s, so it is now %q: the image it chooses is the one the start runs", i.Key, in.refusedRecord(i, was), now)
			default:
				o.logf("warning: %s: %s, so it is now %q", i.Key, in.refusedRecord(i, was), in.shownValue(i.Key, now, map[string]bool{i.Key: i.Secret}))
			}
		}
	}
	if in.crossing != nil {
		// No release is kept to go back to, nor one left by a rollback: across a baseline neither
		// reads the data.
		if err := in.wipeData(ctx, env, in.crossing.old); err != nil {
			return err
		}
		for _, d := range []string{PrevDir, FailedDir} {
			if err := os.RemoveAll(in.path(d)); err != nil {
				return err
			}
		}
	} else {
		if st.Snapshot, err = in.snapshot(ctx, env); err != nil {
			return err
		}
		if err := in.keepPrev(env, st, kept); err != nil {
			return err
		}
	}
	// .env is the switch: before it the install still runs the release it ran (a re-run of its
	// installer rewrites the stack files), after it this release.
	if err := in.writeStack(next); err != nil {
		return err
	}
	// A crossing's releases are recorded before the switch, the record dropped by another
	// upgrade after it: a record naming releases the install does not run means nothing.
	if in.crossing != nil {
		if err := writeAtomic(in.path(crossedFile), strings.NewReader(fmt.Sprintf("%s %s %s %d\n", cur, rev, m.ProjectVersion, m.Revision)), 0o600, nil); err != nil {
			return err
		}
	}
	if err := in.writeEnv(next); err != nil {
		return err
	}
	if in.crossing == nil {
		if err := os.Remove(in.path(crossedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			o.logf("warning: removing %s: %v", in.path(crossedFile), err)
		}
	}
	in.forgetChanges()
	// Marked as a change whose stack has not come up, until it does: a re-run after a start that
	// failed takes no .env.prev from values that never came up.
	if err := os.WriteFile(in.path(changingFile), nil, 0o600); err != nil {
		return err
	}
	if err := in.copySelf(); err != nil {
		return fmt.Errorf("the installer could not be kept (%w)\nthe install runs %s now: `%s --dir %s` keeps it and starts it", err, m.ProjectVersion, o.Self, o.Dir)
	}
	if err := in.cameUp(in.up(ctx, next)); err != nil {
		if in.crossing != nil {
			return fmt.Errorf("%w\nthe install runs %s %s, its data wiped: `%s --dir %s` starts it again", err, name, m.ProjectVersion, in.ctl(), o.Dir)
		}
		return fmt.Errorf("%w\n%s %s is kept: `%s rollback --dir %s` goes back to it", err, name, cur, in.ctl(), o.Dir)
	}
	h, err := in.hook()
	if err != nil {
		return err
	}
	if err := in.provisionUp(ctx, next, h); err != nil {
		return err
	}
	in.installDone() // a first install that stopped is finished by an upgrade whose stack came up
	in.upgraded = true
	return nil
}

// upgradeRefusals runs what an upgrade of the install env records (name cur at revision rev) to
// this release refuses before it asks or changes anything: its front, ports, hook and schema
// compat (upgradeFits, returning the TLS mode and the ports), the inputs it adds (returned), an
// upgrade or rollback that stopped, the release the install runs (its kept installer, returned)
// and the schema baseline — crossed only with in.crossing, whose old release it reads (wipeOf)
// each time, under whatever lock its caller holds —, Docker and the L4 routes' ports. It writes
// nothing but in.crossing.old.
func (in *Installer) upgradeRefusals(ctx context.Context, env *EnvFile, name, cur, rev string) (mode string, pub publish, added []input, kept *keptRelease, err error) {
	o, m := &in.O, in.R.Manifest
	mode, _ = env.Get("STOWAGE_TLS_MODE")
	pub, err = in.upgradeFits(env, mode)
	if err != nil {
		return "", publish{}, nil, nil, err
	}
	if o.Offline && pinnedImages(env) {
		return "", publish{}, nil, nil, refusal(in.flagFix("leave out --offline"), errors.New("--offline: this install pulls its images by digest; an install made with --offline upgrades from loaded images"))
	}
	if err := in.recordedForms(env); err != nil {
		return "", publish{}, nil, nil, err
	}
	added = in.addedInputs(env, mode)
	if err := in.onlyAdded(env, added); err != nil {
		return "", publish{}, nil, nil, err
	}
	if st, err := in.readPrevState(); err == nil && st != nil {
		if isAt(st.ProjectVersion, st.Revision, cur, rev) {
			return "", publish{}, nil, nil, refuse(in.fixOn(in.ctl()+" rollback --dir "+o.Dir, ""), "an upgrade from or a rollback to %s %s stopped before it finished: `%s rollback --dir %s` finishes it, back on %s %s", name, cur, in.ctl(), o.Dir, name, cur)
		}
	}
	kept, err = in.keptInstaller(ctx, name, cur, rev)
	if err != nil {
		return "", publish{}, nil, nil, err
	}
	if in.crossing != nil {
		if err := in.crosses(kept, name, cur); err != nil {
			return "", publish{}, nil, nil, err
		}
		if in.crossing.old, err = in.wipeOf(kept); err != nil {
			return "", publish{}, nil, nil, err
		}
		if wipe, _, _, _, err := in.wipeSet(in.crossing.old); err != nil || len(wipe) == 0 {
			return "", publish{}, nil, nil, cmp.Or(err, refuse("install the release afresh", "neither %s %s nor %s %s names a volume in data.reset: --new-baseline has nothing to wipe, and the new release would start on the old baseline's data", name, cur, name, m.ProjectVersion))
		}
	} else if from, to, ok := baselines(o, kept, in); ok && from != to {
		return "", publish{}, nil, nil, baselineRefused(in.fixOn(cmp.Or(o.Self, in.ctl())+" reset-db --new-baseline --dir "+o.Dir, ""), m, to, fmt.Sprintf("the install runs %s %s", name, cur), from,
			fmt.Sprintf("`%s reset-db --new-baseline --dir %s` wipes it and installs %s", cmp.Or(o.Self, in.ctl()), o.Dir, m.ProjectVersion))
	}
	if o.Self == "" {
		return "", publish{}, nil, nil, refusal("run the installer from its file", errors.New("an upgrade keeps the installer it runs as the install's: its path is not known"))
	}
	if err := in.volumesSplit(); err != nil {
		return "", publish{}, nil, nil, err
	}
	if err := in.checkDocker(ctx); err != nil {
		return "", publish{}, nil, nil, err
	}
	if err := in.l4Upgrade(ctx, env, mode); err != nil {
		return "", publish{}, nil, nil, err
	}
	if err := in.coresUpgrade(ctx); err != nil {
		return "", publish{}, nil, nil, err
	}
	return mode, pub, added, kept, nil
}

// upgradeFits refuses a release the install cannot move to as it stands, before anything is asked:
// its front (sameFront) and where it listens (upgradePorts, returned), its provision hook, its
// database.schema_compat.
func (in *Installer) upgradeFits(env *EnvFile, mode string) (publish, error) {
	if in.O.Preloaded {
		if err := bridgesFree(in.R.Spec, in.O.networkdDir(), in.O.Dir); err != nil {
			return publish{}, err
		}
	}
	if err := in.sameFront(env, mode); err != nil {
		return publish{}, err
	}
	pub, err := in.upgradePorts(env, mode)
	if err != nil {
		return publish{}, err
	}
	if _, err := in.hook(); err != nil {
		return publish{}, err
	}
	if in.schemaOn() {
		if err := providers.SchemaCompat(in.R.Spec.DB().SchemaCompat, in.R.Spec.Images); err != nil {
			return publish{}, fmt.Errorf("database.schema_compat: %w", err)
		}
	}
	return pub, nil
}

// coresUpgrade refuses, before an upgrade changes anything, a release whose services ask more
// whole cores (services.<name>.cpus) than this host has beside CPU 0's: its start would fail, on
// the VM after the release's OS is written. Without a host to read, or on Docker Desktop, which
// gives no cores, the start judges.
func (in *Installer) coresUpgrade(ctx context.Context) error {
	if in.O.Tune == nil || len(coreRequests(in.R.Spec)) == 0 {
		return nil
	}
	// Read for this check alone: the upgrade's start reads the host again, from the env it writes.
	prev := in.tuned
	defer func() { in.tuned = prev }()
	// An engine or a host that does not read refuses: nothing changed yet, and the upgrade is
	// tried again once it answers (the start would fail on it all the same).
	sys, err := in.tuneSystem(ctx)
	if err != nil {
		return fmt.Errorf("reading this host's cores for the services' cpus: %w", err)
	}
	h, err := sys.Host()
	if err != nil {
		return fmt.Errorf("reading this host's cores for the services' cpus: %w", err)
	}
	if _, err := hostCPUSets(in.R.Spec, sys, h); errors.Is(err, tune.ErrCoresSpec) {
		return refuse("a release whose spec lint accepts (services.<name>.cpus)", "%s %s cannot run on any host, and nothing was changed: %w", in.R.Spec.Name, in.R.Manifest.ProjectVersion, err)
	} else if err != nil {
		return refuse("give the host the cores the services ask (services.<name>.cpus)", "%s %s cannot run here, and nothing was changed: %w", in.R.Spec.Name, in.R.Manifest.ProjectVersion, err)
	}
	return nil
}

// addedInputs are the inputs of the release in this mode the install does not record, and those
// whose recorded value the release's own check refuses (a table it picks no file of, an element a
// set refuses, a narrower check): each is given (--set, --answers), asked or defaulted as the
// release's own, so no recorded value the release refuses reaches the start.
func (in *Installer) addedInputs(env *EnvFile, mode string) []input {
	var added []input
	for _, i := range in.inputList(mode) {
		v, ok := env.Get(i.Key)
		// A required file input recorded empty would start on an empty file.
		if !ok || i.checkValue(v) != nil || i.File() && i.Required && v == "" {
			added = append(added, i)
		}
	}
	return added
}

// refusedRecord says why the release asks again input i, whose recorded value is v (addedInputs).
func (in *Installer) refusedRecord(i input, v string) string {
	m := in.R.Manifest
	if pick := in.tablePick(i.Key); pick != nil && pick(v) != nil {
		return fmt.Sprintf("the recorded value picks no table of %s %s", m.Name, m.ProjectVersion)
	}
	if pick := in.imagePick(i.Key); pick != nil && pick(v) != nil {
		return fmt.Sprintf("the recorded value chooses no image of %s %s", m.Name, m.ProjectVersion)
	}
	if err := i.checkValue(v); err != nil && i.Secret {
		return fmt.Sprintf("%s %s refuses the recorded value", m.Name, m.ProjectVersion)
	} else if err != nil {
		return fmt.Sprintf("%s %s refuses the recorded value (%v)", m.Name, m.ProjectVersion, err)
	}
	return fmt.Sprintf("%s %s requires a file, and the recorded one is empty", m.Name, m.ProjectVersion)
}

// keptInstaller returns the release the install's kept installer carries (readKept), and refuses
// one that is not the release it runs: kept with it in PrevDir, that installer is what a
// rollback goes back with. On Docker the installer of that release, run again, keeps itself; the
// VM's kept installer is its OS's, which no step of its verbs is sure to put back, so there the
// refusal — an absent one's too — has no fix, whatever the order of the two releases.
func (in *Installer) keptInstaller(ctx context.Context, name, version, revision string) (*keptRelease, error) {
	k, refused, err := in.installerOf(ctx, name, version, revision)
	if err == nil {
		return k, nil
	}
	if in.O.Preloaded {
		// An absent one too: the VM's comes from its OS's boot alone.
		refused = refused || errors.Is(err, os.ErrNotExist)
		err = fmt.Errorf("%s is not the installer of %s %s (revision %s), which the install runs: %w", in.ctl(), name, version, revision, err)
	} else {
		err = fmt.Errorf("%s is not the installer of %s %s (revision %s), so a rollback could not go back: re-run that release's installer in %s first (%w)",
			in.ctl(), name, version, revision, in.O.Dir, err)
	}
	if refused {
		return nil, refusal(in.fixOn(fmt.Sprintf("run the installer of %s %s with --dir %s", name, version, in.O.Dir), ""), err)
	}
	return nil, err
}

// installerOf returns the release the install's kept installer carries (readKept) when it is
// name's version at revision. refused tells it carries another release, or none it reads: a
// refusal's case; another error (a file that does not read, a probe that timed out, a stopped
// run) is a failure.
func (in *Installer) installerOf(ctx context.Context, name, version, revision string) (k *keptRelease, refused bool, err error) {
	other := false
	k, err = in.readKept(ctx, in.ctl(), func(m *release.Manifest) error {
		if m.Name == name && isAt(m.ProjectVersion, m.Revision, version, revision) {
			return nil
		}
		other = true
		return fmt.Errorf("it carries %s %s (revision %d)", m.Name, m.ProjectVersion, m.Revision)
	})
	if err != nil {
		return nil, other || errors.As(err, new(notCarried)), err
	}
	return k, false, nil
}

// newer refuses to upgrade to a release that is not after the one the install runs, ordered by
// the scheme the release records. A `command` scheme is the project's own program, which an
// install does not run: the order is then not checked.
func (in *Installer) newer(cur, rev string) error {
	m := in.R.Manifest
	if m.Scheme.Provider == "command" {
		in.O.logf("%s orders its versions with its own command, which an install does not run: not checking %s comes after %s", m.Name, m.ProjectVersion, cur)
		return nil
	}
	r, err := strconv.Atoi(rev)
	if err != nil {
		return fmt.Errorf("the install's revision %q is not a number", rev)
	}
	c, err := compareTo(m, cur)
	if err != nil {
		return err
	}
	if cmp.Or(c, cmp.Compare(r, m.Revision)) > 0 {
		return refuse(in.fixOn(laterFix(in.ctl()), ""), "%s runs %s %s (revision %d), after this installer's %s (revision %d)%s",
			in.O.Dir, m.Name, cur, r, m.ProjectVersion, m.Revision, in.fixOn(fmt.Sprintf(": `%s rollback --dir %s` goes back one upgrade", in.ctl(), in.O.Dir), ""))
	}
	return nil
}

// sameFront refuses a release whose front the install cannot keep: a front where the install has
// none or none where it has one, a TLS mode it no longer offers, a route's domain under an input
// the install records empty, or one it does not record for a route the install publishes, routes
// the recorded domains make clash (routeDomains). A route the release adds is decided as a first
// install decides it: on its domain input's recorded value, or on the value given to that input
// the release adds (upgradeRoutes); in loopback mode on its own port (upgradePorts).
func (in *Installer) sameFront(env *EnvFile, mode string) error {
	m := in.R.Manifest
	_, served := env.Get("STOWAGE_TLS_MODE") // recorded by an install with a front
	switch {
	case !in.R.Spec.HasFront() && served:
		return refuse("install the release afresh", "%s %s has no front, and this install serves through one: a release without a front needs a new install", m.Name, m.ProjectVersion)
	case !in.R.Spec.HasFront():
		return nil
	case !served:
		return refuse("install the release afresh", "%s %s serves through a front, and this install has none: a front needs a new install", m.Name, m.ProjectVersion)
	}
	if !slices.Contains(in.R.Spec.Front.TLSModes, mode) {
		return refuse(in.fixOn(in.ctl()+" --dir "+in.O.Dir+" --tls MODE moves the install to a mode it offers, then upgrade", in.vmCtl()+" install --tls MODE moves the install to a mode it offers, then upgrade"), "%s %s does not offer the TLS mode this install uses (%s)", m.Name, m.ProjectVersion, mode)
	}
	if mode == Loopback {
		return nil
	}
	unrecorded := false
	for _, r := range in.R.Spec.Front.Routes {
		v, recorded := env.Get(r.DomainInput)
		_, published := env.Get(spec.URLVar(r.Name))
		switch {
		case !recorded && !published:
			unrecorded = true // an input the release adds: given with the others
		case v == "":
			rerun := in.fixOn(fmt.Sprintf("%s --dir %s --set %s=<domain>", in.ctl(), in.O.Dir, r.DomainInput), fmt.Sprintf("%s install --set %s=<domain>", in.vmCtl(), r.DomainInput))
			return refuse(rerun+", then upgrade", "%s %s takes the domain of %s from %s, which this install does not record (or records empty): give it to a re-run of the installer the install runs, `%s`, then upgrade",
				m.Name, m.ProjectVersion, r.Name, r.DomainInput, rerun)
		}
	}
	if unrecorded {
		return nil // the routes' domains are checked once given (upgradeRoutes)
	}
	_, err := in.routeDomains(mode, func(k string) string { v, _ := env.Get(k); return v })
	if err != nil {
		rerun := in.fixOn(in.ctl()+" --dir "+in.O.Dir, in.vmCtl()+" install --set KEY=<domain>")
		return refuse(rerun+" gives the routes their domains, then upgrade", "%s %s: %w; give the routes their domains with a re-run of the installer the install runs, `%s`, then upgrade", m.Name, m.ProjectVersion, err, rerun)
	}
	return nil
}

// certFix is the fix of an upgrade the install's byo certificate does not cover: a re-run of the
// install giving it one that does.
func (in *Installer) certFix() string {
	return in.fixOn(in.ctl()+" --dir "+in.O.Dir, in.vmCtl()+" install") + " --cert FILE --key FILE gives the install a certificate that covers it, then upgrade"
}

// upgradePorts is where the upgraded install's front listens: in a TLS mode the recorded HTTP and
// HTTPS ports; in loopback mode the recorded address, each route the install publishes on its
// recorded port, and each route the release adds on its port from --ports, else the release's
// front.loopback_ports — one no other route has, no L4 route publishes, and free on the host.
// --ports names only a route the release adds.
func (in *Installer) upgradePorts(env *EnvFile, mode string) (publish, error) {
	s, o, m := in.R.Spec, &in.O, in.R.Manifest
	get := func(k string) string { v, _ := env.Get(k); return v }
	switch {
	case !s.HasFront() && len(o.Ports) > 0:
		return publish{}, refuse(in.flagFix("leave out --ports"), "--ports: %s %s has no front", m.Name, m.ProjectVersion)
	case !s.HasFront():
		return publish{}, nil
	case mode != Loopback && len(o.Ports) > 0:
		return publish{}, refuse(in.flagFix("leave out --ports"), "--ports is for loopback mode: this install's front serves %s, on its recorded ports", mode)
	}
	none := func(string) bool { return false }
	recorded, err := in.recordedFrontPorts(env, mode, false, none)
	if err != nil {
		return publish{}, err
	}
	if mode != Loopback {
		return publish{addr: "127.0.0.1", all: true, ports: recorded, unserved: in.unservedPorts(mode)}, nil
	}
	pub := publish{addr: get("STOWAGE_LOOPBACK_ADDRESS"), ports: map[string]int{}}
	added := publish{addr: pub.addr, ports: map[string]int{}}
	for _, r := range s.Front.Routes {
		if _, ok := env.Get(spec.URLVar(r.Name)); ok {
			if _, given := o.Ports[r.Name]; given {
				return publish{}, refuse(in.flagFix("leave out --ports "+r.Name), "--ports: the route %s is recorded at the install, and an upgrade keeps its port (only a route the release adds is given one)", r.Name)
			}
			pub.ports[r.Name] = recorded[r.Name]
			continue
		}
		p, ok := o.Ports[r.Name]
		if !ok {
			p, ok = s.Front.LoopbackPorts[r.Name]
		}
		if !ok {
			return publish{}, refuse(in.flagFix("--ports "+r.Name+"=PORT"), "%s %s adds the route %s, which has no loopback port%s", m.Name, m.ProjectVersion, r.Name, in.flagFix(": give it one with --ports "+r.Name+"=PORT"))
		}
		if p < 1 || p > 65535 {
			return publish{}, refuse(in.flagFix("--ports "+r.Name+"=PORT, a port from 1 to 65535"), "--ports: %s=%d is not a TCP port", r.Name, p)
		}
		pub.ports[r.Name], added.ports[r.Name] = p, p
	}
	for _, k := range sortedKeys(o.Ports) {
		if _, ok := pub.ports[k]; !ok {
			return publish{}, refuse(in.flagFix("--ports names a route the release adds"), "--ports: %q is no route (%s)", k, strings.Join(s.Front.RouteNames(), ", "))
		}
	}
	for _, k := range sortedKeys(added.ports) {
		for _, other := range sortedKeys(pub.ports) {
			if other != k && pub.ports[other] == added.ports[k] {
				return publish{}, refuse(in.flagFix("--ports "+k+"=PORT"), "%s %s adds the route %s on port %d, which %s has%s", m.Name, m.ProjectVersion, k, added.ports[k], other, in.flagFix(": choose another with --ports "+k+"=PORT"))
			}
		}
	}
	if err := in.l4Clash(added); err != nil {
		return publish{}, err
	}
	// A port the install records for a route the release removes is the stack's own (its front
	// holds it until the upgrade's start): an added route may take it, unprobed.
	kept := map[string]bool{}
	for _, r := range s.Front.Routes {
		kept[PortVar(r.Name)] = true
	}
	added.unserved = map[string]bool{}
	for _, k := range env.Keys() {
		if !strings.HasPrefix(k, "STOWAGE_PORT_") || kept[k] {
			continue
		}
		if p, ok := recordedPortOf(get(k)); ok {
			for name, q := range added.ports {
				if q == p {
					added.unserved[name] = true
				}
			}
		}
	}
	return pub, in.portsFree(added)
}

// upgradeRoutes records in next the URL of each route the release adds (and its port in loopback
// mode) as a first install records it, where pub has the front listen; the routes the install
// publishes keep theirs (routePaths). In a TLS mode every route's domain is its domain input's
// value — recorded, or given to an input the release adds — and the routes must not clash on
// them (routeDomains).
func (in *Installer) upgradeRoutes(env, next *EnvFile, mode string, pub publish) error {
	s, m := in.R.Spec, in.R.Manifest
	if !s.HasFront() {
		return nil
	}
	get := func(k string) string { v, _ := next.Get(k); return v }
	if mode != Loopback {
		for _, r := range s.Front.Routes {
			if get(r.DomainInput) == "" {
				return refuse(in.flagFix("--set "+r.DomainInput+"=<domain>"), "%s %s adds the route %s, whose domain %s nothing gives%s", m.Name, m.ProjectVersion, r.Name, r.DomainInput, in.flagFix(": --set "+r.DomainInput+"=<domain>"))
			}
		}
	}
	// In byo mode the install's certificate must cover the domain of a route the release adds, as
	// a re-run's.
	adds := slices.ContainsFunc(s.Front.Routes, func(r spec.Route) bool { _, ok := env.Get(spec.URLVar(r.Name)); return !ok })
	// An L4 route the front terminates TLS on: its domain given, and in byo covered, whether the
	// release adds it or its tls (an upgrade records no mark of either).
	var l4 []spec.L4Route
	if mode != Loopback {
		for _, r := range s.L4.Routes {
			if !r.Terminated() {
				continue
			}
			if get(r.TLS.DomainInput) == "" {
				return refuse(in.flagFix("--set "+r.TLS.DomainInput+"=<domain>"), "%s %s terminates TLS on the L4 route %s, whose domain %s nothing gives%s", m.Name, m.ProjectVersion, r.Name, r.TLS.DomainInput, in.flagFix(": --set "+r.TLS.DomainInput+"=<domain>"))
			}
			l4 = append(l4, r)
		}
	}
	if mode == "byo" && (adds || len(l4) > 0) {
		_, leaf, err := readLeaf(filepath.Join(in.O.Dir, TLSDir, "cert.pem"))
		if err != nil {
			return fmt.Errorf("the install's certificate: %w", err)
		}
		for _, r := range s.Front.Routes {
			if _, ok := env.Get(spec.URLVar(r.Name)); !ok && leaf.VerifyHostname(get(r.DomainInput)) != nil {
				return refuse(in.certFix(), "%s %s adds the route %s: the install's certificate does not cover %s (%s)", m.Name, m.ProjectVersion, r.Name, get(r.DomainInput), r.DomainInput)
			}
		}
		for _, r := range l4 {
			if leaf.VerifyHostname(get(r.TLS.DomainInput)) != nil {
				return refuse(in.certFix(), "%s %s: the install's certificate does not cover %s (%s), the domain of the L4 route %s", m.Name, m.ProjectVersion, get(r.TLS.DomainInput), r.TLS.DomainInput, r.Name)
			}
		}
	}
	domains, err := in.routeDomains(mode, get)
	if err != nil {
		return fmt.Errorf("%s %s: %w", m.Name, m.ProjectVersion, err)
	}
	if err := in.routePaths(next, mode); err != nil {
		return err
	}
	for _, r := range s.Front.Routes {
		if _, ok := env.Get(spec.URLVar(r.Name)); !ok {
			routeVars(next, mode, r, pub, domains[r.Name])
		}
	}
	return nil
}

// onlyAdded refuses a --set or answers key that is not an input the release adds: an upgrade keeps
// every recorded value.
func (in *Installer) onlyAdded(env *EnvFile, added []input) error {
	var recorded, unknown []string
	for _, m := range []map[string]string{in.O.Set, in.O.Answers} {
		for _, k := range sortedKeys(m) {
			_, rec := env.Get(k)
			switch {
			case slices.ContainsFunc(added, func(i input) bool { return i.Key == k }):
			case rec && !slices.Contains(recorded, k):
				recorded = append(recorded, k)
			case !rec && !slices.Contains(unknown, k):
				unknown = append(unknown, k)
			}
		}
	}
	if len(recorded) > 0 {
		return refuse("leave out "+strings.Join(recorded, ", ")+": a re-run of the installer the install runs changes a recorded input", "%s: recorded at the install, and an upgrade keeps it (only an input the release adds is set)", strings.Join(recorded, ", "))
	}
	if len(unknown) > 0 {
		var keys []string
		for _, i := range added {
			keys = append(keys, i.Key)
		}
		return refuse("leave out "+strings.Join(unknown, ", "), "no input this release adds is named %s (it adds: %s)", strings.Join(unknown, ", "), cmp.Or(strings.Join(keys, ", "), "none"))
	}
	return nil
}

// upgradeEnv is env with what the release adds and its own values: version, revision and images.
// It returns which keys hold secrets.
func (in *Installer) upgradeEnv(env *EnvFile, mode string, added []input, values map[string]string) (*EnvFile, map[string]bool, error) {
	s := in.R.Spec
	next := NewEnvFile()
	for _, k := range env.Keys() {
		if slices.Contains(in.dropped.inputs, k) || in.retiredToken(k) {
			continue
		}
		v, _ := env.Get(k)
		next.Set(k, v)
	}
	secrets := map[string]bool{}
	derived := derivedInputs(env) // the added inputs as inputs() took them (in.derived)
	for _, i := range added {
		if v, ok := values[i.Key]; ok || !i.Advanced { // an advanced input only when given
			next.Set(i.Key, v)
		}
		secrets[i.Key] = i.Secret
		derived[i.Key] = in.derived[i.Key]
	}
	recordDerived(next, derived)
	if err := in.generateMissing(next, in.secrets(), secrets); err != nil {
		return nil, nil, err
	}
	rotationVars(in.secrets(), func(k string) bool { _, ok := next.Get(k); return ok }, func(k, v string) { next.Set(k, v); secrets[k] = true })
	acceptedVars(in.secrets(), func(k string) string { v, _ := next.Get(k); return v }, func(k, v string) { next.Set(k, v); secrets[k] = true })
	for _, k := range sortedKeys(s.SafeDefaults) {
		if _, ok := next.Get(k); ok {
			continue
		}
		v := s.SafeDefaults[k]
		if relaxed, ok := s.Front.LoopbackEnv[k]; ok && mode == Loopback {
			v = relaxed
		}
		next.Set(k, v)
	}
	next.Set("STOWAGE_PROJECT_VERSION", in.R.Manifest.ProjectVersion)
	next.Set("STOWAGE_REVISION", strconv.Itoa(in.R.Manifest.Revision))
	if _, ok := next.Get(IPv6Var); !ok {
		next.Set(IPv6Var, "false") // an install made before --ipv6
	}
	prefix, _ := env.Get("STOWAGE_REGISTRY")
	in.stowageImageVars(next, prefix)
	for _, k := range s.ImageNames() {
		next.Set(ImageVar(k), in.imageRef(prefix, k))
	}
	in.profilesVar(next)
	in.l4Vars(next)
	in.fileVars(next)
	return next, secrets, next.Check()
}

// snapshot dumps the database of the running stack into SnapshotsDir, readable by the operator
// only, and returns the file; "" when the release has no database. A dump that fails leaves no
// file.
func (in *Installer) snapshot(ctx context.Context, env *EnvFile) (string, error) {
	d := in.R.Spec.DB()
	if d.Service == "" {
		return "", nil
	}
	dir := in.path(SnapshotsDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	final := filepath.Join(dir, time.Now().UTC().Format("2006-01-02T15-04-05Z")+".sql.gz")
	in.O.logf("dumping the database to %s", final)
	f, err := os.CreateTemp(dir, ".partial-")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	gz := gzip.NewWriter(f)
	_, err = in.O.Docker.Run(ctx, Cmd{
		Args:   append(in.composeBase(), "exec", "-T", d.Service, "pg_dump", "-U", d.Roles.Migrate, d.Name),
		Env:    env.Environ(in.O.environ()),
		Stdout: gz,
	})
	err = errors.Join(err, gz.Close(), f.Sync(), f.Close())
	if err == nil {
		err = os.Rename(f.Name(), final)
	}
	if err != nil {
		return "", fmt.Errorf("the database could not be dumped, so nothing was changed: %w", err)
	}
	return final, nil
}

// keepPrev keeps the running release — kept, the install's kept installer — in PrevDir, replacing
// the one kept before. Its stack files are rendered from that release, not copied from the
// install, whose files an interrupted upgrade may have left at another release; another
// Stowage's release is copied as the install holds it, as its installer, which a rollback starts
// it with, writes them again.
func (in *Installer) keepPrev(env *EnvFile, st state, kept *keptRelease) error {
	tmp := in.path(PrevDir + ".new")
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.Mkdir(tmp, 0o700); err != nil {
		return err
	}
	if kept.Release != nil {
		if err := (&Installer{R: kept.Release, O: in.O}).renderStack(env, tmp); err != nil {
			return err
		}
	} else {
		// Another Stowage's stack files are its own to render: those its last start wrote.
		for _, f := range stackFiles {
			if err := copyFile(in.path(f), filepath.Join(tmp, f), stackFileMode(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if err := copyFile(in.ctl(), filepath.Join(tmp, in.R.Ctl()), 0o755); err != nil {
		return err
	}
	if err := env.WriteFile(filepath.Join(tmp, envName)); err != nil {
		return err
	}
	// What the hook returned, which a rollback takes back what the upgrade dropped from.
	if err := copyFile(in.path(ProvisionEnv), filepath.Join(tmp, ProvisionEnv), 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, prevState), append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.RemoveAll(in.path(PrevDir)); err != nil {
		return err
	}
	return os.Rename(tmp, in.path(PrevDir))
}

// copyFile replaces dst with a copy of src and mode, atomically.
func copyFile(src, dst string, mode os.FileMode) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeAtomic(dst, f, mode, nil)
}

// restoreReturned takes back, from what the hook returned when the previous release ran (kept),
// the keys the hook's record cur lacks: what an upgrade dropped. Nothing is kept: nothing to do.
func restoreReturned(kept, cur string) error {
	prev, err := ReadEnvFile(kept)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	now, err := ReadEnvFile(cur)
	if errors.Is(err, os.ErrNotExist) {
		now, err = NewEnvFile(), nil
	}
	if err != nil {
		return err
	}
	changed := false
	for _, k := range prev.Keys() {
		if _, ok := now.Get(k); !ok {
			v, _ := prev.Get(k)
			now.Set(k, v)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return now.WriteFile(cur)
}

// releaseKeys are the recorded values a release sets: a rollback takes them back from the
// previous release and keeps every other value, so a secret an upgrade added is the same when
// the release that uses it comes back.
func releaseKey(k string) bool {
	switch k {
	case "STOWAGE_PROJECT_VERSION", "STOWAGE_REVISION", InstallerVar, InstallerOfVar, FrontImageVar, ChownImageVar:
		return true
	}
	return strings.HasPrefix(k, "STOWAGE_IMAGE_")
}

// Rollback goes back to the release the last upgrade replaced. It is run by the installer of the
// release the install runs, and refuses — before anything changes — when the database moved past
// what the previous release reads: a rollback barrier since, or a previous release that does not
// read a newer schema. A check that cannot run does not refuse.
func (in *Installer) Rollback(ctx context.Context) (err error) {
	var mutated bool
	defer afterChange(&mutated, &err)
	o := &in.O
	env, locked, err := in.openLocked(ctx)
	if err != nil {
		return err
	}
	// The previous release's installer starts it, taking the lock itself.
	unlock := sync.OnceFunc(locked)
	defer unlock()
	m := in.R.Manifest
	name, cur, rev, err := in.sameProject(env, m)
	if err != nil {
		return err
	}
	prev := in.path(PrevDir)
	kept, err := in.readPrevState()
	if err != nil {
		return err
	}
	if kept == nil {
		return refuse("nothing to go back to: an upgrade keeps the release it replaces", "%s has no previous release to go back to (an upgrade keeps one)", o.Dir)
	}
	st := *kept
	prevEnv, err := ReadEnvFile(filepath.Join(prev, envName))
	if err != nil {
		return err
	}
	pname, pversion, prevRev := runs(prevEnv)
	// A stopped upgrade or rollback is finished by whichever installer runs it; any other rollback
	// by the installer the install keeps, refused before the kept release is read.
	stopped := isAt(st.ProjectVersion, st.Revision, cur, rev)
	if !stopped && !isAt(m.ProjectVersion, m.Revision, cur, rev) {
		fix := sameArgs(in.ctl(), "a rollback is run by the installer the install keeps", "")
		if sameFile(o.Self, in.ctl()) {
			// This is the kept one: an upgrade to the release installed stopped before it kept its own.
			fix = fmt.Sprintf("run the installer of %s %s (revision %s) instead of this one, with the same arguments: the install runs that release, and the upgrade to it stopped before it kept its own installer", name, cur, rev)
		}
		// The VM's rollback is its daemon's, whose plan reads this as its OS's: no installer is
		// the operator's to run there.
		way := in.fixOn(fmt.Sprintf(": a rollback is run by the installer the install keeps, `%s rollback --dir %s`", in.ctl(), o.Dir), "")
		return refuse(in.fixOn(fix, ""), "%s runs %s %s (revision %s), and this installer carries %s (revision %d)%s",
			o.Dir, name, cur, rev, m.ProjectVersion, m.Revision, way)
	}
	var mixed error // PrevDir holding more than one release, told before its installer is run
	pk, err := in.readKept(ctx, filepath.Join(prev, in.R.Ctl()), func(pm *release.Manifest) error {
		if pm.Name != name || pm.ProjectVersion != st.ProjectVersion || pm.Revision != st.Revision ||
			pname != name || !isAt(st.ProjectVersion, st.Revision, pversion, prevRev) {
			mixed = refuse("look into "+prev+": its installer, its record and its .env must name the release a rollback goes back to", "%s does not hold one release: its installer carries %s %s (revision %d), its record says %s (revision %d), its .env %s %s (revision %s)",
				prev, pm.Name, pm.ProjectVersion, pm.Revision, st.ProjectVersion, st.Revision, pname, pversion, prevRev)
		}
		return mixed
	})
	switch {
	case mixed != nil:
		return mixed
	case errors.As(err, new(notCarried)):
		// It carries no release it reads: nothing to go back with.
		return refusal("stay on the installed release: the installer kept for going back does not read its own release", fmt.Errorf("the previous release's installer: %w", err))
	case err != nil:
		return fmt.Errorf("the previous release's installer: %w", err)
	}
	if stopped {
		// A rollback that stopped after .env switched, or an upgrade that stopped before it (its
		// stack files may already be the next release's): the stack files and the installer
		// PrevDir keeps, then the start.
		if o.DryRun {
			o.logf("a run would finish the upgrade from or the rollback to %s %s that stopped", name, cur)
			return nil
		}
		o.logf("finishing the upgrade from or the rollback to %s %s that stopped, back on it", name, cur)
		mutated = true
		if err := in.restoreStack(prev, true); err != nil {
			return err
		}
		if err := copyFile(filepath.Join(prev, in.R.Ctl()), in.ctl(), 0o755); err != nil {
			return err
		}
		if err := os.RemoveAll(prev); err != nil {
			return err
		}
		in.inputBeforeHandover(ctx, pk.Manifest)
		return in.startKept(ctx, pk.Manifest, pk.Release, o.Offline || !pinnedImages(env), true, unlock)
	}
	o.Offline = o.Offline || !pinnedImages(prevEnv)
	// back is the previous release as this Stowage reads it: nil when another built it, whose
	// spec only its own installer reads.
	var back *Installer
	if pk.Release != nil {
		back = &Installer{R: pk.Release, O: in.O}
	} else {
		o.logf("%s: what only its spec tells is not checked", pk.foreign())
	}
	rolled := NewEnvFile()
	var postures []string
	// A value the release sets is the previous release's, or none where it records none (an image
	// only the newer release has); so is an input picking a table or choosing an image (the
	// upgrade may have asked it again).
	for _, k := range env.Keys() {
		v, _ := env.Get(k)
		// An input picking a table or choosing an image, in either release, takes back its value
		// from before the upgrade, which the previous release ran: the posture goes back with the
		// release, a re-run's change since included; said once the rollback is past its checks.
		if pv, ok := prevEnv.Get(k); ok && pv != v && (in.picks(k) || back != nil && back.picks(k)) {
			postures = append(postures, fmt.Sprintf("%s goes back to the value %s %s ran with", k, name, pk.projectVersion()))
			v = pv
		}
		// A value the previous release cannot read (a file given to the newer one for what it reads
		// as text, or the other way) is the one it ran with, or none. A release whose spec this
		// installer does not read is judged by its own record alone.
		pv, prevOK := prevEnv.Get(k)
		unreadable := false
		if back == nil {
			unreadable = isFileValue(v) && !isFileValue(pv)
		} else if i, ok := back.R.Spec.Input(k); ok {
			// A file input it requires, emptied since, would not start either.
			unreadable = wrongForm(i, v) || i.File() && i.Required && v == ""
		}
		if unreadable {
			postures = append(postures, fmt.Sprintf("%s goes back to the value %s %s ran with", k, name, pk.projectVersion()))
		}
		if releaseKey(k) || unreadable {
			if !prevOK {
				continue
			}
			v = pv
		}
		rolled.Set(k, v)
	}
	for _, k := range prevEnv.Keys() {
		if _, ok := rolled.Get(k); !ok {
			v, _ := prevEnv.Get(k)
			rolled.Set(k, v)
		}
	}
	if back != nil {
		back.fileVars(rolled)
	}
	if err := in.baselineCheck(pk, st); err != nil {
		return err
	}
	if err := in.volumesSplit(); err != nil {
		return err
	}
	if err := in.checkDocker(ctx); err != nil {
		return err
	}
	// The images before anything changes: the previous release's, as its spec tells them, else
	// as its record does (a release whose spec this installer does not read). A dry run pulls them
	// only when the check may read them.
	switch {
	case back != nil && (!o.DryRun || in.schemaOn() && back.schemaOn()):
		if err := back.fetchImages(ctx, rolled); err != nil {
			return err
		}
	case back == nil && !o.DryRun:
		if err := in.fetchList(ctx, rolled, recordedImages(prevEnv), nil); err != nil {
			return err
		}
	}
	if err := in.rollbackCheck(ctx, back, env, prevEnv, st); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stopped before anything changed: %w", err)
	}
	if o.DryRun {
		o.logf("a run would go back to %s %s (revision %d)", pk.Manifest.Name, st.ProjectVersion, st.Revision)
		return nil
	}
	for _, p := range postures {
		o.logf("%s", p)
	}
	mutated = true // FailedDir, then the files go back
	failed := in.path(FailedDir)
	if err := os.RemoveAll(failed); err != nil {
		return err
	}
	if err := os.Mkdir(failed, 0o700); err != nil {
		return err
	}
	for _, f := range append(slices.Clone(stackFiles), envName, in.R.Ctl()) {
		mode := stackFileMode(f)
		switch f {
		case envName:
			mode = 0o600
		case in.R.Ctl():
			mode = 0o755
		}
		if err := copyFile(in.path(f), filepath.Join(failed, f), mode); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// As an upgrade: stack files, then .env (the switch), then the installer; PrevDir stays whole
	// until the end, so an interrupted rollback can run again.
	if err := in.restoreStack(prev, back == nil); err != nil {
		return err
	}
	// The newer release's list and the one rolled back to's: a value either recorded comes back.
	in.recordInputKeys(rolled, env, prevEnv)
	if back != nil { // the rolled-back release's own inputs, when its spec is read
		back.recordInputKeys(rolled, rolled)
	}
	// The previous release's files before its .env, as every .env write (writeEnv); one whose
	// spec this installer does not read has its own installer's start write them.
	if back != nil {
		if err := back.writeEnv(rolled); err != nil {
			return err
		}
	} else if err := rolled.WriteFile(in.path(envName)); err != nil {
		return err
	}
	if err := restoreReturned(filepath.Join(prev, ProvisionEnv), in.path(ProvisionEnv)); err != nil {
		return err
	}
	in.forgetChanges()
	if err := copyFile(filepath.Join(prev, in.R.Ctl()), in.ctl(), 0o755); err != nil {
		return err
	}
	if err := os.RemoveAll(prev); err != nil {
		return err
	}
	// Not --offline for images fetched above: an install by digest offline would record them by
	// tag. Its own installer finds them there, and pulls what its record does not name.
	in.inputBeforeHandover(ctx, pk.Manifest)
	if err := in.startKept(ctx, pk.Manifest, pk.Release, o.Offline, false, unlock); err != nil {
		return fmt.Errorf("%w\nthe install records %s %s; the release left is kept in %s", err, pk.Manifest.Name, st.ProjectVersion, failed)
	}
	return nil
}

// startKept starts the release the install now records, m, with the installer it keeps: a release
// is started by its own Stowage's code, whichever Stowage built the one this installer carries.
// On Docker that is a re-run of it (without the provision hook); a VM's installer (an OS
// bundle's) runs its boot, which brings up the release the install records. The child locks the
// install, and says how to start it again if it cannot: unlock releases this run's lock, held
// until then — handed to the child (flock.Hand) when its Stowage takes a lock handed to it
// (handsLock), so no other run comes between them; released before it otherwise, as such a child
// takes the lock anew. rel is that release as this Stowage reads it, nil when another Stowage
// built it. stopped is a run finishing one that stopped, which may have stopped before the newer
// release ever ran on the data.
func (in *Installer) startKept(ctx context.Context, m *release.Manifest, rel *Release, offline, stopped bool, unlock func()) error {
	defer unlock()
	if in.lockHeld == nil || !handsLock(m) {
		unlock()
	} else {
		in.O.handLock = in.lockHeld
		defer func() { in.O.handLock = nil }()
	}
	args := []string{"--dir", in.O.Dir, "--no-input", "--no-provision"}
	if m.Bundled() {
		args = []string{bootCmd, "--dir", in.O.Dir}
	} else if offline {
		args = append(args, "--offline")
	}
	in.O.logf("starting %s %s (revision %d) with its own installer: %s %s", m.Name, m.ProjectVersion, m.Revision, in.ctl(), strings.Join(args, " "))
	// The rollback changed the install already: whatever the child says, this run failed.
	if err := childFailed(in.ctl(), in.O.exec(ctx, in.ctl(), args)); err != nil {
		return err
	}
	// The child, whichever Stowage built it, words its skipped hook as an operator's
	// --no-provision: the rollback says why it skipped it, for a release with a hook (one this
	// Stowage cannot read may have one).
	if m.Bundled() {
		return nil
	}
	has := ""
	if rel == nil {
		has = ", if it has one,"
	} else if h, err := (&Installer{R: rel, O: in.O}).hook(); err != nil {
		has = ", if it has one,"
	} else if h == nil {
		return nil
	}
	data := "on the data as the newer release left it"
	if stopped {
		data = "on the data as the run that stopped left it (as it was, if it stopped before the newer release started)"
	}
	in.O.logf("the provision hook is not run on a rollback (the --no-provision above is the rollback's): `%s provision --dir %s` runs %s %s's hook%s %s, only if that release needs it", in.ctl(), in.O.Dir, m.Name, m.ProjectVersion, has, data)
	return nil
}

// lockHandedSince is the first Stowage whose installers take, as their lock, the one the run that
// started them handed them (flock.Hand); an earlier one's would find it held.
const lockHandedSince = "0.39.0"

// handsLock reports whether the installer of release m, by the Stowage its manifest records,
// takes a lock handed to it.
func handsLock(m *release.Manifest) bool {
	order, err := version.SemVer{}.Compare(m.StowageVersion, lockHandedSince)
	return err == nil && order >= 0
}

// rollbackRefused is the rollback check's refusal: the database moved past what the previous
// release reads, so going back would leave the install unable to start.
type rollbackRefused string

func (e rollbackRefused) Error() string { return string(e) }

// rollbackCheck refuses to go back when the database moved past what the previous release reads.
// The installed release's provider reads the database; whether the previous release reads a newer
// schema is the previous release's own provider's answer (back).
func (in *Installer) rollbackCheck(ctx context.Context, back *Installer, env, prevEnv *EnvFile, st state) error {
	if !in.schemaOn() {
		return nil
	}
	unchecked := func(why string, a ...any) error {
		in.O.logf("going back unchecked: "+why, a...)
		return nil
	}
	if st.Schema == "" {
		return unchecked("the schema version before the upgrade was not recorded")
	}
	if !schemaVersion.MatchString(st.Schema) {
		return unchecked("the schema version recorded before the upgrade, %q, is not a migration number", st.Schema)
	}
	s := schema{in: in, stack: env}
	now, err := s.current(ctx, env)
	if err != nil {
		return unchecked("the schema version could not be read (%v)", err)
	}
	if !laterSchema(now, st.Schema) {
		return nil
	}
	refuse := func(why string) error {
		var b strings.Builder
		fmt.Fprintf(&b, "refusing: %s; going back would leave the install unable to start.", why)
		if st.Snapshot != "" {
			fmt.Fprintf(&b, "\nRestore from the snapshot taken before the upgrade instead: %s", st.Snapshot)
		}
		return rollbackRefused(b.String())
	}
	barriers, err := s.barriers(ctx, st.Schema)
	if err != nil {
		in.O.logf("the rollback barriers could not be read (%v)", err)
	} else if barriers != "" {
		return refuse(fmt.Sprintf("the database carries %s, which removed something %s may still use", barriers, st.ProjectVersion))
	}
	if back == nil {
		return unchecked("whether %s reads the newer schema %s is not known: another Stowage built it", st.ProjectVersion, now)
	}
	if !back.schemaOn() {
		return unchecked("%s declares no schema compatibility", st.ProjectVersion)
	}
	reads, err := (schema{in: back, stack: env}).readsNewer(ctx, prevEnv, now)
	if err != nil {
		return unchecked("whether %s reads the newer schema %s is not known (%v)", st.ProjectVersion, now, err)
	}
	if !reads {
		return refuse(fmt.Sprintf("the database is at %s, and %s predates reading a newer schema", now, st.ProjectVersion))
	}
	in.O.logf("the database is at %s; %s reads past the newer migrations", now, st.ProjectVersion)
	return nil
}

// baseline is the schema baseline the release declares (providers.SchemaBaseline); 0 for a release
// without a database, which has no schema to share.
func (in *Installer) baseline() (int, error) {
	if !in.R.Spec.HasDatabase() {
		return 0, nil
	}
	return providers.SchemaBaseline(in.R.Spec.DB().SchemaCompat)
}

func (in *Installer) projectVersion() string { return in.R.Manifest.ProjectVersion }

// baselined is a release whose schema baseline is told: an installer's own, or a kept release's,
// read from its payload whichever Stowage built it.
type baselined interface {
	baseline() (int, error)
	projectVersion() string
}

// baselines are the schema baselines of the releases from (the install's) and to; ok is false
// when either has no database or its baseline does not read (said in the log): the check then
// does not refuse.
func baselines(o *Options, from, to baselined) (int, int, bool) {
	a, err := from.baseline()
	if err != nil {
		o.logf("the schema baseline of %s is not known (%v): not checked", from.projectVersion(), err)
		return 0, 0, false
	}
	b, err := to.baseline()
	if err != nil {
		o.logf("the schema baseline of %s is not known (%v): not checked", to.projectVersion(), err)
		return 0, 0, false
	}
	return a, b, a != 0 && b != 0
}

// baselineCheck refuses to go back to the release back when it starts another schema baseline
// than the installed one: decided from the two specs alone, before Docker is asked anything, back's
// read from its payload whichever Stowage built it.
func (in *Installer) baselineCheck(back *keptRelease, st state) error {
	from, to, ok := baselines(&in.O, in, back)
	if !ok || from == to {
		return nil
	}
	return rollbackRefused(fmt.Sprintf("refusing: the database is at schema baseline %d, and %s starts baseline %d, which shares no schema with it; going back would leave the install unable to start, and takes a fresh install of %s.",
		from, st.ProjectVersion, to, st.ProjectVersion))
}
