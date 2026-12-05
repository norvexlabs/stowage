package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/tofupkg"
)

func moduleDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for p, data := range map[string]string{
		"main.tf":               "variable \"x\" {}\n",
		"modules/truenas/vm.tf": "module \"core\" { source = \"../..\" }\n",
		"README.md":             "# vm\n",
		"terraform.tfvars":      "secret = 1\n", // never packaged
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../../main.tf", filepath.Join(dir, "modules/truenas/main.tf")); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A plain directory is pushed as the module package ship vendors: read back by its digest, it
// holds the directory's files as Files reads them, the link copied, the variable values left out.
func TestOpenTofuPushPushesAModulePackage(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	dir := moduleDir(t)
	repo := e.prefix + "/terraform-vm"
	out, stderr, code := e.run(t, "opentofu", "push", dir, repo+":0.1.0", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var got struct {
		Reference string `json:"reference"`
		Tag       string `json:"tag"`
		Pushed    bool   `json:"pushed"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	// Exactly these keys: a publisher's output, no machine-interface `format`.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &keys); err != nil || len(keys) != 3 || keys["reference"] == nil || keys["tag"] == nil || keys["pushed"] == nil {
		t.Errorf("keys %v %v", keys, err)
	}
	if got.Tag != repo+":0.1.0" || !got.Pushed || !tofupkg.ModuleRef.MatchString(got.Reference) || !strings.HasPrefix(got.Reference, repo+"@sha256:") {
		t.Fatalf("got %+v", got)
	}
	d, err := e.c.Digest(repo, strings.TrimPrefix(got.Reference, repo+"@"))
	if err != nil {
		t.Fatal(err)
	}
	zip, err := e.c.GetPackage(context.Background(), d, tofupkg.ArtifactType, tofupkg.LayerMediaType, tofupkg.MaxSize)
	if err != nil || zip == nil {
		t.Fatalf("package: %v", err)
	}
	files, err := tofupkg.Unpack(zip)
	if err != nil {
		t.Fatal(err)
	}
	want, err := tofupkg.Files(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.EqualFunc(files, want, func(a, b tofupkg.File) bool {
		return a.Path == b.Path && a.Mode == b.Mode && string(a.Data) == string(b.Data)
	}) {
		t.Errorf("files %v, want %v", paths(files), paths(want))
	}
	if !slices.Contains(paths(files), "modules/truenas/main.tf") || slices.Contains(paths(files), "terraform.tfvars") {
		t.Errorf("files %v", paths(files))
	}
	// Its one layer is titled, so oras pull writes it as <repository's last element>.zip.
	desc, err := e.c.Get(context.Background(), d)
	if err != nil || desc == nil {
		t.Fatalf("manifest: %v", err)
	}
	var m struct {
		Layers []struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"layers"`
	}
	if err := json.Unmarshal(desc.Manifest, &m); err != nil || len(m.Layers) != 1 || m.Layers[0].Annotations["org.opencontainers.image.title"] != "terraform-vm.zip" {
		t.Errorf("layers %+v %v", m.Layers, err)
	}

	// Pushed again unchanged: the tag already holds it, nothing is written.
	out, stderr, code = e.run(t, "opentofu", "push", dir, repo+":0.1.0")
	if code != 0 || strings.TrimSpace(out) != got.Reference || !strings.Contains(stderr, "already held by the tag") {
		t.Fatalf("again: exit %d %q %q", code, out, stderr)
	}
	// Changed: the tag never moves.
	writeFile(t, filepath.Join(dir, "main.tf"), "variable \"y\" {}\n")
	_, stderr, code = e.run(t, "opentofu", "push", dir, repo+":0.1.0")
	if code == 0 || !strings.Contains(stderr, ":0.1.0 holds another package ("+strings.TrimPrefix(got.Reference, repo+"@")+"), and a pushed tag never moves: push this one under a new tag") {
		t.Fatalf("moved: exit %d %q", code, stderr)
	}
	if out, stderr, code = e.run(t, "opentofu", "push", dir, repo+":0.1.1"); code != 0 || strings.TrimSpace(out) == got.Reference {
		t.Fatalf("new tag: exit %d %q %q", code, out, stderr)
	}
}

func TestOpenTofuPushRefuses(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	dir := moduleDir(t)
	noTF := t.TempDir()
	writeFile(t, filepath.Join(noTF, "README.md"), "x")
	badLink := moduleDir(t)
	if err := os.Symlink("/etc/passwd", filepath.Join(badLink, "passwd.tf")); err != nil {
		t.Fatal(err)
	}
	repo := e.prefix + "/terraform-vm"
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no tag", []string{dir, repo}, `want <host>/<repository>:<tag>`},
		{"port only", []string{dir, strings.Replace(repo, "/acme", ":5000/acme", 1)}, `want <host>/<repository>:<tag>`},
		{"by digest", []string{dir, repo + "@sha256:" + strings.Repeat("a", 64)}, `want <host>/<repository>:<tag>`},
		{"bad tag", []string{dir, repo + ":a b"}, `tag can only contain`},
		{"no tf", []string{noTF, repo + ":1"}, "no .tf or .tofu file; a module package holds OpenTofu modules"},
		{"missing", []string{filepath.Join(dir, "nope"), repo + ":1"}, "lstat: no such file or directory"},
		{"bad link", []string{badLink, repo + ":1"}, "passwd.tf: a symbolic link to an absolute path"},
		{"test flag", []string{dir, repo + ":1", "--test-key", "k"}, "--test-key: opentofu push reads no project; remove it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, code := e.run(t, append([]string{"opentofu", "push"}, tc.args...)...)
			if code == 0 || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit %d: %q, want %q", code, stderr, tc.want)
			}
		})
	}
	r, err := e.c.Repo(repo)
	if err != nil {
		t.Fatal(err)
	}
	if tags, err := e.c.Tags(context.Background(), r); err == nil && len(tags) > 0 {
		t.Errorf("pushed despite refusals: %v", tags)
	}
}

func writeFile(t *testing.T, p, data string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func paths(files []tofupkg.File) []string {
	var ps []string
	for _, f := range files {
		ps = append(ps, f.Path)
	}
	return ps
}
