package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/norvexlabs/stowage/internal/digest"
	"github.com/norvexlabs/stowage/internal/gitcmd"
	"github.com/norvexlabs/stowage/internal/hook"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/testutil"
)

type launched struct {
	exe     string
	args    []string
	logPath string
}

// runHook runs stowage with a stand-in executable path and launcher, recording what it launches.
func runHook(t *testing.T, b *randomBuilder, env map[string]string, args ...string) (string, string, []launched, error) {
	t.Helper()
	var out bytes.Buffer
	logs, l, err := runHookTo(t, &out, b, env, args...)
	return out.String(), logs, l, err
}

// runHookTo runs the command with its standard output written to out, and returns its error
// output.
func runHookTo(t *testing.T, out io.Writer, b *randomBuilder, env map[string]string, args ...string) (string, []launched, error) {
	t.Helper()
	var errOut bytes.Buffer
	var l []launched
	o := &options{buildVersion: "0.1.0", getenv: func(k string) string { return env[k] }, builder: b, installers: testInstallers,
		now: func() time.Time { return time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC) }, out: out, err: &errOut,
		executable: func() (string, error) { return "/usr/local/bin/stowage", nil },
		launch: func(exe string, args []string, logPath string) error {
			if env["FAIL_LAUNCH"] == "1" {
				return errors.New("no session")
			}
			l = append(l, launched{exe, args, logPath})
			return nil
		}}
	cmd := newRoot(o)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return errOut.String(), l, err
}

// waitWriter is a buffer that closes waiting once a write holds the hook ship's waiting line.
type waitWriter struct {
	bytes.Buffer
	waiting chan struct{}
}

func (w *waitWriter) Write(p []byte) (int, error) {
	if w.waiting != nil && strings.Contains(string(p), "waiting for the hook ship running") {
		close(w.waiting)
		w.waiting = nil
	}
	return w.Buffer.Write(p)
}

func TestHookPostCommit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := filepath.Join(dir, "proj")
	if err := os.Rename(testutil.CopyExample(t, "minimal"), root); err != nil {
		t.Fatal(err)
	}
	testutil.GitRepo(t, dir)
	head := strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD"))
	out, _, l, err := runHook(t, nil, nil, "-C", root, "hook", "post-commit")
	wantLog := filepath.Join(dir, ".git", "stowage", "log", "notes-1.0.0.log")
	if err != nil || len(l) != 1 || l[0].exe != "/usr/local/bin/stowage" || l[0].logPath != wantLog ||
		strings.Join(l[0].args, " ") != "-C "+root+" hook post-commit --channel stable --ship 1.0.0 --commit "+head {
		t.Fatalf("launch: %v %+v", err, l)
	}
	if want := "stowage hook: release 1.0.0: ship to channel stable started in the background, without disks (vm create of it refused unless the channel's disks boot it)\n  follow: tail -f " + wantLog + "\n"; out != want {
		t.Fatalf("output:\n%s", out)
	}
	// The disks: by the hook's flag, or by the commit's environment.
	for _, c := range []struct {
		env  map[string]string
		args []string
	}{{nil, []string{"--disks"}}, {map[string]string{"STOWAGE_SHIP_DISKS": "1"}, nil}, {map[string]string{"STOWAGE_SHIP_DISKS": "TRUE"}, nil}} {
		out, _, l, err := runHook(t, nil, c.env, append([]string{"-C", root, "hook", "post-commit"}, c.args...)...)
		if err != nil || len(l) != 1 || !strings.HasSuffix(strings.Join(l[0].args, " "), "--commit "+head+" --disks") ||
			!strings.HasPrefix(out, "stowage hook: release 1.0.0: ship to channel stable started in the background, with its disks\n") {
			t.Fatalf("disks %v %v: %v %+v %q", c.env, c.args, err, l, out)
		}
	}
	if _, _, l, _ := runHook(t, nil, map[string]string{"STOWAGE_SHIP_DISKS": "0"}, "-C", root, "hook", "post-commit"); len(l) != 1 || slices.Contains(l[0].args, "--disks") {
		t.Fatalf("STOWAGE_SHIP_DISKS=0: %+v", l)
	}
	// Or by the spec's policy; a project without the kairos shape has no disks to speak of.
	spec := filepath.Join(root, "stowage.yaml")
	raw, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Edit(t, root, "stowage.yaml", "    disk_formats: [qcow2]\n", "    disk_formats: [qcow2]\n    disks: always\n")
	if out, _, l, err := runHook(t, nil, nil, "-C", root, "hook", "post-commit"); err != nil || len(l) != 1 || !slices.Contains(l[0].args, "--disks") ||
		!strings.Contains(out, "started in the background, with its disks\n") {
		t.Fatalf("disks: always: %v %+v %q", err, l, out)
	}
	testutil.SetYAML(t, root, "stowage.yaml", []string{"shapes", "kairos"}, nil)
	if out, _, l, err := runHook(t, nil, nil, "-C", root, "hook", "post-commit"); err != nil || len(l) != 1 || strings.Contains(out, "disks") {
		t.Fatalf("no kairos shape: %v %+v %q", err, l, out)
	}
	if err := os.WriteFile(spec, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, l, _ := runHook(t, nil, nil, "-C", root, "-f", spec, "hook", "post-commit", "--channel", "beta"); len(l) != 1 ||
		strings.Join(l[0].args, " ") != "-C "+root+" -f "+spec+" hook post-commit --channel beta --ship 1.0.0 --commit "+head {
		t.Fatalf("launch with -f and --channel: %+v", l)
	}
	testutil.Git(t, dir, "commit", "-q", "--allow-empty", "-m", "b")
	if out, _, l, err := runHook(t, nil, nil, "-C", root, "hook", "post-commit"); err != nil || len(l) != 0 || out != "stowage hook: no version bump (1.0.0): not a release\n" {
		t.Fatalf("no bump: %v %+v %q", err, l, out)
	}
	// Every failure is reported and exits 0: a commit never fails on its release.
	for _, c := range []struct{ args, want string }{
		{"--channel nope", `stowage hook: channel "nope" is not declared (beta, stable)`},
		{"", "stowage hook: version at HEAD"},
	} {
		if c.want == "stowage hook: version at HEAD" {
			testutil.Write(t, root, "VERSION", "bad\n")
			testutil.Git(t, dir, "commit", "-qam", "bad")
		}
		args := append([]string{"-C", root, "hook", "post-commit"}, strings.Fields(c.args)...)
		if _, logs, l, err := runHook(t, nil, nil, args...); err != nil || len(l) != 0 || !strings.HasPrefix(logs, c.want) {
			t.Errorf("%s: %v %+v %q", c.want, err, l, logs)
		}
	}
	// A spec outside the repository: a hook ship could not check it out, so none starts.
	outside := filepath.Join(t.TempDir(), "stowage.yaml")
	if b, err := os.ReadFile(spec); err != nil || os.WriteFile(outside, b, 0o644) != nil {
		t.Fatal(err)
	}
	if _, logs, l, err := runHook(t, nil, nil, "-C", root, "-f", outside, "hook", "post-commit"); err != nil || len(l) != 0 || !strings.Contains(logs, "is outside the repository") {
		t.Errorf("spec outside: %v %+v %q", err, l, logs)
	}
	if _, _, _, err := runHook(t, nil, nil, "-C", root, "-f", outside, "hook", "install"); err == nil || !strings.Contains(err.Error(), "is outside the repository") {
		t.Errorf("install with a spec outside: %v", err)
	}
	// A spec the commit does not record is not in the checkout either.
	untracked := filepath.Join(root, "local.yaml")
	if b, err := os.ReadFile(spec); err != nil || os.WriteFile(untracked, b, 0o644) != nil {
		t.Fatal(err)
	}
	if _, logs, l, err := runHook(t, nil, nil, "-C", root, "-f", untracked, "hook", "post-commit"); err != nil || len(l) != 0 || !strings.Contains(logs, "local.yaml is not committed (at HEAD)") {
		t.Errorf("uncommitted spec: %v %+v %q", err, l, logs)
	}
	if _, _, _, err := runHook(t, nil, nil, "-C", root, "-f", untracked, "hook", "install"); err == nil || !strings.Contains(err.Error(), "is not committed") {
		t.Errorf("install with an uncommitted spec: %v", err)
	}
	os.Remove(untracked)
	if _, logs, _, err := runHook(t, nil, nil, "-C", t.TempDir(), "hook", "post-commit"); err != nil || !strings.HasPrefix(logs, "stowage hook: ") {
		t.Errorf("no project: %v %q", err, logs)
	}
}

func TestHookShip(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	testutil.GitRepo(t, root)
	head := strings.TrimSpace(testutil.Git(t, root, "rev-parse", "HEAD"))
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	ship := func(args ...string) (string, error) {
		t.Helper()
		out, logs, _, err := runHook(t, b, env, append([]string{"-C", root, "hook", "post-commit"}, args...)...)
		return out + logs, err
	}
	if _, err := ship("--ship", "1.0.0"); err == nil || err.Error() != "--ship and --commit go together" {
		t.Fatalf("--ship alone: %v", err)
	}
	if _, err := ship("--ship", "1.0.1", "--commit", head); err == nil || err.Error() != "the tree is at 1.0.0 now, not 1.0.1: not shipped" || b.n != 0 {
		t.Fatalf("another version: %v (%d builds)", err, b.n)
	}
	// The release is the commit's: built from a checkout of it, whatever the working tree holds
	// and wherever HEAD moved since.
	testutil.Write(t, root, "api/extra.txt", "not committed")
	testutil.Write(t, root, "VERSION", "9.9.9\n")
	testutil.Git(t, root, "add", "api")
	testutil.Git(t, root, "commit", "-q", "-m", "later")
	r, err := hook.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(r.Dir(), "tree", head)
	b.seen = func(p *project.Project) {
		if p.Root != checkout {
			t.Errorf("built from %s, not the checkout %s", p.Root, checkout)
		}
		if _, err := os.Stat(filepath.Join(p.Root, "api", "extra.txt")); !os.IsNotExist(err) {
			t.Errorf("a later file is in the build: %v", err)
		}
	}
	// A second hook ship waits for the one running, then ships.
	unlock, err := hook.Lock(r.LockPath(), func() {})
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		out string
		err error
	}
	done := make(chan result)
	waiting := make(chan struct{})
	go func() {
		w := &waitWriter{waiting: waiting}
		logs, _, err := runHookTo(t, w, b, env, "-C", root, "hook", "post-commit", "--ship", "1.0.0", "--commit", head, "--channel", "beta")
		done <- result{w.String() + logs, err}
	}()
	// The lock is released only once the second ship waits on it, however long it takes to get
	// there.
	select {
	case res := <-done:
		t.Fatalf("shipped while another held the lock: %v\n%s", res.err, res.out)
	case <-waiting:
	}
	unlock()
	res := <-done
	if res.err != nil || !strings.HasPrefix(res.out, "2026-10-08T00:00:00Z stowage hook: ship 1.0.0 (commit "+head+") to channel beta\nstowage hook: waiting for the hook ship running in this repository\n") ||
		!strings.Contains(res.out, "notes 1.0.0 revision 1 · channel beta") || b.n == 0 {
		t.Fatalf("ship: %v (%d builds)\n%s", res.err, b.n, res.out)
	}
	if _, err := os.Stat(checkout); !os.IsNotExist(err) {
		t.Fatalf("checkout left: %v", err)
	}
	if wt := testutil.Git(t, root, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Fatalf("worktrees left:\n%s", wt)
	}
	if _, err := ship("--ship", "1.0.0", "--commit", "^HEAD"); err == nil || err.Error() != "^HEAD is not a commit of this repository" {
		t.Fatalf("--commit ^HEAD: %v", err)
	}
	// A submodule's content is checked out from the repository's own module, with the `.git`
	// file a working tree's submodule holds: a context that does not exclude it is refused as
	// stowage ship refuses it from the working tree.
	lib := t.TempDir()
	testutil.Write(t, lib, "proto.txt", "shared")
	testutil.GitRepo(t, lib)
	testutil.Git(t, root, "submodule", "add", "-q", lib, "api/lib")
	testutil.Git(t, root, "commit", "-qm", "lib")
	withLib := strings.TrimSpace(testutil.Git(t, root, "rev-parse", "HEAD"))
	libHead := strings.TrimSpace(testutil.Git(t, lib, "rev-parse", "HEAD"))
	n := b.n
	if out, err := ship("--ship", "1.0.0", "--commit", withLib); err == nil || !strings.Contains(err.Error(), "lint: 2 error(s)") ||
		!strings.Contains(out, "error: images.api.context: api/lib/.git: "+digest.ErrGitInContext.Error()) || b.n != n {
		t.Fatalf("submodule's .git in the context: %v\n%s", err, out)
	}
	testutil.Write(t, root, "api/.dockerignore", "**/.git\n")
	testutil.Git(t, root, "add", "api/.dockerignore")
	testutil.Git(t, root, "commit", "-qm", "ignore")
	withLib = strings.TrimSpace(testutil.Git(t, root, "rev-parse", "HEAD"))
	b.seen = func(p *project.Project) {
		if got, err := os.ReadFile(filepath.Join(p.Root, "api", "lib", "proto.txt")); err != nil || string(got) != "shared" {
			t.Errorf("submodule content in the build: %q %v", got, err)
		}
	}
	if out, err := ship("--ship", "1.0.0", "--commit", withLib, "--channel", "stable"); err != nil ||
		!strings.Contains(out, "stowage hook: submodule api/lib checked out at "+libHead+"\n") || b.n == n {
		t.Fatalf("ship with a submodule: %v\n%s", err, out)
	}
	// A commit the module lacks is refused at the commit, naming the fix.
	testutil.Write(t, lib, "proto.txt", "later")
	testutil.Git(t, lib, "commit", "-qam", "later")
	later := strings.TrimSpace(testutil.Git(t, lib, "rev-parse", "HEAD"))
	testutil.Git(t, root, "update-index", "--cacheinfo", "160000,"+later+",api/lib")
	testutil.Write(t, root, "VERSION", "1.0.1\n")
	testutil.Git(t, root, "add", "VERSION")
	testutil.Git(t, root, "commit", "-qm", "1.0.1")
	if _, logs, l, err := runHook(t, b, env, "-C", root, "hook", "post-commit"); err != nil || len(l) != 0 ||
		!strings.Contains(logs, "stowage hook: submodule api/lib: "+filepath.Join(r.CommonDir, "modules", "api", "lib")+" does not hold its commit "+later+" (git submodule update --init --recursive in "+r.Top+" fetches it); 1.0.1 not shipped") {
		t.Fatalf("missing submodule commit: %v %+v\n%s", err, l, logs)
	}
	if _, err := os.Stat(r.StagedDir(strings.TrimSpace(testutil.Git(t, root, "rev-parse", "HEAD")))); !os.IsNotExist(err) {
		t.Fatalf("untracked files staged for a refused commit: %v", err)
	}
	// A spec outside the repository has no commit to check out.
	outside := filepath.Join(t.TempDir(), "stowage.yaml")
	if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ship("-f", outside, "--ship", "1.0.0", "--commit", head); err == nil || !strings.Contains(err.Error(), "is outside the repository") {
		t.Fatalf("spec outside: %v", err)
	}
}

// A hook in a linked worktree runs with git's GIT_DIR (and no GIT_WORK_TREE): detection must not
// read the repository through it.
func TestHookPostCommitInALinkedWorktree(t *testing.T) {
	dir := t.TempDir()
	if err := os.Rename(testutil.CopyExample(t, "minimal"), filepath.Join(dir, "proj")); err != nil {
		t.Fatal(err)
	}
	testutil.GitRepo(t, dir)
	wt := filepath.Join(t.TempDir(), "wt")
	testutil.Git(t, dir, "worktree", "add", "-q", wt)
	testutil.Write(t, wt, "proj/VERSION", "1.0.1\n")
	testutil.Git(t, wt, "commit", "-qam", "bump")
	t.Setenv("GIT_DIR", filepath.Join(dir, ".git", "worktrees", "wt"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(dir, ".git", "worktrees", "wt", "index"))
	t.Setenv("GIT_PREFIX", "")
	out, logs, l, err := runHook(t, nil, nil, "-C", filepath.Join(wt, "proj"), "hook", "post-commit")
	if err != nil || len(l) != 1 || !strings.Contains(out, "release 1.0.1") {
		t.Fatalf("%v %+v\n%s%s", err, l, out, logs)
	}
}

func TestHookInstall(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := filepath.Join(dir, "sub", "proj")
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(testutil.CopyExample(t, "minimal"), root); err != nil {
		t.Fatal(err)
	}
	testutil.GitRepo(t, dir)
	hookFile := filepath.Join(dir, ".git", "hooks", "post-commit")
	if out, _, _, err := runHook(t, nil, nil, "-C", root, "hook", "install"); err != nil || out != "wrote "+hookFile+"\n" {
		t.Fatalf("install: %v %q", err, out)
	}
	if b, _ := os.ReadFile(hookFile); !strings.Contains(string(b), "\n/usr/local/bin/stowage -C sub/proj hook post-commit\n") {
		t.Fatalf("hook:\n%s", b)
	}
	// core.hooksPath is where git looks, so it is where the hook goes.
	testutil.Git(t, dir, "config", "core.hooksPath", ".githooks")
	out, _, _, err := runHook(t, nil, nil, "-C", root, "-f", filepath.Join(root, "stowage.yaml"), "hook", "install", "--channel", "beta")
	hookFile = filepath.Join(dir, ".githooks", "post-commit")
	if err != nil || out != "wrote "+hookFile+"\n" {
		t.Fatalf("install under core.hooksPath: %v %q", err, out)
	}
	if b, _ := os.ReadFile(hookFile); !strings.Contains(string(b), "\n/usr/local/bin/stowage -C sub/proj -f sub/proj/stowage.yaml hook post-commit --channel beta\n") {
		t.Fatalf("hook:\n%s", b)
	}
	// A project reached through a symbolic link is named by its path inside the repository.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := runHook(t, nil, nil, "-C", filepath.Join(link, "sub", "proj"), "hook", "install"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(hookFile); !strings.Contains(string(b), "\n/usr/local/bin/stowage -C sub/proj hook post-commit\n") {
		t.Fatalf("hook through a link:\n%s", b)
	}
	if _, _, _, err := runHook(t, nil, nil, "-C", root, "hook", "install", "--disks"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(hookFile); !strings.Contains(string(b), "\n/usr/local/bin/stowage -C sub/proj hook post-commit --disks\n") {
		t.Fatalf("hook with --disks:\n%s", b)
	}
	if _, _, _, err := runHook(t, nil, nil, "-C", root, "hook", "install", "--channel", "nope"); err == nil || !strings.Contains(err.Error(), `channel "nope" is not declared`) {
		t.Fatalf("undeclared channel: %v", err)
	}
	// --pre-commit also writes the pre-commit hook, running lint on the same project and spec.
	preFile := filepath.Join(dir, ".githooks", "pre-commit")
	out, _, _, err = runHook(t, nil, nil, "-C", root, "-f", filepath.Join(root, "stowage.yaml"), "hook", "install", "--pre-commit")
	if err != nil || out != "updated "+hookFile+"\nwrote "+preFile+"\n" {
		t.Fatalf("install --pre-commit: %v %q", err, out)
	}
	if b, _ := os.ReadFile(preFile); !strings.HasSuffix(string(b), "\n[ ! -e sub/proj ] || [ ! -e sub/proj/stowage.yaml ] || /usr/local/bin/stowage -C sub/proj -f sub/proj/stowage.yaml lint || exit 1\n") {
		t.Fatalf("pre-commit hook:\n%s", b)
	}
	if out, _, _, err := runHook(t, nil, nil, "-C", root, "hook", "install", "--pre-commit"); err != nil || out != "updated "+hookFile+"\nupdated "+preFile+"\n" {
		t.Fatalf("install --pre-commit again: %v %q", err, out)
	}
	// Without the flag, the pre-commit hook is left as it is.
	if out, _, _, err := runHook(t, nil, nil, "-C", root, "hook", "install", "--channel", "beta"); err != nil || out != "updated "+hookFile+"\n" {
		t.Fatalf("install without --pre-commit: %v %q", err, out)
	}
	if b, _ := os.ReadFile(preFile); !strings.HasSuffix(string(b), "\n[ ! -e sub/proj/stowage.yaml ] || /usr/local/bin/stowage -C sub/proj lint || exit 1\n") {
		t.Fatalf("pre-commit hook changed:\n%s", b)
	}
	// A pre-commit hook stowage did not write is refused, naming the line, and the post-commit
	// hook is not written either.
	testutil.Write(t, dir, ".githooks/pre-commit", "#!/bin/sh\nmine\n")
	post, _ := os.ReadFile(hookFile)
	if _, _, _, err := runHook(t, nil, nil, "-C", root, "hook", "install", "--pre-commit", "--disks"); err == nil ||
		err.Error() != preFile+" exists and was not written by stowage: add this line to it instead:\n  [ ! -e sub/proj/stowage.yaml ] || /usr/local/bin/stowage -C sub/proj lint || exit 1" {
		t.Fatalf("foreign pre-commit hook: %v", err)
	}
	if b, _ := os.ReadFile(hookFile); string(b) != string(post) {
		t.Fatalf("post-commit hook written beside a refused pre-commit one:\n%s", b)
	}
	if b, _ := os.ReadFile(preFile); string(b) != "#!/bin/sh\nmine\n" {
		t.Fatalf("foreign pre-commit hook changed:\n%s", b)
	}
}

// A hook ship publishes from a checkout, which has no untracked key file: a relative signing key
// is read from the project's own directory.
func TestHookShipSigningKey(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "full")
	testutil.Edit(t, root, "stowage.yaml", "keys: [env://ATLAS_SIGNING_KEY]", "keys: [keys/release.key]")
	p, err := project.Open(root, "")
	if err != nil {
		t.Fatal(err)
	}
	// The signer checks its key is listed: a cosign deriving the project's public key, and the
	// key file in both places, so only the path read can tell them apart.
	work := t.TempDir()
	cosign := filepath.Join(t.TempDir(), "cosign")
	if err := testutil.WriteExecutable(cosign, []byte("#!/bin/sh\ncat "+filepath.Join(root, "keys", "release-2026.pub")+"\n")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, work} {
		writeKey(t, filepath.Join(dir, "keys", "release.key"), []byte("a key"))
	}
	getenv := func(k string) string {
		if k == "STOWAGE_COSIGN" {
			return cosign
		}
		return ""
	}
	plain := &options{getenv: getenv, cacheDir: t.TempDir()}
	at := plain.inCheckout("/git/stowage/tree/c0ffee", "proj", "proj/stowage.yaml", work)
	if at.root != "/git/stowage/tree/c0ffee/proj" || at.specPath != "/git/stowage/tree/c0ffee/proj/stowage.yaml" || plain.root != "" {
		t.Fatalf("in the checkout: root %s, spec %s (original root %q)", at.root, at.specPath, plain.root)
	}
	for _, c := range []struct {
		o    *options
		want string
	}{
		{plain, filepath.Join(root, "keys", "release.key")},
		{at, filepath.Join(work, "keys", "release.key")},
	} {
		s, err := c.o.signer(context.Background(), p, authn.NewMultiKeychain(), writeAccess, registry.New(authn.NewMultiKeychain()))
		if err != nil {
			t.Fatal(err)
		}
		if k := s.(*publish.CosignSigner).Keys; len(k) != 1 || k[0] != c.want {
			t.Errorf("keyRoot %q: key %s, want %s", c.o.keyRoot, k, c.want)
		}
	}
}

// A version out of its month is said at the commit, and no ship starts; this month's starts.
func TestHookPostCommitRefusesAVersionOutOfItsMonth(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := filepath.Join(dir, "proj")
	if err := os.Rename(testutil.CopyExample(t, "minimal"), root); err != nil {
		t.Fatal(err)
	}
	testutil.Edit(t, root, "stowage.yaml", "scheme: { provider: semver }", "scheme: { provider: calver, format: YYYY.M.MICRO, month_guard: utc }")
	testutil.Write(t, root, "VERSION", "2026.9.1\n")
	testutil.Write(t, root, "changes/2026.9.1.md", "- x\n")
	testutil.GitRepo(t, dir)
	if _, logs, l, err := runHook(t, nil, nil, "-C", root, "hook", "post-commit"); err != nil || len(l) != 0 ||
		!strings.HasPrefix(logs, "stowage hook: version.scheme month_guard: version 2026.9.1 is not in the current month (2026.10, UTC)") {
		t.Fatalf("last month's: %v %+v %q", err, l, logs)
	}
	testutil.Write(t, root, "VERSION", "2026.10.1\n")
	testutil.Write(t, root, "changes/2026.10.1.md", "- x\n")
	testutil.Git(t, dir, "add", "-A")
	testutil.Git(t, dir, "commit", "-qm", "this month")
	if _, logs, l, err := runHook(t, nil, nil, "-C", root, "hook", "post-commit"); err != nil || len(l) != 1 {
		t.Fatalf("this month's: %v %+v %q", err, l, logs)
	}
}

// An untracked file an image declares is taken from the working tree at the commit, not when the
// ship starts: the release is built with the file the commit was made beside, copied into the
// checkout, its SHA-256 logged; one declared required and absent ships nothing.
func TestHookShipTakesTheUntrackedFilesOfTheCommit(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	testutil.SetYAML(t, root, "stowage.yaml", []string{"images", "api"}, map[string]any{"context": "api", "dockerfile": "api/Dockerfile", "inputs": []string{"api/"},
		"untracked": []map[string]any{{"path": "api/blob.bin", "required": true}}})
	testutil.Write(t, root, ".gitignore", "api/blob.bin\n")
	testutil.GitRepo(t, root)
	head := strings.TrimSpace(testutil.Git(t, root, "rev-parse", "HEAD"))
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	r, err := hook.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	// The commit's spec decides, whatever the working tree's holds.
	raw, err := os.ReadFile(filepath.Join(root, "stowage.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	testutil.SetYAML(t, root, "stowage.yaml", []string{"images", "api"}, map[string]any{"context": "api", "dockerfile": "api/Dockerfile", "inputs": []string{"api/"}})
	out, logs, l, err := runHook(t, b, env, "-C", root, "hook", "post-commit")
	if err != nil || len(l) != 0 || !strings.Contains(logs, "images.api.untracked: api/blob.bin is required and absent from the working tree; 1.0.0 not shipped") {
		t.Fatalf("absent: %v %+v\n%s%s", err, l, out, logs)
	}
	if err := os.WriteFile(filepath.Join(root, "stowage.yaml"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "api/blob.bin", "made elsewhere")
	out, logs, l, err = runHook(t, b, env, "-C", root, "hook", "post-commit")
	if err != nil || len(l) != 1 || !strings.Contains(out, "stowage hook: untracked api/blob.bin taken for the ship\n") {
		t.Fatalf("staged: %v %+v\n%s%s", err, l, out, logs)
	}
	// The next release's file, put there before this one's ship starts, does not reach it.
	testutil.Write(t, root, "api/blob.bin", "the next release's")
	b.seen = func(p *project.Project) {
		if got, err := os.ReadFile(filepath.Join(p.Root, "api", "blob.bin")); err != nil || string(got) != "made elsewhere" {
			t.Errorf("the build read %q (%v), not the file of the commit", got, err)
		}
	}
	// A ship that fails keeps them, for its run by hand.
	if _, _, _, err := runHook(t, b, nil, "-C", root, "hook", "post-commit", "--ship", "1.0.0", "--commit", head); err == nil {
		t.Fatal("shipped without the push token")
	}
	if _, err := os.Stat(filepath.Join(r.StagedDir(head), "api", "blob.bin")); err != nil {
		t.Fatalf("a failed ship left no staged file: %v", err)
	}
	// The hook run again for that commit ships the files taken at its first run, never the
	// working tree's, which holds the next release's now.
	out, logs, l, err = runHook(t, b, env, "-C", root, "hook", "post-commit")
	if err != nil || !strings.Contains(out, "the untracked files taken at this commit's first run are shipped") ||
		len(l) != 1 || !slices.Contains(l[0].args, "--ship") || !slices.Contains(l[0].args, head) {
		t.Fatalf("again: %v %+v\n%s%s", err, l, out, logs)
	}
	if got, err := os.ReadFile(filepath.Join(r.StagedDir(head), "api", "blob.bin")); err != nil || string(got) != "made elsewhere" {
		t.Fatalf("restaged: %q %v", got, err)
	}
	out, logs, _, err = runHook(t, b, env, "-C", root, "hook", "post-commit", "--ship", "1.0.0", "--commit", head)
	if err != nil || b.n == 0 || !strings.Contains(out, "stowage hook: untracked api/blob.bin copied into the checkout\n") ||
		!strings.Contains(out+logs, "image api: untracked api/blob.bin sha256:") {
		t.Fatalf("ship: %v (%d builds)\n%s%s", err, b.n, out, logs)
	}
	if _, err := os.Stat(r.StagedDir(head)); !os.IsNotExist(err) {
		t.Errorf("the staged files are left: %v", err)
	}
	// A stale entry that cannot be removed is warned after the release, which stands.
	if os.Geteuid() == 0 {
		return // root removes what any mode keeps
	}
	stuck := strings.Repeat("e", 40)
	if err := r.Stage(stuck, nil); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, r.StagedDir(stuck), "f", "x")
	old := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(r.StagedDir(stuck), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(r.StagedDir(stuck), 0o500); err != nil { // a directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.StagedDir(stuck), 0o700) }) // a directory
	testutil.Write(t, root, "api/blob.bin", "made elsewhere")
	if _, _, l, err := runHook(t, b, env, "-C", root, "hook", "post-commit"); err != nil || len(l) != 1 {
		t.Fatalf("staged again: %v", err)
	}
	out, logs, _, err = runHook(t, b, env, "-C", root, "hook", "post-commit", "--ship", "1.0.0", "--commit", head)
	if err != nil || !strings.Contains(out, "stowage hook: warning: staged untracked files left in ") {
		t.Fatalf("a stale entry left: %v\n%s%s", err, out, logs)
	}
}

// The -f spec's path is the commit's to resolve below the repository's top level: a link the
// working tree repointed after the commit does not change the spec a queued ship reads, and a
// way into the repository through a link outside it still names the spec in it.
func TestSpecInRepoFollowsTheCommitsLinks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "a.yaml", "a\n")
	testutil.Write(t, dir, "b.yaml", "b\n")
	if err := os.Symlink("a.yaml", filepath.Join(dir, "s.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("gone.yaml", filepath.Join(dir, "d.yaml")); err != nil {
		t.Fatal(err)
	}
	testutil.GitRepo(t, dir)
	// The working tree's link now names b.yaml, which is committed too; the commit's names a.yaml.
	if err := os.Remove(filepath.Join(dir, "s.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b.yaml", filepath.Join(dir, "s.yaml")); err != nil {
		t.Fatal(err)
	}
	r, err := hook.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "repo")
	if err := os.Symlink(dir, outside); err != nil {
		t.Fatal(err)
	}
	// A link to a directory of the repository is a way in too: the rest is kept as written.
	testutil.Write(t, dir, "services/app/s.yaml", "app\n")
	testutil.Git(t, dir, "add", "services/app/s.yaml")
	testutil.Git(t, dir, "commit", "-q", "-m", "app", "--", "services/app/s.yaml")
	app := filepath.Join(t.TempDir(), "app")
	if err := os.Symlink(filepath.Join(dir, "services", "app"), app); err != nil {
		t.Fatal(err)
	}
	if rel, err := (&options{specPath: filepath.Join(app, "s.yaml")}).specInRepo(r, "HEAD"); err != nil || rel != filepath.Join("services", "app", "s.yaml") {
		t.Fatalf("through a link to a directory of the repository: %q %v", rel, err)
	}
	for _, spec := range []string{filepath.Join(dir, "s.yaml"), filepath.Join(outside, "s.yaml")} {
		o := &options{specPath: spec}
		rel, err := o.specInRepo(r, "HEAD")
		if err != nil || rel != "s.yaml" {
			t.Fatalf("%s: %q %v", spec, rel, err)
		}
		if raw, ok, err := gitcmd.FileAt(r.Top, "HEAD", rel); err != nil || !ok || string(raw) != "a\n" {
			t.Fatalf("%s at the commit: %q %v %v", rel, raw, ok, err)
		}
	}
	// A link the commit lacks is the working tree's to resolve: to a committed file, that file.
	if err := os.Symlink("b.yaml", filepath.Join(dir, "t.yaml")); err != nil {
		t.Fatal(err)
	}
	if rel, err := (&options{specPath: filepath.Join(dir, "t.yaml")}).specInRepo(r, "HEAD"); err != nil || rel != "b.yaml" {
		t.Fatalf("an untracked link to a committed file: %q %v", rel, err)
	}
	// A link the commit holds to nothing, which the working tree resolves to an untracked file,
	// is no committed spec.
	testutil.Write(t, dir, "gone.yaml", "here now\n")
	if _, err := (&options{specPath: filepath.Join(dir, "d.yaml")}).specInRepo(r, "HEAD"); err == nil || !strings.Contains(err.Error(), "d.yaml is not committed (at HEAD)") {
		t.Fatalf("d.yaml: %v", err)
	}
	// The project's directory maps the same way: an untracked link to a committed directory is
	// that directory; a committed one is as written.
	if err := os.Symlink("services", filepath.Join(dir, "svc")); err != nil {
		t.Fatal(err)
	}
	if rel, present, err := repoPath(r.Top, "HEAD", filepath.Join(dir, "svc", "app"), true); err != nil || !present || rel != filepath.Join("services", "app") {
		t.Fatalf("an untracked link to a committed directory: %q %v %v", rel, present, err)
	}
	if rel, present, err := repoPath(r.Top, "HEAD", filepath.Join(app), true); err != nil || !present || rel != filepath.Join("services", "app") {
		t.Fatalf("a link from outside to a directory of the repository: %q %v %v", rel, present, err)
	}
	if rel, present, err := repoPath(r.Top, "HEAD", dir, true); err != nil || !present || rel != "." {
		t.Fatalf("the top level: %q %v %v", rel, present, err)
	}
}

// A first run that staged nothing (an optional file absent) is kept as such: a run again takes no
// file the working tree holds since. A stage that fails leaves nothing staged, so the run after it
// stages whole. A launch that fails keeps what an earlier run staged. A ship whose staged files
// are gone (published already) is refused, never made without them.
func TestHookStagesWholeOrNothing(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	testutil.SetYAML(t, root, "stowage.yaml", []string{"images", "api"}, map[string]any{"context": "api", "dockerfile": "api/Dockerfile", "inputs": []string{"api/"},
		"untracked": []map[string]any{{"path": "api/blob.bin"}, {"path": "api/more.bin"}}})
	testutil.Write(t, root, ".gitignore", "api/blob.bin\napi/more.bin\n")
	testutil.GitRepo(t, root)
	head := strings.TrimSpace(testutil.Git(t, root, "rev-parse", "HEAD"))
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	r, err := hook.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, logs, l, err := runHook(t, b, env, "-C", root, "hook", "post-commit"); err != nil || len(l) != 1 {
		t.Fatalf("first: %v %+v %s", err, l, logs)
	}
	if entries, err := os.ReadDir(r.StagedDir(head)); err != nil || len(entries) != 0 {
		t.Fatalf("nothing staged, recorded: %v %v", entries, err)
	}
	testutil.Write(t, root, "api/blob.bin", "the next release's")
	if out, logs, _, err := runHook(t, b, env, "-C", root, "hook", "post-commit"); err != nil || !strings.Contains(out, "first run are shipped") {
		t.Fatalf("again: %v\n%s%s", err, out, logs)
	}
	if _, err := os.Stat(filepath.Join(r.StagedDir(head), "api", "blob.bin")); !os.IsNotExist(err) {
		t.Fatalf("the working tree's file taken: %v", err)
	}
	// A launch that fails keeps the staged set of an earlier run.
	fail := map[string]string{"NOTES_PUSH_TOKEN": "t0ken", "FAIL_LAUNCH": "1"}
	if _, logs, _, _ := runHook(t, b, fail, "-C", root, "hook", "post-commit"); !strings.Contains(logs, "no session") {
		t.Fatalf("launch: %s", logs)
	}
	if _, err := os.Stat(r.StagedDir(head)); err != nil {
		t.Fatalf("a failed launch removed the kept set: %v", err)
	}
	// A stage that fails half-way leaves nothing staged (root reads what any mode keeps: there,
	// the set is removed by hand instead).
	if err := os.RemoveAll(r.StagedDir(head)); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "api/more.bin", "x")
	if os.Geteuid() != 0 {
		if err := os.Chmod(filepath.Join(root, "api", "more.bin"), 0); err != nil {
			t.Fatal(err)
		}
		if _, logs, _, _ := runHook(t, b, env, "-C", root, "hook", "post-commit"); !strings.Contains(logs, "stage api/more.bin") {
			t.Fatalf("unreadable: %s", logs)
		}
		if _, err := os.Stat(r.StagedDir(head)); !os.IsNotExist(err) {
			t.Fatalf("a partial set staged: %v", err)
		}
		if err := os.Chmod(filepath.Join(root, "api", "more.bin"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, _, _, err := runHook(t, b, env, "-C", root, "hook", "post-commit"); err != nil || !strings.Contains(out, "untracked api/more.bin taken for the ship") || !strings.Contains(out, "untracked api/blob.bin taken for the ship") {
		t.Fatalf("whole: %v %s", err, out)
	}
	// Published, its staged files go: a ship of it run again is refused.
	if _, _, _, err := runHook(t, b, env, "-C", root, "hook", "post-commit", "--ship", "1.0.0", "--commit", head); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := runHook(t, b, env, "-C", root, "hook", "post-commit", "--ship", "1.0.0", "--commit", head); err == nil || !strings.Contains(err.Error(), "no untracked files are staged for "+head+", whose spec declares some (a ship of it published already") {
		t.Fatalf("published already: %v", err)
	}
}
