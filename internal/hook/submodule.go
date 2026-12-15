package hook

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/norvexlabs/stowage/internal/gitcmd"
)

// A Submodule is one CheckoutSubmodules wrote (or checked): its path relative to the top level
// (a nested one's through its parents) and the commit its parent records for it.
type Submodule struct {
	Path, Commit string
}

// GitFile is what CheckoutSubmodules writes as a checked-out submodule's `.git`: a submodule's
// directory holds a `.git` file in a working tree, so the checkout holds one too (a build context
// must exclude it alike), and git run there refuses it as an invalid gitfile rather than acting on
// the repository's module, whose working tree is the user's.
const GitFile = "# stowage hook ship: a submodule's content, checked out without a git directory\n"

// CheckoutSubmodules writes into the checkout at top (a linked worktree of commit id, whose
// gitlinks are empty directories) the content of every submodule id records under the directory
// rel, at the commit id records, then of every submodule each of those records, recursively. Each
// is read from the module git directory of the working tree r is (git keeps a linked worktree's
// apart from the main one's): <git dir>/modules/<name>, its name
// the one id's .gitmodules gives its path (a nested one's under its parent's module directory,
// named by the parent's .gitmodules at the parent's commit). The files are written as a checkout
// writes them (attributes and filters applied) through a temporary index: no repository's
// index, HEAD, configuration or worktree list changes, and nothing is fetched. A module missing
// locally, or lacking the commit, is refused, naming git submodule update (and absorbgitdirs, for
// a submodule whose git directory is its own .git). With top "", nothing
// is written: it checks only that every one can be.
func (r Repo) CheckoutSubmodules(id, rel, top string) ([]Submodule, error) {
	if !objectID.MatchString(id) {
		return nil, fmt.Errorf("%q is not a full commit id", id)
	}
	under := filepath.ToSlash(rel)
	if under == "." {
		under = ""
	}
	w := subWalk{repoTop: r.Top, top: top}
	if err := w.walk(r.GitDir, filepath.Join(r.GitDir, "modules"), id, under, ""); err != nil {
		return nil, err
	}
	return w.done, nil
}

type subWalk struct {
	repoTop, top string
	done         []Submodule
}

// walk checks out the submodules commit records (in the repository at gitDir, its modules under
// modules) under the path under ("" for all), the repository's own path in the checkout being at.
func (w *subWalk) walk(gitDir, modules, commit, under, at string) error {
	args := []string{"--literal-pathspecs", "ls-tree", "-r", "-z", "--full-tree", commit}
	if under != "" {
		args = append(args, "--", under)
	}
	out, _, err := git(gitDir, "", "", args...)
	if err != nil {
		return err
	}
	type link struct{ path, commit string }
	var links []link
	for _, e := range strings.Split(out, "\x00") {
		meta, p, ok := strings.Cut(e, "\t")
		if f := strings.Fields(meta); ok && len(f) == 3 && f[0] == "160000" {
			links = append(links, link{p, f[2]})
		}
	}
	if len(links) == 0 {
		return nil
	}
	names, err := moduleNames(gitDir, commit)
	if err != nil {
		return err
	}
	fix := "git submodule update --init --recursive in " + w.repoTop + " fetches it"
	for _, l := range links {
		full := path.Join(at, l.path)
		name, ok := names[l.path]
		if !ok {
			return fmt.Errorf("submodule %s: the .gitmodules its commit records names none at this path (git submodule add records it)", full)
		}
		if err := checkName(name); err != nil {
			return fmt.Errorf("submodule %s: %w", full, err)
		}
		dir := filepath.Join(modules, filepath.FromSlash(name))
		if fi, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) || err == nil && !fi.IsDir() {
			return fmt.Errorf("submodule %s: its git directory %s is missing (%s; a submodule holding its own .git directory: git submodule absorbgitdirs moves it there)", full, dir, fix)
		} else if err != nil {
			return err
		}
		if _, missing, err := git(dir, "", "", "rev-parse", "--verify", "-q", "--end-of-options", l.commit+"^{commit}"); missing {
			return fmt.Errorf("submodule %s: %s does not hold its commit %s (%s)", full, dir, l.commit, fix)
		} else if err != nil {
			return fmt.Errorf("submodule %s: %w", full, err)
		}
		if w.top != "" {
			if err := w.write(dir, l.commit, full); err != nil {
				return fmt.Errorf("submodule %s: %w", full, err)
			}
		}
		w.done = append(w.done, Submodule{Path: full, Commit: l.commit})
		if err := w.walk(dir, filepath.Join(dir, "modules"), l.commit, "", full); err != nil {
			return err
		}
	}
	return nil
}

// write checks commit of the module at dir out into the checkout's directory at full, which the
// checkout of its parent left empty, and writes its `.git` (GitFile).
func (w *subWalk) write(dir, commit, full string) error {
	dst := filepath.Join(w.top, filepath.FromSlash(full))
	if fi, err := os.Lstat(dst); err != nil || !fi.IsDir() {
		return fmt.Errorf("the checkout has no directory %s: %v", dst, err)
	}
	if ents, err := os.ReadDir(dst); err != nil || len(ents) > 0 {
		return fmt.Errorf("the checkout's %s is not empty: %v", dst, err)
	}
	tmp, err := os.MkdirTemp("", "stowage-index-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	if _, _, err := git(dir, dst, index, "read-tree", commit); err != nil {
		return err
	}
	if _, _, err := git(dir, dst, index, "checkout-index", "-a"); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dst, ".git"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(GitFile); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// moduleNames maps each submodule path the .gitmodules commit records gives to its name; none
// without a .gitmodules. A path two names claim is refused: which one git would use is unclear.
func moduleNames(gitDir, commit string) (map[string]string, error) {
	names := map[string]string{}
	if _, missing, err := git(gitDir, "", "", "rev-parse", "--verify", "-q", "--end-of-options", commit+":.gitmodules"); missing {
		return names, nil
	} else if err != nil {
		return nil, err
	}
	out, none, err := git(gitDir, "", "", "config", "-z", "--blob", commit+":.gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	if none {
		return names, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range strings.Split(out, "\x00") {
		key, p, ok := strings.Cut(e, "\n")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
		p = path.Clean(p)
		if other, ok := names[p]; ok && other != name {
			return nil, fmt.Errorf("the .gitmodules of %s names two submodules at %s (%s, %s)", commit, p, other, name)
		}
		names[p] = name
	}
	return names, nil
}

// checkName refuses a submodule name git refuses (empty, absolute, or with a `..` component): its
// module directory would be outside modules/.
func checkName(name string) error {
	if !filepath.IsLocal(filepath.FromSlash(name)) || strings.Contains(name, `\`) {
		return fmt.Errorf("the submodule name %q is not a path inside modules/", name)
	}
	for _, c := range strings.Split(name, "/") {
		if c == ".." {
			return fmt.Errorf("the submodule name %q is not a path inside modules/", name)
		}
	}
	return nil
}

// git runs git on the repository at gitDir (its work tree workTree and index file index when
// set), without git's per-hook variables, and returns its output; exit1 reports an exit status of
// 1 (what --verify -q and --get-regexp return for nothing found), also returned as an error.
func git(gitDir, workTree, index string, args ...string) (out string, exit1 bool, err error) {
	pre := []string{"--git-dir=" + gitDir}
	if workTree != "" {
		pre = append(pre, "--work-tree="+workTree)
	}
	cmd := exec.Command("git", append(pre, args...)...)
	cmd.Env = gitcmd.Env(os.Environ())
	if index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+index)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		return "", errors.As(err, &exit) && exit.ExitCode() == 1,
			fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(b), false, nil
}
