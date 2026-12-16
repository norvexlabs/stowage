package sbom

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/norvexlabs/stowage/internal/ui"
)

var updatePlain = flag.Bool("update-plain", false, "rewrite testdata/plain/*.golden")

// plainGolden compares out with testdata/plain/<name>.golden: the audit's plain print stays
// byte-identical whatever styling a terminal gets.
func plainGolden(t *testing.T, name, out string) {
	t.Helper()
	file := filepath.Join("testdata", "plain", name+".golden")
	if *updatePlain {
		if err := os.WriteFile(file, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (-update-plain writes it)", err)
	}
	if out != string(want) {
		t.Errorf("%s:\n%s\nwant (%s; -update-plain rewrites it):\n%s", name, out, file, want)
	}
}

// plainReports are a report with nothing needing attention and one with findings needing it, an
// artifact not audited, a gate that fails, an expired allowance and an override.
func plainReports() map[string]Report {
	notAff := &VEX{Status: VEXNotAffected}
	ok := Report{Project: "notes", Version: "1.0.0", Revision: 1, Channel: "stable", OSLeftOut: true,
		Again: "notes-stow audit --dir /srv/notes", GateNote: "published by Stowage 0.66.0, before releases recorded their gate", Subjects: []Subject{
			{Name: "api", Owner: "project", Findings: []Finding{
				{ID: "CVE-1", Severity: Unknown, Package: "zlib", Version: "1", Type: "deb", State: "not-fixed"},
				{ID: "CVE-2", Severity: Critical, Package: "zlib", Version: "1", Type: "deb", State: "not-fixed"},
				{ID: "CVE-3", Severity: Low, Package: "bash", Version: "5", Type: "deb", State: "not-fixed"},
				{ID: "CVE-4", Severity: Medium, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.1"}},
				{ID: "CVE-10", Severity: Unknown, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.1"}},
				{ID: "GO-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"}, VEX: notAff},
				{ID: "CVE-5", Severity: High, Package: "tar", Version: "1", Type: "deb", State: "wont-fix"},
			}},
			{Name: "front", Owner: "stowage", Findings: []Finding{
				{ID: "CVE-6", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"},
					Accepted: &Accepted{Reason: "r", Expires: "2027-02-01"}},
			}},
			{Name: "backup", Owner: "stowage", Findings: []Finding{}},
		}}
	att := Report{Project: "notes", Version: "1.0.0", Revision: 1, Channel: "beta", Tag: "beta-1.0.0", DBBuilt: "2026-12-01",
		Gate: &ReleaseGate{FailOn: "high", FixableOnly: true, Override: "a hotfix",
			Expired: []Allowance{{ID: "CVE-0", Artifact: "api", Reason: "old", Expires: "2026-01-01"}}},
		Subjects: []Subject{
			{Name: "installer", Platform: "darwin/arm64", Owner: "stowage", Error: "no SBOM"},
			{Name: "front", Owner: "stowage", Findings: []Finding{
				{ID: "GO-2", Severity: Critical, Package: "stdlib", Version: "go1.24.1", Type: "go-module", Fixed: []string{"1.24.2"},
					Aliases:     []string{"CVE-2026-100", "GHSA-aaaa-bbbb-cccc"},
					Description: "net/http: a request smuggling flaw lets a crafted chunked body reach the next request on a kept-alive connection"},
				{ID: "GO-4", Severity: Negligible, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.3.0"}, Path: "/usr/bin/caddy"},
				{ID: "CVE-12", Severity: High, Package: "musl", Version: "1.2", Type: "apk", Fixed: []string{"1.3"},
					Accepted: &Accepted{Reason: "r", Expires: "2027-03-01"}},
			}},
			{Name: "api", Owner: "project", Findings: []Finding{
				{ID: "CVE-9", Severity: Medium, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.1"}},
				{ID: "CVE-8", Severity: High, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.2"},
					Description: "curl: a heap overflow\n  in SOCKS5"},
				{ID: "GHSA-9", Severity: Medium, Package: "curl", Version: "8", Type: "deb", State: "wont-fix", Aliases: []string{"GO-9"}},
				{ID: "CVE-7", Severity: Low, Package: "bash", Version: "5", Type: "deb", State: "not-fixed"},
				// One advisory in one module found in two files: one row of the table.
				{ID: "GO-5", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"},
					Path: "/usr/bin/api", VEX: &VEX{Status: VEXNotAffected}, Aliases: []string{"CVE-2026-5"}},
				{ID: "GO-5", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"},
					Path: "/usr/bin/worker", VEX: &VEX{Status: VEXNotAffected}, Aliases: []string{"CVE-2026-5"}, Description: "x/net: html parsing loops"},
			}},
		}}
	att.SetFails(att.GateVerdict())
	// A cell holding a newline (an allowance's reason as a YAML block, an error) is a line more in
	// the table.
	multi := att
	multi.Subjects = append([]Subject{{Name: "web", Owner: "project", Error: "unreadable:\nsecond line"}}, att.Subjects...)
	multi.Subjects = append(multi.Subjects, Subject{Name: "postgres", Owner: "project", Findings: []Finding{
		{ID: "CVE-20", Severity: High, Package: "zlib", Version: "1", Type: "deb", Fixed: []string{"2"},
			Accepted: &Accepted{Reason: "line one\nhigh risk, line two", Expires: "2027-01-01"}},
	}})
	return map[string]Report{"audit-ok": ok, "audit-attention": att, "audit-multiline": multi}
}

func TestPlainAuditPrintIsUnchanged(t *testing.T) {
	t.Parallel()
	for name, r := range plainReports() {
		var b, all strings.Builder
		if err := r.Print(&b); err != nil {
			t.Fatal(err)
		}
		plainGolden(t, name, b.String())
		if err := r.PrintAll(&all); err != nil {
			t.Fatal(err)
		}
		plainGolden(t, name+"-all", all.String())
	}
}

// Styled, the print holds the plain text, escapes aside: styles only wrap what Print says.
func TestStyledAuditPrintIsThePlainTextStyled(t *testing.T) {
	t.Parallel()
	for name, r := range plainReports() {
		for what, f := range map[string][2]func(io.Writer) error{
			"print": {r.Print, func(w io.Writer) error { return r.PrintTo(ui.Printer{W: w, On: true}) }},
			"all":   {r.PrintAll, func(w io.Writer) error { return r.PrintAllTo(ui.Printer{W: w, On: true}) }},
		} {
			var plain, styled strings.Builder
			if err := f[0](&plain); err != nil {
				t.Fatal(err)
			}
			if err := f[1](&styled); err != nil {
				t.Fatal(err)
			}
			if got := ansi.Strip(styled.String()); got != plain.String() || got == styled.String() {
				t.Errorf("%s %s: styled, stripped:\n%s\nwant\n%s", name, what, got, plain.String())
			}
		}
	}
}

// audit --all styled: each row's first line is styled, an artifact not audited as an error, a
// finding by its severity; a cell's further lines are left as they are, whatever they start with.
func TestStyledPrintAllStylesEachRowsFirstLine(t *testing.T) {
	t.Parallel()
	r := plainReports()["audit-multiline"]
	var b strings.Builder
	if err := r.PrintAllTo(ui.Printer{W: &b, On: true}); err != nil {
		t.Fatal(err)
	}
	styledLine := func(has string) bool {
		t.Helper()
		for _, l := range strings.Split(b.String(), "\n") {
			if strings.Contains(ansi.Strip(l), has) {
				return strings.HasPrefix(l, "\x1b[")
			}
		}
		t.Fatalf("no line holds %q:\n%s", has, b.String())
		return false
	}
	for has, styled := range map[string]bool{"unreadable:": true, "second line": false, "no SBOM": true, "CVE-20": true, "high risk, line two": false, "CVE-9": true} {
		if got := styledLine(has); got != styled {
			t.Errorf("the line of %q styled: %v, want %v", has, got, styled)
		}
	}
}
