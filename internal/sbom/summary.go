package sbom

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
)

// A finding's standing in the printed verdict (Print), the first that holds: not affected (the
// artifact's VEX), accepted by the release's gate, fixable at high or above (it needs attention),
// fixable lower, its maintainer declining a fix, no fix published yet.
type standing int

const (
	notAffected standing = iota
	accepted
	attention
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
	case f.Fixable():
		return fixableLower
	case f.State == "wont-fix":
		return wontFix
	}
	return noFix
}

// weight orders standings for a finding in several artifacts (a bundle and its disks share their
// SBOM, a module two binaries link): it counts once, at the heaviest of its copies'.
var weight = map[standing]int{attention: 5, fixableLower: 4, noFix: 3, wontFix: 2, accepted: 1, notAffected: 0}

// where names a subject's group for people, and who fixes its findings: the VM's OS (the bundle
// and its disks, one group), Stowage's artifacts, or the project's.
func where(s Subject) (label, owner string) {
	switch {
	case s.Name == "os" || s.disk:
		return "the VM's OS", "Owner: the VM's OS — its base (the project's shapes.kairos pins) or the packages Stowage's OS bundle adds: a newer pin or Stowage release, then a ship"
	case s.Owner == "stowage":
		return s.Label(), "Owner: Stowage (it builds this artifact): a Stowage release that fixes it, then a ship"
	}
	return s.Label(), "Owner: the project (its image): rebuild it with the fix, then a ship"
}

// plainSeverity says a severity for people: grype's "unknown" is a finding not rated yet.
func plainSeverity(s Severity) string {
	if s == Unknown {
		return "not rated yet"
	}
	return s.String()
}

// plainCounts is counts by severity, highest first, in plain words.
func plainCounts(n map[Severity]int) string {
	var parts []string
	for s := Critical; s >= Unknown; s-- {
		if n[s] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n[s], plainSeverity(s)))
		}
	}
	return strings.Join(parts, ", ")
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

// component is a package (one version) of one group with findings that need attention.
type component struct {
	pkg, version, typ, owner string
	in                       []string // where it is found, the groups' labels
	ids                      []string // its advisories, distinct
	sev                      map[Severity]int
	top                      Severity
	fixes                    []fixGroup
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

// Print writes r for a terminal: the verdict first — what needs the operator's attention, and the
// counts of the rest by standing — then, for what needs attention alone, one line per component
// (a package's version in one group), with what fixes it and who does. PrintAll lists every
// finding.
func (r Report) Print(w io.Writer) error {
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
	fmt.Fprintln(&b, head)

	// Each distinct finding (by advisory, package, version and type) at its heaviest standing,
	// counted once; the components needing attention, by group and package version.
	type key [4]string
	best := map[key]standing{}
	sevOf := map[key]Severity{}
	labelOf := map[key]string{}
	var order []key
	byComp := map[[3]string]*component{}
	var comps []*component
	var notAudited []string
	audited := 0
	expiry := ""
	for _, s := range r.Subjects {
		if s.Error != "" {
			notAudited = append(notAudited, fmt.Sprintf("%s: not audited: %s", s.Label(), s.Error))
			continue
		}
		audited++
		label, owner := where(s)
		for _, f := range s.Findings {
			k := key{f.ID, f.Package, f.Version, f.Type}
			st := standingOf(f)
			if prev, seen := best[k]; !seen {
				order = append(order, k)
				best[k], sevOf[k], labelOf[k] = st, f.Severity, label
			} else if weight[st] > weight[prev] {
				best[k] = st
			}
			if st == accepted && (expiry == "" || f.Accepted.Expires < expiry) {
				expiry = f.Accepted.Expires
			}
			if st != attention {
				continue
			}
			ck := [3]string{owner, f.Package, f.Version}
			c := byComp[ck]
			if c == nil {
				c = &component{pkg: f.Package, version: f.Version, typ: f.Type, owner: owner, sev: map[Severity]int{}}
				byComp[ck] = c
				comps = append(comps, c)
			}
			if !slices.Contains(c.in, label) {
				c.in = append(c.in, label)
			}
			if !slices.Contains(c.ids, f.ID) {
				c.ids = append(c.ids, f.ID)
				c.sev[f.Severity]++
				c.top = max(c.top, f.Severity)
				c.fix(f)
			}
		}
	}
	counts := map[standing]map[Severity]int{}
	total := map[standing]int{}
	noFixBy := map[string]int{} // the findings with no fix yet, by package and where it is first found
	for _, k := range order {
		st := best[k]
		if counts[st] == nil {
			counts[st] = map[Severity]int{}
		}
		counts[st][sevOf[k]]++
		total[st]++
		if st == noFix {
			noFixBy[k[1]+" in "+labelOf[k]]++
		}
	}

	// The verdict.
	var what []string
	if n := total[attention]; n > 0 {
		what = append(what, plural(n, "finding"))
	}
	if na := len(notAudited); na > 0 {
		what = append(what, plural(na, "artifact")+" not audited")
	}
	switch {
	case len(what) == 0 && r.Fails == "":
		fmt.Fprintln(&b, "OK: nothing needs your attention.")
	case len(what) == 0:
		fmt.Fprintln(&b, "Nothing is fixable at high or critical, and every artifact was audited.")
	default:
		verb := "need"
		if len(what) == 1 && strings.HasPrefix(what[0], "1 ") {
			verb = "needs"
		}
		fmt.Fprintf(&b, "%s %s your attention.\n", strings.Join(what, " and "), verb)
	}
	if r.Fails != "" {
		fmt.Fprintf(&b, "This audit fails (exit 1): %s.\n", r.Fails)
	}
	fmt.Fprintf(&b, "  %s audited", plural(audited, "artifact"))
	if len(order) == 0 {
		fmt.Fprint(&b, ", no known vulnerability")
	}
	fmt.Fprintln(&b)
	lines := []struct {
		st   standing
		text string
	}{
		{attention, "fixable, high or critical: %d (%s): they need your attention"},
		{fixableLower, "fixable, lower severity: %d (%s): the next update of their artifact fixes them"},
		{accepted, "accepted by the release's gate: %d (%s)"},
		{notAffected, "not affected: %d (%s): the artifact's VEX says the vulnerable code is not linked"},
		{noFix, "no fix published yet: %d (%s)"},
		{wontFix, "no fix coming, its maintainer declines one: %d (%s)"},
	}
	for _, l := range lines {
		if total[l.st] == 0 {
			continue
		}
		fmt.Fprintf(&b, "  "+l.text, total[l.st], plainCounts(counts[l.st]))
		switch l.st {
		case accepted:
			fmt.Fprintf(&b, ", the earliest until %s", expiry)
		case noFix:
			pkgs := make([]string, 0, len(noFixBy))
			for p := range noFixBy {
				pkgs = append(pkgs, p)
			}
			slices.SortFunc(pkgs, func(a, b string) int { return cmp.Or(cmp.Compare(noFixBy[b], noFixBy[a]), cmp.Compare(a, b)) })
			if len(pkgs) > 1 {
				fmt.Fprintf(&b, ", mostly %s (%d)", pkgs[0], noFixBy[pkgs[0]])
			} else {
				fmt.Fprintf(&b, ", %s", pkgs[0])
			}
		}
		fmt.Fprintln(&b)
	}
	if g := r.Gate; g != nil {
		fmt.Fprintf(&b, "the release's audit gate: %s", gateText(*g))
		if g.Override != "" {
			fmt.Fprintf(&b, "; published past it: %s", g.Override)
		}
		fmt.Fprintln(&b)
		for _, a := range g.Expired {
			fmt.Fprintf(&b, "the release's gate accepted %s until %s: expired, its findings count\n", a, a.Expires)
		}
	}
	r.notes(&b)

	// What needs attention, the most severe first.
	if len(comps)+len(notAudited) > 0 {
		fmt.Fprintln(&b, "\nNeeds your attention:")
	}
	for _, n := range notAudited {
		fmt.Fprintf(&b, "  %s\n", n)
	}
	slices.SortStableFunc(comps, func(a, b *component) int {
		return cmp.Or(cmp.Compare(b.top, a.top), cmp.Compare(len(b.ids), len(a.ids)), cmp.Compare(a.pkg, b.pkg), cmp.Compare(a.in[0], b.in[0]))
	})
	for _, c := range comps {
		fmt.Fprintf(&b, "  %s %s (%s) in %s: %s (%s), %s. %s\n", c.pkg, c.version, c.typ, strings.Join(c.in, ", "),
			plural(len(c.ids), "advisory"), plainCounts(c.sev), fixWords(c.typ, c.pkg, c.fixes), c.owner)
	}
	if len(order) > 0 {
		fmt.Fprintln(&b, "\nEvery finding, each advisory in each file: audit --all.")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// notes says what the report left out: the release's gate record when it is not applied (why),
// and the VM's OS when the release carries one this audit did not read.
func (r Report) notes(w io.Writer) {
	if r.Gate == nil && r.GateNote != "" {
		fmt.Fprintf(w, "the release's audit gate is not applied: %s; nothing is accepted\n", r.GateNote)
	}
	if r.OSLeftOut {
		fmt.Fprintln(w, "the VM's OS (the OS bundle and its disks) is not audited here: audit --os audits it")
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
