package tofupkg

import (
	"archive/zip"
	"bytes"
	"errors"
	"hash/crc32"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// lockFile is a lock file as tofu writes it, every provider with a hash per platform.
const lockFile = `# This file is maintained automatically by "tofu init".
# Manual edits may be lost in future updates.

provider "registry.opentofu.org/hashicorp/aws" {
  version     = "5.80.0"
  constraints = "~> 5.0"
  hashes = [
    "h1:aaaa=",
    "h1:bbbb=",
    "h1:cccc=",
    "h1:dddd=",
    "zh:0123456789abcdef",
    "zh:fedcba9876543210",
  ]
}

provider "registry.opentofu.org/hashicorp/random" {
  version = "3.6.3"
  hashes = [
    "h1:1111=",
    "h1:2222=",
    "h1:3333=",
    "h1:4444=",
    "zh:aaaa"
  ]
}
`

// lockWith is a lock file naming one provider with the given hashes, one per line.
func lockWith(hashes ...string) string {
	var b strings.Builder
	b.WriteString("provider \"registry.opentofu.org/x/y\" {\n  version = \"1.0.0\"\n  hashes = [\n")
	for _, h := range hashes {
		b.WriteString("    \"" + h + "\",\n")
	}
	b.WriteString("  ]\n}\n")
	return b.String()
}

func write(t *testing.T, root, rel, content string, mode fs.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func paths(files []File) []string {
	var ps []string
	for _, f := range files {
		ps = append(ps, f.Path)
	}
	return ps
}

func wantErr(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), sub) {
		t.Fatalf("error %v, want one containing %q", err, sub)
	}
}

func TestFilesSkipsAndKeeps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	skipped := []string{
		"net/terraform.tfstate", "net/terraform.tfstate.backup", "net/.terraform.tfstate.lock.info",
		"net/x.tfvars", "net/x.auto.tfvars.json", "net/override.tf", "net/override.tf.json",
		"net/override.tofu", "net/override.tofu.json", "net/foo_override.tf", "net/foo_override.tf.json",
		"net/foo_override.tofu", "net/foo_override.tofu.json",
		"net/.terraform/providers/p", "modules/a/.terraform/modules/m.tf", ".git/HEAD", "net/.git/config",
		"net/s3.tfbackend", "net/crash.log", "net/crash.1712.log", "net/.terraformrc", "net/terraform.rc",
		"net/.tofurc", "net/tofu.rc", "net/.terraform.d/credentials.tfrc.json",
	}
	kept := []string{
		"net/main.tf", "net/tfvars.md", "net/override.tf.bak", "net/tfstate.md", "net/x.tfvars.example",
		"net/override_tf", "net/" + lockName, "README.md", "modules/a/main.tofu", "net/.terraform.md",
		"net/tfbackend.md", "net/crash.md", "net/terraformrc.md", "net/tofurc.md", "net/terraform.d.md",
	}
	for _, p := range append(slices.Clone(skipped), kept...) {
		write(t, dir, p, p, 0o644)
	}
	write(t, dir, "net/run.sh", "#!/bin/sh\n", 0o700)
	write(t, dir, "net/odd", "x", 0o610)
	files, err := Files(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(kept), "net/run.sh", "net/odd")
	slices.Sort(want)
	if got := paths(files); !slices.Equal(got, want) {
		t.Fatalf("paths %v, want %v", got, want)
	}
	for _, f := range files {
		wantMode := fs.FileMode(0o644)
		if f.Path == "net/run.sh" || f.Path == "net/odd" {
			wantMode = 0o755
		}
		if f.Mode != wantMode {
			t.Errorf("%s: mode %v, want %v", f.Path, f.Mode, wantMode)
		}
		if f.Path == "net/main.tf" && string(f.Data) != "net/main.tf" {
			t.Errorf("%s: data %q", f.Path, f.Data)
		}
	}
}

func TestFilesSortedByPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The walk visits a/ before a.txt; a path sort puts a.txt ('.') before a/b ('/').
	write(t, dir, "a/b", "", 0o644)
	write(t, dir, "a.txt", "", 0o644)
	files, err := Files(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(files); !slices.Equal(got, []string{"a.txt", "a/b"}) {
		t.Fatalf("paths %v", got)
	}
}

// A relative link to a regular file the package holds is packaged as a copy of it, with its mode.
func TestFilesCopiesALinkToAPackagedFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, "net/main.tf", "main", 0o644)
	write(t, dir, "shared/instance.tf", "shared", 0o644)
	write(t, dir, "shared/run.sh", "#!/bin/sh", 0o755)
	link(t, dir, "net/instance.tf", "../shared/instance.tf")
	link(t, dir, "net/run.sh", "../shared/run.sh")
	link(t, dir, "net/same.tf", "main.tf")
	files, err := Files(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]File{}
	for _, f := range files {
		got[f.Path] = f
	}
	for p, want := range map[string]File{
		"net/instance.tf": {Mode: 0o644, Data: []byte("shared")},
		"net/run.sh":      {Mode: 0o755, Data: []byte("#!/bin/sh")},
		"net/same.tf":     {Mode: 0o644, Data: []byte("main")},
	} {
		if f, ok := got[p]; !ok || f.Mode != want.Mode || string(f.Data) != string(want.Data) {
			t.Errorf("%s: %+v, want mode %v data %q", p, f, want.Mode, want.Data)
		}
	}
	if !slices.IsSortedFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) }) {
		t.Errorf("not sorted: %v", paths(files))
	}
}

func TestFilesRefusesALinkToAnythingButAPackagedFile(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, target, want string
		setup              func(t *testing.T, dir string)
	}{
		{"absolute", "", "net/l.tf: a symbolic link to an absolute path", nil},
		{"outside", "../../x.tf", "net/l.tf: a symbolic link to a target outside the package's directory", nil},
		{"outside naming the host", "", "net/l.tf: a symbolic link to a target outside the package's directory", nil},
		{"dot", "./main.tf", `to "./main.tf", which is not written clean`, nil},
		{"trailing slash", "main.tf/", `to "main.tf/", which is not written clean`, nil},
		{"trailing dot", "main.tf/.", `to "main.tf/.", which is not written clean`, nil},
		{"directory", "../shared", `to "../shared", which is not a regular file the package holds`, nil},
		{"missing", "gone.tf", `to "gone.tf", which is not`, nil},
		{"skipped file", "../shared/x.tfvars", `to "../shared/x.tfvars", which is not`, nil},
		{"skipped dir", "../.terraform/x.tf", `to "../.terraform/x.tf", which is not`, nil},
		{"working copy", "../modules/vm/main.tf", `to "../modules/vm/main.tf", which is not`, nil},
		{"chain", "other.tf", `to "other.tf", which is not a regular file`,
			func(t *testing.T, dir string) { link(t, dir, "net/other.tf", "main.tf") }},
		{"down a linked dir", "../ln/a.tf", `to "../ln/a.tf", which is not a regular file`,
			func(t *testing.T, dir string) { link(t, dir, "ln", "shared/a.tf") }},
		{"climbs after a file", "main.tf/../main.tf", `to "main.tf/../main.tf", which is not written clean`, nil},
		{"climbs after a missing dir", "gone/../main.tf", `to "gone/../main.tf", which is not written clean`, nil},
		{"climbs out of a working copy", "../modules/vm/../../net/main.tf", `which is not written clean`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			write(t, dir, "net/main.tf", "x", 0o644)
			write(t, dir, "shared/a.tf", "x", 0o644)
			write(t, dir, "shared/x.tfvars", "secret", 0o644)
			write(t, dir, ".terraform/x.tf", "x", 0o644)
			write(t, dir, "modules/vm/main.tf", "x", 0o644)
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			target := tc.target
			switch tc.name {
			case "absolute":
				target = filepath.Join(dir, "net", "main.tf")
			case "outside naming the host":
				target = strings.Repeat("../", strings.Count(dir, "/")+1) + strings.TrimPrefix(dir, "/") + "/net/main.tf"
			}
			link(t, dir, "net/l.tf", target)
			_, err := readFiles(dir, []string{"vm"}, defaultLimits)
			wantErr(t, err, tc.want)
			if err != nil && strings.Contains(err.Error(), dir) {
				t.Errorf("names the host path: %v", err)
			}
		})
	}
	// A link to something else, never followed: a directory outside.
	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	_, err := Files(dir, nil)
	wantErr(t, err, "linked: a symbolic link to an absolute path")
}

// A copy counts against the limits: one file more, its bytes again.
func TestFilesLinkCopiesCountAgainstTheLimits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, "b", "12345", 0o644)
	link(t, dir, "a", "b") // walked first: counted before the file it copies
	if _, err := readFiles(dir, nil, limits{files: 2, size: 10}); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
	_, err := readFiles(dir, nil, limits{files: 1, size: 10})
	wantErr(t, err, "more than 1 files")
	_, err = readFiles(dir, nil, limits{files: 2, size: 9})
	wantErr(t, err, "more than 9 bytes in all")
}

func link(t *testing.T, dir, rel, target string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
		t.Fatal(err)
	}
}

func TestFilesRefusesSymlinkedRootAndMissing(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	link := filepath.Join(parent, "pkg")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	_, err := Files(link, nil)
	wantErr(t, err, "not a directory")
	if _, err := Files(filepath.Join(parent, "missing"), nil); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing dir: %v", err)
	}
}

func TestFilesLimits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, "a", "12345", 0o644)
	write(t, dir, "b", "12345", 0o644)
	write(t, dir, "c.tfvars", strings.Repeat("x", 100), 0o644) // skipped: never counted
	if _, err := readFiles(dir, nil, limits{files: 2, size: 10}); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
	_, err := readFiles(dir, nil, limits{files: 1, size: 10})
	wantErr(t, err, "more than 1 files")
	_, err = readFiles(dir, nil, limits{files: 2, size: 9})
	wantErr(t, err, "more than 9 bytes in all")
}

func TestLockHashes(t *testing.T) {
	t.Parallel()
	got, err := LockHashes([]byte(lockFile))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"registry.opentofu.org/hashicorp/aws": 4, "registry.opentofu.org/hashicorp/random": 4}
	if len(got) != len(want) || got["registry.opentofu.org/hashicorp/aws"] != 4 || got["registry.opentofu.org/hashicorp/random"] != 4 {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestLockHashesForms(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, lock string
		want       int
	}{
		{"one line", "provider \"a/b\" {\n  hashes = [\"h1:a=\", \"h1:b=\", \"zh:c\"]\n}\n", 2},
		{"one line trailing comma", "provider \"a/b\" {\n  hashes = [ \"h1:a=\", ]\n}\n", 1},
		{"one line empty", "provider \"a/b\" {\n  hashes = []\n}\n", 0},
		{"duplicate counted once", lockWith("h1:a=", "h1:a=", "h1:b="), 2},
		{"zh not counted", lockWith("zh:a", "zh:b", "zh:c", "zh:d"), 0},
		{"no hashes", "provider \"a/b\" {\n  version = \"1\"\n}\n", 0},
		{"comments and CRLF", "// c\r\n# c\r\nprovider \"a/b\" {\r\n  # c\r\n  hashes = [\r\n    // c\r\n    \"h1:a=\"\r\n  ]\r\n}\r\n", 1},
	} {
		got, err := LockHashes([]byte(tc.lock))
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if n, ok := got["a/b"]; !ok && tc.name != "duplicate counted once" && tc.name != "zh not counted" {
			t.Errorf("%s: no a/b in %v", tc.name, got)
		} else if ok && n != tc.want {
			t.Errorf("%s: %d hashes, want %d", tc.name, n, tc.want)
		}
		if n, ok := got["registry.opentofu.org/x/y"]; ok && n != tc.want {
			t.Errorf("%s: %d hashes, want %d", tc.name, n, tc.want)
		}
	}
}

func TestLockHashesRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, lock, want string }{
		{"stray top line", "terraform {\n}\n", "line 1:"},
		{"unclosed provider", "\nprovider \"a/b\" {\n  version = \"1\"\n", "line 2: provider a/b is not closed"},
		{"unclosed hashes", "provider \"a/b\" {\n  hashes = [\n    \"h1:a=\"\n", "line 1: provider a/b is not closed"},
		{"duplicate provider", "provider \"a/b\" {\n}\nprovider \"a/b\" {\n}\n", "line 3: duplicate provider a/b"},
		{"duplicate hashes", "provider \"a/b\" {\n  hashes = []\n  hashes = []\n}\n", "line 3: duplicate hashes"},
		{"bad attribute", "provider \"a/b\" {\n  version = 1\n}\n", "line 2:"},
		{"bad hash line", "provider \"a/b\" {\n  hashes = [\n    h1:a=\n  ]\n}\n", "line 3:"},
		{"inline comment", "provider \"a/b\" {\n  hashes = [\n    \"h1:a=\", # c\n  ]\n}\n", "line 3:"},
		{"bad one-line list", "provider \"a/b\" {\n  hashes = [\"h1:a=\" \"h1:b=\"]\n}\n", "line 2:"},
		{"escape", "provider \"a/b\" {\n  hashes = [\n    \"h1:\\\"=\",\n  ]\n}\n", "line 3:"},
		{"block comment", "/* c */\n", "line 1:"},
	} {
		_, err := LockHashes([]byte(tc.lock))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.want)
		}
	}
}

func FuzzLockHashes(f *testing.F) {
	f.Add([]byte(lockFile))
	f.Add([]byte(lockWith("h1:a=")))
	f.Add([]byte("provider \"a/b\" {\n  hashes = [\"h1:a=\", \"h1:b=\",]\n}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		counts, err := LockHashes(data)
		if err != nil {
			return
		}
		for addr, n := range counts {
			if n < 0 {
				t.Fatalf("%s: %d hashes", addr, n)
			}
		}
	})
}

// tree is a clean package: two roots, a child module, files at the package root.
func tree() []File {
	return []File{
		{Path: "README.md", Mode: 0o644, Data: []byte("readme")},
		{Path: "stowage.yaml", Mode: 0o644, Data: []byte("x: 1")},
		{Path: "net/main.tf", Mode: 0o644, Data: []byte("")},
		{Path: "net/" + lockName, Mode: 0o644, Data: []byte(lockFile)},
		{Path: "vm/main.tofu", Mode: 0o644, Data: []byte("")},
		{Path: "vm/sub/x.txt", Mode: 0o644, Data: []byte("")},
		{Path: "vm/" + lockName, Mode: 0o644, Data: []byte(lockWith("h1:a=", "h1:b=", "h1:c=", "h1:d="))},
		{Path: "modules/disk/main.tf", Mode: 0o644, Data: []byte("")},
	}
}

func without(files []File, p string) []File {
	return slices.DeleteFunc(slices.Clone(files), func(f File) bool { return f.Path == p })
}

func with(files []File, p, data string) []File {
	out := without(files, p)
	return append(out, File{Path: p, Mode: 0o644, Data: []byte(data)})
}

func errStrings(errs []error) []string {
	var s []string
	for _, e := range errs {
		s = append(s, e.Error())
	}
	return s
}

func TestCheckRootsClean(t *testing.T) {
	t.Parallel()
	if errs := CheckRoots("pkg", tree(), nil); len(errs) != 0 {
		t.Fatalf("clean package: %v", errs)
	}
}

func TestCheckRootsErrors(t *testing.T) {
	t.Parallel()
	fix := "init -backend=false && tofu -chdir=pkg/vm providers lock -platform=darwin_amd64 -platform=darwin_arm64 -platform=linux_amd64 -platform=linux_arm64`"
	for _, tc := range []struct {
		name  string
		files []File
		want  []string
	}{
		{"no root", []File{{Path: "README.md"}, {Path: "modules/a/main.tf"}},
			[]string{"no root module: put each root in its own directory directly under the package"}},
		{"no lock", without(tree(), "vm/"+lockName),
			[]string{"vm: no .terraform.lock.hcl; run `tofu -chdir=pkg/vm " + fix + " (a root that uses no provider: an empty .terraform.lock.hcl)"}},
		{"no config", without(tree(), "vm/main.tofu"),
			[]string{"vm: no .tf or .tofu file directly in it; a directory directly under the package is a root module, a child module goes under modules/"}},
		{"config only deeper", with(without(tree(), "vm/main.tofu"), "vm/sub/main.tf", ""),
			[]string{"vm: no .tf or .tofu file directly in it"}},
		{"lock only deeper", with(without(tree(), "vm/"+lockName), "vm/sub/"+lockName, lockFile),
			[]string{"vm: no .terraform.lock.hcl"}},
		{"three hashes", with(tree(), "vm/"+lockName, lockWith("h1:a=", "h1:b=", "h1:c=")),
			[]string{"vm: provider registry.opentofu.org/x/y has 3 h1 hashes, fewer than one per platform (4); run `tofu -chdir=pkg/vm " + fix}},
		{"one hash", with(tree(), "vm/"+lockName, lockWith("h1:a=", "zh:b", "zh:c", "zh:d")),
			[]string{"vm: provider registry.opentofu.org/x/y has 1 h1 hash, fewer"}},
		{"duplicates count once", with(tree(), "vm/"+lockName, lockWith("h1:a=", "h1:a=", "h1:b=", "h1:c=")),
			[]string{"has 3 h1 hashes"}},
		{"bad lock", with(tree(), "vm/"+lockName, "garbage\n"),
			[]string{"vm/.terraform.lock.hcl: line 1: want a provider \"<address>\" { block; run `tofu -chdir=pkg/vm " + fix}},
		{"every problem, sorted", with(with(without(tree(), "vm/"+lockName), "zz/notes.md", ""), "net/"+lockName, lockWith("h1:a=")),
			[]string{"net: provider", "vm: no .terraform.lock.hcl", "zz: no .terraform.lock.hcl", "zz: no .tf or .tofu"}},
	} {
		got := errStrings(CheckRoots("pkg", tc.files, nil))
		if len(got) != len(tc.want) {
			t.Errorf("%s: errors %q, want %d", tc.name, got, len(tc.want))
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], tc.want[i]) {
				t.Errorf("%s: error %d %q, want %q", tc.name, i, got[i], tc.want[i])
			}
		}
	}
}

// The fix names the root from where the package's directory is named, quoted when a shell would
// split it.
func TestCheckRootsFixRunsFromTheProject(t *testing.T) {
	t.Parallel()
	for dir, want := range map[string]string{
		"deploy/opentofu": "`tofu -chdir=deploy/opentofu/vm init -backend=false && tofu -chdir=deploy/opentofu/vm providers lock ",
		"my roots":        "`tofu -chdir='my roots/vm' init -backend=false && tofu -chdir='my roots/vm' providers lock ",
		"it's":            "`tofu -chdir='it'\\''s/vm' init -backend=false && ",
	} {
		got := errStrings(CheckRoots(dir, without(tree(), "vm/"+lockName), nil))
		if len(got) != 1 || !strings.Contains(got[0], want) || strings.Contains(got[0], "vendored") {
			t.Errorf("%s: %q, want %q", dir, got, want)
		}
	}
	// With modules vendored, where a root calling one finds its working copy.
	got := errStrings(CheckRoots("deploy/opentofu", without(tree(), "vm/"+lockName), []string{"vm"}))
	if len(got) != 1 || !strings.Contains(got[0], "(a root calling a vendored module needs a working copy at deploy/opentofu/modules/<name> first: its package's zip unpacked there, `oras pull <opentofu.modules reference>` then `unzip <file> -d 'deploy/opentofu/modules/<name>'`") {
		t.Errorf("vendored: %q", got)
	}
	got = errStrings(CheckRoots("my roots", without(tree(), "vm/"+lockName), []string{"vm"}))
	if len(got) != 1 || !strings.Contains(got[0], "`unzip <file> -d 'my roots/modules/<name>'`") {
		t.Errorf("vendored, a path with a space: %q", got)
	}
}

func TestCheckRootsFourHashesAccepted(t *testing.T) {
	t.Parallel()
	files := with(tree(), "vm/"+lockName, lockWith("h1:a=", "h1:b=", "h1:c=", "h1:d=", "zh:e"))
	if errs := CheckRoots("pkg", files, nil); len(errs) != 0 {
		t.Fatalf("four hashes: %v", errs)
	}
}

func TestCheckRootsModulesNotARoot(t *testing.T) {
	t.Parallel()
	// modules/disk has no lock file: it is a child module, not a root.
	files := with(tree(), "modules/"+lockName, "garbage")
	if errs := CheckRoots("pkg", files, nil); len(errs) != 0 {
		t.Fatalf("modules/: %v", errs)
	}
}

func TestBuildDeterministicAndRoundTrips(t *testing.T) {
	t.Parallel()
	files := tree()
	files = append(files, File{Path: "vm/run.sh", Mode: 0o755, Data: bytes.Repeat([]byte("data "), 1000)})
	a, err := Build(files)
	if err != nil {
		t.Fatal(err)
	}
	rev := slices.Clone(files)
	slices.Reverse(rev)
	b, err := Build(rev)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("two builds of the same files differ")
	}
	got, err := Unpack(a)
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(files)
	sortFiles(want)
	if len(got) != len(want) {
		t.Fatalf("round trip: %v, want %v", paths(got), paths(want))
	}
	for i := range got {
		if got[i].Path != want[i].Path || got[i].Mode != want[i].Mode || !bytes.Equal(got[i].Data, want[i].Data) {
			t.Errorf("round trip %d: %s %v, want %s %v", i, got[i].Path, got[i].Mode, want[i].Path, want[i].Mode)
		}
	}
	zr, err := zip.NewReader(bytes.NewReader(a), int64(len(a)))
	if err != nil {
		t.Fatal(err)
	}
	for _, zf := range zr.File {
		if zf.Method != zip.Deflate || !zf.Modified.Equal(zipTime) || strings.HasSuffix(zf.Name, "/") {
			t.Errorf("%s: method %d, modified %v", zf.Name, zf.Method, zf.Modified)
		}
	}
}

func TestBuildRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		files []File
		want  string
	}{
		{"duplicate", []File{{Path: "a", Mode: 0o644}, {Path: "a", Mode: 0o644}}, "a: duplicate path"},
		{"file and dir", []File{{Path: "a", Mode: 0o644}, {Path: "a/b", Mode: 0o644}}, "a is both a file and a directory"},
		{"deep file and dir", []File{{Path: "x/a/b", Mode: 0o644}, {Path: "x/a/b/c/d", Mode: 0o644}}, "x/a/b is both"},
		{"dot dot", []File{{Path: "../a", Mode: 0o644}}, "\"..\" element"},
		{"mode", []File{{Path: "a", Mode: 0o600}}, "mode"},
		{"symlink mode", []File{{Path: "a", Mode: fs.ModeSymlink | 0o644}}, "mode"},
	} {
		_, err := Build(tc.files)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestBuildLimits(t *testing.T) {
	t.Parallel()
	files := []File{{Path: "a", Mode: 0o644, Data: []byte("12345")}, {Path: "b", Mode: 0o644, Data: []byte("12345")}}
	if _, err := build(files, limits{files: 2, size: 10}); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
	_, err := build(files, limits{files: 1, size: 10})
	wantErr(t, err, "more than 1")
	_, err = build(files, limits{files: 2, size: 9})
	wantErr(t, err, "over 9 bytes")
}

func TestCheckPath(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"a", "a/b.tf", ".terraform.lock.hcl", "a..b", "1:x", "a/C:x"} {
		if err := checkPath(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
	for _, p := range []string{"", "/abs", "../x", "a/../b", "a/..", "a\\b", "C:x", "c:", "c:/x", "./a", "a/./b", "a/", "a//b", "a\x00b", "."} {
		if err := checkPath(p); err == nil {
			t.Errorf("%q: accepted", p)
		}
	}
}

// rawZip writes entries with arbitrary names and headers.
func rawZip(t testing.TB, entries ...*zip.FileHeader) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, h := range entries {
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(h.Name, "/") {
			continue
		}
		if _, err := w.Write([]byte("content " + h.Name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func entry(name string, mode fs.FileMode) *zip.FileHeader {
	h := &zip.FileHeader{Name: name, Method: zip.Deflate}
	h.SetMode(mode)
	return h
}

func TestUnpackRefuses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		zip  []byte
		want string
	}{
		{"parent", rawZip(t, entry("../x", 0o644)), `entry "../x"`},
		{"absolute", rawZip(t, entry("/abs", 0o644)), `entry "/abs"`},
		{"inner parent", rawZip(t, entry("a/../b", 0o644)), `entry "a/../b"`},
		{"backslash", rawZip(t, entry("a\\b", 0o644)), `entry "a\\b"`},
		{"drive letter", rawZip(t, entry("C:x", 0o644)), `entry "C:x"`},
		{"empty", rawZip(t, entry("", 0o644)), `entry ""`},
		{"bad directory entry", rawZip(t, entry("../d/", fs.ModeDir|0o755)), `entry "../d/"`},
		{"symlink", rawZip(t, entry("link", fs.ModeSymlink|0o777)), "entry link: not a regular file"},
		{"directory mode on a file name", rawZip(t, entry("d", fs.ModeDir|0o755)), "entry d: not a regular file"},
		{"duplicate", rawZip(t, entry("a", 0o644), entry("a", 0o644)), "a: duplicate path"},
		{"file and dir", rawZip(t, entry("a/b", 0o644), entry("a/b/c", 0o644)), "a/b is both a file and a directory"},
		{"not a zip", []byte("not a zip"), "package zip:"},
	} {
		_, err := Unpack(tc.zip)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want %q", tc.name, err, tc.want)
		}
	}
}

func TestUnpackSkipsDirectoriesAndNormalizesModes(t *testing.T) {
	t.Parallel()
	z := rawZip(t, entry("d/", fs.ModeDir|0o755), entry("d/x", 0o600), entry("d/y", 0o700), entry("d/z", 0o701))
	files, err := Unpack(z)
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(files); !slices.Equal(got, []string{"d/x", "d/y", "d/z"}) {
		t.Fatalf("paths %v", got)
	}
	for i, want := range []fs.FileMode{0o644, 0o755, 0o755} {
		if files[i].Mode != want {
			t.Errorf("%s: mode %v, want %v", files[i].Path, files[i].Mode, want)
		}
	}
	if string(files[0].Data) != "content d/x" {
		t.Errorf("data %q", files[0].Data)
	}
}

func TestUnpackLimits(t *testing.T) {
	t.Parallel()
	z, err := Build([]File{{Path: "a", Mode: 0o644, Data: []byte("12345")}, {Path: "b", Mode: 0o644, Data: []byte("12345")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unpack(z, limits{files: 2, size: int64(len(z))}); err != nil {
		t.Fatalf("at the limits: %v", err)
	}
	_, err = unpack(z, limits{files: 1, size: int64(len(z))})
	wantErr(t, err, "entries, more than 1")
	_, err = unpack(z, limits{files: 2, size: int64(len(z)) - 1})
	wantErr(t, err, "bytes, more than")

	// Unpacked sizes over the cap, the zip itself under it.
	big, err := Build([]File{{Path: "a", Mode: 0o644, Data: make([]byte, 5000)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := unpack(big, limits{files: 10, size: 5000}); err != nil {
		t.Fatalf("at the size: %v", err)
	}
	_, err = unpack(big, limits{files: 10, size: 4999})
	wantErr(t, err, "entry a: package over 4999 bytes unpacked")
}

func TestUnpackDeclaredSizeLie(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("x"), 1000)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "a", Method: zip.Store, CRC32: crc32.ChecksumIEEE(data),
		CompressedSize64: uint64(len(data)), UncompressedSize64: 1}
	h.SetMode(0o644)
	w, err := zw.CreateRaw(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := unpack(buf.Bytes(), limits{files: 10, size: 1 << 20}); err == nil {
		t.Fatal("an entry larger than its header declares was accepted")
	}
}

func FuzzUnpack(f *testing.F) {
	ok, err := Build(tree())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(ok)
	f.Add(rawZip(f, entry("../x", 0o644)))
	f.Add(rawZip(f, entry("d/", fs.ModeDir|0o755), entry("d/x", 0o755)))
	f.Add([]byte("PK\x03\x04"))
	f.Fuzz(func(t *testing.T, data []byte) {
		files, err := Unpack(data)
		if err != nil {
			return
		}
		for _, f := range files {
			if err := checkPath(f.Path); err != nil {
				t.Fatalf("accepted %v", err)
			}
		}
		if _, err := Build(files); err != nil {
			t.Fatalf("Build(Unpack(x)): %v", err)
		}
	})
}

func TestVendor(t *testing.T) {
	t.Parallel()
	module := []File{
		{Path: "main.tf", Mode: 0o644, Data: []byte("m")},
		{Path: "sub/x.tf", Mode: 0o644, Data: []byte("x")},
	}
	got, err := Vendor(tree(), "net-v2", module)
	if err != nil {
		t.Fatal(err)
	}
	want := append(paths(tree()), "modules/net-v2/main.tf", "modules/net-v2/sub/x.tf")
	slices.Sort(want)
	if !slices.Equal(paths(got), want) {
		t.Fatalf("paths %v, want %v", paths(got), want)
	}
	// The vendored module is a child module: the roots stay clean.
	if errs := CheckRoots("pkg", got, nil); len(errs) != 0 {
		t.Fatalf("vendored: %v", errs)
	}

	_, err = Vendor(tree(), "disk", module)
	wantErr(t, err, "modules/disk: the package already holds modules/disk/main.tf")
	_, err = Vendor(with(tree(), "modules/disk2", ""), "disk2", module)
	wantErr(t, err, "the package already holds modules/disk2;")
	for _, name := range []string{"", "Net", "-net", "_net", "net/x", "..", "a.b"} {
		if _, err := Vendor(tree(), name, module); err == nil || !strings.Contains(err.Error(), "module name") {
			t.Errorf("name %q: %v", name, err)
		}
	}
	for _, name := range []string{"a", "0", "net_v-2"} {
		if _, err := Vendor(tree(), name, module); err != nil {
			t.Errorf("name %q: %v", name, err)
		}
	}
	_, err = Vendor(tree(), "m", []File{{Path: "../x", Mode: 0o644}})
	wantErr(t, err, "module m:")
	_, err = vendor(tree(), "m", module, limits{files: len(tree()) + 1, size: 1 << 20})
	wantErr(t, err, "vendoring module m:")
	if _, err := vendor(tree(), "m", module, limits{files: len(tree()) + 2, size: 1 << 20}); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
}

func TestExtract(t *testing.T) {
	t.Parallel()
	files := append(tree(), File{Path: "vm/run.sh", Mode: 0o755, Data: []byte("#!/bin/sh\n")})
	z, err := Build(files)
	if err != nil {
		t.Fatal(err)
	}
	check := func(dir string, rootMode fs.FileMode) {
		t.Helper()
		got, err := Files(dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := slices.Clone(files)
		sortFiles(want)
		if !slices.EqualFunc(got, want, func(a, b File) bool {
			return a.Path == b.Path && a.Mode == b.Mode && bytes.Equal(a.Data, b.Data)
		}) {
			t.Fatalf("extracted %v, want %v", paths(got), paths(want))
		}
		for _, d := range []string{dir, filepath.Join(dir, "vm", "sub"), filepath.Join(dir, "modules")} {
			st, err := os.Stat(d)
			if err != nil {
				t.Fatal(err)
			}
			want := fs.FileMode(0o755)
			if d == dir {
				want = rootMode
			}
			if st.Mode().Perm() != want {
				t.Errorf("%s: mode %v, want %v", d, st.Mode().Perm(), want)
			}
		}
		noPartial(t, filepath.Dir(dir))
	}

	missing := filepath.Join(t.TempDir(), "pkg")
	if err := Extract(z, missing); err != nil {
		t.Fatal(err)
	}
	check(missing, 0o755)

	if err := Writable(""); err == nil {
		t.Error("an empty directory name was accepted")
	}
}

func noPartial(t *testing.T, parent string) {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".partial-") {
			t.Errorf("partial directory %s left behind", e.Name())
		}
	}
}

// Into a directory that exists, empty or not, a link or a file, nothing is written.
func TestExtractRefusesWhatExists(t *testing.T) {
	t.Parallel()
	z, err := Build(tree())
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	full := filepath.Join(parent, "full")
	write(t, full, "keep", "mine", 0o644)
	empty := filepath.Join(parent, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(parent, "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "file")
	write(t, parent, "file", "", 0o644)
	for _, dir := range []string{full, empty, link, file, empty + "/."} {
		err := Extract(z, dir)
		var nw *NotWritable
		if !errors.As(err, &nw) || nw.Reason != dir+" exists" {
			t.Errorf("%s: %v", dir, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(full, "keep")); err != nil || string(data) != "mine" {
		t.Fatalf("dir touched: %q %v", data, err)
	}
	if entries, _ := os.ReadDir(empty); len(entries) != 0 {
		t.Errorf("empty dir holds %d entries", len(entries))
	}
	noPartial(t, parent)
}

func TestWritable(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	if err := Writable(filepath.Join(parent, "new")); err != nil {
		t.Errorf("missing dir: %v", err)
	}
	empty := filepath.Join(parent, "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	wantErr(t, Writable(empty), empty+" exists")
	file := filepath.Join(parent, "file")
	write(t, parent, "file", "", 0o644)
	orphan := filepath.Join(parent, "nope", "pkg")
	wantErr(t, Writable(orphan), orphan+": its parent "+filepath.Join(parent, "nope")+" does not exist")
	// Under a regular file: Lstat says ENOTDIR, the parent is told for what it is.
	underFile := filepath.Join(file, "pkg")
	var nw *NotWritable
	if err := Writable(underFile); !errors.As(err, &nw) || nw.Reason != underFile+": its parent "+file+" is not a directory" {
		t.Errorf("under a file: %v", err)
	}
	wantErr(t, Extract(nil, orphan), "does not exist")
}

func TestExtractFailureLeavesDirAsItWas(t *testing.T) {
	t.Parallel()
	invalid := rawZip(t, entry("ok", 0o644), entry("../x", 0o644))
	// A name the filesystem refuses: Unpack accepts it, the write fails midway.
	tooLong := rawZip(t, entry("a/ok", 0o644), entry("b/"+strings.Repeat("n", 300), 0o644))
	for _, z := range [][]byte{invalid, tooLong} {
		parent := t.TempDir()
		missing := filepath.Join(parent, "pkg")
		if err := Extract(z, missing); err == nil {
			t.Fatal("extract succeeded")
		}
		if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("missing dir now exists: %v", err)
		}
		noPartial(t, parent)

		noPartial(t, parent)
	}
}

// A directory named with a trailing slash is the directory itself: its parent is the one it is in.
func TestExtractIntoADirectoryNamedWithASlash(t *testing.T) {
	t.Parallel()
	zip, err := Build([]File{{Path: "vm/main.tf", Mode: 0o644, Data: []byte("x")}})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "roots")
	if err := Writable(dir + "/"); err != nil {
		t.Fatalf("writable: %v", err)
	}
	if err := Extract(zip, dir+"/"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "vm/main.tf")); err != nil || string(b) != "x" {
		t.Errorf("%q %v", b, err)
	}
	noPartial(t, filepath.Dir(dir))
}

// A saved plan holds the state and the variables' values: refused whatever its name, while another
// zip is packaged.
func TestFilesRefusesASavedPlan(t *testing.T) {
	t.Parallel()
	zipOf := func(name string) string {
		var b bytes.Buffer
		w := zip.NewWriter(&b)
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.Write([]byte("x"))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	dir := t.TempDir()
	write(t, dir, "net/lambda.zip", zipOf("handler.py"), 0o644)
	if _, err := Files(dir, nil); err != nil {
		t.Fatalf("another zip: %v", err)
	}
	write(t, dir, "net/release.out", zipOf("tfplan"), 0o644)
	if _, err := Files(dir, nil); err == nil || !strings.Contains(err.Error(), "net/release.out: a saved plan (tofu plan -out)") {
		t.Fatalf("a saved plan: %v", err)
	}
}

// A plan or a state as `tofu show -json` prints it is refused; another JSON file is packaged.
func TestFilesRefusesAPlanOrAStateAsJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, "net/settings.json", `{"format_version": "1.0", "name": "x"}`, 0o644)
	write(t, dir, "net/list.json", `["format_version"]`, 0o644)
	write(t, dir, "net/lineage.json", `{"lineage": "x", "serial": 1}`, 0o644)
	write(t, dir, "net/outputs-like.json", `{"a": {"sensitive": true, "type": "string", "value": "x"}, "b": 1}`, 0o644)
	write(t, dir, "net/empty.json", `{}`, 0o644)
	write(t, dir, "net/lines.json", "{\"a\": 1}\n{\"b\": 2}\n", 0o644)
	if _, err := Files(dir, nil); err != nil {
		t.Fatalf("other JSON: %v", err)
	}
	for _, doc := range []string{
		`{"format_version": "1.2", "planned_values": {}}`,
		` {"format_version": "1.0", "values": {"root_module": {}}}`,
		`{"format_version": "1.2", "variables": {"password": {"value": "x"}}}`,
		`{"version": 4, "serial": 3, "lineage": "x", "resources": []}`,
		`{"serial": 3, "lineage": "x", "outputs": {}}`,
		`{"db_password": {"sensitive": true, "type": "string", "value": "x"}}`,
		"\xef\xbb\xbf{\"serial\": 3, \"lineage\": \"x\", \"outputs\": {}}",
		utf16le(`{"serial": 3, "lineage": "x", "outputs": {}}`),
		"{\"@level\":\"info\",\"@message\":\"OpenTofu 1.11\",\"type\":\"version\"}\n{\"@level\":\"info\",\"outputs\":{\"pw\":{\"sensitive\":true,\"value\":\"x\"}},\"type\":\"outputs\"}\n",
	} {
		write(t, dir, "net/plan.json", doc, 0o644)
		if _, err := Files(dir, nil); err == nil || !strings.Contains(err.Error(), "net/plan.json: a plan, a state, outputs or a run's log as JSON") {
			t.Errorf("%s: %v", doc, err)
		}
	}
}

// A vendored module's working copy is never read: not packaged, not counted against the limits.
func TestFilesSkipsAVendoredModulesWorkingCopy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, "net/main.tf", "x", 0o644)
	write(t, dir, "modules/vm/main.tf", "working copy", 0o644)
	write(t, dir, "modules/own/main.tf", "the project's", 0o644)
	// Another kept as a link to a checkout: skipped too, never followed nor refused.
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "modules", "net")); err != nil {
		t.Fatal(err)
	}
	files, err := readFiles(dir, []string{"vm", "net"}, limits{files: 2, size: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if got := paths(files); !slices.Equal(got, []string{"modules/own/main.tf", "net/main.tf"}) {
		t.Errorf("paths %v", got)
	}
}

// Errors name paths under dir relative to it, never the host's absolute path.
func TestFilesErrorsNameNoHostPath(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, dir, "net/a.tf", "x", 0o644)
	write(t, dir, "net/b.tf", "x", 0o644)
	if err := os.Symlink(filepath.Join(dir, "net/a.tf"), filepath.Join(dir, "net/c.tf")); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		func() error { _, err := readFiles(dir, nil, limits{files: 1, size: 1 << 20}); return err }(),
		func() error { _, err := readFiles(dir, nil, limits{files: 10, size: 1}); return err }(),
		func() error { _, err := Files(dir, nil); return err }(),
		func() error { _, err := Files(filepath.Join(dir, "missing"), nil); return err }(),
	} {
		if err == nil || strings.Contains(err.Error(), dir) {
			t.Errorf("%v", err)
		}
	}
}

// Writable tells a directory that cannot take a package, with its fix, from a failure to tell.
func TestWritableSaysWhatToDo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var nw *NotWritable
	if err := Writable(filepath.Join(dir, "build", "roots")); !errors.As(err, &nw) || nw.Fix != "create "+filepath.Join(dir, "build")+" first" {
		t.Errorf("missing parent: %v", err)
	}
	if err := Writable(""); !errors.As(err, &nw) {
		t.Errorf("empty name: %v", err)
	}
	if os.Geteuid() != 0 {
		locked := filepath.Join(dir, "locked")
		if err := os.Mkdir(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) }) // a directory
		if err := Writable(filepath.Join(locked, "roots")); err == nil || errors.As(err, &nw) {
			t.Errorf("unreadable: %v", err)
		}
	}
}

// A directory the walk cannot read is named relative to dir.
func TestFilesNamesAnUnreadableDirectoryRelatively(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	dir := t.TempDir()
	write(t, dir, "net/main.tf", "x", 0o644)
	if err := os.Mkdir(filepath.Join(dir, "net", "sub"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "net", "sub"), 0o755) }) // a directory
	_, err := Files(dir, nil)
	if err == nil || !strings.HasPrefix(err.Error(), "net/sub: ") || strings.Contains(err.Error(), dir) {
		t.Errorf("%v", err)
	}
}

// A directory made at DIR after its check, before the rename, is never replaced: the run is
// refused as if it had been there, and leaves nothing behind. (It sets beforeRename: not parallel.)
func TestExtractRefusesADirectoryMadeMeanwhile(t *testing.T) {
	z, err := Build(tree())
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, "roots")
	beforeRename = func() {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	defer func() { beforeRename = nil }()
	err = Extract(z, dir)
	var nw *NotWritable
	if !errors.As(err, &nw) || nw.Reason != dir+" exists" {
		t.Fatalf("%v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the directory made meanwhile holds %d entries", len(entries))
	}
	noPartial(t, parent)
}

// A path running through a regular file further up is refused like one whose parent is missing.
func TestWritableUnderAFileFurtherUp(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	write(t, parent, "notes.txt", "", 0o644)
	dir := filepath.Join(parent, "notes.txt", "sub", "roots")
	var nw *NotWritable
	if err := Writable(dir); !errors.As(err, &nw) || !strings.Contains(nw.Reason, "its parent") {
		t.Errorf("%v", err)
	}
}

// utf16le is s as UTF-16, little-endian, with its byte-order mark.
func utf16le(s string) string {
	b := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(s)) {
		b = append(b, byte(u), byte(u>>8))
	}
	return string(b)
}

// A rename that fails for another reason names no host path. (It sets beforeRename: not parallel.)
func TestExtractRenameFailureNamesNoHostPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes every directory")
	}
	z, err := Build(tree())
	if err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	beforeRename = func() { _ = os.Chmod(parent, 0o555) }              // a directory
	defer func() { beforeRename = nil; _ = os.Chmod(parent, 0o755) }() // a directory
	err = Extract(z, filepath.Join(parent, "roots"))
	if err == nil || strings.Contains(strings.TrimPrefix(err.Error(), filepath.Join(parent, "roots")), parent) {
		t.Errorf("%v", err)
	}
}
