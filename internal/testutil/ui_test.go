package testutil

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// charmImport: a package path of Charm's (lipgloss, bubbles, bubbletea, huh, their x/ helpers).
func charmImport(path string) bool {
	return strings.HasPrefix(path, "charm.land/") || strings.HasPrefix(path, "github.com/charmbracelet/")
}

// charmAllowed is where a Charm package may be imported, the paths relative to the module's root:
// internal/ui, the one place output is styled, takes any; the prompter takes huh alone; a test
// takes the escape stripper alone (to compare styled output with plain).
func charmAllowed(file, path string) bool {
	switch {
	case filepath.Dir(file) == filepath.Join("internal", "ui"):
		return true
	case file == filepath.Join("internal", "install", "prompt.go"):
		return path == "charm.land/huh/v2"
	case strings.HasSuffix(file, "_test.go"):
		return path == "github.com/charmbracelet/x/ansi"
	}
	return false
}

// escapes says whether a Go string or rune literal (as written in the source) holds a terminal
// escape: an ESC rune, or a CSI (ESC [, or its one-byte form as a byte or a rune), however it is
// spelled ("\x1b[", "\033[", "\u001b[", a raw ESC byte, "\x9b", "\u009b").
func escapes(lit *ast.BasicLit) bool {
	switch lit.Kind {
	case token.STRING:
		v, err := strconv.Unquote(lit.Value)
		if err != nil {
			return false
		}
		// Rune by rune: 0x9b is also a byte of many a UTF-8 character (ě, ┛), which is text.
		for i := 0; i < len(v); {
			r, n := utf8.DecodeRuneInString(v[i:])
			if r == 0x1b || r == 0x9b || (r == utf8.RuneError && n == 1 && v[i] == 0x9b) {
				return true
			}
			i += n
		}
		return false
	case token.CHAR:
		v, _, _, err := strconv.UnquoteChar(strings.Trim(lit.Value, "'"), '\'')
		return err == nil && (v == 0x1b || v == 0x9b)
	}
	return false
}

// uiViolations lists, as file:line, each Charm import outside charmAllowed and each terminal
// escape in a non-test file outside internal/ui, in the Go files under root's dirs.
func uiViolations(t *testing.T, root string, dirs ...string) []string {
	t.Helper()
	var found []string
	for _, dir := range dirs {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testdata" {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, imp := range f.Imports {
				path, _ := strconv.Unquote(imp.Path.Value)
				if charmImport(path) && !charmAllowed(rel, path) {
					found = append(found, rel+":"+strconv.Itoa(fset.Position(imp.Pos()).Line)+": imports "+path)
				}
			}
			if strings.HasSuffix(rel, "_test.go") || filepath.Dir(rel) == filepath.Join("internal", "ui") {
				return nil
			}
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && escapes(lit) {
					found = append(found, rel+":"+strconv.Itoa(fset.Position(lit.Pos()).Line)+": a terminal escape")
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return found
}

// Operator-facing output is styled in internal/ui alone, under its one styled/plain rule: no
// other package imports Charm's (the prompter takes huh, a test the escape stripper) or writes a
// terminal escape of its own.
func TestNoUIOutsideInternalUI(t *testing.T) {
	t.Parallel()
	if found := uiViolations(t, filepath.Join("..", ".."), "internal", "cmd", "test"); len(found) > 0 {
		t.Errorf("terminal UI outside internal/ui (style through its Printer, tables, spinners and run log; prompt through internal/install's Prompter):\n%s",
			strings.Join(found, "\n"))
	}
}

// Each way around internal/ui is caught: a Charm import in another package (huh in the prompter
// aside, the stripper in a test aside), an escape however spelled; text and tests' escapes pass.
func TestUIViolationsCatch(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	files := map[string]string{
		"internal/cli/a.go":              "package cli\nimport _ \"charm.land/lipgloss/v2\"\n",
		"internal/cli/b.go":              "package cli\nimport _ \"github.com/charmbracelet/x/ansi\"\n",
		"internal/install/prompt.go":     "package install\nimport (\n_ \"charm.land/huh/v2\"\n_ \"charm.land/bubbles/v2/spinner\"\n)\n",
		"internal/install/x.go":          "package install\nimport _ \"charm.land/huh/v2\"\n",
		"internal/install/x_test.go":     "package install\nimport (\n_ \"github.com/charmbracelet/x/ansi\"\n_ \"charm.land/lipgloss/v2\"\n)\nconst e = \"\\x1b[31m\"\n",
		"internal/ui/ui.go":              "package ui\nimport _ \"charm.land/lipgloss/v2\"\nconst e = \"\\x1b[2K\"\n",
		"internal/sbom/s.go":             "package sbom\nconst (\na = \"\\x1b[1m\"\nb = \"\\033[0m\"\nc = \"\\u001b[31m\"\nd = '\\x1b'\ne = \"\\x1B[K\"\nf = \"\\u009b2K\"\ng = \"\\x9b[K\"\n)\n",
		"internal/sbom/ok.go":            "package sbom\n// a comment naming \\x1b[ is no escape\nconst ok = `\\x1b[` + \"[x] \\\\x1b[ ě ┛ ⠛ Û ‛\"\n",
		"internal/sbom/testdata/skip.go": "package x\nconst e = \"\\x1b[1m\"\n",
	}
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := uiViolations(t, root, "internal")
	want := []string{
		"internal/cli/a.go:2: imports charm.land/lipgloss/v2",
		"internal/cli/b.go:2: imports github.com/charmbracelet/x/ansi",
		"internal/install/prompt.go:4: imports charm.land/bubbles/v2/spinner",
		"internal/install/x.go:2: imports charm.land/huh/v2",
		"internal/install/x_test.go:4: imports charm.land/lipgloss/v2",
		"internal/sbom/s.go:3: a terminal escape",
		"internal/sbom/s.go:4: a terminal escape",
		"internal/sbom/s.go:5: a terminal escape",
		"internal/sbom/s.go:6: a terminal escape",
		"internal/sbom/s.go:7: a terminal escape",
		"internal/sbom/s.go:8: a terminal escape",
		"internal/sbom/s.go:9: a terminal escape",
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
