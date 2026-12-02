package testutil

import (
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
)

// ISO is an ISO 9660 image (Rock Ridge and Joliet names) holding files, by absolute path (their
// directories made): an installer ISO as auroraboot makes it, as far as a reader of its files'
// extents sees one. go-diskfs shortens an ISO 9660 identifier to 8.3 (CONFIG.YAM;1), where
// xorriso keeps it whole: the Rock Ridge name is the file's.
func ISO(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "image.iso")
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	staging := filepath.Join(dir, "files")
	if err := os.Mkdir(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	fs, err := iso9660.Create(file.New(f, false), 0, 0, 2048, staging)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if d := path.Dir(name); d != "/" {
			if err := fs.Mkdir(d); err != nil {
				t.Fatal(err)
			}
		}
		w, err := fs.OpenFile(name, os.O_CREATE|os.O_RDWR)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(files[name]); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := fs.Finalize(iso9660.FinalizeOptions{RockRidge: true, Joliet: true, VolumeIdentifier: "COS_LIVE"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
