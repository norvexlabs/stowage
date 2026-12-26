package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/testutil"
)

// The commands of a release made over jobs, as a workflow runs them: each part's line is what the
// next command expects, the last one builds nothing and publishes the release the parts name.
func TestBuildInspectShipFrom(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	parts := t.TempDir()
	expect := []string{}
	b, env := &randomBuilder{}, map[string]string{"NOTES_PUSH_TOKEN": "x"}
	for _, node := range []string{"release", "image/api", "image/postgres", "image/web", "image/front", "image/backup", "image/chown"} {
		out := t.TempDir()
		args := append([]string{"-C", root, "build", node, "--out", out, "--parts", parts}, expect...)
		if node == "release" {
			args = append(args, "--channel", "beta") // the later jobs take it from this part
		}
		stdout, stderr, err := run(t, b, env, args...)
		if err != nil {
			t.Fatalf("build %s: %v\n%s", node, err, stderr)
		}
		line := strings.TrimSpace(stdout)
		if !strings.HasPrefix(line, node+" sha256:") {
			t.Fatalf("build %s printed %q", node, stdout)
		}
		expect = append(expect, "--expect", strings.Replace(line, " ", "=", 1))
		dir := strings.ReplaceAll(node, "/", "-")
		if err := os.Rename(filepath.Join(out, dir), filepath.Join(parts, dir)); err != nil {
			t.Fatal(err)
		}
	}
	ship := append([]string{"-C", root, "ship", "--parts", parts}, expect...)
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"a channel":           {append(ship[:len(ship):len(ship)], "--channel", "stable"), "the part release holds the channel"},
		"no --parts":          {[]string{"-C", root, "ship", "--expect", "release="}, "names a part of --parts"},
		"no digest":           {[]string{"-C", root, "ship", "--parts", parts, "--expect", "release"}, "is not NODE=sha256"},
		"named twice":         {append(ship[:len(ship):len(ship)], "--expect", "release="), "names release twice"},
		"nothing expected":    {[]string{"-C", root, "ship", "--parts", parts}, "is not expected"},
		"empty --parts":       {[]string{"-C", root, "ship", "--parts", ""}, "names no directory of parts"},
		"build's own channel": {append([]string{"-C", root, "build", "image/api", "--out", t.TempDir(), "--channel", "stable", "--parts", parts}, expect...), "the part release holds the channel"},
		"a tag, no workflow":  {[]string{"-C", root, "build", "release", "--out", t.TempDir(), "--tag", "v1"}, "cosign-keyless names the form"},
		"no --out":            {[]string{"-C", root, "build", "release"}, "--out is required"},
	} {
		if _, _, err := run(t, b, env, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	built := b.n
	stdout, stderr, err := run(t, b, env, ship...)
	if err != nil {
		t.Fatalf("ship --from: %v\n%s", err, stderr)
	}
	if b.n != built || !strings.Contains(stdout, "channel beta") {
		t.Errorf("built %d more, printed:\n%s", b.n-built, stdout)
	}
	// Promoted from the same part, building nothing; its JSON names what was published.
	promote := append([]string{"-C", root, "promote", "--to", "stable", "--json"}, ship[3:5]...)
	promote = append(promote, ship[5:]...)
	if stdout, stderr, err = run(t, b, env, promote...); err != nil || b.n != built {
		t.Fatalf("promote --parts: %v\n%s", err, stderr)
	}
	var j struct {
		Artifacts []string
		Manifest  struct{ Channel string }
	}
	if err := json.Unmarshal([]byte(stdout), &j); err != nil || j.Manifest.Channel != "stable" || len(j.Artifacts) < 7 || !strings.Contains(j.Artifacts[0], "@sha256:") {
		t.Errorf("%v: %+v", err, j)
	}
	if _, _, err := run(t, b, env, append(promote, "--from", "beta")...); err == nil || !strings.Contains(err.Error(), "--from: the part release holds") {
		t.Errorf("promote --parts --from: %v", err)
	}
	// A scheme that is the project's program is never run by the job that signs.
	testutil.SetYAML(t, root, "stowage.yaml", []string{"version", "scheme"}, map[string]any{"provider": "command", "cmd": []string{"./scheme"}})
	if _, _, err := run(t, b, env, ship...); err == nil || !strings.Contains(err.Error(), "runs none of the project's code") {
		t.Errorf("a command scheme: %v", err)
	}
}

// The workflow is written once for a spec: again it changes nothing, --check tells a stale one, and a
// file of the project's own is left alone.
func TestWorkflowCommand(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	testutil.SetYAML(t, root, "stowage.yaml", []string{"registry"}, map[string]any{"prefix": "ghcr.io/acme/notes", "pull": map[string]any{"provider": "none"},
		"push": map[string]any{"provider": "token", "user": "publisher", "token_env": "NOTES_PUSH_TOKEN"}, "delete": map[string]any{"provider": "github"}})
	testutil.SetYAML(t, root, "stowage.yaml", []string{"shapes", "kairos"}, nil)
	testutil.Edit(t, root, "stowage.yaml", "\nimages:", `
signing: [{ provider: cosign-keyless, issuer: https://token.actions.githubusercontent.com, repository: acme/hello, repository_id: 101, owner_id: 7, workflow: release.yml, tag: "v{v}" }]
images:`)
	own, err := (&options{}).ownSHA256()
	if err != nil {
		t.Fatal(err)
	}
	sums := own + "  stowage-linux-amd64\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0.1.0/SHA256SUMS" || sums == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, sums)
	}))
	t.Cleanup(srv.Close)
	b, at := &randomBuilder{}, []string{"-C", root}
	do := func(want string, args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		o := &options{buildVersion: "0.1.0", getenv: func(string) string { return "" }, installers: testInstallers, cacheDir: t.TempDir(), releases: srv.URL, now: time.Now, out: &stdout, err: &stderr}
		cmd := newRoot(o)
		cmd.SetArgs(append(append(slices.Clone(at), "workflow"), args...))
		err := cmd.ExecuteContext(context.Background())
		out := stdout.String()
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%v: %v, want %q", args, err, want)
		}
		return out
	}
	do("is in no git repository")
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	do("run stowage workflow again", "--check")
	path := filepath.Join(root, ".github", "workflows", "release.yml")
	if out := do(""); !strings.Contains(out, "wrote "+path) {
		t.Errorf("printed %q", out)
	}
	if out := do("", "--check"); strings.Count(out, "is up to date") != 2 {
		t.Errorf("printed %q", out)
	}
	do("run stowage workflow again", "--check", "--channel", "beta")
	do(`channel "x" is not declared`, "--channel", "x")
	if err := os.WriteFile(path, []byte("name: mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	do("was not written by stowage workflow")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	do("", "--since", "2026-12-01")
	// Another spec of the repository never replaces this one's.
	raw, err := os.ReadFile(filepath.Join(root, "stowage.yaml"))
	if err == nil {
		err = os.WriteFile(filepath.Join(root, "edge.yaml"), raw, 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
	at = append(at, "-f", filepath.Join(root, "edge.yaml"))
	do("is the workflow of stowage.yaml, not of edge.yaml")
	at = at[:2]
	sums = strings.Repeat("0", 64) + "  stowage-linux-amd64\n"
	do("this stowage is not the stowage-linux-amd64 of release 0.1.0")
	sums = "x  other\n"
	do("names no stowage-linux-amd64")
	sums = ""
	do("and there is none")
	// The tag gives the revision, and only a tag of this version is taken.
	env := map[string]string{"NOTES_PUSH_TOKEN": "x"}
	if _, _, err := run(t, b, env, "-C", root, "build", "release", "--out", t.TempDir(), "--tag", "v0"); err == nil || !strings.Contains(err.Error(), "the tree is at version") {
		t.Errorf("another version's tag: %v", err)
	}
}
