package hook

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// repo is the minimal example as a git repository's subdirectory, committed at version 1.0.0.
func repo(t *testing.T) (dir, root string) {
	t.Helper()
	dir = t.TempDir()
	root = filepath.Join(dir, "proj")
	if err := os.Rename(testutil.CopyExample(t, "minimal"), root); err != nil {
		t.Fatal(err)
	}
	testutil.GitRepo(t, dir)
	return dir, root
}

func detect(t *testing.T, root string) Decision {
	t.Helper()
	p, err := project.Open(root, "")
	if err != nil {
		t.Fatal(err)
	}
	r, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	d, err := Detect(p, r)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func commitVersion(t *testing.T, dir, root, v string) {
	t.Helper()
	testutil.Write(t, root, "VERSION", v+"\n")
	testutil.Git(t, dir, "commit", "-qam", v)
}

func TestDetect(t *testing.T) {
	t.Parallel()
	dir, root := repo(t)
	// The first commit: HEAD~1 records no version, so the version moved.
	if d := detect(t, root); d.Version != "1.0.0" {
		t.Fatalf("first commit: %+v", d)
	}
	testutil.Write(t, root, "web/note.txt", "x")
	testutil.Git(t, dir, "add", "-A")
	testutil.Git(t, dir, "commit", "-qm", "no bump")
	if d := detect(t, root); d.Version != "" || d.Reason != "no version bump (1.0.0): not a release" {
		t.Fatalf("no bump: %+v", d)
	}
	commitVersion(t, dir, root, "1.0.1")
	// The working tree is not what is read: a later edit does not change the decision.
	testutil.Write(t, root, "VERSION", "1.0.0\n")
	head := strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD"))
	if d := detect(t, root); d.Version != "1.0.1" || d.Commit != head {
		t.Fatalf("bump: %+v (HEAD %s)", d, head)
	}
	// An amend of the release commit does not start it again; an amend that makes the bump does.
	testutil.Git(t, dir, "commit", "-q", "--amend", "-m", "1.0.1 again")
	if d := detect(t, root); d.Reason != "skip: HEAD amends the commit that started the ship of 1.0.1 (run stowage ship to publish the amended one)" {
		t.Fatalf("amend: %+v", d)
	}
	testutil.Write(t, root, "VERSION", "1.0.2\n")
	testutil.Git(t, dir, "commit", "-q", "--amend", "-am", "1.0.2 instead")
	if d := detect(t, root); d.Version != "1.0.2" {
		t.Fatalf("amend to another version: %+v", d)
	}
	testutil.Write(t, root, "web/note.txt", "y")
	testutil.Git(t, dir, "commit", "-qam", "no bump")
	// Amending a commit that was no release does not claim a ship was started.
	testutil.Git(t, dir, "commit", "-q", "--amend", "-m", "still no bump")
	if d := detect(t, root); d.Reason != "no version bump (1.0.2): not a release" {
		t.Fatalf("amend of a non-release: %+v", d)
	}
	testutil.Write(t, root, "VERSION", "1.0.3\n")
	testutil.Git(t, dir, "commit", "-q", "--amend", "-am", "now a bump")
	if d := detect(t, root); d.Version != "1.0.3" {
		t.Fatalf("amend that makes the bump: %+v", d)
	}
	// With the reflog expired, the amended commit is unknown: the amend is judged on its bump.
	testutil.Git(t, dir, "reflog", "expire", "--expire=now", "--all")
	testutil.Git(t, dir, "commit", "-q", "--amend", "-m", "1.0.3 again")
	if d := detect(t, root); d.Version != "1.0.3" {
		t.Fatalf("amend with no reflog: %+v", d)
	}
	commitVersion(t, dir, root, "1.0.0")
	if d := detect(t, root); d.Version != "" || d.Reason != "version moved back from 1.0.3 to 1.0.0: not a release" {
		t.Fatalf("back: %+v", d)
	}
	commitVersion(t, dir, root, "1.0.10")
	// Ordered by the scheme, not as strings ("1.0.10" < "1.0.9" as text).
	commitVersion(t, dir, root, "1.0.9")
	if d := detect(t, root); d.Version != "" || !strings.Contains(d.Reason, "moved back") {
		t.Fatalf("1.0.10 → 1.0.9: %+v", d)
	}
	// A merge brings in another history's version: its tree is not that release's.
	testutil.Git(t, dir, "checkout", "-q", "-b", "side")
	commitVersion(t, dir, root, "3.0.0")
	testutil.Git(t, dir, "checkout", "-q", "-")
	testutil.Git(t, dir, "merge", "-q", "--no-ff", "--no-edit", "side")
	if d := detect(t, root); d.Reason != "skip: HEAD is a merge commit" {
		t.Fatalf("merge: %+v", d)
	}
	// A cherry-pick brings another history's commit.
	testutil.Git(t, dir, "checkout", "-q", "side")
	commitVersion(t, dir, root, "5.0.0")
	pick := strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD"))
	testutil.Git(t, dir, "checkout", "-q", "-")
	testutil.Git(t, dir, "cherry-pick", pick)
	if d := detect(t, root); d.Reason != "skip: HEAD is a cherry-pick" {
		t.Fatalf("cherry-pick: %+v", d)
	}
	commitVersion(t, dir, root, "6.0.0")
	gitDir := filepath.Join(dir, ".git")
	for _, m := range markers {
		testutil.Write(t, gitDir, m, "")
		if d := detect(t, root); d.Reason != "skip: "+m+" in progress" {
			t.Errorf("%s: %+v", m, d)
		}
		os.Remove(filepath.Join(gitDir, m))
	}
	if d := detect(t, root); d.Version != "6.0.0" {
		t.Fatalf("after the markers: %+v", d)
	}
}

func TestDetectEdgeCases(t *testing.T) {
	t.Parallel()
	dir, root := repo(t)
	// A previous commit whose version the scheme refuses counts as none.
	commitVersion(t, dir, root, "one")
	commitVersion(t, dir, root, "1.0.0")
	if d := detect(t, root); d.Version != "1.0.0" {
		t.Fatalf("after an invalid version: %+v", d)
	}
	// An invalid version at HEAD is an error, not a release.
	commitVersion(t, dir, root, "two")
	p, _ := project.Open(root, "")
	r, _ := Open(root)
	if _, err := Detect(p, r); err == nil || !strings.Contains(err.Error(), "version at HEAD") {
		t.Fatalf("invalid HEAD version: %v", err)
	}
	// HEAD without the version file.
	testutil.Git(t, dir, "rm", "-q", "proj/VERSION")
	testutil.Git(t, dir, "commit", "-qm", "rm")
	if d := detect(t, root); d.Reason != "skip: HEAD records no version" {
		t.Fatalf("no file: %+v", d)
	}
	// A version source that cannot read a commit.
	testutil.Edit(t, root, "stowage.yaml", "source: { provider: file, file: VERSION }", "source: { provider: command, cmd: [./v.sh] }")
	if d := detect(t, root); d.Reason != "skip: the command version source does not move with a commit: publish with stowage ship" {
		t.Fatalf("command source: %+v", d)
	}
}

func TestOpenOutsideARepository(t *testing.T) {
	t.Parallel()
	if _, err := Open(t.TempDir()); err == nil {
		t.Fatal("no error outside a repository")
	}
}

func TestOpenInALinkedWorktree(t *testing.T) {
	t.Parallel()
	dir, _ := repo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	testutil.Git(t, dir, "worktree", "add", "-q", wt)
	r, err := Open(filepath.Join(wt, "proj"))
	if err != nil {
		t.Fatal(err)
	}
	main, _ := Open(dir)
	// One lock per repository, the markers of the worktree's own git directory.
	if r.LockPath() != main.LockPath() || r.GitDir == main.GitDir || r.Top != wt {
		t.Fatalf("worktree %+v, main %+v", r, main)
	}
}

func TestCheckout(t *testing.T) {
	t.Parallel()
	dir, root := repo(t)
	first := strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD"))
	commitVersion(t, dir, root, "1.0.1")
	testutil.Write(t, root, "VERSION", "uncommitted\n")
	r, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	top, remove, err := r.Checkout(first)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(top, "proj", "VERSION")); string(b) != "1.0.0\n" || !strings.HasPrefix(top, r.Dir()) {
		t.Fatalf("checkout %s: VERSION %q", top, b)
	}
	// A checkout a killed run left behind is replaced.
	testutil.Write(t, top, "proj/VERSION", "left\n")
	top2, remove2, err := r.Checkout(first)
	if err != nil || top2 != top {
		t.Fatalf("again: %v %s", err, top2)
	}
	if b, _ := os.ReadFile(filepath.Join(top, "proj", "VERSION")); string(b) != "1.0.0\n" {
		t.Fatalf("left checkout kept: %q", b)
	}
	if err := remove2(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(top); !os.IsNotExist(err) {
		t.Fatalf("checkout not removed: %v", err)
	}
	if err := remove(); err != nil {
		t.Fatalf("second remove: %v", err)
	}
	if wt := testutil.Git(t, dir, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Fatalf("worktrees left:\n%s", wt)
	}
	// A checkout deleted by hand leaves git's record of it, which remove clears.
	_, remove3, err := r.Checkout(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(top); err != nil {
		t.Fatal(err)
	}
	if err := remove3(); err != nil {
		t.Fatalf("remove after a manual delete: %v", err)
	}
	if wt := testutil.Git(t, dir, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 1 {
		t.Fatalf("record left:\n%s", wt)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "VERSION")); string(b) != "uncommitted\n" {
		t.Fatalf("working tree touched: %q", b)
	}
	// A checkout is named by the commit's full id, whatever names it.
	full, err := r.Commit("HEAD")
	if err != nil || full != strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD")) {
		t.Fatalf("Commit(HEAD) = %s, %v", full, err)
	}
	for _, c := range []string{"no-such-commit", ":/../../../wt", "^HEAD", "HEAD:proj"} {
		if _, err := r.Commit(c); err == nil || err.Error() != c+" is not a commit of this repository" {
			t.Errorf("Commit(%s): %v", c, err)
		}
	}
	if _, _, err := r.Checkout("HEAD"); err == nil || !strings.Contains(err.Error(), "is not a full commit id") {
		t.Fatalf("Checkout(HEAD): %v", err)
	}
	// A checkout a killed `worktree add` left locked is replaced, with or without its directory.
	top4, remove4, err := r.Checkout(full)
	if err != nil {
		t.Fatal(err)
	}
	testutil.Git(t, dir, "worktree", "lock", top4)
	if _, _, err := r.Checkout(full); err != nil {
		t.Fatalf("over a locked checkout: %v", err)
	}
	testutil.Git(t, dir, "worktree", "lock", top4)
	if err := os.RemoveAll(top4); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Checkout(full); err != nil {
		t.Fatalf("over a locked checkout with no directory: %v", err)
	}
	if err := remove4(); err != nil {
		t.Fatal(err)
	}
	// Another worktree whose directory is gone keeps its record.
	gone := filepath.Join(t.TempDir(), "gone")
	testutil.Git(t, dir, "worktree", "add", "-q", "--detach", gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}
	// A failing post-checkout hook fails the checkout, and leaves nothing.
	if err := testutil.WriteExecutable(filepath.Join(dir, ".git", "hooks", "post-checkout"), []byte("#!/bin/sh\nexit 1\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Checkout(full); err == nil {
		t.Fatal("a failed post-checkout hook passed")
	}
	if _, err := os.Stat(filepath.Join(r.Dir(), "tree", full)); !os.IsNotExist(err) {
		t.Fatalf("failed checkout left: %v", err)
	}
	if wt := testutil.Git(t, dir, "worktree", "list", "--porcelain"); strings.Count(wt, "worktree ") != 2 || !strings.Contains(wt, gone) {
		t.Fatalf("worktrees (want the main one and the user's gone one):\n%s", wt)
	}
}

func TestLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "d", "ship.lock")
	unlock, err := Lock(path, func() { t.Error("waited for a free lock") })
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	got := make(chan error)
	go func() {
		again, err := Lock(path, func() { close(waiting) })
		if err == nil {
			again()
		}
		got <- err
	}()
	<-waiting
	select {
	case err := <-got:
		t.Fatalf("took a held lock: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	if err := <-got; err != nil {
		t.Fatalf("after unlock: %v", err)
	}
}

func TestLaunch(t *testing.T) {
	t.Setenv("GIT_INDEX_FILE", "/gone/index")
	t.Setenv("STOWAGE_TEST_KEPT", "kept")
	log := filepath.Join(t.TempDir(), "log", "x.log")
	testutil.Write(t, filepath.Dir(log), "x.log", "earlier run\n")
	script := `echo "index=$GIT_INDEX_FILE kept=$STOWAGE_TEST_KEPT"; set -- $(cat /proc/$$/stat); [ "$6" -eq $$ ] && echo own-session; read x || echo stdin-empty; echo done`
	if err := Launch("/bin/sh", []string{"-c", script}, log); err != nil {
		t.Fatal(err)
	}
	var b []byte
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if b, _ = os.ReadFile(log); strings.HasSuffix(string(b), "done\n") {
			break
		}
	}
	if string(b) != "earlier run\nindex= kept=kept\nown-session\nstdin-empty\ndone\n" {
		t.Fatalf("log:\n%s", b)
	}
	if err := Launch(filepath.Join(t.TempDir(), "missing"), nil, log); err == nil {
		t.Fatal("a missing executable started")
	}
}

func TestInstall(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "hooks", "post-commit")
	argv := []string{"/opt/my tools/stowage", "-C", "it's", "hook", "post-commit"}
	if replaced, err := PostCommit.Install(path, argv); err != nil || replaced {
		t.Fatalf("first: %v %v", replaced, err)
	}
	b, _ := os.ReadFile(path)
	if want := `'/opt/my tools/stowage' -C 'it'\''s' hook post-commit` + "\nexit 0\n"; !strings.HasSuffix(string(b), want) || !strings.HasPrefix(string(b), "#!/bin/sh\n") {
		t.Fatalf("script:\n%s", b)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if replaced, err := PostCommit.Install(path, argv[:1]); err != nil || !replaced {
		t.Fatalf("again: %v %v", replaced, err)
	}
	// Each hook replaces only its own: the post-commit hook is not the pre-commit one's, nor the
	// reverse, though one marker is a prefix of the other.
	if _, err := PreCommit.Install(path, argv); err == nil || !strings.Contains(err.Error(), "not written by stowage") {
		t.Fatalf("pre-commit over the post-commit hook: %v", err)
	}
	pre := filepath.Join(filepath.Dir(path), "pre-commit")
	if replaced, err := PreCommit.Install(pre, []string{"stowage", "lint"}); err != nil || replaced {
		t.Fatalf("pre-commit: %v %v", replaced, err)
	}
	if b, _ := os.ReadFile(pre); !strings.HasSuffix(string(b), "\nstowage lint\n") {
		t.Fatalf("pre-commit script:\n%s", b)
	}
	if _, err := PreCommit.When("my proj/stowage.yaml").Install(pre, []string{"stowage", "lint"}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(pre); !strings.HasSuffix(string(b), "\n[ ! -e 'my proj/stowage.yaml' ] || stowage lint || exit 1\n") {
		t.Fatalf("pre-commit script:\n%s", b)
	}
	if _, err := PostCommit.Install(pre, argv); err == nil || !strings.Contains(err.Error(), "not written by stowage") {
		t.Fatalf("post-commit over the pre-commit hook: %v", err)
	}
	if exists, err := PreCommit.Check(pre, nil); err != nil || !exists {
		t.Fatalf("check its own: %v %v", exists, err)
	}
	testutil.Write(t, filepath.Dir(path), "post-commit", "#!/bin/sh\nmine\n")
	if _, err := PostCommit.Install(path, argv); err == nil || !strings.Contains(err.Error(), "not written by stowage: add this line to it instead:\n  '/opt/my tools/stowage' -C") {
		t.Fatalf("foreign hook: %v", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "#!/bin/sh\nmine\n" {
		t.Fatalf("foreign hook changed:\n%s", b)
	}
}

// Git runs the pre-commit hook, and its command's exit status is the hook's: a failing lint
// fails the commit.
func TestPreCommitFailsTheCommit(t *testing.T) {
	t.Parallel()
	dir, root := repo(t)
	r, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	status := filepath.Join(t.TempDir(), "status")
	lint := filepath.Join(t.TempDir(), "lint")
	if err := testutil.WriteExecutable(lint, []byte("#!/bin/sh\nexit $(cat "+status+")\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := PreCommit.When("proj/stowage.yaml").Install(r.PreCommitFile, []string{lint}); err != nil {
		t.Fatal(err)
	}
	commit := func() error {
		cmd := exec.Command("git", "-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "c")
		return cmd.Run()
	}
	testutil.Write(t, filepath.Dir(status), "status", "1\n")
	if err := commit(); err == nil {
		t.Fatal("a commit passed a failing lint")
	}
	testutil.Write(t, filepath.Dir(status), "status", "0\n")
	if err := commit(); err != nil {
		t.Fatalf("a commit failed a passing lint: %v", err)
	}
	// A branch without the project (an orphan one) commits whatever lint would say: the hook,
	// shared by every branch, does not run it there.
	testutil.Git(t, dir, "checkout", "-q", "--orphan", "pages")
	testutil.Git(t, dir, "rm", "-rq", "--cached", ".")
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, filepath.Dir(status), "status", "1\n")
	if err := commit(); err != nil {
		t.Fatalf("a commit without the project ran lint: %v", err)
	}
}

// Staged files reach the checkout byte for byte, the executable bit kept; one the checkout holds
// already (the commit records it) is refused, and an absent one is not staged.
func TestStageAndUnstage(t *testing.T) {
	t.Parallel()
	top, common := t.TempDir(), t.TempDir()
	r := Repo{Top: top, CommonDir: common}
	id := strings.Repeat("a", 40)
	if err := os.MkdirAll(filepath.Join(top, "bin"), 0o755); err != nil { // a directory
		t.Fatal(err)
	}
	if err := testutil.WriteExecutable(filepath.Join(top, "bin", "tool"), []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, top, "etc/private.key", "k")
	if err := os.Chmod(filepath.Join(top, "etc", "private.key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.Stage(id, []string{"bin/tool", "etc/private.key", "gone.bin"}); err != nil {
		t.Fatal(err)
	}
	co := t.TempDir()
	copied, err := r.Unstage(id, co)
	if err != nil || strings.Join(copied, ",") != "bin/tool,etc/private.key" {
		t.Fatalf("unstage: %v %q", err, copied)
	}
	fi, err := os.Stat(filepath.Join(co, "bin", "tool"))
	if b, _ := os.ReadFile(filepath.Join(co, "bin", "tool")); err != nil || string(b) != "#!/bin/sh\n" || fi.Mode().Perm() != 0o755 {
		t.Fatalf("copy: %v %q", err, b)
	}
	if fi, err := os.Stat(filepath.Join(co, "etc", "private.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("its mode: %v %v", err, fi)
	}
	if fi, err := os.Stat(filepath.Join(co, "etc")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("a directory made in the checkout: %v %v", err, fi)
	}
	if _, err := r.Unstage(id, co); err == nil || !strings.Contains(err.Error(), "untracked bin/tool: the commit records it") {
		t.Fatalf("a path the checkout holds: %v", err)
	}
	// A directory the commit records as a link is never gone through.
	co2 := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(co2, "bin")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Unstage(id, co2); err == nil || !strings.Contains(err.Error(), "untracked bin/tool: the commit records bin as no directory") {
		t.Fatalf("a link on the way: %v", err)
	}
	if copied, err := r.Unstage(strings.Repeat("b", 40), co); err != nil || len(copied) != 0 {
		t.Fatalf("nothing staged: %v %q", err, copied)
	}
}

// A shipped commit's staged files go; a commit's before it, or one the repository no longer has,
// once stale; a later commit's stay, as does a recent one before it, whose ship may be queued.
func TestSweep(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.Write(t, dir, "a.txt", "a")
	testutil.GitRepo(t, dir)
	var ids []string
	for _, n := range []string{"b", "c", "d"} {
		ids = append(ids, strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD")))
		testutil.Write(t, dir, n+".txt", n)
		testutil.Git(t, dir, "add", ".")
		testutil.Git(t, dir, "commit", "-qm", n)
	}
	ids = append(ids, strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD")))
	old, recent, shipped, later := ids[0], ids[1], ids[2], ids[3]
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	lost := strings.Repeat("e", 40)
	now := time.Now()
	for id, age := range map[string]time.Duration{old: 8 * 24 * time.Hour, recent: time.Hour, shipped: 0, later: 8 * 24 * time.Hour, lost: 8 * 24 * time.Hour} {
		if err := r.Stage(id, []string{"a.txt"}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(r.StagedDir(id), now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	// A Stage killed mid-copy leaves its temporary directory: one an hour old goes, a recent one
	// (a Stage running) stays.
	base := filepath.Dir(r.StagedDir(old))
	testutil.Write(t, base, ".stage-killed/a.txt", "a")
	testutil.Write(t, base, ".stage-running/a.txt", "a")
	if err := os.Chtimes(filepath.Join(base, ".stage-killed"), now.Add(-2*time.Hour), now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := r.Sweep(shipped, now); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{old: false, recent: true, shipped: false, later: true, lost: false} {
		if _, err := os.Stat(r.StagedDir(id)); (err == nil) != want {
			t.Errorf("%s staged %v, want %v", id, err == nil, want)
		}
	}
	if _, err := os.Stat(filepath.Join(base, ".stage-killed")); !os.IsNotExist(err) {
		t.Errorf("a stale stage left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, ".stage-running")); err != nil {
		t.Errorf("a running stage removed: %v", err)
	}
	// Stage again replaces a set whole: the earlier set stays until the new one is in place.
	if err := r.Stage(recent, nil); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(r.StagedDir(recent)); err != nil || len(entries) != 0 {
		t.Errorf("restaged: %v %v", entries, err)
	}
	if left, _ := filepath.Glob(filepath.Join(base, ".aside-*")); len(left) != 0 {
		t.Errorf("the earlier set left aside: %v", left)
	}
	// A set put aside (a Stage between its two renames) is never swept, whatever its date.
	testutil.Write(t, base, ".aside-.stage-1/a.txt", "a")
	if err := os.Chtimes(filepath.Join(base, ".aside-.stage-1"), now.Add(-48*time.Hour), now.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := r.Sweep(shipped, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, ".aside-.stage-1")); err != nil {
		t.Errorf("a set put aside swept: %v", err)
	}
	// Every entry is tried: one that cannot be removed is told, and the others go.
	if os.Geteuid() == 0 {
		return // root removes what any mode keeps
	}
	stuck, other := strings.Repeat("c", 40), strings.Repeat("d", 40)
	for _, id := range []string{stuck, other} {
		if err := r.Stage(id, []string{"a.txt"}); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(r.StagedDir(id), now.Add(-8*24*time.Hour), now.Add(-8*24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(r.StagedDir(stuck), 0o500); err != nil { // a directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.StagedDir(stuck), 0o700) }) // a directory
	if err := r.Sweep(shipped, now); err == nil {
		t.Error("an entry left, and no error")
	}
	if _, err := os.Stat(r.StagedDir(other)); err == nil {
		t.Error("the entry after one that failed was not tried")
	}
}

// sums is the content of every file under dirs (path → content) but under skip, to prove
// nothing changed.
func sums(t *testing.T, skip string, dirs ...string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, d := range dirs {
		err := filepath.WalkDir(d, func(p string, e os.DirEntry, err error) error {
			if err == nil && p == skip {
				return filepath.SkipDir
			}
			if err != nil || e.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			m[p] = string(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func TestCheckoutSubmodules(t *testing.T) {
	t.Parallel()
	// lib holds an executable, a file its attributes convert on checkout, and a submodule of its
	// own (inner); proj/api/lib is lib under another name, other/lib is outside the project.
	inner := t.TempDir()
	testutil.Write(t, inner, "i.txt", "inner")
	testutil.GitRepo(t, inner)
	lib := t.TempDir()
	testutil.Write(t, lib, ".gitattributes", "*.crlf text eol=crlf\n")
	testutil.Write(t, lib, "dos.crlf", "a\n")
	if err := testutil.WriteExecutable(filepath.Join(lib, "run.sh"), []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	testutil.GitRepo(t, lib)
	testutil.Git(t, lib, "submodule", "add", "-q", inner, "deep/inner")
	testutil.Git(t, lib, "commit", "-qm", "inner")
	dir, root := repo(t)
	testutil.Git(t, dir, "submodule", "add", "-q", "--name", "shared", lib, "proj/api/lib")
	testutil.Git(t, dir, "submodule", "add", "-q", lib, "other/lib")
	testutil.Git(t, dir, "submodule", "update", "-q", "--init", "--recursive")
	testutil.Git(t, dir, "commit", "-qm", "libs")
	r, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := r.Commit("HEAD")
	libID := strings.TrimSpace(testutil.Git(t, lib, "rev-parse", "HEAD"))
	innerID := strings.TrimSpace(testutil.Git(t, inner, "rev-parse", "HEAD"))
	want := []Submodule{{"proj/api/lib", libID}, {"proj/api/lib/deep/inner", innerID}}
	top, remove, err := r.Checkout(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remove() })
	before := sums(t, r.Dir(), filepath.Join(dir, ".git"), filepath.Join(dir, "proj", "api", "lib")) // with the checkout's own record
	// Checked only: the same answer, nothing written.
	if got, err := r.CheckoutSubmodules(id, "proj", ""); err != nil || !slices.Equal(got, want) {
		t.Fatalf("check: %v %v", got, err)
	}
	if ents, _ := os.ReadDir(filepath.Join(top, "proj", "api", "lib")); len(ents) != 0 {
		t.Fatalf("a check wrote %v", ents)
	}
	if got, err := r.CheckoutSubmodules(id, "proj", top); err != nil || !slices.Equal(got, want) {
		t.Fatalf("checkout: %v %v", got, err)
	}
	at := filepath.Join(top, "proj", "api", "lib")
	for f, c := range map[string]string{"dos.crlf": "a\r\n", "run.sh": "#!/bin/sh\n", "deep/inner/i.txt": "inner", ".git": GitFile, "deep/inner/.git": GitFile} {
		if b, err := os.ReadFile(filepath.Join(at, f)); err != nil || string(b) != c {
			t.Errorf("%s: %q %v", f, b, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(at, "run.sh")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("run.sh lost its executable bit: %v", err)
	}
	if ents, _ := os.ReadDir(filepath.Join(top, "other", "lib")); len(ents) != 0 {
		t.Errorf("a submodule outside the project was checked out: %v", ents)
	}
	// No repository changed: the modules' indexes, HEADs and configurations, the superproject's.
	if after := sums(t, r.Dir(), filepath.Join(dir, ".git"), filepath.Join(dir, "proj", "api", "lib")); !maps.Equal(after, before) {
		for k := range after {
			if after[k] != before[k] {
				t.Errorf("changed: %s", k)
			}
		}
		t.Fatal("a repository changed")
	}
	// Git refuses the checkout's .git rather than acting on the repository's module.
	cmd := exec.Command("git", "-C", at, "status")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "invalid gitfile format") {
		t.Fatalf("git status in the checked-out submodule: %v\n%s", err, out)
	}
	// Run again over a checkout already holding them: refused, as nothing is overwritten.
	if _, err := r.CheckoutSubmodules(id, "proj", top); err == nil || !strings.Contains(err.Error(), "is not empty") {
		t.Fatalf("over a written checkout: %v", err)
	}
	if _, err := r.CheckoutSubmodules("HEAD", "proj", ""); err == nil || !strings.Contains(err.Error(), "is not a full commit id") {
		t.Fatalf("HEAD: %v", err)
	}
	// The whole tree (rel ".") takes the submodule outside the project too.
	if got, err := r.CheckoutSubmodules(id, ".", ""); err != nil || len(got) != 4 || got[2].Path != "proj/api/lib" {
		t.Fatalf("whole tree: %v %v", got, err)
	}
	fix := " (git submodule update --init --recursive in " + r.Top + " fetches it)"
	absorb := " (git submodule update --init --recursive in " + r.Top + " fetches it; a submodule holding its own .git directory: git submodule absorbgitdirs moves it there)"
	commitAt := func(msg string) string {
		t.Helper()
		testutil.Git(t, dir, "commit", "-qm", msg)
		c, _ := r.Commit("HEAD")
		return c
	}
	// A commit the module lacks.
	testutil.Write(t, lib, "later.txt", "later")
	testutil.Git(t, lib, "add", "later.txt")
	testutil.Git(t, lib, "commit", "-qm", "later")
	later := strings.TrimSpace(testutil.Git(t, lib, "rev-parse", "HEAD"))
	testutil.Git(t, dir, "update-index", "--cacheinfo", "160000,"+later+",proj/api/lib")
	missing := commitAt("later")
	if _, err := r.CheckoutSubmodules(missing, "proj", ""); err == nil ||
		err.Error() != "submodule proj/api/lib: "+filepath.Join(r.CommonDir, "modules", "shared")+" does not hold its commit "+later+fix {
		t.Fatalf("missing commit: %v", err)
	}
	// A module whose git directory is gone, its nested one's included.
	modules := filepath.Join(r.CommonDir, "modules")
	nested := filepath.Join(modules, "shared", "modules", "deep", "inner")
	if err := os.Rename(nested, nested+".away"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CheckoutSubmodules(id, "proj", ""); err == nil ||
		err.Error() != "submodule proj/api/lib/deep/inner: its git directory "+nested+" is missing"+absorb {
		t.Fatalf("missing nested module: %v", err)
	}
	if err := os.Rename(nested+".away", nested); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(modules, "shared"), filepath.Join(modules, "away")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CheckoutSubmodules(id, "proj", ""); err == nil ||
		err.Error() != "submodule proj/api/lib: its git directory "+filepath.Join(modules, "shared")+" is missing"+absorb {
		t.Fatalf("missing module: %v", err)
	}
	if err := os.Rename(filepath.Join(modules, "away"), filepath.Join(modules, "shared")); err != nil {
		t.Fatal(err)
	}
	// A gitlink .gitmodules does not name, and a name leaving modules/.
	testutil.Git(t, dir, "update-index", "--cacheinfo", "160000,"+libID+",proj/api/lib")
	testutil.Git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+libID+",proj/orphan")
	orphan := commitAt("orphan")
	if _, err := r.CheckoutSubmodules(orphan, "proj", ""); err == nil ||
		err.Error() != "submodule proj/orphan: the .gitmodules its commit records names none at this path (git submodule add records it)" {
		t.Fatalf("orphan gitlink: %v", err)
	}
	testutil.Git(t, dir, "config", "-f", ".gitmodules", "submodule.../evil.path", "proj/orphan")
	testutil.Git(t, dir, "add", ".gitmodules")
	evil := commitAt("evil")
	if _, err := r.CheckoutSubmodules(evil, "proj", ""); err == nil ||
		err.Error() != `submodule proj/orphan: the submodule name "../evil" is not a path inside modules/` {
		t.Fatalf("name leaving modules/: %v", err)
	}
	// A path two names claim.
	testutil.Git(t, dir, "config", "-f", ".gitmodules", "submodule.twin.path", "proj/api/lib/")
	testutil.Git(t, dir, "add", ".gitmodules")
	twin := commitAt("twin")
	if _, err := r.CheckoutSubmodules(twin, "proj", ""); err == nil ||
		err.Error() != "the .gitmodules of "+twin+" names two submodules at proj/api/lib (shared, twin)" {
		t.Fatalf("two names at a path: %v", err)
	}
	// A commit with no submodule under the project has nothing to check.
	if got, err := r.CheckoutSubmodules(id, "proj/web", ""); err != nil || len(got) != 0 {
		t.Fatalf("under proj/web: %v %v", got, err)
	}
}

// A linked worktree keeps the git directories of the submodules initialised in it in its own git
// directory: they are read there.
func TestCheckoutSubmodulesInALinkedWorktree(t *testing.T) {
	t.Parallel()
	lib := t.TempDir()
	testutil.Write(t, lib, "proto.txt", "shared")
	testutil.GitRepo(t, lib)
	dir, _ := repo(t)
	testutil.Git(t, dir, "submodule", "add", "-q", lib, "proj/lib")
	testutil.Git(t, dir, "commit", "-qm", "lib")
	// The worktree records the submodule, which the main worktree's module holds, not its own.
	wt := filepath.Join(t.TempDir(), "wt")
	testutil.Git(t, dir, "worktree", "add", "-q", wt)
	testutil.Git(t, wt, "commit", "-q", "--allow-empty", "-m", "in wt")
	r, err := Open(filepath.Join(wt, "proj"))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := r.Commit("HEAD")
	module := filepath.Join(r.GitDir, "modules", "proj", "lib")
	if _, err := r.CheckoutSubmodules(id, "proj", ""); err == nil || !strings.Contains(err.Error(), "submodule proj/lib: its git directory "+module+" is missing (git submodule update --init --recursive in "+wt+" fetches it") {
		t.Fatalf("a module the worktree has not: %v", err)
	}
	// The hint, followed literally, initialises it there.
	testutil.Git(t, wt, "submodule", "update", "-q", "--init", "--recursive")
	if _, err := os.Stat(module); err != nil {
		t.Fatalf("git submodule update in the worktree did not write %s: %v", module, err)
	}
	top, remove, err := r.Checkout(id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remove() })
	if got, err := r.CheckoutSubmodules(id, "proj", top); err != nil || len(got) != 1 {
		t.Fatalf("checkout: %v %v", got, err)
	}
	if b, err := os.ReadFile(filepath.Join(top, "proj", "lib", "proto.txt")); err != nil || string(b) != "shared" {
		t.Fatalf("content: %q %v", b, err)
	}
}

func TestCheckName(t *testing.T) {
	t.Parallel()
	for name, ok := range map[string]bool{"lib": true, "a/b": true, "a.b..c": true, "": false, "..": false, "a/../b": false, "/abs": false, `a\b`: false, "a/..": false} {
		if err := checkName(name); (err == nil) != ok {
			t.Errorf("%q: %v", name, err)
		}
	}
}
