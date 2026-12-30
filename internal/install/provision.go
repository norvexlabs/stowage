package install

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/flock"
	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/spec"
)

// The provision hook runs as a service Stowage adds to the stack, from its own compose file.
const (
	ProvisionService = "stowage-provision"
	ProvisionCompose = "stowage-provision.yaml"
	// ProvisionEnv records what the hook returned, KEY='value' as in .env; the next run receives
	// it, so a value the hook minted comes back to it.
	ProvisionEnv = "provision.env"
	// lifecycleLock is held for a whole provision, upgrade, rollback or reset-db: one at a time per install.
	lifecycleLock = ".stowage.lock"
)

var errLocked = errors.New("locked")

// Bounds on one run of the hook.
var (
	provisionTimeout  = 30 * time.Minute
	maxProvisionOut   = 1 << 20  // bytes of stdout
	maxProvisionLine  = 64 << 10 // a recorded line stays within maxEnvLine
	maxProvisionKeys  = 256
	maxProvisionTotal = 256 << 10 // bytes provision.env may hold, across runs
	maxBadLinesListed = 5
)

// decodeProvision decodes a provision hook (providers.DecodeProvision); tests replace it to count
// the decodes.
var decodeProvision = providers.DecodeProvision

// hook returns the release's provision hook, nil when it has none.
func (in *Installer) hook() (*providers.ProvisionHook, error) {
	h, err := decodeProvision(in.R.Spec.Short(), in.R.Spec.Hooks.Provision, in.R.Spec.Images)
	if err != nil {
		return nil, fmt.Errorf("hooks.provision: %w", err)
	}
	return h, nil
}

// hookEnv lists the recorded keys the provision hook receives as variables (declaredEnv).
func (in *Installer) hookEnv(env *EnvFile, h *providers.ProvisionHook) []string {
	return in.declaredEnv(env, h.Keys())
}

// declaredEnv lists the recorded keys a container Stowage runs with the install's values (the
// provision hook, a `command` provider) receives as variables, its env listing keys: the values
// Stowage provides, each route's URL, and each of keys recorded. Nothing else of .env reaches it:
// not a secret it did not ask for, nor an image, a port or compose's own settings. A file input or
// a secret delivered as a file stays out: it gets its file (declaredFiles).
func (in *Installer) declaredEnv(env *EnvFile, keys []string) []string {
	out := in.providedEnv(env)
	files := in.declaredFiles(keys)
	for _, k := range keys {
		if _, ok := env.Get(k); ok && !slices.Contains(out, k) && !slices.Contains(files, k) {
			out = append(out, k)
		}
	}
	return out
}

// hookFiles lists the keys of the provision hook's env it gets as files (declaredFiles).
func (in *Installer) hookFiles(h *providers.ProvisionHook) []string {
	return in.declaredFiles(h.Keys())
}

// declaredFiles lists the keys of an env listing keys that its container gets as files: the file
// inputs, and the secrets delivered as files.
func (in *Installer) declaredFiles(keys []string) []string {
	var files []string
	mounted := in.mountedFiles()
	for _, k := range keys {
		if slices.ContainsFunc(mounted, func(f mountedFile) bool { return f.Key == k }) {
			files = append(files, k)
		}
	}
	return files
}

// writeHookFiles writes the files the stack mounts when h gets one (hookFiles, returned), before a
// run outside a start: none may have written them, and a mount of a file gone would make a directory.
func (in *Installer) writeHookFiles(env *EnvFile, h *providers.ProvisionHook) ([]string, error) {
	files := in.hookFiles(h)
	if len(files) == 0 {
		return nil, nil
	}
	// The salt names the secrets' files the stack mounts: a new one here, never saved, would name others.
	if _, ok := env.Get(FileSaltVar); !ok && slices.ContainsFunc(files, in.R.Spec.AsFile) {
		return nil, in.noSalt()
	}
	in.fileVars(env)
	return files, in.writeInputFiles(env)
}

// noSalt refuses a run that gets a secret's file, in an install whose .env records no FileSaltVar
// to name it by, naming the install that records it.
func (in *Installer) noSalt() error {
	return refuse(in.ctl()+" install --dir "+in.O.Dir, "%s records no %s, which names the files of the secrets delivered as files: `%s install --dir %s` records it, then run again", in.path(envName), FileSaltVar, in.ctl(), in.O.Dir)
}

// fileVarOf is the variable holding the path of the file key is mounted from.
func (in *Installer) fileVarOf(key string) string {
	if in.R.Spec.AsFile(key) {
		return spec.SecretFileVar(key)
	}
	return spec.FileVar(key)
}

// providedEnv lists the recorded values Stowage provides, each route's URL and each L4 route's
// endpoint.
func (in *Installer) providedEnv(env *EnvFile) []string {
	var keys []string
	add := func(k string) {
		if _, ok := env.Get(k); ok && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	for _, k := range sortedKeys(lint.ProvidedVars) {
		add(k)
	}
	for _, r := range in.R.Spec.Front.Routes {
		add(spec.URLVar(r.Name))
	}
	for _, r := range in.R.Spec.L4.Routes {
		add(spec.L4Var(r.Name))
	}
	return keys
}

// commandFiles readies the files a `command` provider's container mounts, files (declaredFiles):
// each is written when absent, as its recorded value gives it, and named by its variable in the
// environment returned, which compose's run is given. env is only read: the run may be an older
// release's command beside the install's .env, whose recorded paths are not that release's to
// change. A secret's file needs the install's salt, which an install records.
func (in *Installer) commandFiles(env *EnvFile, files []string) ([]string, error) {
	var environ []string
	for _, f := range in.mountedFiles() {
		if !slices.Contains(files, f.Key) {
			continue
		}
		if _, ok := env.Get(FileSaltVar); f.secret && !ok {
			return nil, in.noSalt()
		}
		v, _ := env.Get(f.Key)
		name := f.name(env, v)
		path := filepath.Join(in.path(InputFilesDir), name)
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			content, err := f.content(v)
			if err != nil {
				return nil, fmt.Errorf("input %s: its recorded value: %w", f.Key, err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return nil, err
			}
			if err := writeAtomic(path, bytes.NewReader(content), 0o644, nil); err != nil {
				return nil, fmt.Errorf("%s: %w", f.Key, err)
			}
		} else if err != nil {
			return nil, err
		}
		environ = append(environ, f.Var+"=./"+InputFilesDir+"/"+name)
	}
	return environ, nil
}

// HookUID is the user and group a hook (a service Stowage runs on demand: the provision hook, a
// command provider's, a handoff's step) runs as on Docker when its image declares root, or no user:
// no hook is given root.
const HookUID = 65534

// hookUser is the user a hook of the image ref runs as (compose's user: key): "" (the image's own)
// when the image declares a user other than root, else HookUID's. An image the engine cannot read
// (pruned since, whatever the engine's words) is pulled once, with environ (the pull's
// credentials), as compose's run would, and read again; a failure then is an error, never a guess
// at its user. Read once per image and run.
func (in *Installer) hookUser(ctx context.Context, ref string, environ []string) (string, error) {
	if u, ok := in.hookUsers[ref]; ok {
		return u, nil
	}
	inspect := func() ([]byte, error) {
		return in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format", "{{.Config.User}}", ref}})
	}
	out, err := inspect()
	if err != nil { // not held (whatever the engine's words), or not read: pulled once, read again
		if _, perr := in.O.Docker.Run(ctx, Cmd{Args: []string{"pull", ref}, Env: environ}); perr != nil {
			return "", fmt.Errorf("the hook's image %s, whose user it runs as: %v; pulling it: %w", ref, err, perr)
		}
		out, err = inspect()
	}
	if err != nil {
		return "", fmt.Errorf("the hook's image %s, whose user it runs as: %w", ref, err)
	}
	u := fmt.Sprintf("%d:%d", HookUID, HookUID)
	if name, _, _ := strings.Cut(strings.TrimSpace(string(out)), ":"); name != "" && name != "0" && name != "root" {
		u = ""
	}
	if in.hookUsers == nil {
		in.hookUsers = map[string]string{}
	}
	in.hookUsers[ref] = u
	return u, nil
}

// hookRanAs adds to a hook's failure the user it ran as when Stowage chose it (user, hookUser): its
// image declares root, which no hook is given, so the fix is the image's.
func hookRanAs(err error, user string) error {
	if err == nil || user == "" {
		return err
	}
	return fmt.Errorf("%w (it ran as %s: its image declares root, or no user, and no hook is given root; give the image a USER of its own, non-root, that its program runs as)", err, user)
}

// confined is a service Stowage runs on demand in the stack (behind its own profile): cmd as the
// container's whole command line, no capability, no privilege gain, a read-only root with /tmp
// its only writable path, user (hookUser: "" for the image's own, never root), no file of the host
// (the caller adds what it mounts), and the recorded values by name (compose takes them from the
// environment it runs with).
func confined(service, image, user string, cmd, keys []string) map[string]any {
	c := make([]string, len(cmd))
	for i, a := range cmd {
		c[i] = strings.ReplaceAll(a, "$", "$$") // compose interpolates $; the spec's cmd is literal
	}
	svc := map[string]any{
		"image":        image,
		"entrypoint":   c,
		"profiles":     []string{service},
		"cap_drop":     []string{"ALL"},
		"security_opt": []string{"no-new-privileges:true"},
		"read_only":    true,
		"tmpfs":        []string{"/tmp"},
		"environment":  keys,
		"restart":      "no",
	}
	if user != "" {
		svc["user"] = user
	}
	return svc
}

// serviceFile is a compose file holding one service.
func serviceFile(what, service string, svc map[string]any) ([]byte, error) {
	out, err := yaml.Marshal(map[string]any{"services": map[string]any{service: svc}})
	if err != nil {
		return nil, err
	}
	return append([]byte("# Written by the installer: "+what+", run on demand.\n"), out...), nil
}

// provisionCompose is the hook's service, confined, which also reads the hook's earlier outputs
// from ProvisionEnv, with hosts (targetHosts) as its extra hosts. Each of files is a file it gets
// (a file input, or a secret delivered as a file) mounted read-only, its only mounts, with the
// variable varOf names holding the path inside the container.
func provisionCompose(h *providers.ProvisionHook, user string, keys, files, hosts []string, varOf func(string) string) ([]byte, error) {
	svc := confined(ProvisionService, "${"+ImageVar(h.Image)+"}", user, h.Cmd, keys)
	mountFiles(svc, files, varOf)
	svc["env_file"] = []string{"./" + ProvisionEnv}
	if len(hosts) > 0 {
		svc["extra_hosts"] = hosts
	}
	if h.Network != "" {
		svc["networks"] = []string{h.Network} // declared by the project's compose file (lint)
	}
	return serviceFile("the provision hook", ProvisionService, svc)
}

// mountFiles gives the confined service svc each of files (a file input, or a secret delivered as a
// file) mounted read-only at HookInputsDir/<key>, its only mounts, with the variable varOf names
// holding that path inside the container; the mount's source is that variable compose expands, the
// file's path the install records. The value itself never reaches svc's environment.
func mountFiles(svc map[string]any, files []string, varOf func(string) string) {
	if len(files) == 0 {
		return
	}
	environment := slices.Clone(svc["environment"].([]string))
	var volumes []string
	for _, k := range files {
		target := HookInputsDir + "/" + k
		environment = append(environment, varOf(k)+"="+target)
		volumes = append(volumes, "${"+varOf(k)+"}:"+target+":ro")
	}
	svc["environment"], svc["volumes"] = environment, volumes
}

// containerName is the container of a service Stowage runs on demand: one name per install, so a
// container a stopped run left behind is found.
func containerName(env *EnvFile, service string) string {
	project, _ := env.Get(projectVar)
	return project + "-" + service
}

// lockRun takes the install's lifecycle lock, held until the returned func: one provision,
// upgrade or rollback at a time, and nothing it reads or writes changes under it. It waits up to
// LockWait for another run; the lock is on the file at its path when taken (flock.Take), made
// again when absent. A directory removed meanwhile (an uninstall, a first install that failed) is
// refused, `run again`. A hook or schema container an earlier run left behind is refused too: it
// holds the fixed name a run needs.
func (in *Installer) lockRun(ctx context.Context, env *EnvFile) (func(), error) {
	wait, poll := ctx, 100*time.Millisecond
	if in.O.LockWait <= 0 {
		poll = 0 // no wait: a lock held is flock.ErrHeld
	} else {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, in.O.LockWait)
		defer cancel()
	}
	f, release, err := flock.TakeFile(wait, in.path(lifecycleLock), flock.Create, true, poll, nil)
	unlock := func() {
		if in.lockHeld == f {
			in.lockHeld = nil
		}
		release()
	}
	switch {
	case err == nil:
	case ctx.Err() != nil: // the caller's own end, its deadline included
		return nil, ctx.Err()
	case errors.Is(err, fs.ErrNotExist): // before the wait's end: the install is gone, whenever
		return nil, goneRefusal(in.O.Dir, err)
	case errors.Is(err, flock.ErrHeld), errors.Is(err, context.DeadlineExceeded):
		return nil, lockedRefusal
	default:
		return nil, err
	}
	in.lockHeld = f
	markLockTaken(in.path(lifecycleLock))
	if err := in.leftovers(ctx, env); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

// lockNow takes the install's lifecycle lock without waiting: another run holding it is errLocked;
// a directory that does not exist (none made, or an uninstall removed it) is refused as no install.
func (in *Installer) lockNow() (func(), error) {
	unlock, err := lockFile(in.path(lifecycleLock))
	if errors.Is(err, fs.ErrNotExist) {
		fix := "give the --dir of an install, or install again"
		if in.O.Preloaded { // the VM's: one install, at its one place
			fix = "install again"
		}
		return nil, Refused{Reason: fmt.Sprintf("no install in %s: the directory does not exist (none made there, or an uninstall removed it)", in.O.Dir), Fix: fix, Absent: true, cause: err}
	}
	if err == nil {
		markLockTaken(in.path(lifecycleLock))
	}
	return unlock, err
}

// markLockTaken moves the lifecycle lock file's times as a run takes the lock: the host daemon's
// service watch compares the file's stamp (lockStamp) before and after each look, so a lock taken
// and released wholly inside one is seen. A file whose times cannot be set only costs that.
func markLockTaken(path string) {
	now := time.Now()
	_ = os.Chtimes(path, now, now)
}

// lockStamp is the lifecycle lock file at path as a look reads it: nil when it does not stat. Two
// stamps are the same lock untaken between them when sameLock says so.
func lockStamp(path string) os.FileInfo {
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return fi
}

// sameLock reports whether two stamps of the lifecycle lock file are one file, not taken between
// them (markLockTaken): both absent (a take makes the file), or the same file at the same
// modification time.
func sameLock(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime())
}

// goneRefusal refuses a run whose install was removed while it waited for the lock.
func goneRefusal(dir string, err error) error {
	return Refused{Reason: fmt.Sprintf("the install in %s was removed before this run held its lock (an uninstall, or a first install that failed)", dir), Fix: "run again", cause: err}
}

// lockedRefusal is the refusal of a run while another holds the install's lifecycle lock; its
// cause is errLocked, so a caller tells another run's lock from a lock this run could not take.
var lockedRefusal error = Refused{Reason: "a provision, upgrade, rollback or reset-db is already running for this install: wait for it to finish", Fix: "wait for the run under way to finish, then run again", cause: errLocked}

// leftovers refuses a run while a provision or schema container an earlier run left is there:
// its fixed name would fail the run's own. One created and never started (a run cut off while
// Docker was still creating it) is removed: the lifecycle lock, held here, says no run is about to
// start it, and `docker rm` without --force removes none that runs. A reader, which takes no lock,
// runs under a name of its own: what a killed one left goes (sweepReaders).
func (in *Installer) leftovers(ctx context.Context, env *EnvFile) error {
	in.sweepReaders(ctx, env)
	for _, svc := range []string{ProvisionService, SchemaService, KitService} {
		name := containerName(env, svc)
		if out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"container", "inspect", "--format", "{{.State.Status}}", name}}); err == nil {
			if strings.TrimSpace(string(out)) == "created" {
				if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"rm", name}}); containerGone(err) {
					in.O.logf("removed the container %s, which an earlier run created and never started", name)
					continue
				}
			}
			return refuse("docker rm --force "+name+", then run again", "the container %s of an earlier run is still there: once it is not running anything you need, `docker rm --force %s`, then run again", name, name)
		}
	}
	return nil
}

// runHook runs the hook once, under the lock lockRun took. The files of the file inputs it mounts
// are on disk: up or provisionNow wrote them.
func (in *Installer) runHook(ctx context.Context, env *EnvFile, h *providers.ProvisionHook) error {
	name := containerName(env, ProvisionService)
	keys := in.hookEnv(env, h)
	files := in.hookFiles(h)
	reserved := recordedKeys(env)
	outs := NewEnvFile()
	if _, err := os.Stat(in.path(ProvisionEnv)); err == nil {
		prev, err := ReadEnvFile(in.path(ProvisionEnv))
		if err != nil {
			return err
		}
		for _, k := range prev.Keys() {
			if reserved[k] {
				in.O.logf("%s: dropping %s, now a recorded value of the install", in.path(ProvisionEnv), k)
				continue
			}
			if slices.Contains(in.dropped.returns, k) {
				in.O.logf("the provision hook of %s %s no longer returns %s: dropped", in.R.Spec.Name, in.R.Manifest.ProjectVersion, k)
				continue
			}
			v, _ := prev.Get(k)
			outs.Set(k, v)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Written before the run: compose requires the file, and it holds what the last run returned.
	if err := outs.WriteFile(in.path(ProvisionEnv)); err != nil {
		return err
	}
	base, cleanup, err := in.pullEnviron(env)
	if err != nil {
		return err
	}
	defer cleanup()
	ref, _ := env.Get(ImageVar(h.Image))
	// Its image's pull, if it is gone, within the hook's own time, as compose's run's would be.
	userCtx, userCancel := context.WithTimeout(ctx, provisionTimeout)
	user, err := in.hookUser(userCtx, ref, env.Environ(base))
	userCancel()
	if err != nil {
		return err
	}
	pc, err := provisionCompose(h, user, keys, files, in.targetHosts(), in.fileVarOf)
	if err != nil {
		return err
	}
	if err := os.WriteFile(in.path(ProvisionCompose), pc, 0o644); err != nil {
		return err
	}
	in.O.logf("provisioning %s", in.R.Spec.Name)
	runCtx, cancel := context.WithTimeout(ctx, provisionTimeout)
	defer cancel()
	w := &outputWriter{outs: outs, reserved: reserved, save: func() error { return outs.WriteFile(in.path(ProvisionEnv)) }, stop: cancel}
	// A run the installer stopped (its bound, the hook's output) kills the docker CLI alone: the
	// container is removed by its name, as after any failure.
	_, runErr := in.runNamed(runCtx, name, Cmd{
		Args:   append(in.composeBase(ProvisionCompose), "run", "--rm", "--no-deps", "-T", "--name", name, ProvisionService),
		Env:    env.Environ(base),
		Stream: in.O.Log,
		Stdout: w,
	})
	err = errors.Join(hookRanAs(runErr, user), w.close(runErr == nil))
	if h.Outputs != "" {
		err = errors.Join(err, writeOutputs(in.path(h.Outputs), outs))
	}
	if err != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w (stopped after %s)", err, provisionTimeout)
		}
		return fmt.Errorf("provisioning did not finish: %w\nwhat it returned is recorded in %s; the stack is running: `%s provision --dir %s` continues it%s",
			err, in.path(ProvisionEnv), in.ctl(), in.O.Dir, setHint(outputKeys(outs.Keys(), h, reserved)))
	}
	where := in.path(ProvisionEnv)
	if h.Outputs != "" {
		where = in.path(h.Outputs)
	}
	if ks := outs.Keys(); len(ks) > 0 {
		fmt.Fprintf(in.O.Out, "provisioned: %s (in %s)\n", strings.Join(ks, ", "), where)
	} else {
		fmt.Fprintln(in.O.Out, "provisioned")
	}
	return nil
}

// setHint names, after the command that runs the hook again, how its --set sets a value the hook
// returned or declares it returns (keys): a hook refusing a value that has stopped being true, or
// missing one it cannot mint, is unblocked by it.
func setHint(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return fmt.Sprintf(", and with `--set KEY=VALUE` sets a value it returned or declares it returns (%s) first, `--set KEY=` forgets one", strings.Join(keys, ", "))
}

// recordedKeys are the keys the install records in env: none is ever a value of the hook's.
func recordedKeys(env *EnvFile) map[string]bool {
	keys := map[string]bool{}
	for _, k := range env.Keys() {
		keys[k] = true
	}
	return keys
}

// outputKeys are the keys `provision --set` may set as the hook's: what it returned and what its
// returns declares, sorted, less any key reserved, which the install records.
func outputKeys(returned []string, h *providers.ProvisionHook, reserved map[string]bool) []string {
	var keys, declared []string
	if h != nil {
		declared = h.Returns
	}
	for _, k := range slices.Concat(returned, declared) {
		if !reserved[k] && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// writeOutputs writes what the hook returned as plain KEY=VALUE lines, readable by the operator
// only.
func writeOutputs(path string, outs *EnvFile) error {
	var b bytes.Buffer
	for _, k := range outs.Keys() {
		v, _ := outs.Get(k)
		fmt.Fprintf(&b, "%s=%s\n", k, v)
	}
	return writePrivate(path, b.Bytes())
}

// writePrivate replaces path with data, mode 0600, atomically.
func writePrivate(path string, data []byte) error {
	return writeAtomic(path, bytes.NewReader(data), 0o600, nil)
}

// createTemp creates a temporary file (os.CreateTemp); tests replace it to fail a write into the
// file it created.
var createTemp = os.CreateTemp

// writeAtomic replaces path with what r holds and mode, atomically and durably: the file and the
// rename reach the disk before it returns. check, when set, vets the written copy first.
func writeAtomic(path string, r io.Reader, mode os.FileMode, check func(string) error) error {
	tmp, err := createTemp(filepath.Dir(path), ".stowage-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, r)
	if err = errors.Join(err, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if check != nil {
		if err := check(tmp.Name()); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// outputWriter reads the hook's stdout as it arrives: each KEY=VALUE line is recorded, and saved
// when it changes a value, so a value the hook minted survives a run that stops later. A line that
// is not one, or longer than maxProvisionLine, is reported at the end; empty lines are skipped.
// Past maxProvisionOut bytes the run is stopped.
type outputWriter struct {
	outs     *EnvFile
	reserved map[string]bool
	save     func() error
	buf      []byte
	n        int
	line     int
	bad      []string
	nbad     int
	saveErr  error
	stop     func() // stops the run
	stopped  bool   // a Write refused: the run was stopped
	refused  error  // why: the docker CLI, killed, reports only its signal
	total    int    // bytes of the recorded keys and values
}

// refuse stops the run on a write past the bounds.
func (w *outputWriter) refuse(err error) (int, error) {
	w.stopped = true
	if w.refused == nil {
		w.refused = err
	}
	if w.stop != nil {
		w.stop()
	}
	return 0, err
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.n += len(p)
	if w.n > maxProvisionOut {
		return w.refuse(fmt.Errorf("the hook wrote more than %d bytes on stdout", maxProvisionOut))
	}
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			break
		}
		w.parse(string(w.buf[:i]))
		w.buf = w.buf[i+1:]
	}
	// A CRLF line's '\r' is trimmed by the parse: a buffer one past the bound by it alone waits for its '\n'.
	if len(w.buf) > maxProvisionLine && !(len(w.buf) == maxProvisionLine+1 && w.buf[len(w.buf)-1] == '\r') {
		return w.refuse(fmt.Errorf("stdout line %d is longer than %d bytes", w.line+1, maxProvisionLine))
	}
	return len(p), nil
}

func (w *outputWriter) parse(line string) {
	w.line++
	line = strings.TrimSuffix(line, "\r")
	if strings.TrimSpace(line) == "" {
		return
	}
	k, v, ok := strings.Cut(line, "=")
	old, known := w.outs.Get(k)
	var why string
	switch {
	case len(line) > maxProvisionLine:
		why = fmt.Sprintf("longer than %d bytes", maxProvisionLine)
	case !ok || !providers.EnvName.MatchString(k):
		why = "not KEY=VALUE"
	case w.reserved[k] || strings.HasPrefix(k, "STOWAGE_") || strings.HasPrefix(k, "COMPOSE_"):
		why = k + " is a value the install records, not one a hook returns"
	default:
		if err := spec.CheckEnvValue(v); err != nil {
			why = fmt.Sprintf("%s: %v", k, err)
		} else if !known && len(w.outs.keys) >= maxProvisionKeys {
			why = fmt.Sprintf("more than %d outputs", maxProvisionKeys)
		} else if w.size()+w.grow(k, old, v, known) > maxProvisionTotal {
			why = fmt.Sprintf("the outputs would pass %d bytes", maxProvisionTotal)
		}
	}
	if why != "" {
		w.nbad++
		if len(w.bad) < maxBadLinesListed {
			w.bad = append(w.bad, fmt.Sprintf("stdout line %d: %s", w.line, why))
		}
		return
	}
	if known && old == v {
		return
	}
	w.total += w.grow(k, old, v, known)
	w.outs.Set(k, v)
	if err := w.save(); err != nil && w.saveErr == nil {
		w.saveErr = err
	}
}

// size is what the recorded outputs hold, keys and values. The outputs a run starts from are
// counted once, then each change.
func (w *outputWriter) size() int {
	if w.total == 0 {
		for _, k := range w.outs.keys {
			w.total += len(k) + len(w.outs.vals[k])
		}
	}
	return w.total
}

// grow is how much setting k to v changes size.
func (w *outputWriter) grow(k, old, v string, known bool) int {
	if known {
		return len(v) - len(old)
	}
	return len(k) + len(v)
}

// close reports what was refused. A last line without a line break is recorded only from a run
// that finished: a stopped one may have been cut mid-value.
func (w *outputWriter) close(finished bool) error {
	if len(w.buf) > 0 {
		if finished {
			w.parse(string(w.buf))
		} else if strings.TrimSpace(string(w.buf)) != "" {
			w.line++
			w.nbad++
			w.bad = append(w.bad, fmt.Sprintf("stdout line %d: not recorded, it has no line break and the run did not finish", w.line))
		}
	}
	w.buf = nil
	if w.saveErr != nil || w.refused != nil {
		return errors.Join(w.refused, w.saveErr)
	}
	if w.nbad == 0 {
		return nil
	}
	more := ""
	if w.nbad > len(w.bad) {
		more = fmt.Sprintf("; %d more", w.nbad-len(w.bad))
	}
	return fmt.Errorf("the hook's stdout carries KEY=VALUE lines only (progress goes to stderr): %s%s", strings.Join(w.bad, "; "), more)
}

// Provision runs the provision hook of an install of this release again, on its running stack.
// --set corrects an input only the hook reads, or sets a value the hook returned before or declares
// it returns, and records it first.
func (in *Installer) Provision(ctx context.Context) error {
	o := &in.O
	h, err := in.hook()
	if err != nil {
		return err
	}
	if h == nil {
		if !in.restoreAwaited() || len(o.Set) > 0 {
			return fmt.Errorf("%s has no provision hook", in.R.Spec.Name)
		}
		// An install made again by --secrets awaits its data: loaded by hand, provision ends the
		// wait, with the checks a provision runs (this installer's release, the volumes whole).
		env, unlock, err := in.openLocked(ctx)
		if err != nil {
			return err
		}
		defer unlock()
		if err := in.sameRelease(ctx, env); err != nil {
			return err
		}
		if err := in.volumesSplit(); err != nil {
			return err
		}
		if !in.restoreAwaited() { // ended under the lock meanwhile (a restore)
			return fmt.Errorf("%s has no provision hook", in.R.Spec.Name)
		}
		if err := in.checkDocker(ctx); err != nil {
			return err
		}
		o.logf("%s has no provision hook: the data loaded by hand ends the wait --secrets began", in.R.Spec.Name)
		return in.endWait(ctx, env, nil)
	}
	env, unlock, err := in.openLocked(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := in.sameRelease(ctx, env); err != nil {
		return err
	}
	var inputs, outs map[string]string
	var returned *EnvFile
	if len(o.Set) > 0 {
		if returned, err = in.returned(); err != nil {
			return err
		}
		if inputs, outs, err = in.setHookValues(env, h, returned); err != nil {
			return err
		}
	}
	if err := in.volumesSplit(); err != nil {
		return err
	}
	if err := in.checkDocker(ctx); err != nil {
		return err
	}
	if len(inputs) > 0 {
		for _, k := range sortedKeys(inputs) {
			env.Set(k, inputs[k])
		}
		in.recordInputKeys(env, env)
		if err := env.WriteFile(in.path(envName)); err != nil {
			return err
		}
		o.logf("recorded %s in %s", strings.Join(sortedKeys(inputs), ", "), in.path(envName))
	}
	if len(outs) > 0 {
		setReturned(returned, outs)
		if err := returned.WriteFile(in.path(ProvisionEnv)); err != nil {
			return err
		}
		o.logf("recorded %s in %s", strings.Join(sortedKeys(outs), ", "), in.path(ProvisionEnv))
	}
	// Run by the operator: the data is what they chose. An install awaiting it ends the wait, as a
	// restore does, and starts judged ready on that data before the hook runs on it.
	if in.restoreAwaited() {
		return in.endWait(ctx, env, func() error { return in.provisionNow(ctx, env, h) })
	}
	return in.provisionNow(ctx, env, h)
}

// returned is what the hook returned before, as ProvisionEnv records it; empty when it has not run.
func (in *Installer) returned() (*EnvFile, error) {
	f, err := ReadEnvFile(in.path(ProvisionEnv))
	if errors.Is(err, os.ErrNotExist) {
		return NewEnvFile(), nil
	}
	return f, err
}

// setReturned replaces the values the hook returned with set: an empty value forgets the key, so
// the hook runs without it (and mints it again, when it mints it).
func setReturned(returned *EnvFile, set map[string]string) {
	for _, k := range sortedKeys(set) {
		if set[k] == "" {
			returned.Delete(k)
		} else {
			returned.Set(k, set[k])
		}
	}
}

// provisionNow runs the provision hook h on the running stack, the data it is to provision loaded
// (`provision`, or a restore): a first install whose stack came up and whose hook failed is
// finished by it.
func (in *Installer) provisionNow(ctx context.Context, env *EnvFile, h *providers.ProvisionHook) error {
	if _, err := in.writeHookFiles(env, h); err != nil {
		return err
	}
	if err := in.runHook(ctx, env, h); err != nil {
		return err
	}
	if _, _, up := in.firstInstall(); up {
		in.installDone()
	}
	return nil
}

var composeWord = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// passesEnvOn refuses a compose file through which the stack may read the install's .env: an
// env_file, a bind mount of the install directory, of a directory above it or of .env, a bind
// source compose would expand ($, ~) but a file input's own path, a secret's or a config's file
// reaching one of those, or a volume with driver options (which may bind anything).
func (in *Installer) passesEnvOn() error {
	var doc struct {
		Services map[string]struct {
			EnvFile any   `yaml:"env_file"`
			Volumes []any `yaml:"volumes"`
		} `yaml:"services"`
		Volumes map[string]struct {
			DriverOpts map[string]any `yaml:"driver_opts"`
		} `yaml:"volumes"`
		Secrets map[string]struct {
			File string `yaml:"file"`
		} `yaml:"secrets"`
		Configs map[string]struct {
			File string `yaml:"file"`
		} `yaml:"configs"`
	}
	if err := yaml.Unmarshal(in.R.Compose, &doc); err != nil {
		return fmt.Errorf("compose.yaml: %w", err)
	}
	refuse := func(why string) error {
		return fmt.Errorf("--set: %s may pass the install's .env to the stack: a re-run, `%s --dir %s --set KEY=VALUE`, changes an input and brings the stack up again", why, in.ctl(), in.O.Dir)
	}
	for _, name := range sortedKeys(doc.Volumes) {
		if len(doc.Volumes[name].DriverOpts) > 0 {
			return refuse("volume " + name + "'s driver_opts")
		}
	}
	for _, name := range sortedKeys(doc.Secrets) {
		if f := doc.Secrets[name].File; f != "" && bindsEnv(in.O.Dir, f) {
			return refuse("secret " + name + "'s file")
		}
	}
	for _, name := range sortedKeys(doc.Configs) {
		if f := doc.Configs[name].File; f != "" && bindsEnv(in.O.Dir, f) {
			return refuse("config " + name + "'s file")
		}
	}
	for _, name := range sortedKeys(doc.Services) {
		svc := doc.Services[name]
		if svc.EnvFile != nil {
			return refuse("service " + name + "'s env_file")
		}
		for _, v := range svc.Volumes {
			var src string
			switch v := v.(type) {
			case string:
				src, _, _ = strings.Cut(v, ":")
			case map[string]any:
				src, _ = v["source"].(string)
			}
			if src != "" && !in.fileInputMount(src) && bindsEnv(in.O.Dir, src) {
				return refuse(fmt.Sprintf("service %s's mount of %s", name, src))
			}
		}
	}
	return nil
}

// fileInputMount reports whether a mount source is exactly a mounted file's variable (a file
// input's, a secret's delivered as a file): the installer records that path, under InputFilesDir,
// so it never reaches .env.
func (in *Installer) fileInputMount(src string) bool {
	return slices.ContainsFunc(in.mountedFiles(), func(f mountedFile) bool { return src == "${"+f.Var+"}" })
}

// bindsEnv reports whether a mount source may reach dir/.env: dir itself, a directory above it,
// .env, or a path compose would expand. A named volume, read as a path inside dir, never does.
func bindsEnv(dir, src string) bool {
	if strings.ContainsAny(src, "$~") {
		return true
	}
	p := src
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	p = filepath.Clean(p)
	rel, err := filepath.Rel(p, filepath.Join(dir, envName))
	return err == nil && (rel == "." || !strings.HasPrefix(rel, ".."))
}

// setHookValues sorts --set: an input the install recorded that nothing but the hook reads (its
// env lists it), or a key the hook returned before (returned) or declares it returns. One the stack
// or the front reads is changed by a re-run, which brings the stack up again; any other key is
// refused.
func (in *Installer) setHookValues(env *EnvFile, h *providers.ProvisionHook, returned *EnvFile) (inputs, outs map[string]string, err error) {
	settable := in.hookInputs(env, h)
	outputs := outputKeys(returned.Keys(), h, recordedKeys(env)) // a key the install records is never the hook's
	inputs, outs = map[string]string{}, map[string]string{}
	var bad []string
	for _, k := range sortedKeys(in.O.Set) {
		v := in.O.Set[k]
		if f, ok := in.R.Spec.Input(k); ok && f.File() {
			rerun := fmt.Sprintf("%s --dir %s", in.ctl(), in.O.Dir)
			if in.O.Preloaded {
				rerun = fmt.Sprintf("sudo %s install", in.R.Ctl())
			}
			bad = append(bad, fmt.Sprintf("%s is a file input: a re-run, `%s --set-file %s=PATH`, changes it (`--set %s=` empties an optional one)", k, rerun, k, k))
			continue
		}
		i, isInput := settable[k]
		isOutput := slices.Contains(outputs, k)
		switch {
		case !isInput && !isOutput:
			bad = append(bad, fmt.Sprintf("%s is neither an input only the provision hook reads (%s) nor a value it returned or declares it returns (%s); a re-run, `%s --dir %s --set %s=…`, changes an input the stack reads",
				k, cmp.Or(strings.Join(sortedKeys(settable), ", "), "none"), cmp.Or(strings.Join(outputs, ", "), "none"), in.ctl(), in.O.Dir, k))
			continue
		case isInput && v == "" && i.Required:
			bad = append(bad, fmt.Sprintf("%s is required", k))
			continue
		}
		if err := spec.CheckEnvValue(v); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", k, err))
			continue
		}
		if isInput {
			inputs[k] = v
		} else {
			outs[k] = v
		}
	}
	if len(bad) > 0 {
		return nil, nil, fmt.Errorf("--set: %s", strings.Join(bad, "; "))
	}
	if len(inputs) > 0 {
		// Conservative: a stack that may read .env itself may read any of them.
		if err := in.passesEnvOn(); err != nil {
			return nil, nil, err
		}
	}
	return inputs, outs, nil
}

// hookInputs are the inputs the install recorded that only the provision hook reads: its env
// lists them, and the compose file names none of them anywhere — interpolated, passed by name, in
// a comment (conservative) — nor does the front. A file input is none: a re-run checks its file.
func (in *Installer) hookInputs(env *EnvFile, h *providers.ProvisionHook) map[string]spec.Input {
	stack := map[string]bool{}
	for _, w := range composeWord.FindAll(in.R.Compose, -1) {
		stack[string(w)] = true
	}
	for _, d := range in.R.Spec.RouteDomains() {
		stack[d.Input] = true // the front's
	}
	settable := map[string]spec.Input{}
	for _, i := range in.R.Spec.Inputs {
		if _, recorded := env.Get(i.Key); recorded && !i.File() && !stack[i.Key] && slices.Contains(h.Keys(), i.Key) {
			settable[i.Key] = i
		}
	}
	return settable
}
