package hook

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// A Hook is one of the git hooks `hook install` writes. Its marker, followed by a colon, starts a
// line of every file it writes, and of no other hook's: it is how Install knows a file it may
// replace.
type Hook struct {
	marker, purpose, again, last string
	// when are the paths (relative to the working tree's top level) the command needs: while one
	// is absent, the hook does nothing (When).
	when []string
}

var (
	// PostCommit ships a release when a commit moves the version. It always exits 0: a commit is
	// never failed by its release.
	PostCommit = Hook{
		marker:  "# Written by stowage hook install",
		purpose: "it ships a release when a commit moves the version.",
		again:   "stowage hook install",
		last:    "exit 0\n",
	}
	// PreCommit runs lint and fails the commit with it (exit 1) when lint fails, on an error or
	// a failure to run. Git shares hooks across branches and worktrees: given When the project's
	// paths, it does nothing in a working tree without them (a branch without the project).
	PreCommit = Hook{
		marker:  "# Written by stowage hook install --pre-commit",
		purpose: "it refuses a commit while stowage lint reports an error.",
		again:   "stowage hook install --pre-commit",
	}
)

// Command is argv as one shell command line.
func Command(argv []string) string {
	q := make([]string, len(argv))
	for i, a := range argv {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

// When is h run only in a working tree holding each of paths (relative to its top level).
func (h Hook) When(paths ...string) Hook {
	h.when = paths
	return h
}

// Line is the shell line that runs argv: with When, only while each path is there, and a
// failure exits 1 (the hook's status, the last line of its script, or of the user's own).
func (h Hook) Line(argv []string) string {
	if len(h.when) == 0 {
		return Command(argv)
	}
	line := ""
	for _, p := range h.when {
		line += "[ ! -e " + shellQuote(p) + " ] || "
	}
	return line + Command(argv) + " || exit 1"
}

// Script is the hook that runs argv (the stowage executable and its arguments) from the working
// tree's top level, where git runs hooks.
func (h Hook) Script(argv []string) string {
	return "#!/bin/sh\n" + h.marker + ": " + h.purpose + "\n" +
		"# Run " + h.again + " again to update it.\n" + h.Line(argv) + "\n" + h.last
}

// owns reports whether content is a file h wrote: a line of it starts with h's marker and a
// colon (the post-commit hook's marker is a prefix of the pre-commit one's, never with the colon).
func (h Hook) owns(content []byte) bool {
	s := bufio.NewScanner(bytes.NewReader(content))
	for s.Scan() {
		if strings.HasPrefix(s.Text(), h.marker+":") {
			return true
		}
	}
	return false
}

// Check refuses a file at path that h did not write, naming the line to add to it (Line); it
// reports whether h wrote one there.
func (h Hook) Check(path string, argv []string) (exists bool, err error) {
	old, err := os.ReadFile(path)
	switch {
	case os.IsNotExist(err):
		return false, nil
	case err != nil:
		return false, err
	case !h.owns(old):
		return false, fmt.Errorf("%s exists and was not written by stowage: add this line to it instead:\n  %s",
			path, h.Line(argv))
	}
	return true, nil
}

// Install writes the hook that runs argv at path. It replaces a file only h wrote (Check), and
// reports whether there was one.
func (h Hook) Install(path string, argv []string) (replaced bool, err error) {
	replaced, err = h.Check(path, argv)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(h.Script(argv)); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return replaced, os.Rename(tmp.Name(), path)
}

func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./=:@+,") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
