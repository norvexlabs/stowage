package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// testSeedRoom is the room for the seed of the installer ISOs these tests make.
const testSeedRoom = 256 << 10

// installerISOOf is an installer ISO as auroraboot makes it, as far as writeISOSeed reads one: its
// /config.yaml config, beside a kernel under /boot.
func installerISOOf(t *testing.T, config []byte) []byte {
	t.Helper()
	return testutil.ISO(t, map[string][]byte{"/config.yaml": config, "/boot/kernel": bytes.Repeat([]byte("k"), 5000)})
}

// testInstallerISO is an installer ISO as Stowage publishes it: its /config.yaml the ISO's config
// padded to testSeedRoom.
func testInstallerISO(t *testing.T) []byte {
	t.Helper()
	return installerISOOf(t, kairos.PadSeed([]byte("#cloud-config\ninstall:\n  partitions:\n    state:\n      size: 10500\n"), testSeedRoom))
}

// isoFile reads the file name of the ISO image at path.
func isoFile(t *testing.T, path, name string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	fs, err := iso9660.Read(file.New(f, true), st.Size(), 0, 2048)
	if err != nil {
		t.Fatal(err)
	}
	r, err := fs.OpenFile(name, os.O_RDONLY)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The seed is written over the ISO's /config.yaml, padded to its size, every other byte kept;
// the file is the same by its Joliet name.
func TestWriteISOSeed(t *testing.T) {
	t.Parallel()
	iso := testInstallerISO(t)
	path := filepath.Join(t.TempDir(), "i.iso")
	if err := os.WriteFile(path, iso, 0o600); err != nil {
		t.Fatal(err)
	}
	seed := []byte("#cloud-config\nhostname: notes-1\n")
	if err := writeISOSeed(path, seed, testSeedRoom); err != nil {
		t.Fatal(err)
	}
	got := isoFile(t, path, "/config.yaml")
	if want := kairos.PadSeed(seed, testSeedRoom); !bytes.Equal(got, want) {
		t.Fatalf("/config.yaml begins %q, %d bytes; want the seed padded to %d", got[:min(len(got), 60)], len(got), testSeedRoom)
	}
	if string(isoFile(t, path, "/boot/kernel")) != strings.Repeat("k", 5000) {
		t.Error("/boot/kernel changed")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	off, err := kairos.ISOConfigExtent(bytes.NewReader(iso), int64(len(iso)), testSeedRoom)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(iso) || !bytes.Equal(after[:off], iso[:off]) || !bytes.Equal(after[off+testSeedRoom:], iso[off+testSeedRoom:]) {
		t.Error("bytes outside /config.yaml changed")
	}
	// The Joliet tree names the same extent: what the extent holds is what both read.
	if _, err := kairos.ISOConfigExtent(bytes.NewReader(after), int64(len(after)), testSeedRoom); err != nil {
		t.Error(err)
	}
}

// An ISO that is not the one Stowage publishes, or a seed it cannot hold, is refused, the file
// left as it was (the reader's own refusals are kairos's tests).
func TestWriteISOSeedRefuses(t *testing.T) {
	t.Parallel()
	iso := testInstallerISO(t)
	seed := []byte("#cloud-config\n")
	for _, c := range []struct {
		name string
		iso  []byte
		seed []byte
		room int
		want string
	}{
		{"room", iso, seed, testSeedRoom + 1, "its /config.yaml is 262144 bytes, its disk records 262145"},
		{"too big", iso, bytes.Repeat([]byte("#"), testSeedRoom), testSeedRoom, "the cloud-config needs 262145 bytes, and the installer ISO holds 262144"},
		{"not a cloud-config", installerISOOf(t, bytes.Repeat([]byte("x"), testSeedRoom)), seed, testSeedRoom, "is not a cloud-config"},
		{"not ISO", make([]byte, 40*2048), seed, testSeedRoom, "not an ISO 9660 image"},
	} {
		path := filepath.Join(t.TempDir(), "i.iso")
		if err := os.WriteFile(path, c.iso, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeISOSeed(path, c.seed, c.room); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(after, c.iso) {
			t.Errorf("%s: the file changed", c.name)
		}
	}
}

// vm seed --disk-dir on metal writes the machine's installer, the ISO with user_data as its
// /config.yaml, 0600 (it holds the one-time host key), and disk_file is that file, its sha256 the
// written bytes'; the release's ISO is not kept.
func TestVMSeedOnMetalWritesTheMachinesInstaller(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "iso")
	dir := t.TempDir()
	in := v.installer(func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	})
	s, err := in.SeedVM(context.Background(), &VMCreate{Platform: "metal", Hostname: "notes-1", User: "ops", SSHKey: v.key, Device: "/dev/sda"}, SeedOptions{DiskDir: dir})
	if err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	f := s.DiskFile
	if f == nil || f.Path != filepath.Join(dir, "notes-1-installer.iso") || f.Format != "iso" {
		t.Fatalf("%+v", f)
	}
	data, err := os.ReadFile(f.Path)
	sum := sha256.Sum256(data)
	if err != nil || f.SHA256 != hex.EncodeToString(sum[:]) || len(data) != len(v.disks["iso"]) {
		t.Errorf("%v: sha256 %s, %d bytes", err, f.SHA256, len(data))
	}
	if fi, err := os.Stat(f.Path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode: %v %v", fi, err)
	}
	if got := isoFile(t, f.Path, "/config.yaml"); !bytes.Equal(got, kairos.PadSeed([]byte(s.UserData), testSeedRoom)) || !strings.Contains(s.UserData, "BEGIN OPENSSH PRIVATE KEY") {
		t.Errorf("/config.yaml is not user_data padded: %q", got[:120])
	}
	if left, _ := os.ReadDir(dir); len(left) != 1 {
		t.Errorf("%s holds %v, want the installer alone", dir, left)
	}
	// Again: the file is replaced whole, by the same release's ISO with the new seed.
	s2, err := in.SeedVM(context.Background(), &VMCreate{Platform: "metal", Hostname: "notes-1", User: "ops", SSHKey: v.key, Device: "/dev/sda"}, SeedOptions{DiskDir: dir})
	if err != nil || s2.DiskFile.SHA256 == f.SHA256 || !bytes.Equal(isoFile(t, f.Path, "/config.yaml"), kairos.PadSeed([]byte(s2.UserData), testSeedRoom)) {
		t.Errorf("a second seed: %v", err)
	}
}

// An ISO disk published with no room for the seed (an earlier Stowage's) is refused before any
// download, naming the fix; so is a cloud-config past the room it records.
func TestVMCreateOnMetalRefusesAnISOWithoutRoom(t *testing.T) {
	t.Parallel()
	set := func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	}
	for _, c := range []struct{ room, want string }{
		{"", "records no room for a machine's seed (dev.stowage.disk.seed-bytes): published by an earlier Stowage, the publisher ships a new revision with its disks"},
		{"4095", "records dev.stowage.disk.seed-bytes \"4095\", not a size in bytes (4096 to 2097151): not as Stowage publishes it"},
		{"2097152", "records dev.stowage.disk.seed-bytes \"2097152\", not a size in bytes"},
		{"x", "records dev.stowage.disk.seed-bytes \"x\", not a size in bytes"},
		{"4096", "and the installer ISO holds 4096: give fewer --add-host entries or a smaller --registry-ca bundle"},
	} {
		v := newVMCreate(t, "iso")
		var hosts []string
		if c.room == "4096" { // a seed past it: the ISO holds 4 KiB, the seed names 64 hosts of long names
			v.disks["iso"] = installerISOOf(t, kairos.PadSeed([]byte("#cloud-config\n"), 4096))
			for i := range 64 {
				hosts = append(hosts, fmt.Sprintf("host-%02d.%s.example.org=10.0.0.%d", i, strings.Repeat("a", 40), i+1))
			}
		}
		repoISO(t, v, c.room)
		err := v.create(VMCreate{Platform: "metal", Hostname: "notes-1", User: "ops", Device: "/dev/sda", Hosts: hosts}, set)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("room %q: %v, want %q", c.room, err, c.want)
		}
		if left, _ := os.ReadDir(v.out); len(left) != 0 || strings.Contains(v.log.String(), "fetching") {
			t.Errorf("room %q: refused past the download: %s holds %v\n%s", c.room, v.out, left, v.log)
		}
	}
	// The machine's installer is never replaced: it may be on a stick already.
	v := newVMCreate(t, "iso")
	if err := os.MkdirAll(v.out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v.out, "notes-1-installer.iso"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := v.create(VMCreate{Platform: "metal", Hostname: "notes-1", User: "ops", Device: "/dev/sda"}, set); err == nil || !strings.Contains(err.Error(), "notes-1-installer.iso exists") {
		t.Errorf("%v", err)
	}
}

// repoISO pushes v's iso disk again with room as its DiskSeedAnnotation (empty: none), the
// release's disk set naming it.
func repoISO(t *testing.T, v *vmCreate, room string) {
	t.Helper()
	c := registry.New(nil)
	repo, err := c.Repo(v.prefix + "/notes-disk")
	if err != nil {
		t.Fatal(err)
	}
	ann := map[string]string{release.DiskOSAnnotation: "23000", release.DiskStateAnnotation: "10500"}
	if room != "" {
		ann[release.DiskSeedAnnotation] = room
	}
	b := registry.Blob{MediaType: release.DiskMediaType("iso"), Data: v.disks["iso"], Annotations: map[string]string{registry.TitleAnnotation: "notes-1.0.0.iso"}}
	h, err := c.PutManifest(context.Background(), repo, registry.Manifest{ArtifactType: release.DiskArtifactType,
		Config: registry.Blob{MediaType: registry.EmptyMediaType, Data: []byte("{}")}, Layers: []registry.Blob{b}, Annotations: ann}, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.r.Manifest.Artifacts.Disks["iso"] = h.String()
}

// The ISO's room refuses a cloud-config past it, naming the file inputs it carries, else what else
// makes it large; both sides of the boundary (the newline PadSeed adds counted).
func TestISOSeedFits(t *testing.T) {
	t.Parallel()
	if err := isoSeedFits([]byte("a: 1"), 5, nil); err != nil {
		t.Errorf("at the room: %v", err)
	}
	err := isoSeedFits([]byte("a: 1"), 4, []string{"CA", "KEY"})
	if err == nil || !strings.Contains(err.Error(), "the cloud-config needs 5 bytes, and the installer ISO holds 4: give smaller files for CA, KEY;") {
		t.Errorf("past it, file inputs: %v", err)
	}
	if err := isoSeedFits([]byte("a: 1\n"), 4, nil); err == nil || !strings.Contains(err.Error(), "needs 5 bytes") || !strings.Contains(err.Error(), "--add-host") || strings.Contains(err.Error(), "files") {
		t.Errorf("past it, no file input: %v", err)
	}
}
