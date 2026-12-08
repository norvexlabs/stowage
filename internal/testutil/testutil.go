// Package testutil holds helpers shared by the test suites.
package testutil

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/gitcmd"
)

// RepoRoot is the Stowage repository root: the nearest directory above the test's working
// directory (its package directory) holding go.mod. It does not read source paths from the
// binary, which -trimpath rewrites.
func RepoRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
}

// CopyExample copies examples/<name> into a fresh temporary directory and returns it, so a test
// may mutate the project freely.
func CopyExample(t testing.TB, name string) string {
	t.Helper()
	src := filepath.Join(RepoRoot(t), "examples", name)
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
	return dst
}

// Edit replaces old with new in root/rel exactly once, failing the test when old is not found
// once: a mutation that silently does nothing would make its negative test pass for the wrong
// reason.
func Edit(t testing.TB, root, rel, old, new string) {
	t.Helper()
	p := filepath.Join(root, rel)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), old); n != 1 {
		t.Fatalf("%s: %q occurs %d times, want 1", rel, old, n)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Write creates root/rel with content.
func Write(t testing.TB, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// SetYAML sets the key at path in root/rel to value, rewriting the whole document through its
// parsed form (comments are lost). Every key of the path must exist.
func SetYAML(t testing.TB, root, rel string, path []string, value any) {
	t.Helper()
	p := filepath.Join(root, rel)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	m := doc
	for i, k := range path {
		if _, ok := m[k]; !ok {
			t.Fatalf("%s: no key %s", rel, strings.Join(path[:i+1], "."))
		}
		if i == len(path)-1 {
			m[k] = value
			break
		}
		next, ok := m[k].(map[string]any)
		if !ok {
			t.Fatalf("%s: %s is not a mapping", rel, strings.Join(path[:i+1], "."))
		}
		m = next
	}
	out, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Allowance is an audit allowances file of one entry, a fixture of an OS-bundle finding no
// release holds: a test writes it as the full example's audit-allow.yaml and edits its lines,
// never a live entry's, which change as upstream fixes land.
const Allowance = `- id: GO-0000-0001
  artifact: os
  package: example.com/fixture
  path: /usr/bin/fixture
  reason: a fixture of the tests
  expires: 2027-01-31
`

// KairosPin is shapes.kairos.<key> of root/stowage.yaml (a pinned image: base, kairos_init), for a
// test to build its edits from the example's pin instead of quoting it.
func KairosPin(t testing.TB, root, key string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "stowage.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Shapes struct {
			Kairos map[string]any `yaml:"kairos"`
		} `yaml:"shapes"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	v, ok := doc.Shapes.Kairos[key].(string)
	if !ok || v == "" {
		t.Fatalf("%s: no shapes.kairos.%s", root, key)
	}
	return v
}

// Git runs git in dir with a fixed identity and returns its output; the package's TestMain calls
// IsolateGit. The test skips when git is not installed.
func Git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// GitRepo makes dir a git repository with everything in it committed.
func GitRepo(t testing.TB, dir string) {
	t.Helper()
	Git(t, dir, "init", "-q")
	Git(t, dir, "add", "-A")
	Git(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
}

// IsolateGit points git at a global configuration of its own and none of the system's, and drops
// git's per-hook variables, for a package's TestMain: git that the code under test runs then reads
// no hook, setting or repository of the host. The configuration allows file:// submodules, which
// tests use. It returns the cleanup.
func IsolateGit() func() {
	dir, err := os.MkdirTemp("", "stowage-git-")
	if err != nil {
		panic(err)
	}
	cfg := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(cfg, []byte("[protocol \"file\"]\n\tallow = always\n"), 0o644); err != nil {
		panic(err)
	}
	os.Setenv("GIT_CONFIG_GLOBAL", cfg)
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	// Run from a git hook, the tests would otherwise act on the hook's repository and index.
	for _, k := range gitcmd.HookVars {
		os.Unsetenv(k)
	}
	return func() { os.RemoveAll(dir) }
}

// WriteExecutable writes data to path, mode 0755, through a child process, so this process never
// holds the file open for writing: a child another goroutine forks inherits every descriptor the
// process holds until it execs, and an executable some process holds open for writing cannot be
// executed (ETXTBSY) — a shell then runs the next one PATH names, a real one. Every test writing a
// program it runs writes it with this, never os.WriteFile.
func WriteExecutable(path string, data []byte) error {
	cmd := exec.Command("/bin/sh", "-c", `/bin/cat >"$1" && /bin/chmod 755 "$1"`, "sh", path) // absolute: a test may set its own PATH
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("write %s: %w: %s", path, err, out)
	}
	return nil
}

// FreshStage reports why a recipe Stowage supplies does not keep its archive's packages in its
// final stage, named stage, which its build takes fresh (or, under a publisher's day cache, for
// that day at most): its last FROM does not
// name that stage, or a stage before it runs a package manager (that stage's layers would be
// served from the cache, holding the packages of the first build). It reads the recipe's own text:
// a script it copies and runs is not read.
func FreshStage(recipe []byte, stage string) error {
	lines := strings.Split(strings.ReplaceAll(string(recipe), "\r\n", "\n"), "\n")
	last := -1
	for i, l := range lines {
		if f := strings.Fields(l); len(f) > 0 && strings.EqualFold(f[0], "FROM") {
			last = i
		}
	}
	if last < 0 {
		return fmt.Errorf("no FROM")
	}
	f := strings.Fields(lines[last])
	if len(f) < 4 || !strings.EqualFold(f[len(f)-2], "AS") || f[len(f)-1] != stage {
		return fmt.Errorf("the last FROM (%q) does not name the stage %s", lines[last], stage)
	}
	// Any package manager named before the final stage, whatever it does: a stage there is served
	// from the cache. FROM lines (stage names) and comments aside.
	managers := []string{"apk", "dpkg", "dnf", "tdnf", "yum", "microdnf", "rpm", "zypper", "pacman", "emerge", "opkg", "swupd",
		"install_packages", "debootstrap", "mmdebstrap", "kairos-init"}
	for i, l := range lines[:last] {
		t := strings.TrimSpace(l)
		if fl := strings.Fields(t); len(fl) == 0 || strings.HasPrefix(t, "#") || strings.EqualFold(fl[0], "FROM") {
			continue
		}
		for _, w := range strings.FieldsFunc(t, func(r rune) bool {
			return strings.ContainsRune(" \t;&|()<>{}!\\\"'`$=", r)
		}) {
			b, _, _ := strings.Cut(path.Base(w), ".") // apk.static
			if slices.Contains(managers, b) || strings.HasPrefix(b, "apt") || strings.HasPrefix(b, "xbps-") {
				return fmt.Errorf("line %d, before the final stage, runs a package manager (%s): %q", i+1, b, l)
			}
		}
	}
	return nil
}
