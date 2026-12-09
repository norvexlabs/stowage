package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/install"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/testutil"
	"github.com/norvexlabs/stowage/internal/tofupkg"
)

// pushPackage pushes files as notes' OpenTofu package, by digest: its digest.
func (e *resolveEnv) pushPackage(t *testing.T, files []tofupkg.File) string {
	t.Helper()
	zip, err := tofupkg.Build(files)
	if err != nil {
		t.Fatal(err)
	}
	return e.pushManifest(t, registry.Manifest{
		ArtifactType: tofupkg.ArtifactType,
		Config:       registry.Blob{MediaType: tofupkg.ConfigMediaType, Data: []byte("{}")},
		Layers:       []registry.Blob{{MediaType: tofupkg.LayerMediaType, Data: zip}},
	})
}

func (e *resolveEnv) pushManifest(t *testing.T, m registry.Manifest) string {
	t.Helper()
	repo, err := e.c.Repo(e.prefix + "/notes-opentofu")
	if err != nil {
		t.Fatal(err)
	}
	h, err := e.c.PutManifest(context.Background(), repo, m, nil)
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func (e *resolveEnv) fetch(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	return e.run(t, append([]string{"fetch", e.prefix + "/notes-installer"}, args...)...)
}

var rootFiles = []tofupkg.File{
	{Path: "docker/main.tf", Mode: 0o644, Data: []byte("output \"x\" { value = 1 }\n")},
	{Path: "modules/vm/run.sh", Mode: 0o755, Data: []byte("#!/bin/sh\n")},
}

// A release's package is unpacked by the digest its signed manifest names, as one JSON object.
func TestFetchUnpacksTheOpenTofuPackage(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	d := e.pushPackage(t, rootFiles)
	e.publish(t, "2.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = d }, e.signer)
	dir := filepath.Join(t.TempDir(), "roots")
	out, stderr, code := e.fetch(t, "2.0.0", "opentofu", dir, "--key", keyFile(t, e.signer), "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := map[string]any{"format": float64(install.MachineFormat), "name": "notes", "release": map[string]any{"version": "2.0.0", "revision": float64(1)},
		"channel": "stable", "opentofu": e.prefix + "/notes-opentofu@" + d, "dir": dir, "signed_by": keyID(t, e.signer.PEM), "yanked": false}
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("got  %s\nwant %s", g, w)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "docker/main.tf")); err != nil || string(b) != "output \"x\" { value = 1 }\n" {
		t.Errorf("root: %q %v", b, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "modules/vm/run.sh")); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("executable: %v %v", fi, err)
	}
	// resolve names it too; the text output of fetch says where it went.
	out, stderr, code = e.resolve(t, "2.0.0", "--key", keyFile(t, e.signer))
	if code != 0 || !strings.Contains(out, "opentofu   "+e.prefix+"/notes-opentofu@"+d+"\n") {
		t.Errorf("resolve: exit %d: %s%s", code, out, stderr)
	}
	// latest takes the version the channel's pointer names, not a later one published.
	e.point(t, "stable", e.publish(t, "2.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = d }, e.signer), e.signer)
	e.publish(t, "3.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = d }, e.signer)
	if out, stderr, code := e.fetch(t, "latest", "opentofu", filepath.Join(t.TempDir(), "latest"), "--channel", "stable", "--key", keyFile(t, e.signer)); code != 0 || !strings.HasPrefix(out, "notes 2.0.0 (revision 1), channel stable\n") {
		t.Errorf("latest: exit %d: %s%s", code, out, stderr)
	}
	again := filepath.Join(t.TempDir(), "again")
	out, stderr, code = e.fetch(t, "2.0.0", "opentofu", again, "--key", keyFile(t, e.signer))
	if code != 0 || !strings.Contains(out, "unpacked   "+again+"\n") || !strings.Contains(out, "signed by  "+keyID(t, e.signer.PEM)) {
		t.Errorf("text: exit %d: %s%s", code, out, stderr)
	}
}

// Each refusal exits 3 and leaves the directory as it was; a package that is not there, or not
// one, is a failure (exit 1).
func TestFetchRefusalsAndFailures(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	good := e.pushPackage(t, rootFiles)
	other := e.pushManifest(t, registry.Manifest{Config: registry.Blob{MediaType: tofupkg.ConfigMediaType, Data: []byte("{}")},
		Layers: []registry.Blob{{MediaType: tofupkg.LayerMediaType, Data: []byte("PK")}}})
	e.publish(t, "2.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = good }, e.signer)
	e.publish(t, "3.0.0", 1, "stable", nil, e.signer)
	e.publish(t, "4.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = "sha256:" + strings.Repeat("0", 64) }, e.signer)
	e.publish(t, "5.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = other }, e.signer)
	// Another key's release naming a package that is not there: refused for its signature, before
	// anything it names is read.
	e.publish(t, "6.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = "sha256:" + strings.Repeat("1", 64) }, testutil.NewKeySigner(t))
	key := keyFile(t, e.signer)
	full := t.TempDir()
	if err := os.WriteFile(filepath.Join(full, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, version, dir string
		code               int
		want               string
	}{
		{"no package", "3.0.0", "", 3, "notes 3.0.0 (revision 1, 3.0.0-stable-1) was published without an OpenTofu package"},
		{"exists", "2.0.0", full, 3, full + " exists\nstowage: to go on: name a directory that does not exist yet"},
		{"another key", "6.0.0", "", 3, "is not signed by a key given (--key)"},
		{"no parent", "2.0.0", filepath.Join(t.TempDir(), "build", "roots"), 3, "does not exist\nstowage: to go on: create "},
		{"not there", "4.0.0", "", 1, "its OpenTofu package"},
		{"not a package", "5.0.0", "", 1, "is not a " + tofupkg.ArtifactType + " artifact"},
	} {
		dir := c.dir
		if dir == "" {
			dir = filepath.Join(t.TempDir(), "roots")
		}
		out, stderr, code := e.fetch(t, c.version, "opentofu", dir, "--key", key, "--json")
		if code != c.code || out != "" || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d: %s%s", c.name, code, out, stderr)
		}
		if c.dir == "" {
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("%s: %s made: %v", c.name, dir, err)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(full, "keep")); err != nil || string(b) != "x" {
		t.Errorf("the full directory changed: %q %v", b, err)
	}
	if _, stderr, code := e.fetch(t, "2.0.0", "chart", t.TempDir(), "--key", key); code != 1 || !strings.Contains(stderr, `"chart": fetch fetches opentofu`) {
		t.Errorf("chart: exit %d: %s", code, stderr)
	}
}

// A directory made at DIR while the package is read is never written into: the run is refused
// as if it had been there (exit 3), the directory left as it was.
func TestFetchRefusesADirectoryMadeMeanwhile(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	d := e.pushPackage(t, rootFiles)
	e.publish(t, "2.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.OpenTofu = d }, e.signer)
	dir := filepath.Join(t.TempDir(), "roots")
	made := func(path string) {
		if strings.Contains(path, "/notes-opentofu/") {
			_ = os.Mkdir(dir, 0o700)
		}
	}
	e.onBlob.Store(&made)
	out, stderr, code := e.fetch(t, "2.0.0", "opentofu", dir, "--key", keyFile(t, e.signer), "--json")
	if code != 3 || out != "" || !strings.Contains(stderr, dir+" exists\nstowage: to go on: name a directory that does not exist yet") {
		t.Errorf("exit %d: %s%s", code, out, stderr)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("the directory made meanwhile: %d entries, %v", len(entries), err)
	}
}
