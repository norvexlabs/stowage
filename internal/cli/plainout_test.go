package cli

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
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
