package sbom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

// gateDoc is a gate record of entries, failing on high, fixable findings only.
func gateDoc(t *testing.T, override string, allow ...Allowance) []byte {
	t.Helper()
	doc, err := json.Marshal(GateRecord{FailOn: "high", FixableOnly: true, Allow: append([]Allowance{}, allow...), Override: override})
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func acceptedReport() Report {
	net := Finding{ID: "GO-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"}, State: "fixed", Path: "/usr/bin/runc"}
	return Report{Subjects: []Subject{
		{Name: "api", Owner: "project", Findings: []Finding{net, {ID: "CVE-2", Severity: Critical, Package: "zlib", Version: "1", Type: "apk", State: "not-fixed"}}},
		{Name: "os", Owner: "project", Findings: []Finding{net}},
		{Name: "disk-raw", Owner: "project", disk: true, Findings: []Finding{net}},
		{Name: "disk-x", Owner: "project", Findings: []Finding{net}}, // an image keyed disk-x, not a disk
	}}
}

func TestApplyGateMarksWhatAnEntryInForceAccepts(t *testing.T) {
	t.Parallel()
	until := Allowance{ID: "GO-1", Artifact: "os", Package: "golang.org/x/net", Path: "/usr/bin/runc", Reason: "not reached", Expires: "2027-03-31"}
	end := until.end()
	for _, tc := range []struct {
		name string
		now  time.Time
		want bool
	}{
		{"the last instant of its day", end.Add(-time.Nanosecond), true},
		{"its end", end, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := acceptedReport()
			if err := ApplyGate(&r, gateDoc(t, "", until), tc.now); err != nil {
				t.Fatal(err)
			}
			marked := func(i int) bool { return r.Subjects[i].Findings[0].IsAccepted() }
			// os, and the disk that carries its SBOM, are the entry's artifact; api and an image
			// keyed disk-x are not.
			if marked(1) != tc.want || marked(2) != tc.want || marked(0) || marked(3) {
				t.Fatalf("accepted (api, os, disk-raw, disk-x) = %v %v %v %v, want os and the disk %v", marked(0), marked(1), marked(2), marked(3), tc.want)
			}
			if tc.want {
				if a := r.Subjects[1].Findings[0].Accepted; a.Reason != "not reached" || a.Expires != "2027-03-31" || len(r.Gate.Expired) != 0 {
					t.Fatalf("accepted %+v, expired %v", a, r.Gate.Expired)
				}
			} else if len(r.Gate.Expired) != 1 || r.Gate.Expired[0].ID != "GO-1" {
				t.Fatalf("expired = %v, want the entry: it matches a finding", r.Gate.Expired)
			}
		})
	}
}

func TestApplyGateNarrowsAsTheGate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		entry Allowance
		want  []bool // api's GO-1, os, disk-raw, disk-x
	}{
		{"every artifact", Allowance{ID: "GO-1", Artifact: "*"}, []bool{true, true, true, true}},
		{"another package", Allowance{ID: "GO-1", Artifact: "*", Package: "golang.org/x/crypto"}, []bool{false, false, false, false}},
		{"another file", Allowance{ID: "GO-1", Artifact: "*", Path: "/usr/bin/containerd"}, []bool{false, false, false, false}},
		{"its file", Allowance{ID: "GO-1", Artifact: "api", Path: "/usr/bin/runc"}, []bool{true, false, false, false}},
		{"another id", Allowance{ID: "GO-9", Artifact: "*"}, []bool{false, false, false, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.entry.Reason, tc.entry.Expires = "r", "2027-01-31"
			r := acceptedReport()
			if err := ApplyGate(&r, gateDoc(t, "", tc.entry), now); err != nil {
				t.Fatal(err)
			}
			for i, w := range tc.want {
				if got := r.Subjects[i].Findings[0].IsAccepted(); got != w {
					t.Errorf("%s: accepted = %v, want %v", r.Subjects[i].Name, got, w)
				}
			}
		})
	}
}

func TestApplyGateLeavesNotAffectedUnmarked(t *testing.T) {
	t.Parallel()
	r := acceptedReport()
	r.Subjects[1].Findings[0].VEX = &VEX{Status: VEXNotAffected, Justification: VEXCodeNotLinked}
	if err := ApplyGate(&r, gateDoc(t, "", Allowance{ID: "GO-1", Artifact: "os", Reason: "r", Expires: "2027-01-31"}), time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if r.Subjects[1].Findings[0].IsAccepted() {
		t.Fatal("a finding the VEX says is not affected is marked accepted")
	}
	if !r.Subjects[2].Findings[0].IsAccepted() {
		t.Fatal("the disk's finding, which its VEX does not judge, is not accepted")
	}
}

func TestApplyGateCountsAndFails(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	r := acceptedReport()
	if err := ApplyGate(&r, gateDoc(t, "", Allowance{ID: "GO-1", Artifact: "*", Reason: "r", Expires: "2027-01-31"}), now); err != nil {
		t.Fatal(err)
	}
	// GO-1 is accepted everywhere: the totals and an audit at the operator's own level count it
	// still, the gate's verdict does not.
	if n := r.Counts(); n[High] != 1 || n[Critical] != 1 {
		t.Fatalf("counts = %v, want the high and the critical", n)
	}
	alone := r.only(func(f Finding) bool { return f.ID == "GO-1" })
	alone.Gate = r.Gate
	if !alone.Failed(High, true) || alone.GateVerdict() != nil {
		t.Fatalf("the accepted high alone: --fail-on high fails %v (want true), the gate's verdict %v (want none)", alone.Failed(High, true), alone.GateVerdict())
	}
	// The gate counts fixable findings alone: CVE-2 has no fix, so it passes.
	if err := r.GateVerdict(); err != nil {
		t.Fatalf("gate verdict: %v", err)
	}
	r.Subjects[0].Findings[1].Fixed = []string{"2"}
	if err := r.GateVerdict(); err == nil || !strings.Contains(err.Error(), "fixable vulnerabilities at or above high") {
		t.Fatalf("gate verdict with a fixable critical = %v", err)
	}
	r.Gate.FixableOnly = false
	r.Subjects[0].Findings[1].Fixed = nil
	if err := r.GateVerdict(); err == nil {
		t.Fatal("a gate counting every finding passes a critical")
	}
	r.Gate.FailOn = "none"
	if err := r.GateVerdict(); err != nil {
		t.Fatalf("a gate failing on none: %v", err)
	}
	r.Subjects[0].Error = "no SBOM"
	if err := r.GateVerdict(); err == nil || !strings.Contains(err.Error(), "not audited") {
		t.Fatalf("an artifact not audited = %v", err)
	}
	if err := (Report{}).GateVerdict(); err == nil {
		t.Fatal("a report with no gate record gives a verdict")
	}
}

func TestReadGateIsStrict(t *testing.T) {
	t.Parallel()
	ok := `{"fail_on":"high","fixable_only":true,"allow":[{"id":"GO-1","artifact":"os","reason":"r","expires":"2099-01-01"}]}`
	if _, err := ReadGate([]byte(ok)); err != nil {
		t.Fatalf("a valid record (an entry far ahead: the year rule is the publisher's): %v", err)
	}
	for name, doc := range map[string]string{
		"unknown key":          `{"fail_on":"high","fixable_only":true,"allow":[],"since":"x"}`,
		"unknown entry key":    `{"fail_on":"high","allow":[{"id":"GO-1","artifact":"os","reason":"r","expires":"2027-01-01","until":"x"}]}`,
		"no fail_on":           `{"fixable_only":true,"allow":[]}`,
		"bad level":            `{"fail_on":"severe","allow":[]}`,
		"entry without reason": `{"fail_on":"high","allow":[{"id":"GO-1","artifact":"os","expires":"2027-01-01"}]}`,
		"overlapping entries":  `{"fail_on":"high","allow":[{"id":"GO-1","artifact":"*","reason":"r","expires":"2027-01-01"},{"id":"GO-1","artifact":"os","reason":"r","expires":"2027-01-01"}]}`,
		"two documents":        ok + ok,
		"not an object":        `[]`,
		"bad date":             `{"fail_on":"high","allow":[{"id":"GO-1","artifact":"os","reason":"r","expires":"soon"}]}`,
	} {
		if _, err := ReadGate([]byte(doc)); err == nil {
			t.Errorf("%s: read", name)
		}
	}
	r := acceptedReport()
	if err := ApplyGate(&r, []byte(`{"fail_on":"high","since":1}`), time.Now()); err == nil || r.Gate != nil {
		t.Fatalf("a bad record applied: %v, gate %v", err, r.Gate)
	}
}

func TestMakeGateKeepsTheEntriesInForceInOrder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	p := Policy{FailOn: High, On: true, FixableOnly: true, Allow: []Allowance{
		{ID: "B", Artifact: "os", Reason: "b", Expires: "2027-01-31"},
		{ID: "OLD", Artifact: "os", Reason: "o", Expires: "2026-12-14"},
		{ID: "A", Artifact: "api", Reason: "a", Expires: "2027-02-28"},
	}}
	doc, err := MakeGate(p, "", now)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := ReadGate(doc)
	if err != nil {
		t.Fatal(err)
	}
	if rec.FailOn != "high" || !rec.FixableOnly || rec.Override != "" || len(rec.Allow) != 2 || rec.Allow[0].ID != "B" || rec.Allow[1].ID != "A" {
		t.Fatalf("record = %+v", rec)
	}
	if bytes.Contains(doc, []byte("override")) {
		t.Fatalf("a gate passed records an override: %s", doc)
	}
	again, _ := MakeGate(p, "", now.Add(time.Hour))
	if !bytes.Equal(doc, again) || !SameGate(doc, again) {
		t.Fatalf("the same gate gives other bytes:\n%s\n%s", doc, again)
	}
	over, _ := MakeGate(p, "upstream has no fix", now)
	if SameGate(doc, over) {
		t.Fatal("a record with an override is the same as one without")
	}
	if rec, _ := ReadGate(over); rec.Override != "upstream has no fix" {
		t.Fatalf("override = %q", rec.Override)
	}
	off, _ := MakeGate(Policy{}, "", now)
	if rec, err := ReadGate(off); err != nil || rec.FailOn != "none" || rec.Allow == nil {
		t.Fatalf("a gate off: %+v %v", rec, err)
	}
	if SameGate(doc, []byte("{")) || SameGate([]byte("{"), []byte("{")) {
		t.Fatal("a record that does not decode is the same as one")
	}
}

func TestPrintSaysWhatTheGateAccepted(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	r := acceptedReport()
	r.Project, r.Version, r.Revision = "demo", "1.0.0", 3
	doc := gateDoc(t, "the vendor ships a fix next week",
		Allowance{ID: "GO-1", Artifact: "os", Reason: "runc reaches no x/net code", Expires: "2027-01-31"},
		Allowance{ID: "CVE-2", Artifact: "api", Reason: "old", Expires: "2026-12-01"})
	if err := ApplyGate(&r, doc, now); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := r.PrintAll(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"the release's audit gate (applied): refuses fixable high or critical findings; published past it: the vendor ships a fix next week; it fails now (--fail-on gate exits 1)\n",
		"; accepted until 2027-01-31: runc reaches no x/net code\n",
		"4 artifacts, vulnerabilities: 1 critical, 1 high; of which the release's gate accepted: 1 high\n",
		"the release's gate accepted CVE-2 in api until 2026-12-01: expired, its findings count\n",
		"; of which the release's gate accepted 1 high\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("print lacks %q:\n%s", want, out)
		}
	}
	var j bytes.Buffer
	if err := r.JSON(&j); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"gate": {`, `"fail_on": "high"`, `"override": "the vendor ships a fix next week"`, `"expired": [`, `"accepted": {`, `"reason": "runc reaches no x/net code"`} {
		if !strings.Contains(j.String(), want) {
			t.Errorf("JSON lacks %s:\n%s", want, j.String())
		}
	}
	if strings.Contains(j.String(), `"disk"`) {
		t.Errorf("JSON carries the disk mark:\n%s", j.String())
	}
	// Without a record, the report says nothing of a gate.
	plain := acceptedReport()
	b.Reset()
	_ = plain.PrintAll(&b)
	if strings.Contains(b.String(), "gate") {
		t.Errorf("a report with no record speaks of a gate:\n%s", b.String())
	}
}

// GateOf says why the record is not applied when it is not: none recorded, one that does not
// read, or no installer read to carry it; a record applied says nothing.
func TestGateOfSaysWhyNoRecordIsApplied(t *testing.T) {
	t.Parallel()
	d, err := name.NewDigest("r.example/acme/notes-installer@sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	inst := Target{Name: "installer", Digest: d}
	read := func(doc []byte, err error) AttestedGate {
		return func(context.Context, name.Digest) ([]byte, error) { return doc, err }
	}
	logf := func(string, ...any) {}
	for what, c := range map[string]struct {
		read    AttestedGate
		targets []Target
		note    string
		doc     bool
	}{
		"none recorded":       {read(nil, nil), []Target{inst}, "its project declared no audit gate (audit) when Stowage 0.67.0 published it", false},
		"one that won't read": {read([]byte(`{"fail_on":"x"}`), nil), []Target{inst}, "its record does not read (fail_on: ", false},
		"a read that fails":   {read(nil, errors.New("registry down")), []Target{inst}, "its record does not read (registry down)", false},
		"no installer":        {read([]byte(`{"fail_on":"high"}`), nil), nil, "the release's installer, which carries it, is not read", false},
		"applied":             {read([]byte(`{"fail_on":"high"}`), nil), []Target{inst}, "", true},
	} {
		doc, note, err := GateOf(context.Background(), c.read, c.targets, false, "notes 1.0.0 (revision 1)", GateRecordSince, logf)
		if err != nil || (doc != nil) != c.doc || c.note == "" && note != "" || !strings.HasPrefix(note, c.note) {
			t.Errorf("%s: doc %s, note %q, err %v", what, doc, note, err)
		}
	}
}

// Why a release records no gate is the cause that holds for the Stowage that published it,
// ordered by Stowage's own scheme: published before releases recorded their gate (a version
// that a string comparison would order after 0.67.0 included), or its project declared none; a
// version that does not read names both. --fail-on gate names the same cause.
func TestNoGateCauseNamesTheCauseThatHolds(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]string{
		"0.66.0":        "published by Stowage 0.66.0, before releases recorded their gate",
		"0.9.0":         "published by Stowage 0.9.0, before releases recorded their gate",
		"0.67.0-rc.1":   "published by Stowage 0.67.0-rc.1, before releases recorded their gate",
		"0.67.0":        "its project declared no audit gate (audit) when Stowage 0.67.0 published it",
		"0.100.0":       "its project declared no audit gate (audit) when Stowage 0.100.0 published it",
		"":              "its project declares no audit gate (audit), or a Stowage before 0.67.0 published it",
		"not-a-version": "its project declares no audit gate (audit), or a Stowage before 0.67.0 published it",
	} {
		if got := NoGateCause(v); got != want {
			t.Errorf("%q: %q, not %q", v, got, want)
		}
	}
	d, err := name.NewDigest("r.example/acme/notes-installer@sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	none := func(context.Context, name.Digest) ([]byte, error) { return nil, nil }
	_, _, err = GateOf(context.Background(), none, []Target{{Name: "installer", Digest: d}}, true, "notes 1.0.0 (revision 1)", "0.66.0", func(string, ...any) {})
	if err == nil || err.Error() != "--fail-on gate: notes 1.0.0 (revision 1) records no audit gate: published by Stowage 0.66.0, before releases recorded their gate" {
		t.Errorf("--fail-on gate: %v", err)
	}
}
