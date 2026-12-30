//go:build unix

package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/norvexlabs/stowage/internal/flock"
)

// lockFile takes an exclusive lock on path, created 0600 if absent, without waiting: another
// process holding it is an error (errLocked). The lock goes with the process, however it ends,
// and is on the file at path when taken (flock.Take).
func lockFile(path string) (func(), error) {
	unlock, err := flock.Take(context.Background(), path, flock.Create, true, 0, nil)
	if errors.Is(err, flock.ErrHeld) {
		return nil, errLocked
	}
	return unlock, err
}

// flockWait takes a lock on path, created 0600 if absent, waiting for another holder to release
// it until ctx ends: exclusive, or shared when exclusive is false. The lock goes with the process,
// however it ends, and is on the file at path when taken (flock.Take).
func flockWait(ctx context.Context, path string, exclusive bool) (func(), error) {
	return flock.Take(ctx, path, flock.Create, exclusive, 100*time.Millisecond, nil)
}

// lockHeld reports whether a process holds a flock on path, read from the kernel (procDir) and
// never by taking the lock, which a run taking it at that instant would find held: from its table
// of locks, then from the processes' own descriptors (heldByDescriptor), which miss no lock held
// all along where this process may read them (the host daemon's root). False where path does not
// exist, or the holder is in another PID namespace.
func lockHeld(path string) bool { return lockHeldIn("/proc", path) }

// lockHeldIn is lockHeld, procDir being the kernel's /proc.
func lockHeldIn(procDir, path string) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return false
	}
	// "1: FLOCK  ADVISORY  WRITE 1234 fd:01:5678 0 EOF": the device's major and minor in hex, the
	// inode in decimal.
	want := fmt.Sprintf("%02x:%02x:%d", unix.Major(uint64(st.Dev)), unix.Minor(uint64(st.Dev)), st.Ino)
	// The table reads a page at a time, each from the entry at its offset then: a lock released
	// between two reads shifts the later ones down, and one held all along can fall between the
	// pages. Each read misses it only while other locks come and go across that boundary.
	for range lockTableReads {
		raw, err := os.ReadFile(filepath.Join(procDir, "locks"))
		if err != nil {
			break
		}
		for _, line := range strings.Split(string(raw), "\n") {
			f := strings.Fields(line)
			if len(f) >= 6 && f[1] == "FLOCK" && strings.EqualFold(f[5], want) {
				return true
			}
		}
	}
	return heldByDescriptor(procDir, path, st)
}

// heldByDescriptor reports whether a process whose descriptors read holds a flock on the file st at
// path: a descriptor on that file whose fdinfo has a "lock:" line of a FLOCK, which the kernel
// writes for the open file that holds it, in every process that has it (a lock a parent handed its
// child: flock.Hand). A process's descriptors are looked at only by the name path has.
func heldByDescriptor(procDir, path string, st unix.Stat_t) bool {
	base := filepath.Base(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		base = filepath.Base(real)
	}
	fds, _ := filepath.Glob(filepath.Join(procDir, "[0-9]*", "fd", "[0-9]*"))
	for _, fd := range fds {
		// The name first: following a descriptor may block on a filesystem that hangs.
		if to, err := os.Readlink(fd); err != nil || filepath.Base(to) != base {
			continue
		}
		var on unix.Stat_t
		if unix.Stat(fd, &on) != nil || on.Dev != st.Dev || on.Ino != st.Ino {
			continue
		}
		info, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(fd)), "fdinfo", filepath.Base(fd)))
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(info), "\n") {
			// "lock:	1: FLOCK  ADVISORY  WRITE 1234 fd:01:5678 0 EOF"
			if f := strings.Fields(line); len(f) > 2 && f[0] == "lock:" && f[2] == "FLOCK" {
				return true
			}
		}
	}
	return false
}

// keepFromChildren marks the descriptor a path names close-on-exec (inheritedFD): a descriptor a
// parent handed this run (childLogin's login) reaches no process this run starts (helm, kubectl,
// a hook), whether its read then succeeds or not. Any other path is left as it is.
func keepFromChildren(path string) {
	if fd, ok := inheritedFD(path); ok {
		unix.CloseOnExec(fd)
	}
}

// fdPath is a path naming one of this process's descriptors: /dev/fd/N, /proc/self/fd/N,
// /proc/thread-self/fd/N, /proc/PID/fd/N and /proc/PID/task/TID/fd/N (PID this process's or one
// of its threads', ownProcess).
var fdPath = regexp.MustCompile(`^/(?:dev|proc/(self|thread-self|[0-9]+)(?:/task/[0-9]+)?)/fd/([0-9]+)$`)

// inheritedFD is the descriptor path names (fdPath, once resolveFDPath resolved it: a symlink to
// /dev/fd/N names N), past standard error: those three (/dev/stdin among their spellings) are the
// run's own.
func inheritedFD(path string) (int, bool) {
	m := fdPath.FindStringSubmatch(resolveFDPath(path))
	if m == nil || !ownProcess(m[1]) {
		return 0, false
	}
	fd, err := strconv.Atoi(m[2])
	return fd, err == nil && fd > 2
}

// ownProcess reports whether id, fdPath's process part, names this process: empty (/dev/fd),
// self, thread-self, this process's id or one of its threads' (/proc/self/task/<id>).
func ownProcess(id string) bool {
	switch id {
	case "", "self", "thread-self", strconv.Itoa(os.Getpid()):
		return true
	}
	_, err := os.Stat("/proc/self/task/" + id)
	return err == nil
}

// resolveFDPath is path with its symlinks resolved up to the descriptor it names: each directory
// through filepath.EvalSymlinks (/dev/fd to /proc/<pid>/fd), a link it ends in followed until the
// path is one fdPath reads, whose own link (pipe:[…], a file's path) is never followed. A path
// that cannot be resolved is taken cleaned.
func resolveFDPath(path string) string {
	p := filepath.Clean(path)
	for range 40 { // the kernel's own bound on a chain of links
		dir, err := filepath.EvalSymlinks(filepath.Dir(p))
		if err != nil {
			return p
		}
		p = filepath.Join(dir, filepath.Base(p))
		if fdPath.MatchString(p) {
			return p
		}
		target, err := os.Readlink(p)
		if err != nil {
			return p
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		p = filepath.Clean(target)
	}
	return p
}

// lockTableReads is how many times lockHeld reads the kernel's lock table before it asks the
// processes' descriptors (each read can skip a held entry while other locks change): a holder
// whose descriptors this process may not read is found by the table alone.
const lockTableReads = 3
