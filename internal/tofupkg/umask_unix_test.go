//go:build unix

package tofupkg

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestExtractModesWhateverTheUmask sets the process umask, so it never runs in parallel.
func TestExtractModesWhateverTheUmask(t *testing.T) {
	old := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(old) })
	z, err := Build([]File{{Path: "d/a", Mode: 0o644}, {Path: "d/run.sh", Mode: 0o755}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "pkg")
	if err := Extract(z, dir); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]os.FileMode{".": 0o755, "d": 0o755, "d/a": 0o644, "d/run.sh": 0o755} {
		st, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode().Perm(); got != want {
			t.Errorf("%s: mode %v, want %v", rel, got, want)
		}
	}
}

func TestFilesRefusesFIFO(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Files(dir, nil)
	wantErr(t, err, "pipe: not a regular file")
}
