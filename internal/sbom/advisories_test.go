package sbom

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/norvexlabs/stowage/internal/ui"
)

func TestCVEText(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		f    Finding
		want string
	}{
		{Finding{ID: "CVE-1", Aliases: []string{"GHSA-1", "CVE-2"}}, "-"},
		{Finding{ID: "GHSA-1"}, "-"},
		{Finding{ID: "GO-1", Aliases: []string{"GHSA-1"}}, "-"},
		{Finding{ID: "GO-1", Aliases: []string{"CVE-1", "CVE-2", "GHSA-1"}}, "CVE-1, CVE-2"},
	} {
		if got := cveText(c.f); got != c.want {
			t.Errorf("%+v: %q, want %q", c.f, got, c.want)
		}
	}
}

// A description is one line, cut with "…" past n runes (counted as runes, not bytes) and kept
// whole at n.
func TestOneLine(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":              "-",
		" \n ":          "-",
		"a\n  b\tc":     "a b c",
		"ééééé":         "ééééé",
		"éééééé":        "éééé…",
		"abcd\n\nefghi": "abcd…",
	} {
		if got := oneLine(in, 5); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// Styled, the description takes what the terminal leaves after the other columns, and no less
// than minDescription.
func TestDescriptionFits(t *testing.T) {
	t.Parallel()
	rows := [][]string{{"critical", "GO-2", "CVE-2026-100", "stdlib", "go1.24.1", "1.24.2", "attention", "x"}}
	// The headers' and the cells' widest, each padded by 2: 10+10+14+9+11+8+11 = 73.
	if got := descriptionFits(120, rows); got != 47 {
		t.Errorf("120 columns: %d, want 47", got)
	}
	if got := descriptionFits(73+minDescription, rows); got != minDescription {
		t.Errorf("at the floor: %d", got)
	}
	if got := descriptionFits(40, rows); got != minDescription {
		t.Errorf("narrower than the other columns: %d, want %d", got, minDescription)
	}
}

// Styled, the advisory table is its plain text with each cell in its colour: the severity in its
// style, the advisory bold, the CVE dim, a fix as a success and none dim, the standing as an
// error (attention), a warning (accepted) or dim.
func TestStyledAdvisoryTableColoursItsCells(t *testing.T) {
	t.Parallel()
	r := plainReports()["audit-attention"]
	var plain, styled strings.Builder
	if err := r.Print(&plain); err != nil {
		t.Fatal(err)
	}
	st := ui.Printer{W: &styled, On: true}
	if err := r.PrintTo(st); err != nil {
		t.Fatal(err)
	}
	if got := ansi.Strip(styled.String()); got != plain.String() {
		t.Fatalf("styled, stripped:\n%s\nwant\n%s", got, plain.String())
	}
	row := func(id string) string {
		t.Helper()
		for _, l := range strings.Split(styled.String(), "\n") {
			if f := strings.Fields(ansi.Strip(l)); len(f) > 1 && f[1] == id {
				return l
			}
		}
		t.Fatalf("no row of %s:\n%s", id, styled.String())
		return ""
	}
	for id, cells := range map[string][]string{
		"GO-2":   {st.Error("critical"), st.Bold("GO-2"), st.Dim("CVE-2026-100"), st.OK("1.24.2"), st.Error("attention")},
		"CVE-12": {st.Error("high"), st.Warn("accepted until 2027-03-01")},
		"GO-5":   {st.Error("high"), st.Dim("CVE-2026-5"), st.Dim("not affected")},
		"CVE-9":  {st.Warn("medium"), st.OK("8.1"), st.Dim("-")},
		"GHSA-9": {st.Dim("won't fix")},
		"CVE-7":  {st.Dim("low"), st.Dim("no fix yet")},
	} {
		l := row(id)
		for _, c := range cells {
			if !strings.Contains(l, c) {
				t.Errorf("the row of %s lacks %q:\n%q", id, c, l)
			}
		}
	}
	if !strings.Contains(styled.String(), "\x1b[") || strings.Contains(plain.String(), "\x1b[") {
		t.Error("styled holds escapes, plain none")
	}
}

// The table is under each full block alone: a one-line module and the modules with nothing to
// act on get none.
func TestAdvisoryTableOnlyUnderBlocks(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	if err := plainReports()["audit-ok"].Print(&b); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(b.String(), "ADVISORY") {
		t.Errorf("a table under a one-line module:\n%s", b.String())
	}
	var m strings.Builder
	if err := plainReports()["audit-multiline"].Print(&m); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(m.String(), "zlib") {
		t.Errorf("postgres, one line, has its advisory listed:\n%s", m.String())
	}
}

// --json carries a finding's aliases and its whole description, and neither key when the
// database gives none.
func TestJSONFindingAliasesAndDescription(t *testing.T) {
	t.Parallel()
	with, _ := json.Marshal(Finding{ID: "GO-1", Aliases: []string{"CVE-1"}, Description: "a\nb"})
	without, _ := json.Marshal(Finding{ID: "GO-1"})
	if !strings.Contains(string(with), `"aliases":["CVE-1"],"description":"a\nb"`) ||
		strings.Contains(string(without), "aliases") || strings.Contains(string(without), "description") {
		t.Errorf("%s / %s", with, without)
	}
}

// One advisory in one package version across a module's artifacts and files is one row, at its
// highest severity and heaviest standing, with every copy's aliases and the first description.
func TestAdvisoryRowIsOnePerAdvisoryAndPackage(t *testing.T) {
	t.Parallel()
	f := Finding{ID: "GHSA-1", Severity: Medium, Package: "p", Version: "1", Type: "go-module", Fixed: []string{"2"}, Path: "/a",
		Accepted: &Accepted{Reason: "r", Expires: "2027-01-01"}, Aliases: []string{"CVE-2"}}
	g := f
	g.Severity, g.Path, g.Accepted, g.Aliases, g.Description = High, "/b", nil, []string{"CVE-1"}, "d"
	r := Report{Project: "notes", Version: "1", Revision: 1, Subjects: []Subject{
		{Name: "installer", Owner: "stowage", Findings: []Finding{f}},
		{Name: "installer", Platform: "linux/arm64", Owner: "stowage", Findings: []Finding{g}},
	}}
	var b strings.Builder
	if err := r.Print(&b); err != nil {
		t.Fatal(err)
	}
	var rows []string
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.Contains(l, "GHSA-1") {
			rows = append(rows, strings.Join(strings.Fields(l), " "))
		}
	}
	if want := "high GHSA-1 CVE-1, CVE-2 p 1 2 attention d"; len(rows) != 1 || rows[0] != want {
		t.Errorf("rows %q, want [%q]:\n%s", rows, want, b.String())
	}
}
