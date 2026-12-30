//go:build unix

package flock

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// Root gives a lock file it made, or one an earlier run of root's left, to its directory's owner:
// never a file with content or another name, nor what a link leads to; another user gives nothing.
func TestRootGivesALockToItsDirectorysOwner(t *testing.T) {
	euid, chown := geteuid, fchown
	defer func() { geteuid, fchown = euid, chown }()
	// The files of the tests' own user stand for root's, foreign is another user's directory they
	// may write in: root's, or one root gives away.
	foreign, owner := "/dev/shm", []int{0, 0}
	if os.Geteuid() == 0 {
		foreign, owner = t.TempDir(), []int{1234, 1234}
		if err := os.Chown(foreign, 1234, 1234); err != nil {
			t.Fatal(err)
		}
	} else if fi, err := os.Stat(foreign); err != nil || !fi.IsDir() {
		t.Skip("no directory of another user's to write in")
	}
	var given []int
	fchown = func(_, uid, gid int) error { given = append(given, uid, gid); return nil }
	for _, c := range []struct {
		name  string
		ready func(p string) error
		dir   string // the directory judged
		given []int
	}{
		{name: "new", dir: foreign, given: owner},
		{name: "left", ready: func(p string) error { return os.WriteFile(p, nil, 0o600) }, dir: foreign, given: owner},
		{name: "its own directory"},
		{name: "content", ready: func(p string) error { return os.WriteFile(p, []byte("x"), 0o600) }, dir: foreign},
		{name: "two names", ready: func(p string) error {
			if err := os.WriteFile(p+".other", nil, 0o600); err != nil {
				return err
			}
			return os.Link(p+".other", p)
		}, dir: foreign},
	} {
		given = nil
		dir := t.TempDir()
		p := filepath.Join(dir, "l")
		if c.ready != nil {
			if err := c.ready(p); err != nil {
				t.Fatal(err)
			}
		}
		f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if c.dir == "" {
			c.dir = dir
		}
		if giveToOwner(f, c.dir); !slices.Equal(given, c.given) {
			t.Errorf("%s: given to %v", c.name, given)
		}
		f.Close()
	}
	// Create gives as root alone.
	d, err := os.MkdirTemp(foreign, "stowage-lock-")
	if err != nil {
		t.Fatal(err)
	}
	lock := d + ".lock"
	defer os.Remove(lock)
	if err := os.Remove(d); err != nil {
		t.Fatal(err)
	}
	for _, euid := range []int{1, 0} {
		given = nil
		geteuid = func() int { return euid }
		f, err := Create(lock)
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		if (euid == 0) != slices.Equal(given, owner) || euid != 0 && given != nil {
			t.Errorf("as uid %d: given to %v", euid, given)
		}
	}
	p := filepath.Join(t.TempDir(), "l")
	f, err := Create(p)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(p, link); err != nil {
		t.Fatal(err)
	}
	if f, err := Create(link); err == nil {
		f.Close()
		t.Error("a symbolic link is followed")
	}
	var st unix.Stat_t
	if err := unix.Stat(p, &st); err != nil || st.Mode&0o777 != 0o600 {
		t.Errorf("%v, mode %o", err, st.Mode&0o777)
	}
}
