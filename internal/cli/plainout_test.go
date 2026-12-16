package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/testutil"
	"github.com/norvexlabs/stowage/internal/ui"
)

var updatePlain = flag.Bool("update-plain", false, "rewrite testdata/plain/*.golden")

var (
	// hexRuns are digests, whole or short, which the stand-in builder's random images change.
	hexRuns = regexp.MustCompile(`[0-9a-f]{12,}`)
	// localRegistry is the in-process registry's address, a port picked per run.
	localRegistry = regexp.MustCompile(`127\.0\.0\.1:[0-9]+`)
)

// plainGolden compares out, what a command printed on a writer that is no terminal, with
// testdata/plain/<name>.golden: the plain output stays byte-identical whatever styling a terminal
// gets. Digests and the registry's port, which change per run, are replaced by fixed-width
// placeholders after the output is laid out, so the columns stay as printed.
func plainGolden(t *testing.T, name, out string) {
	t.Helper()
	got := localRegistry.ReplaceAllString(hexRuns.ReplaceAllString(out, "<hex>"), "<registry>")
	file := filepath.Join("testdata", "plain", name+".golden")
	if *updatePlain {
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (-update-plain writes it)", err)
	}
	if got != string(want) {
		t.Errorf("%s:\n%s\nwant (%s; -update-plain rewrites it):\n%s", name, got, file, want)
	}
}

func TestPlainPlanReleasesVerifyAreUnchanged(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	if _, logs, err := run(t, b, env, "-C", root, "ship", "--channel", "beta"); err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	for _, c := range []struct {
		name string
		args []string
	}{
		{"plan", []string{"plan"}},
		{"plan-no-installer", []string{"plan"}},
		{"releases", []string{"releases"}},
		{"verify", []string{"verify", "--channel", "beta"}},
	} {
		args := append([]string{"-C", root}, c.args...)
		var out, logs string
		var err error
		if c.name == "plan-no-installer" {
			out, logs, err = runNoBuilder(t, args...) // a warning on stderr
		} else {
			out, logs, err = run(t, b, env, args...)
		}
		if err != nil {
			t.Fatalf("%s: %v\n%s", c.name, err, logs)
		}
		plainGolden(t, c.name, strings.Join([]string{"stdout:", out, "stderr:", logs}, "\n"))
	}
}

// The publisher's run log (ship, a ship again, promote, yank, prune) and lint's listing stay
// byte-identical outside a terminal, whatever a terminal gets (the run's checklist, its styled
// lines, a push's progress bar, a spinner).
func TestPlainPublisherRunsAreUnchanged(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	for _, c := range []struct {
		name string
		args []string
	}{
		{"lint", []string{"lint"}},
		{"ship", []string{"ship", "--channel", "beta"}},
		{"ship-again", []string{"ship", "--channel", "beta"}},
		{"promote", []string{"promote", "1.0.0", "--from", "beta", "--to", "stable"}},
		{"yank", []string{"yank", "1.0.0", "--channel", "stable", "--reason", "bad"}},
		{"prune", []string{"prune", "--channel", "beta", "1.0.0"}},
		{"ship-refused", []string{"ship", "--channel", "nope"}},
	} {
		out, logs, err := run(t, b, env, append([]string{"-C", root}, c.args...)...)
		if (err != nil) != (c.name == "ship-refused") {
			t.Fatalf("%s: %v\n%s", c.name, err, logs)
		}
		plainGolden(t, c.name, strings.Join([]string{"stdout:", out, "stderr:", logs}, "\n"))
	}
	// lint's findings, an error among them.
	testutil.Edit(t, root, "deploy/compose.yaml", "${LOG_LEVEL:-info}", "${LOG_LEVEL}")
	out, logs, _ := run(t, b, env, "-C", root, "lint")
	plainGolden(t, "lint-error", strings.Join([]string{"stdout:", out, "stderr:", logs}, "\n"))
}

// On a terminal, a ship's log is its checklist: a header per step, the log's lines under it, and
// the checklist once it ends; a refused one marks the step it stopped in.
func TestStyledShipIsAChecklist(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	ship := func(args ...string) (string, error) {
		var out, errOut bytes.Buffer
		o := &options{buildVersion: "0.1.0", getenv: func(k string) string { return env[k] }, builder: b, installers: testInstallers, cacheDir: t.TempDir(),
			now: func() time.Time { return time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC) }, out: &out, err: &errOut}
		o.runLog = ui.Printer{W: &errOut, On: true}.RunLog()
		cmd := newRoot(o)
		cmd.SetArgs(append([]string{"-C", root, "ship"}, args...))
		err := cmd.ExecuteContext(context.Background())
		return ansi.Strip(errOut.String()), err
	}
	logs, err := ship("--channel", "beta")
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	for _, want := range []string{"▸ plan\n", "▸ image api\n  image api: build\n", "▸ release\n", "  release beta-1.0.0 published (seq 1)\n▸ verify\n",
		"\n✓ plan\n✓ image api\n", "✓ channel\n✓ cleanup\n"} {
		if !strings.Contains(logs, want) {
			t.Errorf("lacks %q:\n%s", want, logs)
		}
	}
	// Other inputs under a tag of the immutable channel stop the ship at its plan.
	if logs, err := ship("--channel", "stable"); err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	dockerfile, err := os.ReadFile(filepath.Join(root, "api", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, root, "api/Dockerfile", string(dockerfile)+"# changed\n")
	logs, err = ship("--channel", "stable")
	if err == nil || !strings.Contains(logs, "✗ plan — stopped here\n") {
		t.Errorf("refused: %v\n%s", err, logs)
	}
}

// A lint finding, off, is its String.
func TestPlainFindingLineIsItsString(t *testing.T) {
	t.Parallel()
	for _, f := range []lint.Finding{{Severity: lint.Error, Where: "a.yaml:3", Message: "bad"}, {Severity: lint.Warning, Where: "images.api", Message: "unpinned"}} {
		if got := findingLine(ui.Printer{}, f); got != f.String() {
			t.Errorf("%q, want %q", got, f.String())
		}
		if got := findingLine(ui.Printer{On: true}, f); ansi.Strip(got) != f.String() || got == f.String() {
			t.Errorf("styled %q", got)
		}
	}
}

// sbom export's line, off, is the "%-12s %s  %s%s" it printed: a name shorter than the column and
// one longer, with and without a VEX.
func TestPlainExportLineIsUnchanged(t *testing.T) {
	t.Parallel()
	for _, a := range []sbom.Exported{
		{Name: "api", Digest: "sha256:ab", File: "api.spdx.json"},
		{Name: "installer-linux-arm64", Digest: "sha256:cd", File: "i.spdx.json", VEX: "i.vex.json"},
		{Name: "front", Digest: "sha256:ef", File: "front.spdx.json", VEXError: "unreadable"},
	} {
		var b bytes.Buffer
		sbom.ExportLine(ui.Printer{W: &b}, "out", a)
		if want := fmt.Sprintf("%-12s %s  %s%s\n", a.Name, a.Digest, filepath.Join("out", a.File), sbom.VEXText("out", a)); b.String() != want {
			t.Errorf("%q, want %q", b.String(), want)
		}
	}
}
