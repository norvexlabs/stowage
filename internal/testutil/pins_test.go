package testutil

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// unpinned is the images a Dockerfile takes that no digest pins: its frontend (# syntax=) and each
// stage's base, its global ARGs' defaults put in. A template's action ({{…}}) is the project's
// image, which lint checks.
func unpinned(dockerfile string) []string {
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}$`)
	args, stages := map[string]string{}, map[string]bool{"scratch": true}
	var bad []string
	for line := range strings.SplitSeq(dockerfile, "\n") {
		if ref, ok := strings.CutPrefix(line, "# syntax="); ok && !digest.MatchString(ref) {
			bad = append(bad, ref)
		}
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch strings.ToUpper(f[0]) {
		case "ARG":
			if name, value, ok := strings.Cut(f[1], "="); ok && len(stages) == 1 {
				args[name] = value
			}
		case "FROM":
			f = f[1:]
			for len(f) > 1 && strings.HasPrefix(f[0], "--") {
				f = f[1:]
			}
			ref := os.Expand(f[0], func(n string) string { return args[n] })
			if !stages[ref] && !strings.HasPrefix(ref, "{{") && !digest.MatchString(ref) {
				bad = append(bad, ref)
			}
			if len(f) == 3 {
				stages[f[2]] = true
			}
		}
	}
	return bad
}

// Stowage's own builds take every image by digest, as lint asks of a project's.
func TestEveryBuildImageIsPinned(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	files, err := filepath.Glob(filepath.Join(root, "internal", "*", "Dockerfile*"))
	if err != nil || len(files) < 3 {
		t.Fatalf("recipes found: %v, %v", files, err)
	}
	for _, f := range append(files, filepath.Join(root, "Dockerfile")) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range unpinned(string(raw)) {
			t.Errorf("%s: %s is not pinned by digest", f, ref)
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.Contains(line, "golang:") && !strings.Contains(line, "bookworm@$(shell sed -n 's/^ARG GO_DIGEST=//p' Dockerfile)") {
			t.Errorf("Makefile:%d takes a Go image that is not the Dockerfile's, by digest: %s", i+1, line)
		}
	}
}

func TestUnpinned(t *testing.T) {
	t.Parallel()
	d := "@sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"# syntax=docker/dockerfile:1\n":                               "docker/dockerfile:1",
		"FROM a:1\n":                                                   "a:1",
		"FROM --platform=linux/amd64 a:1 AS x\nFROM x\n":               "a:1",
		"ARG V=1\nFROM a:${V}\n":                                       "a:1",
		"ARG V=1\nARG D=sha256:" + d[8:] + "\nFROM a:${V}@${D} AS b\n": "",
		"FROM a" + d + " AS b\nFROM b\nFROM scratch\nFROM {{.Base}}\n": "",
	} {
		if got := strings.Join(unpinned(in), " "); got != want {
			t.Errorf("%q: unpinned %q, want %q", in, got, want)
		}
	}
}
