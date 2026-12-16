package sbom

import (
	"cmp"
	"slices"
	"strings"

	"github.com/norvexlabs/stowage/internal/ui"
)

// advisory is a row of a module's advisory table: one advisory in one package (a version of a
// type), counted once across the files and the artifacts of the module that hold it, at the
// highest severity and the heaviest standing of its copies.
type advisory struct {
	f   Finding
	st  standing
	sev Severity
}

// advise counts f, at standing st, in m's advisory table.
func (m *module) advise(f Finding, st standing) {
	k := [4]string{f.ID, f.Package, f.Version, f.Type}
	a := m.advs[k]
	if a == nil {
		m.advs[k] = &advisory{f: f, st: st, sev: f.Severity}
		return
	}
	a.sev = max(a.sev, f.Severity)
	aliases, about := slices.Sorted(slices.Values(union(a.f.Aliases, f.Aliases))), cmp.Or(a.f.Description, f.Description)
	if weight[st] > weight[a.st] {
		a.f, a.st = f, st
	}
	a.f.Aliases, a.f.Description = aliases, about
}

// union is a's strings and b's not in a.
func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// descriptionRunes is where a plain advisory table, and audit --all, cut a description; a styled
// table cuts it to fit the terminal (descriptionFits), no shorter than minDescription.
const (
	descriptionRunes = 80
	minDescription   = 20
)

// advisoryHeaders are the columns of a module's advisory table.
var advisoryHeaders = []string{"SEVERITY", "ADVISORY", "CVE", "PACKAGE", "INSTALLED", "FIX", "STANDING", "DESCRIPTION"}

// cveText is the CVEs a finding's advisory aliases, "-" when its id is a CVE or it aliases none.
func cveText(f Finding) string {
	if strings.HasPrefix(f.ID, "CVE-") {
		return "-"
	}
	var cves []string
	for _, a := range f.Aliases {
		if strings.HasPrefix(a, "CVE-") {
			cves = append(cves, a)
		}
	}
	if len(cves) == 0 {
		return "-"
	}
	return strings.Join(cves, ", ")
}

// fixCell is a finding's fix in a table: the versions that fix it, else "won't fix" or "no fix yet".
func fixCell(f Finding) string {
	if f.Fixable() {
		return strings.Join(f.Fixed, ", ")
	}
	return fixText(f)
}

// standingCell is a row's standing: attention, accepted until its date, not affected, else "-"
// (the FIX column says the rest).
func standingCell(a *advisory) string {
	switch a.st {
	case attention:
		return "attention"
	case accepted:
		return "accepted until " + a.f.Accepted.Expires
	case notAffected:
		return "not affected"
	}
	return "-"
}

// oneLine is text on one line, cut at n runes with "…" when longer; "-" when empty.
func oneLine(text string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return "-"
	}
	if r := []rune(text); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return text
}

// table writes m's advisory table, indented under its block: a row per advisory and package,
// the most severe first, then by id, package and version. Plain, each description is cut at
// descriptionRunes. Styled, it is cut to fit the terminal, and the cells are coloured: the
// severity in its style (severityStyle), the advisory bold, the CVEs dim, a fix as a success and
// none dim, the standing as an error when it needs attention, a warning when accepted, else dim.
func (m *module) table(b *strings.Builder, st ui.Printer) {
	if len(m.advs) == 0 {
		return
	}
	advs := make([]*advisory, 0, len(m.advs))
	for _, a := range m.advs {
		advs = append(advs, a)
	}
	slices.SortFunc(advs, func(x, y *advisory) int {
		return cmp.Or(cmp.Compare(y.sev, x.sev), cmp.Compare(x.f.ID, y.f.ID), cmp.Compare(x.f.Package, y.f.Package),
			cmp.Compare(x.f.Version, y.f.Version), cmp.Compare(x.f.Type, y.f.Type))
	})
	rows := make([][]string, len(advs))
	for i, a := range advs {
		rows[i] = []string{plainSeverity(a.sev), a.f.ID, cveText(a.f), a.f.Package, a.f.Version, fixCell(a.f), standingCell(a), a.f.Description}
	}
	const indent = "  "
	n := descriptionRunes
	if w := st.Width(); w > 0 {
		n = descriptionFits(w-len(indent), rows)
	}
	for i, a := range advs {
		r := rows[i]
		r[7] = oneLine(r[7], n)
		r[0], r[1], r[2] = severityStyle(st, a.sev, r[0]), st.Bold(r[1]), st.Dim(r[2])
		if a.f.Fixable() {
			r[5] = st.OK(r[5])
		} else {
			r[5] = st.Dim(r[5])
		}
		switch a.st {
		case attention:
			r[6] = st.Error(r[6])
		case accepted:
			r[6] = st.Warn(r[6])
		default:
			r[6] = st.Dim(r[6])
		}
	}
	var t strings.Builder
	_ = ui.Printer{W: &t, On: st.On}.Table(advisoryHeaders, rows)
	for _, l := range strings.SplitAfter(t.String(), "\n") {
		if l != "" {
			b.WriteString(indent + l)
		}
	}
}

// descriptionFits is how many runes of a description fit on a line width columns wide after the
// other columns of rows (each padded as the table pads it), no fewer than minDescription.
func descriptionFits(width int, rows [][]string) int {
	used := 0
	for c := range len(advisoryHeaders) - 1 {
		w := len([]rune(advisoryHeaders[c]))
		for _, r := range rows {
			w = max(w, len([]rune(r[c])))
		}
		used += w + 2
	}
	return max(width-used, minDescription)
}
