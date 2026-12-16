package sbom

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// sarifOf is r as SARIF writes it, decoded loosely, with its bytes.
func sarifOf(t *testing.T, r Report) (map[string]any, string) {
	t.Helper()
	var b bytes.Buffer
	if err := r.SARIF(&b, "0.70.0"); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b.String())
	}
	return doc, b.String()
}

// at walks doc by keys and indexes.
func at(t *testing.T, doc any, path ...any) any {
	t.Helper()
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, ok := doc.(map[string]any)
			if !ok {
				t.Fatalf("%v: not an object at %q", path, k)
			}
			doc = m[k]
		case int:
			a, ok := doc.([]any)
			if !ok || k >= len(a) {
				t.Fatalf("%v: no index %d", path, k)
			}
			doc = a[k]
		}
	}
	return doc
}

func sarifReport() Report {
	return Report{Project: "notes", Version: "1.2.0", Revision: 1, Channel: "stable", Tag: "1.2.0-1", DBBuilt: "2026-12-16",
		Subjects: []Subject{
			{Name: "api", Owner: "project", Digest: "sha256:aa", Findings: []Finding{
				{ID: "GO-2026-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Path: "/usr/bin/api",
					Fixed: []string{"0.2.0"}, State: "fixed", VEX: &VEX{Status: VEXNotAffected, Justification: VEXCodeNotLinked}},
				{ID: "CVE-2026-2", Severity: Critical, Package: "openssl", Version: "3.0.1", Type: "deb", Source: "openssl-src",
					Fixed: []string{"3.0.2"}, State: "fixed"},
				{ID: "CVE-2026-3", Severity: Medium, Package: "zlib", Version: "1.2", Type: "deb", State: "not-fixed",
					Accepted: &Accepted{Reason: " no fix upstream \n", Expires: "2027-01-31"}},
			}},
			{Name: "installer", Platform: "linux/arm64", Owner: "stowage", Digest: "sha256:bb", Findings: []Finding{
				{ID: "CVE-2026-2", Severity: High, Package: "openssl", Version: "3.0.1", Type: "deb", State: "fixed", Fixed: []string{"3.0.2"}},
				{ID: "GHSA-xxxx", Severity: Low, Package: "x", Version: "1", Type: "go-module", State: "unknown"},
				{ID: "DSA-9", Severity: Unknown, Package: "y", Version: "1", Type: "deb", State: "wont-fix"},
			}},
			{Name: "front", Owner: "stowage", Digest: "sha256:cc", Error: "no SBOM attested by a trusted key"},
		}}
}

// SARIF is one run of the tool stowage: a rule per advisory at its findings' highest severity,
// GitHub's security-severity in its band, its page for the id schemes with one; a result per
// finding in each artifact, its level by its own severity, located in its artifact (and file),
// fingerprinted by its identity; an artifact not audited fails the invocation.
func TestSARIFRulesResultsAndLocations(t *testing.T) {
	t.Parallel()
	doc, _ := sarifOf(t, sarifReport())
	if at(t, doc, "version") != "2.1.0" || !strings.Contains(at(t, doc, "$schema").(string), "sarif-schema-2.1.0.json") {
		t.Errorf("version, schema: %v %v", at(t, doc, "version"), at(t, doc, "$schema"))
	}
	run := at(t, doc, "runs", 0)
	if at(t, run, "tool", "driver", "name") != "stowage" || at(t, run, "tool", "driver", "version") != "0.70.0" {
		t.Errorf("driver: %v", at(t, run, "tool", "driver"))
	}
	if got := at(t, run, "automationDetails", "id"); got != "stowage-audit/notes/" {
		t.Errorf("category %v", got)
	}
	rules := at(t, run, "tool", "driver", "rules").([]any)
	var ids []string
	for _, r := range rules {
		ids = append(ids, at(t, r, "id").(string))
	}
	if strings.Join(ids, " ") != "CVE-2026-2 CVE-2026-3 DSA-9 GHSA-xxxx GO-2026-1" {
		t.Fatalf("rules %v", ids)
	}
	for i, want := range []struct{ sev, level, uri string }{
		{"9.5", "error", "https://nvd.nist.gov/vuln/detail/CVE-2026-2"}, // critical in api, high in the installer: the highest
		{"5.5", "warning", "https://nvd.nist.gov/vuln/detail/CVE-2026-3"},
		{"", "note", ""}, // not rated, and no canonical page
		{"2.0", "note", "https://github.com/advisories/GHSA-xxxx"},
		{"8.0", "error", "https://pkg.go.dev/vuln/GO-2026-1"},
	} {
		r := rules[i].(map[string]any)
		props := r["properties"].(map[string]any)
		if sev, _ := props["security-severity"].(string); sev != want.sev {
			t.Errorf("%s: security-severity %q, want %q", ids[i], sev, want.sev)
		}
		if uri, _ := r["helpUri"].(string); uri != want.uri {
			t.Errorf("%s: helpUri %q, want %q", ids[i], uri, want.uri)
		}
		if lvl := at(t, r, "defaultConfiguration", "level"); lvl != want.level {
			t.Errorf("%s: default level %v, want %s", ids[i], lvl, want.level)
		}
		for _, k := range []string{"shortDescription", "fullDescription", "help"} {
			if at(t, r, k, "text") == "" {
				t.Errorf("%s: no %s", ids[i], k)
			}
		}
		if tags := props["tags"].([]any); len(tags) == 0 || tags[0] != "security" {
			t.Errorf("%s: tags %v", ids[i], tags)
		}
	}

	results := at(t, run, "results").([]any)
	if len(results) != 6 {
		t.Fatalf("%d results, want 6 (the subject not audited has none)", len(results))
	}
	type want struct{ rule, level, uri, logical string }
	for i, w := range []want{
		{"CVE-2026-2", "error", "api", "api/openssl"},
		{"CVE-2026-3", "warning", "api", "api/zlib"},
		{"GO-2026-1", "error", "api/usr/bin/api", "api/golang.org/x/net"},
		{"CVE-2026-2", "error", "installer/linux/arm64", "installer (linux/arm64)/openssl"},
		{"DSA-9", "note", "installer/linux/arm64", "installer (linux/arm64)/y"},
		{"GHSA-xxxx", "note", "installer/linux/arm64", "installer (linux/arm64)/x"},
	} {
		r := results[i]
		if at(t, r, "ruleId") != w.rule || at(t, r, "level") != w.level {
			t.Errorf("result %d: %v %v, want %s %s", i, at(t, r, "ruleId"), at(t, r, "level"), w.rule, w.level)
		}
		if ri := int(at(t, r, "ruleIndex").(float64)); ids[ri] != w.rule {
			t.Errorf("result %d: ruleIndex %d is %s", i, ri, ids[ri])
		}
		if uri := at(t, r, "locations", 0, "physicalLocation", "artifactLocation", "uri"); uri != w.uri {
			t.Errorf("result %d: uri %v, want %s", i, uri, w.uri)
		}
		if l := at(t, r, "locations", 0, "logicalLocations", 0); at(t, l, "fullyQualifiedName") != w.logical || at(t, l, "kind") != "module" {
			t.Errorf("result %d: logical location %v", i, l)
		}
		fp := at(t, r, "partialFingerprints").(map[string]any)
		if h, _ := fp[sarifFingerprint].(string); len(h) != 32 || fp["primaryLocationLineHash"] != h {
			t.Errorf("result %d: fingerprints %v", i, fp)
		}
	}
	msg := at(t, results[0], "message", "text").(string)
	for _, s := range []string{"CVE-2026-2", "openssl 3.0.1 (deb)", "in api", "fixed in 3.0.2", "critical"} {
		if !strings.Contains(msg, s) {
			t.Errorf("message %q lacks %q", msg, s)
		}
	}
	if m := at(t, results[2], "message", "text").(string); !strings.Contains(m, "in api in /usr/bin/api") {
		t.Errorf("message %q lacks the file", m)
	}
	if p := at(t, results[0], "properties").(map[string]any); p["source"] != "openssl-src" || p["standing"] != "attention" || p["digest"] != "sha256:aa" {
		t.Errorf("properties %v", p)
	}

	inv := at(t, run, "invocations", 0)
	if at(t, inv, "executionSuccessful") != false {
		t.Errorf("an artifact not audited: invocation %v", inv)
	}
	if n := at(t, inv, "toolExecutionNotifications", 0); at(t, n, "level") != "error" || !strings.Contains(at(t, n, "message", "text").(string), "front (sha256:cc): not audited: no SBOM") {
		t.Errorf("notification %v", n)
	}
}

// A finding's standing is its suppression: not affected by the artifact's VEX and accepted by the
// release's gate (the allowance's reason and expiry) are external and accepted; any other has
// none. The VEX wins over an allowance, as in the verdict.
func TestSARIFSuppressionsByStanding(t *testing.T) {
	t.Parallel()
	vex := &VEX{Status: VEXNotAffected, Justification: VEXCodeNotLinked}
	acc := &Accepted{Reason: "waiting on upstream\n", Expires: "2027-01-31"}
	for _, c := range []struct {
		name        string
		f           Finding
		just, until string
		standing    string
	}{
		{"not affected", Finding{VEX: vex, Fixed: []string{"2"}}, "not affected: the artifact's VEX says the binary does not link the vulnerable code (vulnerable_code_not_present)", "", "not-affected"},
		{"both", Finding{VEX: vex, Accepted: acc}, "not affected: the artifact's VEX says", "", "not-affected"},
		{"accepted", Finding{Accepted: acc}, "accepted by the release's gate: waiting on upstream", "2027-01-31", "accepted"},
		{"affected", Finding{VEX: &VEX{Status: VEXAffected}, Fixed: []string{"2"}, Severity: High}, "", "", "attention"},
		{"fixable lower", Finding{Fixed: []string{"2"}, Severity: Medium}, "", "", "fixable-lower"},
		{"no fix", Finding{Severity: Critical, State: "not-fixed"}, "", "", "no-fix"},
		{"won't fix", Finding{Severity: Critical, State: "wont-fix"}, "", "", "wont-fix"},
	} {
		c.f.ID, c.f.Package, c.f.Version, c.f.Type = "CVE-1", "p", "1", "deb"
		doc, _ := sarifOf(t, Report{Project: "notes", Subjects: []Subject{{Name: "api", Findings: []Finding{c.f}}}})
		r := at(t, doc, "runs", 0, "results", 0).(map[string]any)
		if p := r["properties"].(map[string]any); p["standing"] != c.standing {
			t.Errorf("%s: standing %v, want %s", c.name, p["standing"], c.standing)
		}
		sup, has := r["suppressions"].([]any)
		if c.just == "" {
			if has {
				t.Errorf("%s: suppressed %v", c.name, sup)
			}
			continue
		}
		if len(sup) != 1 {
			t.Fatalf("%s: suppressions %v", c.name, r["suppressions"])
		}
		s := sup[0].(map[string]any)
		if s["kind"] != "external" || s["status"] != "accepted" || !strings.HasPrefix(s["justification"].(string), c.just) {
			t.Errorf("%s: suppression %v", c.name, s)
		}
		props, _ := s["properties"].(map[string]any)
		until, _ := props["expires"].(string)
		if until != c.until {
			t.Errorf("%s: expires %q, want %q", c.name, until, c.until)
		}
	}
}

// The level and GitHub's score per severity, on both sides of each band's edge.
func TestSARIFLevelsAndScores(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		s            Severity
		level, score string
	}{
		{Critical, "error", "9.5"}, {High, "error", "8.0"}, {Medium, "warning", "5.5"},
		{Low, "note", "2.0"}, {Negligible, "note", "0.5"}, {Unknown, "note", ""},
	} {
		if got := sarifLevel(c.s); got != c.level {
			t.Errorf("%s: level %s, want %s", c.s, got, c.level)
		}
		if got := securitySeverity(c.s); got != c.score {
			t.Errorf("%s: score %q, want %q", c.s, got, c.score)
		}
	}
}

// The same report gives the same bytes, whatever its subjects' and findings' order; a finding's
// fingerprint holds across an upgrade that keeps it (another installed version) and differs per
// artifact, platform, advisory, package, type and file. The VM's OS is a category apart; a report
// with no finding has empty rules and results, never null.
func TestSARIFIsDeterministicAndStable(t *testing.T) {
	t.Parallel()
	r := sarifReport()
	_, want := sarifOf(t, r)
	rev := sarifReport()
	for i, j := 0, len(rev.Subjects)-1; i < j; i, j = i+1, j-1 {
		rev.Subjects[i], rev.Subjects[j] = rev.Subjects[j], rev.Subjects[i]
	}
	for i := range rev.Subjects {
		fs := rev.Subjects[i].Findings
		for a, b := 0, len(fs)-1; a < b; a, b = a+1, b-1 {
			fs[a], fs[b] = fs[b], fs[a]
		}
	}
	if _, got := sarifOf(t, rev); got != want {
		t.Errorf("the order changed the output:\n%s\nwant\n%s", got, want)
	}

	// Two artifacts with the same finding, no platform: their names alone order them.
	same := Finding{ID: "CVE-1", Package: "p", Version: "1", Type: "deb"}
	_, ab := sarifOf(t, Report{Subjects: []Subject{{Name: "api", Findings: []Finding{same}}, {Name: "web", Findings: []Finding{same}}}})
	if _, ba := sarifOf(t, Report{Subjects: []Subject{{Name: "web", Findings: []Finding{same}}, {Name: "api", Findings: []Finding{same}}}}); ab != ba {
		t.Errorf("the artifacts' order changed the output:\n%s\nwant\n%s", ba, ab)
	}

	s := Subject{Name: "api"}
	f := Finding{ID: "CVE-1", Package: "p", Version: "1", Type: "deb", Path: "/a"}
	base := findingHash(s, f)
	g := f
	g.Version, g.Fixed, g.Severity = "2", []string{"3"}, High
	if findingHash(s, g) != base {
		t.Error("another installed version, fix or severity changed the fingerprint")
	}
	for name, h := range map[string]string{
		"artifact": findingHash(Subject{Name: "web"}, f),
		"platform": findingHash(Subject{Name: "api", Platform: "linux/arm64"}, f),
		"id":       findingHash(s, Finding{ID: "CVE-2", Package: "p", Type: "deb", Path: "/a"}),
		"package":  findingHash(s, Finding{ID: "CVE-1", Package: "q", Type: "deb", Path: "/a"}),
		"type":     findingHash(s, Finding{ID: "CVE-1", Package: "p", Type: "apk", Path: "/a"}),
		"path":     findingHash(s, Finding{ID: "CVE-1", Package: "p", Type: "deb", Path: "/b"}),
		"joined":   findingHash(Subject{Name: "ap"}, Finding{ID: "iCVE-1", Package: "p", Type: "deb", Path: "/a"}),
	} {
		if h == base {
			t.Errorf("another %s, the same fingerprint", name)
		}
	}

	doc, out := sarifOf(t, Report{Project: "notes", OS: true, Subjects: []Subject{{Name: "os", Findings: []Finding{}}}})
	if got := at(t, doc, "runs", 0, "automationDetails", "id"); got != "stowage-audit/notes/os/" {
		t.Errorf("the VM's OS: category %v", got)
	}
	if !strings.Contains(out, `"rules": []`) || !strings.Contains(out, `"results": []`) || at(t, doc, "runs", 0, "invocations", 0, "executionSuccessful") != true {
		t.Errorf("no finding:\n%s", out)
	}
}

// A rule carries its advisory's aliases (every finding's, once, sorted) in its properties, and
// its description as its fullDescription when the database gives one; without, neither changes.
func TestSARIFRuleAliasesAndDescription(t *testing.T) {
	t.Parallel()
	r := sarifReport()
	r.Subjects[0].Findings[1].Aliases = []string{"GHSA-b"}
	r.Subjects[1].Findings[0].Aliases = []string{"GHSA-a", "GHSA-b"}
	r.Subjects[1].Findings[0].Description = "openssl: a flaw"
	doc, _ := sarifOf(t, r)
	rules := at(t, doc, "runs", 0, "tool", "driver", "rules").([]any)
	for _, rule := range rules {
		id := at(t, rule, "id")
		props := at(t, rule, "properties").(map[string]any)
		full := at(t, rule, "fullDescription", "text").(string)
		switch id {
		case "CVE-2026-2":
			if a, _ := json.Marshal(props["aliases"]); string(a) != `["GHSA-a","GHSA-b"]` || full != "openssl: a flaw" {
				t.Errorf("%s: aliases %s, fullDescription %q", id, a, full)
			}
		default:
			if _, has := props["aliases"]; has || full != at(t, rule, "shortDescription", "text") {
				t.Errorf("%s: aliases or a description it lacks: %v %q", id, props, full)
			}
		}
	}
}
