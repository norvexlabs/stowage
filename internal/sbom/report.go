package sbom

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/norvexlabs/stowage/internal/ui"
)

// Severity is a finding's, as grype rates it; ordered, Unknown lowest.
type Severity int

const (
	Unknown Severity = iota
	Negligible
	Low
	Medium
	High
	Critical
)

var severityNames = []string{"unknown", "negligible", "low", "medium", "high", "critical"}

func (s Severity) String() string {
	if s < 0 || int(s) >= len(severityNames) {
		return "unknown"
	}
	return severityNames[s]
}

func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

func (s *Severity) UnmarshalText(b []byte) error { *s = ParseSeverity(string(b)); return nil }

// ParseSeverity reads grype's name of a severity, in any case; another is Unknown.
func ParseSeverity(name string) Severity {
	if i := slices.Index(severityNames, strings.ToLower(name)); i >= 0 {
		return Severity(i)
	}
	return Unknown
}

// FailOn reads --fail-on: a severity's name, or "none".
func FailOn(name string) (Severity, bool, error) {
	if name == "none" {
		return 0, false, nil
	}
	i := slices.Index(severityNames, strings.ToLower(name))
	if i < 1 {
		return 0, false, fmt.Errorf("--fail-on %q: none, %s", name, strings.Join(severityNames[1:], ", "))
	}
	return Severity(i), true, nil
}

// Finding is a vulnerability grype matched to a package.
type Finding struct {
	ID       string   `json:"id"`
	Severity Severity `json:"severity"`
	Package  string   `json:"package"`
	Version  string   `json:"version"`
	Type     string   `json:"type"`
	Fixed    []string `json:"fixed_in,omitempty"`
	// Source is the source package the distribution builds Package from, when grype names one
	// other than Package (a kernel's binary packages, busybox's applets): the printed verdict
	// counts an advisory once per source package.
	Source string `json:"source,omitempty"`
	// State is the vulnerability database's word on a fix (FixStates): "fixed" (Fixed names the
	// versions), "not-fixed" (none published yet), "wont-fix" (the maintainer declines one) or
	// "unknown".
	State string `json:"fix_state"`
	// Path is the file the SBOM says the package was found in (a Go module's binary), when it
	// says: a package found in several files is a finding per file. An OS package database's
	// package (a deb, an apk) has none: it is one finding.
	Path string `json:"path,omitempty"`
	// VEX is what the artifact's VEX says of a Go module's finding in Path (ApplyVEX): affected,
	// or not affected because the binary does not link its vulnerable code; absent when it says
	// nothing of it.
	VEX *VEX `json:"vex,omitempty"`
	// Accepted is the allowance of the release's gate record that accepts the finding, in force
	// when the audit ran (ApplyGate): the gate's verdict (GateVerdict) leaves it out, an audit at
	// the operator's own level (Failed) does not.
	Accepted *Accepted `json:"accepted,omitempty"`
	// Aliases are the other ids of the advisory (a GHSA's or a GO-'s CVE), as the vulnerability
	// database relates them, sorted; absent when it relates none.
	Aliases []string `json:"aliases,omitempty"`
	// Description is the database's description of the advisory (its own, else a related one's),
	// as the database says it; absent when it has none.
	Description string `json:"description,omitempty"`
}

// IsAccepted: the release's gate accepts f (Accepted).
func (f Finding) IsAccepted() bool { return f.Accepted != nil }

// gateCounts: the release's gate counts f: neither said not affected by the artifact's VEX nor
// accepted by the gate.
func (f Finding) gateCounts() bool { return !f.NotAffected() && !f.IsAccepted() }

// counts: f counts toward the totals and an audit's own level: not said not affected by the
// artifact's VEX (accepted by the release's gate or not).
func (f Finding) counts() bool { return !f.NotAffected() }

func sortFindings(f []Finding) {
	slices.SortStableFunc(f, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(b.Severity, a.Severity), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Package, b.Package), cmp.Compare(a.Version, b.Version),
			cmp.Compare(a.Type, b.Type), cmp.Compare(a.Path, b.Path))
	})
}

// Subject is one artifact of the release audited: its SBOM's findings, or why it has none.
type Subject struct {
	Name string `json:"name"` // the image key, installer or os
	// Platform is an image's platform in its artifact's index (the installer's other images);
	// absent for the artifact itself.
	Platform string    `json:"platform,omitempty"`
	Owner    string    `json:"owner"` // who fixes its findings: "project" or "stowage" (Owner)
	Digest   string    `json:"digest"`
	Error    string    `json:"error,omitempty"`
	Findings []Finding `json:"findings"`
	// disk: the subject is a disk of the OS bundle, whose findings the gate's allowances name
	// under os (allowName).
	disk bool
}

// allowName is the artifact an allowance names the subject's findings by: its name, but os for a
// disk, which carries its bundle's SBOM.
func (s Subject) allowName() string {
	if s.disk {
		return "os"
	}
	return s.Name
}

// Label names the subject for people: its name, and its platform when it has one.
func (s Subject) Label() string { return label(s.Name, s.Platform) }

// label is name, with platform in parentheses when there is one.
func label(name, platform string) string {
	if platform == "" {
		return name
	}
	return name + " (" + platform + ")"
}

// Report is an audit of one release.
type Report struct {
	Project  string `json:"project"`
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	Channel  string `json:"channel"`
	Tag      string `json:"tag"` // the release manifest's
	DBBuilt  string `json:"db_built,omitempty"`
	// Gate is the release's audit gate, read from its record (ApplyGate); absent when the
	// release carries none.
	Gate     *ReleaseGate `json:"gate,omitempty"`
	Subjects []Subject    `json:"subjects"`
	// OS: the report is of the VM's OS alone (audit --os); OSLeftOut: the release carries a VM OS
	// this report, of the rest, leaves out. Neither is in --json, which lists the subjects read.
	OS        bool `json:"-"`
	OSLeftOut bool `json:"-"`
	// GateNote is why the release's gate record is not applied (Gate nil): it carries none, or it
	// could not be read (GateOf). Printed in the verdict, not in --json.
	GateNote string `json:"-"`
	// Fails is why the run fails, its verdict at --fail-on (Verdict, GateVerdict), set before
	// the report is printed: the verdict a person reads never says OK of a run that exits 1.
	Fails string `json:"-"`
	// GateRun: the run judges by the release's gate (--fail-on gate), whose line then says the
	// run's exit status rather than how the gate would judge now.
	GateRun bool `json:"-"`
	// Again is the command line that ran the audit, as its user typed it but --all, --json,
	// --sarif and --fail-on (AuditAgain): the print's hints add a flag to it.
	Again string `json:"-"`
}

// SetFails records err, the run's verdict (Verdict, GateVerdict), for the print; nil fails nothing.
func (r *Report) SetFails(err error) {
	r.Fails = ""
	if err != nil {
		r.Fails = strings.TrimPrefix(err.Error(), "audit: ")
	}
}

// Counts are the distinct findings by severity, but those the artifact's VEX says are not
// affected: one in several artifacts (a bundle and its disks share their SBOM) counts once.
func (r Report) Counts() map[Severity]int {
	return r.count(Finding.counts)
}

// count is Counts of the findings keep holds.
func (r Report) count(keep func(Finding) bool) map[Severity]int {
	n := map[Severity]int{}
	seen := map[[4]string]bool{}
	for _, s := range r.Subjects {
		for _, f := range s.Findings {
			if !keep(f) {
				continue
			}
			k := [4]string{f.ID, f.Package, f.Version, f.Type}
			if !seen[k] {
				seen[k] = true
				n[f.Severity]++
			}
		}
	}
	return n
}

// Failed: a subject could not be audited (no SBOM by a trusted key, or no scan), or a finding is
// at or above min (when on) that the artifact's VEX does not say is not affected — one the
// release's gate accepted included: min is the operator's own level.
func (r Report) Failed(min Severity, on bool) bool { return r.failed(min, on, false, Finding.counts) }

// failed is Failed, counting fixable findings alone when fixableOnly, and those counts holds.
func (r Report) failed(min Severity, on, fixableOnly bool, counts func(Finding) bool) bool {
	for _, s := range r.Subjects {
		if s.Error != "" {
			return true
		}
		for _, f := range s.Findings {
			if on && f.Severity >= min && counts(f) && (!fixableOnly || f.Fixable()) {
				return true
			}
		}
	}
	return false
}

// Verdict is the audit's failure: an artifact not audited, or a finding at or above min (when on).
func (r Report) Verdict(min Severity, on bool) error {
	if !r.Failed(min, on) {
		return nil
	}
	var not []string
	for _, s := range r.Subjects {
		if s.Error != "" {
			not = append(not, s.Label())
		}
	}
	if len(not) > 0 {
		return fmt.Errorf("audit: not audited: %s", strings.Join(not, ", "))
	}
	return fmt.Errorf("audit: vulnerabilities at or above %s", min)
}

// GateVerdict is Verdict at the release's gate (Gate): its level, fixable findings alone when it
// counts those alone; an error when the report read no gate record.
func (r Report) GateVerdict() error {
	if r.Gate == nil {
		return errors.New("audit: the release records no audit gate")
	}
	min, on := Severity(0), false
	if r.Gate.FailOn != "none" {
		var err error
		if min, on, err = FailOn(r.Gate.FailOn); err != nil {
			return err
		}
	}
	if !r.failed(min, on, r.Gate.FixableOnly, Finding.gateCounts) {
		return nil
	}
	if err := r.Verdict(Severity(0), false); err != nil {
		return err // an artifact not audited
	}
	what := "vulnerabilities"
	if r.Gate.FixableOnly {
		what = "fixable vulnerabilities"
	}
	return fmt.Errorf("audit: %s at or above %s, which the release's gate refuses", what, min)
}

// JSON writes r as JSON.
func (r Report) JSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

// PrintAll writes r for a terminal in full (audit --all): every finding by severity, highest
// first, with the CVEs its advisory aliases and its description, then a summary.
func (r Report) PrintAll(w io.Writer) error { return r.PrintAllTo(ui.Printer{W: w}) }

// PrintAllTo is PrintAll on p's writer, styled when p is: each finding's severity in its style
// (severityStyle), an artifact not audited as an error. The columns are laid out on the plain
// text, so they line up as PrintAll's.
func (r Report) PrintAllTo(st ui.Printer) error {
	w := st.W
	// A VM's OS carries its release without a channel: what is not known is left out.
	about := []string{fmt.Sprintf("revision %d", r.Revision)}
	for _, s := range []string{r.Channel, r.Tag} {
		if s != "" {
			about = append(about, s)
		}
	}
	head := fmt.Sprintf("%s %s (%s)", r.Project, r.Version, strings.Join(about, ", "))
	if r.DBBuilt != "" {
		head += ", vulnerability database built " + r.DBBuilt
	}
	fmt.Fprintln(w, st.Heading(head))
	r.gateLines(w, st)
	r.notes(w, st)
	type row struct {
		subject string
		f       Finding
	}
	var rows []row
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	// Each row's lines, in the order written: a cell may hold a newline (an allowance's reason, an
	// error), so a row is one line or more. Its first line is styled: an error for a subject not
	// audited (sev -1), else its severity, which starts it.
	type span struct {
		sev   Severity
		lines int
	}
	var spans []span
	put := func(sev Severity, line string) {
		fmt.Fprint(tw, line)
		spans = append(spans, span{sev, strings.Count(line, "\n")})
	}
	for _, s := range r.Subjects {
		if s.Error != "" {
			put(-1, fmt.Sprintf("%s\t%s\tnot audited: %s\n", s.Label(), s.Digest, s.Error))
		}
		for _, f := range s.Findings {
			rows = append(rows, row{s.Label(), f})
		}
	}
	slices.SortStableFunc(rows, func(a, b row) int {
		return cmp.Or(cmp.Compare(b.f.Severity, a.f.Severity), cmp.Compare(a.subject, b.subject), cmp.Compare(a.f.ID, b.f.ID))
	})
	for _, x := range rows {
		// The description, when the database gives one, ends the row's first line: a reason's
		// further lines follow it.
		line := fmt.Sprintf("%s\t%s\t%s\t%s\t%s %s (%s)%s\t%s%s\n", x.f.Severity, x.subject, x.f.ID, cveText(x.f), x.f.Package, x.f.Version, x.f.Type, inText(x.f), fixText(x.f), vexText(x.f)+acceptedText(x.f))
		if x.f.Description != "" {
			line = strings.Replace(line, "\n", "\t"+oneLine(x.f.Description, descriptionRunes)+"\n", 1)
		}
		put(x.f.Severity, line)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	// Plain, the table as laid out; styled, each row's lines (spans), its lines past the first
	// as they are.
	lines := []string{table.String()}
	if st.On {
		lines = strings.SplitAfter(table.String(), "\n")
	}
	at, left := -1, 0
	for _, l := range lines {
		if st.On && l != "" {
			if left == 0 && at+1 < len(spans) {
				at++
				left = spans[at].lines
				if sev := spans[at].sev; sev < 0 {
					l = st.Error(strings.TrimSuffix(l, "\n")) + "\n"
				} else if word := sev.String(); strings.HasPrefix(l, word) {
					l = severityStyle(st, sev, word) + strings.TrimPrefix(l, word)
				}
			}
			left--
		}
		if _, err := io.WriteString(w, l); err != nil {
			return err
		}
	}
	accepted := ""
	if r.Gate != nil {
		accepted = "; of which the release's gate accepted: " + countText(r.count(Finding.IsAccepted))
	}
	_, err := fmt.Fprintf(w, "%d artifacts, vulnerabilities: %s%s\n", len(r.Subjects), countText(r.Counts()), accepted)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	// Who fixes what: the project's images, or what Stowage supplies; each side's counts split
	// between the findings a published version fixes, those none does yet, those whose
	// maintainer declines a fix, and those the artifact's VEX says are not affected (their binary
	// does not link the vulnerable code), which the first three leave out, and, when the release
	// records its gate, how many of the first three the gate accepts.
	for _, side := range []struct{ owner, label string }{{"project", "the project's"}, {"stowage", "Stowage's"}} {
		var sub Report
		for _, s := range r.Subjects {
			if s.Owner == side.owner {
				sub.Subjects = append(sub.Subjects, s)
			}
		}
		fix := sub.only(func(f Finding) bool { return f.Fixable() })
		yet := sub.only(func(f Finding) bool { return !f.Fixable() && f.State != "wont-fix" })
		wont := sub.only(func(f Finding) bool { return !f.Fixable() && f.State == "wont-fix" })
		gate := ""
		if r.Gate != nil {
			gate = "; of which the release's gate accepted " + countText(sub.count(Finding.IsAccepted))
		}
		if _, err := fmt.Fprintf(w, "  %s: fixable %s; no fix yet %s; won't fix %s; not affected (code not linked) %s%s\n", side.label,
			countText(fix.Counts()), countText(yet.Counts()), countText(wont.Counts()), countText(sub.count(Finding.NotAffected)), gate); err != nil {
			return err
		}
	}
	return nil
}

// only is r with the findings keep holds alone.
func (r Report) only(keep func(Finding) bool) Report {
	var out Report
	for _, s := range r.Subjects {
		s.Findings = slices.DeleteFunc(slices.Clone(s.Findings), func(f Finding) bool { return !keep(f) })
		out.Subjects = append(out.Subjects, s)
	}
	return out
}

// countText is counts by severity, highest first, or "none".
func countText(n map[Severity]int) string {
	var parts []string
	for s := Critical; s >= Unknown; s-- {
		if n[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n[s], s))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// Stowage's artifacts in a release: the images Stowage builds from its own recipes (front, backup,
// chown, audit) and the installer. Every other subject is the project's, the OS bundle and its
// disks included: the project's pins (shapes.kairos's base and kairos_init) decide what they hold.
var StowageSubjects = []string{"front", "backup", "chown", Key, "installer"}

// Owner is who fixes a subject's findings: "stowage" for what Stowage supplies, else "project".
func Owner(subject string) string {
	if slices.Contains(StowageSubjects, subject) {
		return "stowage"
	}
	return "project"
}

// Fixable: a fixed version of the package is published.
func (f Finding) Fixable() bool { return len(f.Fixed) > 0 }

// FixStates are the words a finding's State takes, the most hopeful first: when two matches of
// one finding disagree, the first wins (a fix one source knows of is never hidden by another's
// refusal).
var FixStates = []string{"fixed", "not-fixed", "wont-fix", "unknown"}

// fixState is grype's fix state as a FixStates word: another, or none, is "unknown".
func fixState(s string) string {
	if s = strings.ToLower(s); slices.Contains(FixStates, s) {
		return s
	}
	return "unknown"
}

// fixText says a finding's fix for people: the versions that fix it, "won't fix" when its
// maintainer declines one, else "no fix yet".
func fixText(f Finding) string {
	switch {
	case f.Fixable():
		return "fixed in " + strings.Join(f.Fixed, ", ")
	case f.State == "wont-fix":
		return "won't fix"
	}
	return "no fix yet"
}

// vexText says what the artifact's VEX says of a finding, when it says.
func vexText(f Finding) string {
	switch {
	case f.NotAffected():
		return "; not affected: code not linked"
	case f.VEX != nil && f.VEX.Status == VEXAffected:
		return "; affected: code linked"
	}
	return ""
}

// acceptedText says which allowance of the release's gate accepts a finding, when one does.
func acceptedText(f Finding) string {
	if f.Accepted == nil {
		return ""
	}
	return fmt.Sprintf("; accepted until %s: %s", f.Accepted.Expires, strings.TrimSpace(f.Accepted.Reason))
}

// gateText says what a release's gate refuses: the severities from its level up, fixable
// findings alone when it counts those alone.
func gateText(g ReleaseGate) string {
	min, on, err := FailOn(g.FailOn)
	if err != nil || !on {
		return "refuses no finding"
	}
	var levels []string
	for s := min; s <= Critical; s++ {
		levels = append(levels, s.String())
	}
	words := levels[0]
	if n := len(levels); n > 1 {
		words = strings.Join(levels[:n-1], ", ") + " or " + levels[n-1]
	}
	if g.FixableOnly {
		words = "fixable " + words
	}
	return "refuses " + words + " findings"
}

// inText names the file a finding's package was found in, when the SBOM says.
func inText(f Finding) string {
	if f.Path == "" {
		return ""
	}
	return " in " + f.Path
}
