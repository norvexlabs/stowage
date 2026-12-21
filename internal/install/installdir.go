package install

import (
	"errors"
	"os"
	"path/filepath"
)

// dirValue is the --dir flag's value: given records that the operator named a directory, so the
// default (defaultDir) is decided only when they did not.
type dirValue struct {
	p     *string
	given *bool
}

func (d dirValue) String() string { return *d.p }

func (d dirValue) Set(v string) error {
	*d.p, *d.given = v, true
	return nil
}

func (dirValue) Type() string { return "string" }

// defaultDir is the install directory a run without --dir acts on: the installed <short>-stow's own
// directory when it holds this project's install (its copy, run from anywhere, acts on its
// install); else the current directory when it holds this project's install (any installer run
// from inside it acts on it, never nesting a second install in ./<name>); else ./<name>. Run from
// inside another install of the project than its own, it refuses: which one is meant is the
// operator's to say.
func defaultDir(name, ctl, self, cwd string) (string, error) {
	own := self != "" && holdsInstall(filepath.Dir(self), name)
	here := holdsInstall(cwd, name)
	switch {
	case own && here && !sameFile(filepath.Dir(self), cwd):
		return "", refuse("give the install with --dir: --dir . for this one, or run its own ./"+ctl,
			"%s holds an install of %s, and this %s is %s's: without --dir the install meant is not known", cwd, name, ctl, filepath.Dir(self))
	case own:
		return filepath.Dir(self), nil
	case here:
		return cwd, nil
	}
	return "./" + name, nil
}

// holdsInstall reports whether dir holds an install of the project name: its record names it, or
// a record the installer wrote does not read (damaged, or unreadable), which the verb then refuses
// itself, naming why, rather than act on another directory.
func holdsInstall(dir, name string) bool {
	rec, err := readRecord(filepath.Join(dir, envName))
	switch {
	case errors.Is(err, os.ErrNotExist), isNotRecord(err):
		return false
	case err != nil:
		return true
	}
	n, _ := rec.Get(recordKey)
	return n == name
}

// workDir is the current directory, "." when it cannot be read.
func workDir() string {
	if d, err := os.Getwd(); err == nil {
		return d
	}
	return "."
}
