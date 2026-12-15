package sbom

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
)

// vexSPDX is a syft-shaped document: a Go module found in two binaries (one twice), one found in
// a file the document gives no sha256, and a deb whose evidence is dpkg's files.
const vexSPDX = `{"spdxVersion":"SPDX-2.3",
 "packages":[
  {"SPDXID":"SPDXRef-Package-net","externalRefs":[{"referenceType":"purl","referenceLocator":"pkg:golang/golang.org/x/net@v0.55.0"}]},
  {"SPDXID":"SPDXRef-Package-nosum","externalRefs":[{"referenceType":"purl","referenceLocator":"pkg:golang/example.com/m@v1.0.0"}]},
  {"SPDXID":"SPDXRef-Package-deb","externalRefs":[{"referenceType":"purl","referenceLocator":"pkg:deb/ubuntu/adduser@3"}]}],
 "files":[
  {"SPDXID":"SPDXRef-File-runc","fileName":"usr/bin/runc","comment":"layerID: sha256:` + "1111111111111111111111111111111111111111111111111111111111111111" + `",
   "checksums":[{"algorithm":"SHA1","checksumValue":"aa"},{"algorithm":"SHA256","checksumValue":"` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `"}]},
  {"SPDXID":"SPDXRef-File-ctr","fileName":"/usr/bin/ctr","checksums":[{"algorithm":"SHA256","checksumValue":"` + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" + `"}]},
  {"SPDXID":"SPDXRef-File-nosum","fileName":"usr/bin/m","checksums":[{"algorithm":"SHA1","checksumValue":"cc"}]},
  {"SPDXID":"SPDXRef-File-dpkg","fileName":"var/lib/dpkg/status","checksums":[{"algorithm":"SHA256","checksumValue":"` + "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd" + `"}]}],
 "relationships":[
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-runc","relationshipType":"OTHER","comment":"evident-by: indicates the package's existence is evident by the given file"},
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-ctr","relationshipType":"OTHER","comment":"evident-by: indicates the package's existence is evident by the given file"},
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-runc","relationshipType":"OTHER","comment":"evident-by: twice"},
  {"spdxElementId":"SPDXRef-Package-nosum","relatedSpdxElement":"SPDXRef-File-nosum","relationshipType":"OTHER","comment":"evident-by: x"},
  {"spdxElementId":"SPDXRef-Package-deb","relatedSpdxElement":"SPDXRef-File-dpkg","relationshipType":"OTHER","comment":"evident-by: x"},
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-dpkg","relationshipType":"CONTAINS"}]}`

func TestGoBinariesAreTheFilesItsGoModulesWereFoundIn(t *testing.T) {
	t.Parallel()
	got, err := GoBinaries([]byte(vexSPDX))
	if err != nil {
		t.Fatal(err)
	}
	want := []Binary{
		{Path: "/usr/bin/ctr", SHA256: strings.Repeat("b", 64)},
		{Path: "/usr/bin/runc", SHA256: strings.Repeat("a", 64), Layer: "sha256:" + strings.Repeat("1", 64)},
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("a Go module's files with their sha256 and layer, once each, sorted; no file without a sha256, no deb's: %+v", got)
	}
	if _, err := GoBinaries([]byte("not json")); err == nil {
		t.Error("not JSON passed")
	}
}

// govulnAnswer is govulncheck's JSON answer in binary mode: GO-1 found at a symbol (affected),
// GO-2 at its module alone and GO-3 at its package without its symbols (both not affected), GO-1
// also in stdlib at its module.
const govulnAnswer = `{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck","scanner_version":"v1.11.0","db":"https://vuln.go.dev","db_last_modified":"2026-12-14T09:00:00Z","scan_level":"symbol","scan_mode":"binary"}}
{"progress":{"message":"Scanning your binary for known vulnerabilities..."}}
{"osv":{"id":"GO-1","aliases":["GHSA-1","CVE-1"]}}
{"osv":{"id":"GO-2","aliases":["CVE-2"]}}
{"osv":{"id":"GO-3"}}
{"finding":{"osv":"GO-1","fixed_version":"v0.63.0","trace":[{"module":"golang.org/x/net","version":"v0.55.0"}]}}
{"finding":{"osv":"GO-1","fixed_version":"v0.63.0","trace":[{"module":"golang.org/x/net","version":"v0.55.0","package":"golang.org/x/net/http2"}]}}
{"finding":{"osv":"GO-1","fixed_version":"v0.63.0","trace":[{"module":"golang.org/x/net","version":"v0.55.0","package":"golang.org/x/net/http2","function":"ServeConn"}]}}
{"finding":{"osv":"GO-1","trace":[{"module":"stdlib","version":"v1.24.6"}]}}
{"finding":{"osv":"GO-2","fixed_version":"v0.60.0","trace":[{"module":"golang.org/x/net","version":"v0.55.0"}]}}
{"finding":{"osv":"GO-3","trace":[{"module":"golang.org/x/net","version":"v0.55.0"}]}}
{"finding":{"osv":"GO-3","trace":[{"module":"golang.org/x/net","version":"v0.55.0","package":"golang.org/x/net/html"}]}}
`

const vexSubject = "pkg:oci/notes-os@sha256%3Aabc?repository_url=registry.example%2Facme"

func TestMakeVEXSaysAffectedWhereASymbolIsLinked(t *testing.T) {
	t.Parallel()
	runc := Binary{Path: "/usr/bin/runc", SHA256: strings.Repeat("a", 64)}
	doc, err := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(govulnAnswer)}})
	if err != nil {
		t.Fatal(err)
	}
	var d vexDoc
	if err := json.Unmarshal(doc, &d); err != nil {
		t.Fatal(err)
	}
	if d.Context != vexContext || d.Author != "notes" || d.Timestamp != "2026-12-14T09:00:00Z" || d.Version != 1 || d.Tooling != "govulncheck v1.11.0" || !strings.HasPrefix(d.ID, "urn:sha256:") {
		t.Errorf("the document's head: %+v", d)
	}
	type row struct{ name, product, sub, status, just, action, aliases string }
	var got []row
	for _, s := range d.Statements {
		got = append(got, row{s.Vulnerability.Name, s.Products[0].ID, s.Products[0].Subcomponents[0].ID, s.Status, s.Justification, s.ActionStatement, strings.Join(s.Vulnerability.Aliases, ",")})
	}
	p := vexSubject + "#usr/bin/runc"
	want := []row{
		{"GO-1", p, "pkg:golang/golang.org/x/net@v0.55.0", "affected", "", "update golang.org/x/net to v0.63.0", "CVE-1,GHSA-1"},
		{"GO-1", p, "pkg:golang/stdlib@v1.24.6", "not_affected", "vulnerable_code_not_present", "", "CVE-1,GHSA-1"},
		{"GO-2", p, "pkg:golang/golang.org/x/net@v0.55.0", "not_affected", "vulnerable_code_not_present", "", "CVE-2"},
		{"GO-3", p, "pkg:golang/golang.org/x/net@v0.55.0", "not_affected", "vulnerable_code_not_present", "", ""},
	}
	if len(got) != len(want) {
		t.Fatalf("statements: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("statement %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	// The same judgement is the same document, and a symbol found without a fixed version says so.
	if again, _ := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(govulnAnswer)}}); !bytes.Equal(again, doc) {
		t.Error("the same judgement made another document")
	}
	nofix := strings.Replace(govulnAnswer, `{"osv":"GO-1","fixed_version":"v0.63.0","trace":[{"module":"golang.org/x/net","version":"v0.55.0","package":"golang.org/x/net/http2","function":"ServeConn"}]}`,
		`{"osv":"GO-1","trace":[{"module":"golang.org/x/net","version":"v0.55.0","package":"golang.org/x/net/http2","function":"ServeConn"}]}`, 1)
	nofix = strings.ReplaceAll(nofix, `"fixed_version":"v0.63.0",`, "")
	if doc, err := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(nofix)}}); err != nil || !strings.Contains(string(doc), `"action_statement":"no fixed version of golang.org/x/net is published"`) {
		t.Errorf("no fixed version: %s %v", doc, err)
	}
	for _, bad := range []string{
		strings.Replace(govulnAnswer, `"scan_level":"symbol","scan_mode":"binary"`, `"scan_mode":"source"`, 1),
		strings.Replace(govulnAnswer, `"db_last_modified":"2026-12-14T09:00:00Z",`, "", 1),
		govulnAnswer + "{",
	} {
		if _, err := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(bad)}}); err == nil {
			t.Errorf("refused nothing: %.80s", bad[len(bad)-80:])
		}
	}
	if doc, err := MakeVEX(vexSubject, "notes", nil); doc != nil || err != nil {
		t.Errorf("no binary judged: %s %v", doc, err)
	}
}

func TestApplyVEXTakesTheStatementOfTheFindingsBinaryAndModule(t *testing.T) {
	t.Parallel()
	runc, ctr := Binary{Path: "/usr/bin/runc"}, Binary{Path: "/usr/bin/ctr"}
	ctrAnswer := strings.Replace(govulnAnswer, `"function":"ServeConn"`, `"function":""`, 1)
	doc, err := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(govulnAnswer)}, {ctr, []byte(ctrAnswer)}})
	if err != nil {
		t.Fatal(err)
	}
	f := func(id, pkg, path, typ string) Finding {
		return Finding{ID: id, Package: pkg, Version: "v0.55.0", Type: typ, Path: path}
	}
	findings := []Finding{
		f("GHSA-1", "golang.org/x/net", "/usr/bin/runc", "go-module"),  // an alias of GO-1: affected in runc
		f("GO-1", "golang.org/x/net", "/usr/bin/ctr", "go-module"),     // not linked in ctr
		f("CVE-2", "golang.org/x/net", "/usr/bin/runc", "go-module"),   // not linked
		f("GO-1", "stdlib", "/usr/bin/runc", "go-module"),              // not linked
		f("GO-4", "golang.org/x/net", "/usr/bin/runc", "go-module"),    // judged of nothing
		f("GO-1", "golang.org/x/net", "/usr/bin/dockerd", "go-module"), // another binary
		f("GO-1", "golang.org/x/net", "", "go-module"),                 // no file
		f("GO-2", "golang.org/x/net", "/usr/bin/runc", "deb"),          // not a Go module
	}
	if err := ApplyVEX(findings, doc); err != nil {
		t.Fatal(err)
	}
	want := []string{"affected", "not_affected", "not_affected", "not_affected", "", "", "", ""}
	for i, w := range want {
		got := ""
		if findings[i].VEX != nil {
			got = findings[i].VEX.Status
			if findings[i].NotAffected() != (got == VEXNotAffected) || got == VEXNotAffected && findings[i].VEX.Justification != VEXCodeNotLinked {
				t.Errorf("%d: %+v", i, findings[i].VEX)
			}
		}
		if got != w {
			t.Errorf("finding %d (%s %s in %s): %q, want %q", i, findings[i].ID, findings[i].Package, findings[i].Path, got, w)
		}
	}
	// Two statements of one finding that disagree: affected, in either order; another status or
	// justification is not taken.
	for _, order := range [][]string{{"not_affected", "affected"}, {"affected", "not_affected"}} {
		var d vexDoc
		_ = json.Unmarshal(doc, &d)
		s := d.Statements[0]
		d.Statements = nil
		for _, st := range order {
			s.Status, s.Justification = st, ""
			if st == VEXNotAffected {
				s.Justification = VEXCodeNotLinked
			}
			d.Statements = append(d.Statements, s)
		}
		raw, _ := json.Marshal(d)
		one := []Finding{f("GO-1", "golang.org/x/net", "/usr/bin/ctr", "go-module")}
		if err := ApplyVEX(one, raw); err != nil || one[0].VEX == nil || one[0].VEX.Status != VEXAffected {
			t.Errorf("%v: %+v %v", order, one[0].VEX, err)
		}
	}
	other := strings.ReplaceAll(string(doc), `"vulnerable_code_not_present"`, `"inline_mitigations_already_exist"`)
	one := []Finding{f("GO-1", "golang.org/x/net", "/usr/bin/ctr", "go-module")}
	if err := ApplyVEX(one, []byte(other)); err != nil || one[0].VEX != nil {
		t.Errorf("another justification taken: %+v %v", one[0].VEX, err)
	}
	for _, bad := range []string{"not json", strings.Replace(string(doc), vexContext, "https://example.com/other", 1)} {
		one := []Finding{f("GO-1", "golang.org/x/net", "/usr/bin/ctr", "go-module")}
		if err := ApplyVEX(one, []byte(bad)); err == nil || one[0].VEX != nil {
			t.Errorf("%.40s: %v %+v", bad, err, one[0].VEX)
		}
	}
}

func TestSameVEXComparesStatementsAlone(t *testing.T) {
	t.Parallel()
	runc := Binary{Path: "/usr/bin/runc"}
	a, _ := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(govulnAnswer)}})
	later, _ := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(strings.Replace(govulnAnswer, "2026-12-14T09:00:00Z", "2026-12-20T09:00:00Z", 1))}})
	other, _ := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(strings.Replace(govulnAnswer, `"function":"ServeConn"`, `"function":""`, 1))}})
	if bytes.Equal(a, later) || !SameVEX(a, later) {
		t.Error("a later database with the same statements is not the same VEX")
	}
	if SameVEX(a, other) || SameVEX(a, []byte("not json")) {
		t.Error("other statements are the same VEX")
	}
}

// A finding the VEX says is not affected never counts, and an allowance matching it alone is
// noted for removal, not as matching nothing.
func TestTheGateCountsNoFindingTheVEXSaysIsNotAffected(t *testing.T) {
	t.Parallel()
	not := Finding{ID: "GO-1", Severity: Critical, Package: "m", Version: "v1", Type: "go-module", Path: "/bin/a", Fixed: []string{"v2"},
		VEX: &VEX{Status: VEXNotAffected, Justification: VEXCodeNotLinked}}
	r := Report{Subjects: []Subject{{Name: "api", Findings: []Finding{not}}}}
	allow, err := ParseAllowances([]byte("- { id: GO-1, artifact: api, reason: r, expires: 2027-01-31 }\n"), policyNow)
	if err != nil {
		t.Fatal(err)
	}
	p := Policy{FailOn: High, On: true, Allow: allow}
	g := r.Judge(p, policyNow)
	if g.Err(p) != nil || len(g.NotAffected) != 1 || len(g.Unused) != 0 || len(g.Applied) != 0 {
		t.Errorf("%v %+v", g.Err(p), g)
	}
	if n := g.Notes(); len(n) != 1 || !strings.Contains(n[0], "matches only findings the release's VEX says are not affected") {
		t.Errorf("%q", n)
	}
	// Affected, or said nothing of, it counts.
	for _, v := range []*VEX{{Status: VEXAffected}, nil} {
		f := not
		f.VEX = v
		r := Report{Subjects: []Subject{{Name: "api", Findings: []Finding{f}}}}
		if g := r.Judge(Policy{FailOn: High, On: true}, policyNow); g.Err(Policy{FailOn: High, On: true}) == nil {
			t.Errorf("%+v: not counted", v)
		}
	}
}

// Audit gives each target the statements of its own VEX: two targets sharing one SBOM (a bundle
// and its disk) are scanned once, and one's VEX changes nothing of the other's findings.
func TestAuditAppliesEachTargetsVEX(t *testing.T) {
	t.Parallel()
	doc := []byte(spdxDoc)
	grype := `{"matches":[{"vulnerability":{"id":"GO-1","severity":"Critical","fix":{"versions":["v0.63.0"],"state":"fixed"}},"artifact":{"id":"Package-net","name":"golang.org/x/net","version":"v0.55.0","type":"go-module"}}]}`
	f := &fakeDocker{out: map[string]string{"sbom:": grype}}
	repo, _ := name.NewRepository("registry.example/acme/notes-os")
	os, disk := repo.Digest("sha256:"+strings.Repeat("1", 64)), repo.Digest("sha256:"+strings.Repeat("2", 64))
	runc := Binary{Path: "/usr/bin/ctr"}
	notLinked := strings.Replace(govulnAnswer, `"function":"ServeConn"`, `"function":""`, 1)
	vex, err := MakeVEX(vexSubject, "notes", []Judged{{runc, []byte(notLinked)}})
	if err != nil {
		t.Fatal(err)
	}
	read := func(context.Context, name.Digest) ([]byte, error) { return doc, nil }
	readVEX := func(_ context.Context, d name.Digest) ([]byte, error) {
		if d == os {
			return vex, nil
		}
		return nil, nil
	}
	var logged []string
	logf := func(format string, a ...any) { logged = append(logged, format) }
	r, err := Audit(context.Background(), read, readVEX, Scanner{Docker: f.run, Cache: t.TempDir()},
		[]Target{{Name: "os", Digest: os}, {Name: "disk-raw", Digest: disk, Disk: true}}, logf)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, s := range r.Subjects {
		for _, x := range s.Findings {
			if x.Path != "/usr/bin/ctr" {
				continue
			}
			seen++
			if got := x.NotAffected(); got != (s.Name == "os") {
				t.Errorf("%s %s: not affected %v", s.Name, x.Path, got)
			}
		}
	}
	if seen != 2 {
		t.Errorf("the finding in /usr/bin/ctr is in %d targets, not both: %+v", seen, r.Subjects)
	}
	// A VEX that does not read is logged, and changes nothing.
	readBad := func(context.Context, name.Digest) ([]byte, error) { return []byte("not json"), nil }
	logged = nil
	r, err = Audit(context.Background(), read, readBad, Scanner{Docker: f.run, Cache: t.TempDir()}, []Target{{Name: "os", Digest: os}}, logf)
	if err != nil || len(logged) == 0 || !strings.Contains(strings.Join(logged, "\n"), "its findings are judged without it") {
		t.Errorf("%v %q", err, logged)
	}
	for _, x := range r.Subjects[0].Findings {
		if x.VEX != nil {
			t.Errorf("%+v", x)
		}
	}
}

// --fail-on and the counts leave out a finding the VEX says is not affected, as the gate does.
func TestAuditFailsOnNoFindingTheVEXSaysIsNotAffected(t *testing.T) {
	t.Parallel()
	not := Finding{ID: "GO-1", Severity: Critical, Package: "m", Type: "go-module", Path: "/bin/a", VEX: &VEX{Status: VEXNotAffected, Justification: VEXCodeNotLinked}}
	r := Report{Subjects: []Subject{{Name: "api", Findings: []Finding{not}}}}
	if r.Failed(High, true) || r.Verdict(High, true) != nil || len(r.Counts()) != 0 {
		t.Errorf("a not affected finding failed the audit or was counted: %v %v", r.Verdict(High, true), r.Counts())
	}
	r.Subjects[0].Findings[0].VEX = &VEX{Status: VEXAffected}
	if !r.Failed(High, true) || r.Counts()[Critical] != 1 {
		t.Error("an affected finding did not fail the audit")
	}
}

// The predicate type the VEX is read under is the one `cosign attest --type <VEXCosignType>`
// writes (cosign v3's pkg/cosign/attestation: "openvex" is attestation.OpenVexNamespace), as the
// SBOM's is spdxjson's: a reader of another would never find what ship attests.
func TestTheVEXIsReadUnderThePredicateCosignWrites(t *testing.T) {
	t.Parallel()
	cosign := map[string]string{"spdxjson": "https://spdx.dev/Document", "openvex": "https://openvex.dev/ns"}
	if cosign[CosignType] != PredicateType || cosign[VEXCosignType] != VEXPredicateType {
		t.Errorf("cosign writes %q for --type %s, read %q", cosign[VEXCosignType], VEXCosignType, VEXPredicateType)
	}
}

// A finding is the module's that owns its package, whichever nested module govulncheck's trace
// names (it varies from run to run): the same binary makes the same statements. A vulnerability
// read for a module the binary links and found nowhere in it is not affected; one of a module it
// does not link says nothing; the standard library is at the binary's Go version.
func TestStatementsTakeTheModuleThatOwnsThePackage(t *testing.T) {
	t.Parallel()
	answer := func(traced string) string {
		return `{"config":{"scanner_version":"v1.11.0","db_last_modified":"2026-12-14T09:00:00Z","scan_level":"symbol","scan_mode":"binary"}}
{"SBOM":{"go_version":"go1.24.6","modules":[{"path":"go.opentelemetry.io/otel","version":"v1.46.0"},{"path":"go.opentelemetry.io/otel/sdk","version":"v1.46.0"},{"path":"stdlib","version":"go1.24.6"}]}}
{"osv":{"id":"GO-6974","affected":[{"package":{"name":"go.opentelemetry.io/otel"}},{"package":{"name":"go.opentelemetry.io/otel/sdk"}}]}}
{"osv":{"id":"GO-6604","affected":[{"package":{"name":"stdlib"}}]}}
{"osv":{"id":"GO-9","affected":[{"package":{"name":"example.com/notlinked"}}]}}
{"osv":{"id":"GO-5","affected":[{"package":{"name":"stdlib"}}]}}
{"finding":{"osv":"GO-5","trace":[{"module":"stdlib","version":"v1.24.6"}]}}
{"finding":{"osv":"GO-6974","fixed_version":"v1.47.0","trace":[{"module":"go.opentelemetry.io/otel","version":"v1.46.0"}]}}
{"finding":{"osv":"GO-6974","fixed_version":"v1.47.0","trace":[{"module":"go.opentelemetry.io/otel/sdk","version":"v1.46.0"}]}}
{"finding":{"osv":"GO-6974","trace":[{"module":"` + traced + `","version":"v1.46.0","package":"go.opentelemetry.io/otel/sdk/trace","function":"Start"}]}}
`
	}
	b := Binary{Path: "/usr/bin/caddy"}
	a, err := MakeVEX(vexSubject, "notes", []Judged{{b, []byte(answer("go.opentelemetry.io/otel"))}})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := MakeVEX(vexSubject, "notes", []Judged{{b, []byte(answer("go.opentelemetry.io/otel/sdk"))}})
	if !bytes.Equal(a, other) {
		t.Errorf("the module the trace names changed the statements:\n%s\n%s", a, other)
	}
	var d vexDoc
	_ = json.Unmarshal(a, &d)
	got := map[string]string{}
	for _, s := range d.Statements {
		got[s.Vulnerability.Name+" "+s.Products[0].Subcomponents[0].ID] = s.Status + " " + s.ActionStatement
	}
	want := map[string]string{
		"GO-6974 pkg:golang/go.opentelemetry.io/otel/sdk@v1.46.0": "affected update go.opentelemetry.io/otel/sdk to v1.47.0",
		"GO-6974 pkg:golang/go.opentelemetry.io/otel@v1.46.0":     "not_affected ",
		"GO-6604 pkg:golang/stdlib@v1.24.6":                       "not_affected ",
		"GO-5 pkg:golang/stdlib@v1.24.6":                          "not_affected ",
	}
	if len(got) != len(want) {
		t.Errorf("statements %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
}

// Nothing is inferred of a module govulncheck matched nowhere: a version it cannot read ("(devel)")
// or a module the binary replaces with another path gets no finding of any entry, which says
// nothing of it; and an answer of a lower scan level than symbol is refused.
func TestNoStatementOfAModuleGovulncheckDidNotMatch(t *testing.T) {
	t.Parallel()
	answer := `{"config":{"scanner_version":"v1.11.0","db_last_modified":"2026-12-14T09:00:00Z","scan_level":"symbol","scan_mode":"binary"}}
{"SBOM":{"go_version":"go1.24.6","modules":[{"path":"github.com/opencontainers/runc","version":"(devel)"},{"path":"github.com/moby/moby","version":"v28.0.0"},{"path":"stdlib","version":"go1.24.6"}]}}
{"osv":{"id":"GO-R","affected":[{"package":{"name":"github.com/opencontainers/runc"}}]}}
{"osv":{"id":"GO-M","affected":[{"package":{"name":"github.com/moby/moby"}}]}}
{"osv":{"id":"GO-S","affected":[{"package":{"name":"stdlib"}}]}}
{"osv":{"id":"GO-W","affected":[{"package":{"name":"stdlib"}}]}}
{"finding":{"osv":"GO-S","trace":[{"module":"stdlib","version":"v1.24.6"}]}}
`
	doc, err := MakeVEX(vexSubject, "notes", []Judged{{Binary{Path: "/usr/bin/runc"}, []byte(answer)}})
	if err != nil {
		t.Fatal(err)
	}
	var d vexDoc
	_ = json.Unmarshal(doc, &d)
	var got []string
	for _, s := range d.Statements {
		got = append(got, s.Vulnerability.Name+" "+s.Status)
	}
	if strings.Join(got, ",") != "GO-S not_affected,GO-W not_affected" {
		t.Errorf("statements of modules govulncheck matched nowhere: %v", got)
	}
	for _, level := range []string{"package", "module", ""} {
		bad := strings.Replace(answer, `"scan_level":"symbol"`, `"scan_level":"`+level+`"`, 1)
		if _, err := MakeVEX(vexSubject, "notes", []Judged{{Binary{Path: "/usr/bin/runc"}, []byte(bad)}}); err == nil {
			t.Errorf("scan level %q taken", level)
		}
	}
}
