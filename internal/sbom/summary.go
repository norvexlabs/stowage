package sbom

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/norvexlabs/stowage/internal/ui"
)

// A finding's standing in the printed verdict (Print), the first that holds: not affected (the
// artifact's VEX), accepted by the release's gate, fixable at high or above (it needs attention),
// fixable and not rated yet, fixable lower, its maintainer declining a fix, no fix published yet.
type standing int

const (
	notAffected standing = iota
	accepted
	attention
	fixableUnrated
	fixableLower
	wontFix
	noFix
)

// standingOf is f's standing.
func standingOf(f Finding) standing {
	switch {
	case f.NotAffected():
		return notAffected
	case f.IsAccepted():
		return accepted
	case f.Fixable() && f.Severity >= High:
		return attention
	case f.Fixable() && f.Severity == Unknown:
		return fixableUnrated
	case f.Fixable():
		return fixableLower
	case f.State == "wont-fix":
		return wontFix
	}
	return noFix
}

// weight orders standings for a finding in several artifacts (a bundle and its disks share their
// SBOM, a module two binaries link, a source package several binary packages): it counts once, at
// the heaviest of its copies'.
var weight = map[standing]int{attention: 6, fixableLower: 5, fixableUnrated: 4, noFix: 3, wontFix: 2, accepted: 1, notAffected: 0}

// sourceOf is the package a finding is counted under for people: the source package its
// distribution builds it from (a kernel's binary packages, busybox's applets), else its own.
func sourceOf(f Finding) string { return cmp.Or(f.Source, f.Package) }

// counted is what the printed verdict counts once: an advisory in a source package (sourceOf) of
// a package type. The machine report (--json) and --all keep each binary package and file.
func counted(f Finding) [3]string { return [3]string{f.ID, sourceOf(f), f.Type} }

// plainSeverity says a severity for people: grype's "unknown" is a finding not rated yet.
func plainSeverity(s Severity) string {
	if s == Unknown {
		return "not rated yet"
	}
	return s.String()
}

// styledCounts is counts by severity, highest first, in plain words, each severity's count in its
// style (severityStyle) when st is styled.
func styledCounts(st ui.Printer, n map[Severity]int) string {
	var parts []string
	for s := Critical; s >= Unknown; s-- {
		if n[s] > 0 {
			parts = append(parts, severityStyle(st, s, fmt.Sprintf("%d %s", n[s], plainSeverity(s))))
		}
	}
	return strings.Join(parts, ", ")
}

// eachLine is text with style applied to each of its lines apart: a style given several lines
// pads them to one width.
func eachLine(text string, style func(string) string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = style(l)
	}
	return strings.Join(lines, "\n")
}

// severityStyle is text in the style of severity s: critical and high as errors, medium as a
// warning, the lower ones and those not rated dimmed.
func severityStyle(st ui.Printer, s Severity, text string) string {
	switch {
	case s >= High:
		return st.Error(text)
	case s == Medium:
		return st.Warn(text)
	}
	return st.Dim(text)
}

// fixWords says where a component's fix is: a Go module's (or Go's own) build, or upstream.
// Advisories that different versions fix are named with theirs: each version is needed.
func fixWords(typ, pkg string, fixes []fixGroup) string {
	v := fixes[0].versions
	if len(fixes) > 1 {
		parts := make([]string, len(fixes))
		for i, g := range fixes {
			parts[i] = g.versions + " (" + strings.Join(g.ids, ", ") + ")"
		}
		v = strings.Join(parts, ", ")
	}
	switch {
	case pkg == "stdlib":
		return "fixed when built with Go " + v
	case typ == "go-module":
		return "fixed when built with " + pkg + " " + v
	}
	return "a fix exists upstream (" + v + ")"
}

// component is a source package (one version, one type) of one module with findings that need
// attention: the binary packages built from it are one line.
type component struct {
	src, version, typ string
	pkgs              []string // its binary packages, distinct
	in                []string // where it is found, the subjects' labels
	ids               []string // its advisories, distinct
	sev               map[Severity]int
	top               Severity
	fixes             []fixGroup
}

// name says the component for people: the package and its type, or the source package and the
// binary packages built from it (the first three, and how many more).
func (c *component) name() string {
	if len(c.pkgs) == 1 && c.pkgs[0] == c.src {
		return fmt.Sprintf("%s %s (%s)", c.src, c.version, c.typ)
	}
	pkgs := slices.Sorted(slices.Values(c.pkgs))
	if len(pkgs) > 4 {
		pkgs = append(pkgs[:3], fmt.Sprintf("%d more", len(c.pkgs)-3))
	}
	return fmt.Sprintf("%s %s (%s)", c.src, c.version, strings.Join(pkgs, ", "))
}

// fixGroup is the advisories of a component that the same versions fix (any one of them: a
// fixed version per branch), in the order first met.
type fixGroup struct {
	versions string // the versions, " or " between them, as the finding names them
	ids      []string
}

// fix adds f's advisory to the group of its fixed versions.
func (c *component) fix(f Finding) {
	v := strings.Join(f.Fixed, " or ")
	for i := range c.fixes {
		if c.fixes[i].versions == v {
			c.fixes[i].ids = append(c.fixes[i].ids, f.ID)
			return
		}
	}
	c.fixes = append(c.fixes, fixGroup{versions: v, ids: []string{f.ID}})
}

// module is one artifact of the release as the operator sees it: an image, the front, the
// backup, the installer (its platforms one module), or the VM's OS (its bundle and disks one
// module). Its findings are counted once each (counted), at their heaviest standing among its
// subjects.
type module struct {
	name, whose, action string
	labels              []string // its subjects' labels, distinct
	notAudited          []string // "<label>: not audited: <why>", one per subject not read
	audited             int      // its subjects read
	best                map[[3]string]standing
	sev                 map[[3]string]Severity
	order               [][3]string
	comps               []*component
	byComp              map[[3]string]*component
	expiry              string // the earliest date an acceptance of its findings ends
	advs                map[[4]string]*advisory
}

// moduleOf names s's module for people, whose it is, and what fixes a finding in it.
func moduleOf(s Subject) (name, whose, action string) {
	switch {
	case s.Name == "os" || s.disk:
		return "the VM's OS", "the OS bundle and its disks: its base (the project's shapes.kairos pins) and the packages Stowage adds",
			"a newer base pin or Stowage release, then a ship"
	case s.Owner == "stowage":
		return s.Name, "built by Stowage", "a Stowage release that fixes it, then a ship"
	}
	return s.Name, "the project's image", "rebuild it with the fix, then a ship"
}

// add counts s's findings in m.
func (m *module) add(s Subject) {
	if !slices.Contains(m.labels, s.Label()) {
		m.labels = append(m.labels, s.Label())
	}
	if s.Error != "" {
		m.notAudited = append(m.notAudited, fmt.Sprintf("%s: not audited: %s", s.Label(), s.Error))
		return
	}
	m.audited++
	for _, f := range s.Findings {
		k := counted(f)
		st := standingOf(f)
		if prev, seen := m.best[k]; !seen {
			m.order = append(m.order, k)
			m.best[k], m.sev[k] = st, f.Severity
		} else if weight[st] > weight[prev] {
			m.best[k] = st
		}
		m.sev[k] = max(m.sev[k], f.Severity)
		if st == accepted && (m.expiry == "" || f.Accepted.Expires < m.expiry) {
			m.expiry = f.Accepted.Expires
		}
		m.advise(f, st)
		if st != attention {
			continue
		}
		ck := [3]string{sourceOf(f), f.Version, f.Type}
		c := m.byComp[ck]
		if c == nil {
			c = &component{src: ck[0], version: f.Version, typ: f.Type, sev: map[Severity]int{}}
			m.byComp[ck] = c
			m.comps = append(m.comps, c)
		}
		if !slices.Contains(c.pkgs, f.Package) {
			c.pkgs = append(c.pkgs, f.Package)
		}
		if !slices.Contains(c.in, s.Label()) {
			c.in = append(c.in, s.Label())
		}
		if !slices.Contains(c.ids, f.ID) {
			c.ids = append(c.ids, f.ID)
			c.sev[f.Severity]++
			c.top = max(c.top, f.Severity)
			c.fix(f)
		}
	}
}

// attention is the distinct findings of m that need the operator's attention, and the most
// severe of them.
func (m *module) attention() (n int, top Severity) {
	for _, k := range m.order {
		if m.best[k] == attention {
			n++
			top = max(top, m.sev[k])
		}
	}
	return n, top
}

// acting: m has something to act on — a finding needing attention, or a subject not read.
func (m *module) acting() bool {
	n, _ := m.attention()
	return n > 0 || len(m.notAudited) > 0
}

// quiet: m has nothing to act on and nothing to watch — every subject read, and no finding but
// those its VEX says are not affected.
func (m *module) quiet() bool {
	if m.acting() {
		return false
	}
	for _, k := range m.order {
		if m.best[k] != notAffected {
			return false
		}
	}
	return true
}

// tally is m's findings counted by standing: their number, by severity, and the source
// packages of those with no fix published yet.
func (m *module) tally() (total map[standing]int, bySev map[standing]map[Severity]int, noFixBy map[string]int) {
	total, bySev, noFixBy = map[standing]int{}, map[standing]map[Severity]int{}, map[string]int{}
	for _, k := range m.order {
		st := m.best[k]
		if bySev[st] == nil {
			bySev[st] = map[Severity]int{}
		}
		bySev[st][m.sev[k]]++
		total[st]++
		if st == noFix {
			noFixBy[k[1]]++
		}
	}
	return total, bySev, noFixBy
}

// The standings a module's findings are counted under, but attention, in the order printed: the
// full block's words (with their counts by severity) and the one line's.
var standingWords = []struct {
	st         standing
	block, one string
}{
	{fixableLower, "fixable, lower severity", "fixable, lower severity"},
	{fixableUnrated, "fixable, not rated yet", "fixable, not rated yet"},
	{noFix, "no fix published yet", "with no fix yet"},
	{wontFix, "no fix coming, its maintainer declines one", "with no fix coming"},
	{accepted, "accepted by the release's gate", "accepted by the gate"},
	{notAffected, "not affected", "not affected"},
}

// print writes m's block: its name, whose it is and its state (what fixes a finding needing
// attention), then each source package needing attention with its fix, each subject not audited,
// its other findings counted by standing, and the table of its advisories.
func (m *module) print(b *strings.Builder, st ui.Printer) {
	n, top := m.attention()
	state := st.OK("OK")
	switch {
	case m.audited == 0:
		state = st.Error("not audited")
	case n > 0:
		verb := "need"
		if n == 1 {
			verb = "needs"
		}
		state = severityStyle(st, top, fmt.Sprintf("%s %s your attention", plural(n, "finding"), verb)) + ": " + m.action
	case len(m.notAudited) > 0:
		state = st.Warn("partly audited")
	case len(m.order) == 0:
		state = st.OK("OK, no known vulnerability")
	}
	fmt.Fprintf(b, "%s, %s: %s\n", st.Heading(m.name), m.whose, state)
	slices.SortStableFunc(m.comps, func(a, b *component) int {
		return cmp.Or(cmp.Compare(b.top, a.top), cmp.Compare(len(b.ids), len(a.ids)), cmp.Compare(a.src, b.src))
	})
	for _, c := range m.comps {
		in := ""
		if len(m.labels) > 1 {
			in = " in " + strings.Join(c.in, ", ")
		}
		fmt.Fprintf(b, "  %s%s: %s (%s), %s\n", c.name(), in,
			plural(len(c.ids), "advisory"), styledCounts(st, c.sev), fixWords(c.typ, c.src, c.fixes))
	}
	for _, s := range m.notAudited {
		fmt.Fprintf(b, "  %s\n", eachLine(s, st.Error))
	}
	total, bySev, noFixBy := m.tally()
	for _, l := range standingWords {
		if total[l.st] == 0 {
			continue
		}
		fmt.Fprintf(b, "  %s: %d", l.block, total[l.st])
		if l.st != fixableUnrated {
			fmt.Fprintf(b, " (%s)", styledCounts(st, bySev[l.st]))
		}
		switch l.st {
		case fixableLower, fixableUnrated:
			fmt.Fprint(b, ": a fix exists: "+m.action)
		case accepted:
			fmt.Fprintf(b, ", the earliest until %s", m.expiry)
		case noFix:
			fmt.Fprint(b, ", "+mostText(noFixBy))
		case notAffected:
			fmt.Fprint(b, ": the artifact's VEX says the vulnerable code is not linked")
		}
		fmt.Fprintln(b)
	}
	m.table(b, st)
}

// line writes m, which needs no attention, on one line: its name, whose it is, OK, and its
// findings counted by standing, the high and critical among them said.
func (m *module) line(b *strings.Builder, st ui.Printer) {
	fmt.Fprintf(b, "%s, %s: %s", st.Heading(m.name), m.whose, st.OK("OK"))
	total, bySev, _ := m.tally()
	for _, l := range standingWords {
		if total[l.st] == 0 {
			continue
		}
		fmt.Fprintf(b, "; %d %s", total[l.st], l.one)
		if l.st == accepted {
			fmt.Fprintf(b, " until %s", m.expiry)
		}
		if top := styledCounts(st, map[Severity]int{Critical: bySev[l.st][Critical], High: bySev[l.st][High]}); top != "" {
			fmt.Fprintf(b, " (%s)", top)
		}
	}
	fmt.Fprintln(b)
}

// mostText names the source packages with the most findings of by: all of them when one, else
// the three with the most.
func mostText(by map[string]int) string {
	pkgs := make([]string, 0, len(by))
	for p := range by {
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 1 {
		return "all in " + pkgs[0]
	}
	slices.SortFunc(pkgs, func(a, b string) int { return cmp.Or(cmp.Compare(by[b], by[a]), cmp.Compare(a, b)) })
	parts := make([]string, 0, 3)
	for _, p := range pkgs[:min(3, len(pkgs))] {
		parts = append(parts, fmt.Sprintf("%s (%d)", p, by[p]))
	}
	return "the most: " + strings.Join(parts, ", ")
}

// Print writes r for a terminal: the verdict first — what needs the operator's attention across
// the release, each distinct finding counted once (an advisory in a source package) — and the
// gate's state, then a block per module (artifact) with something to act on, the most severe
// first: its state and what fixes it, each source package needing attention with its fix, its
// other findings counted by standing, and the table of its advisories (table); then one line per
// other module, and one line naming the
// modules with nothing to act on or watch. A report of one module prints its block whatever it
// holds. PrintAll lists every finding.
func (r Report) Print(w io.Writer) error { return r.PrintTo(ui.Printer{W: w}) }

// PrintTo is Print on p's writer, styled when p is: the verdict and each module's state in the
// colour of what they say, counts in their severity's (severityStyle). Plain, it is Print's text.
func (r Report) PrintTo(st ui.Printer) error {
	w := st.W
	about := []string{fmt.Sprintf("revision %d", r.Revision)}
	for _, s := range []string{r.Channel, r.Tag} {
		if s != "" {
			about = append(about, s)
		}
	}
	head := fmt.Sprintf("%s %s (%s)", r.Project, r.Version, strings.Join(about, ", "))
	if r.OS {
		head += ", the VM's OS"
	}
	if r.DBBuilt != "" {
		head += ", vulnerability database built " + r.DBBuilt
	}
	var b strings.Builder
	fmt.Fprintln(&b, st.Heading(head))

	// The modules, in the report's order; the release's distinct findings at their heaviest
	// standing, for the verdict.
	byName := map[string]*module{}
	var mods []*module
	best := map[[3]string]standing{}
	notAudited, audited := 0, 0
	for _, s := range r.Subjects {
		name, whose, action := moduleOf(s)
		m := byName[name]
		if m == nil {
			m = &module{name: name, whose: whose, action: action, best: map[[3]string]standing{},
				sev: map[[3]string]Severity{}, byComp: map[[3]string]*component{}, advs: map[[4]string]*advisory{}}
			byName[name] = m
			mods = append(mods, m)
		}
		m.add(s)
		if s.Error != "" {
			notAudited++
			continue
		}
		audited++
		for _, f := range s.Findings {
			k := counted(f)
			if prev, seen := best[k]; !seen || weight[standingOf(f)] > weight[prev] {
				best[k] = standingOf(f)
			}
		}
	}
	need := 0
	for _, st := range best {
		if st == attention {
			need++
		}
	}

	// The verdict.
	var what []string
	if need > 0 {
		what = append(what, plural(need, "finding"))
	}
	if notAudited > 0 {
		what = append(what, plural(notAudited, "artifact")+" not audited")
	}
	switch {
	case len(what) == 0 && r.Fails == "":
		fmt.Fprintln(&b, st.OK("OK: nothing needs your attention."))
	case len(what) == 0:
		fmt.Fprintln(&b, "Nothing is fixable at high or critical, and every artifact was audited.")
	default:
		verb := "need"
		if len(what) == 1 && strings.HasPrefix(what[0], "1 ") {
			verb = "needs"
		}
		fmt.Fprintln(&b, st.Error(fmt.Sprintf("%s %s your attention.", strings.Join(what, " and "), verb)))
	}
	if r.Fails != "" {
		fmt.Fprintln(&b, st.Error(fmt.Sprintf("This audit fails (exit 1): %s.", r.Fails)))
	}
	fmt.Fprintf(&b, "  %s audited", plural(audited, "artifact"))
	if len(best) == 0 {
		fmt.Fprint(&b, ", no known vulnerability")
	}
	fmt.Fprintln(&b)
	r.gateLines(&b, st)
	r.notes(&b, st)

	// A block per module with something to act on (or the report's only one): those needing
	// attention first, the most severe first, then those not all audited; then a line per other
	// module, in the report's order, and the quiet ones named on one line.
	var acting, rest, quiet []*module
	for _, m := range mods {
		switch {
		case m.acting() || len(mods) == 1:
			acting = append(acting, m)
		case m.quiet():
			quiet = append(quiet, m)
		default:
			rest = append(rest, m)
		}
	}
	rank := func(m *module) (int, Severity, int) {
		n, top := m.attention()
		if n == 0 {
			return 1, 0, 0
		}
		return 0, top, n
	}
	slices.SortStableFunc(acting, func(a, b *module) int {
		ra, ta, na := rank(a)
		rb, tb, nb := rank(b)
		return cmp.Or(cmp.Compare(ra, rb), cmp.Compare(tb, ta), cmp.Compare(nb, na))
	})
	for _, m := range acting {
		fmt.Fprintln(&b)
		m.print(&b, st)
	}
	if len(rest)+len(quiet) > 0 {
		fmt.Fprintln(&b)
	}
	for _, m := range rest {
		m.line(&b, st)
	}
	if len(quiet) > 0 {
		names, unaffected := make([]string, len(quiet)), 0
		for i, m := range quiet {
			names[i] = m.name
			unaffected += len(m.order)
		}
		fmt.Fprintf(&b, "%s %s", st.OK("nothing to act on:"), strings.Join(names, ", "))
		if unaffected > 0 {
			fmt.Fprintf(&b, " (%s their VEX says are not affected)", plural(unaffected, "finding"))
		}
		fmt.Fprintln(&b)
	}
	if len(best) > 0 {
		fmt.Fprintf(&b, "\n%s\n", st.Dim(fmt.Sprintf("Every finding, each advisory in each file: `%s`.", r.again("--all"))))
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// again is the command line that runs this audit again with flag added: Again's, else the bare
// verb.
func (r Report) again(flag string) string {
	return cmp.Or(r.Again, "audit") + " " + flag
}

// gateLines say the release's gate record when it is applied: what it refuses, whether the
// release was published past it, and whether it passes now — the run's own verdict under
// --fail-on gate (GateRun) — then each allowance of it expired since that matches a finding.
func (r Report) gateLines(w io.Writer, st ui.Printer) {
	g := r.Gate
	if g == nil {
		return
	}
	if r.GateRun {
		fmt.Fprintf(w, "the release's audit gate, run now (--fail-on gate): %s", gateText(*g))
	} else {
		fmt.Fprintf(w, "the release's audit gate (applied): %s", gateText(*g))
	}
	if g.Override != "" {
		fmt.Fprintf(w, "; published past it: %s", g.Override)
	}
	passes := r.GateVerdict() == nil
	switch {
	case r.GateRun && passes:
		fmt.Fprint(w, "; "+st.OK("passes (exit 0)"))
	case r.GateRun:
		fmt.Fprint(w, "; "+st.Error("fails (exit 1)"))
	case passes:
		fmt.Fprint(w, "; "+st.OK("it passes now"))
	default:
		fmt.Fprint(w, "; "+st.Error("it fails now")+" (--fail-on gate exits 1)")
	}
	// The gate judged the whole release at its ship; this run judges what it read.
	switch {
	case r.OS:
		fmt.Fprint(w, ", on the VM's OS alone")
	case r.OSLeftOut:
		fmt.Fprint(w, ", on what this audit read (not the VM's OS)")
	}
	fmt.Fprintln(w)
	for _, a := range g.Expired {
		fmt.Fprintf(w, "the release's gate accepted %s until %s: %s\n", a, a.Expires, st.Warn("expired, its findings count"))
	}
}

// notes says what the report left out: the release's gate record when it is not applied (why),
// and the VM's OS when the release carries one this audit did not read.
func (r Report) notes(w io.Writer, st ui.Printer) {
	if r.Gate == nil && r.GateNote != "" {
		fmt.Fprintln(w, st.Dim(fmt.Sprintf("the release's audit gate is not applied: %s; nothing is accepted", r.GateNote)))
	}
	if r.OSLeftOut {
		fmt.Fprintln(w, st.Dim(fmt.Sprintf("the VM's OS (the OS bundle and its disks) is not audited here: `%s` audits it", r.again("--os"))))
	}
}

// plural is n and noun, made plural when n is not 1.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	if strings.HasSuffix(noun, "y") {
		return fmt.Sprintf("%d %sies", n, strings.TrimSuffix(noun, "y"))
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
