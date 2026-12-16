package sbom

import (
	"strings"
	"testing"
)

// printed is r as Print writes it.
func printed(t *testing.T, r Report) string {
	t.Helper()
	var b strings.Builder
	if err := r.Print(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func wants(t *testing.T, what, out string, has []string, lacks []string) {
	t.Helper()
	for _, s := range has {
		if !strings.Contains(out, s) {
			t.Errorf("%s lacks %q:\n%s", what, s, out)
		}
	}
	for _, s := range lacks {
		if strings.Contains(out, s) {
			t.Errorf("%s holds %q:\n%s", what, s, out)
		}
	}
}

// The default print opens with the verdict: OK when nothing is fixable at high or above (and
// every artifact was audited), each other standing counted once per distinct finding, in plain
// words; the gate record's state and the VM's OS left out are said there too.
func TestPrintGivesTheVerdictFirst(t *testing.T) {
	t.Parallel()
	notAff := &VEX{Status: VEXNotAffected}
	ok := Report{Project: "notes", Version: "1.0.0", Revision: 1, Channel: "stable", OSLeftOut: true,
		GateNote: "the release records none", Subjects: []Subject{
			{Name: "api", Owner: "project", Findings: []Finding{
				{ID: "CVE-1", Severity: Unknown, Package: "zlib", Version: "1", Type: "deb", State: "not-fixed"},
				{ID: "CVE-2", Severity: Critical, Package: "zlib", Version: "1", Type: "deb", State: "not-fixed"},
				{ID: "CVE-3", Severity: Low, Package: "bash", Version: "5", Type: "deb", State: "not-fixed"},
				{ID: "CVE-4", Severity: Medium, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.1"}},
				{ID: "GO-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"}, VEX: notAff},
				{ID: "CVE-5", Severity: High, Package: "tar", Version: "1", Type: "deb", State: "wont-fix"},
			}},
			{Name: "front", Owner: "stowage", Findings: []Finding{
				{ID: "CVE-6", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"},
					Accepted: &Accepted{Reason: "r", Expires: "2027-02-01"}},
			}},
			{Name: "backup", Owner: "stowage", Findings: []Finding{
				{ID: "CVE-6", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"},
					Accepted: &Accepted{Reason: "r", Expires: "2027-01-15"}},
			}},
		}}
	out := printed(t, ok)
	wants(t, "nothing needing attention", out, []string{
		"notes 1.0.0 (revision 1, stable)\nOK: nothing needs your attention.\n",
		"  3 artifacts audited\n",
		"  fixable, lower severity: 1 (1 medium)",
		"  accepted by the release's gate: 1 (1 critical), the earliest until 2027-01-15\n",
		"  not affected: 1 (1 high)",
		"  no fix published yet: 3 (1 critical, 1 low, 1 not rated yet), mostly zlib in api (2)\n",
		"  no fix coming, its maintainer declines one: 1 (1 high)\n",
		"the release's audit gate is not applied: the release records none; nothing is accepted\n",
		"the VM's OS (the OS bundle and its disks) is not audited here: audit --os audits it\n",
		"audit --all",
	}, []string{"Needs your attention", "unknown", "fixable, high or critical"})

	// Fixable at high or above, not accepted: one line per package version and group, its
	// advisories counted once, the artifacts it is in named, its fix and its owner said.
	att := Report{Project: "notes", Version: "1.0.0", Revision: 1, Gate: &ReleaseGate{FailOn: "high", FixableOnly: true},
		Subjects: []Subject{
			{Name: "front", Owner: "stowage", Findings: []Finding{
				{ID: "GO-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"}, Path: "/usr/bin/caddy"},
				{ID: "GO-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"}, Path: "/usr/bin/other"},
				{ID: "GO-2", Severity: Critical, Package: "stdlib", Version: "go1.24.1", Type: "go-module", Fixed: []string{"1.24.2"}},
			}},
			{Name: "backup", Owner: "stowage", Findings: []Finding{
				{ID: "GO-3", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.3.0"}},
			}},
			{Name: "api", Owner: "project", Findings: []Finding{
				{ID: "CVE-9", Severity: Medium, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.1"}},
				{ID: "CVE-8", Severity: High, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.2"}},
			}},
			{Name: "installer", Platform: "darwin/arm64", Owner: "stowage", Error: "no SBOM"},
		}}
	out = printed(t, att)
	wants(t, "findings needing attention", out, []string{
		"\n4 findings and 1 artifact not audited need your attention.\n",
		"  3 artifacts audited\n",
		"  fixable, high or critical: 4 (1 critical, 3 high): they need your attention\n",
		"the release's audit gate: fails on high, fixable findings only\n",
		"\nNeeds your attention:\n  installer (darwin/arm64): not audited: no SBOM\n",
		"  stdlib go1.24.1 (go-module) in front: 1 advisory (1 critical), fixed when built with Go 1.24.2. Owner: Stowage",
		"  golang.org/x/net 0.1.0 (go-module) in front, backup: 2 advisories (2 high), fixed when built with golang.org/x/net 0.2.0 (GO-1), 0.3.0 (GO-3). Owner: Stowage",
		"  curl 8 (deb) in api: 1 advisory (1 high), a fix exists upstream (8.2). Owner: the project",
		"  stdlib go1.24.1 (go-module) in front: 1 advisory (1 critical), fixed when built with Go 1.24.2. Owner",
	}, []string{"not applied", "VM's OS", "OK:"})
	if strings.Index(out, "stdlib") > strings.Index(out, "golang.org/x/net 0.1.0 (go-module) in") {
		t.Errorf("the most severe component is not first:\n%s", out)
	}

	// One finding needing attention; the VM's OS (audit --os): its bundle and disks one group,
	// a finding they share counted once.
	osRep := Report{Project: "notes", Version: "1.0.0", Revision: 1, OS: true, Subjects: []Subject{
		{Name: "os", Owner: "project", Findings: []Finding{{ID: "CVE-1", Severity: High, Package: "containerd", Version: "1.7", Type: "deb", Fixed: []string{"1.7.9"}}}},
		{Name: "disk-qcow2", Owner: "project", disk: true, Findings: []Finding{{ID: "CVE-1", Severity: High, Package: "containerd", Version: "1.7", Type: "deb", Fixed: []string{"1.7.9"}}}},
	}}
	out = printed(t, osRep)
	wants(t, "the VM's OS", out, []string{
		"notes 1.0.0 (revision 1), the VM's OS\n1 finding needs your attention.\n",
		"  fixable, high or critical: 1 (1 high)",
		"  containerd 1.7 (deb) in the VM's OS: 1 advisory (1 high), a fix exists upstream (1.7.9). Owner: the VM's OS",
	}, []string{"audit --os audits it", "disk-qcow2"})

	// A finding accepted in one artifact but not in another counts once, at its heaviest standing.
	split := Report{Project: "notes", Version: "1.0.0", Revision: 1, Subjects: []Subject{
		{Name: "front", Owner: "stowage", Findings: []Finding{{ID: "CVE-6", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"}, Accepted: &Accepted{Reason: "r", Expires: "2027-01-15"}}}},
		{Name: "api", Owner: "project", Findings: []Finding{{ID: "CVE-6", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"}}}},
	}}
	out = printed(t, split)
	wants(t, "a finding accepted in one artifact alone", out, []string{
		"1 finding needs your attention.\n", "  fixable, high or critical: 1 (1 critical)", "  openssl 3 (apk) in api: 1 advisory",
	}, []string{"accepted by the release's gate", "in front"})

	// A run --fail-on fails never reads OK: the verdict says it fails, and why.
	lower := Report{Project: "notes", Version: "1.0.0", Revision: 1, Subjects: []Subject{
		{Name: "api", Owner: "project", Findings: []Finding{{ID: "CVE-9", Severity: Medium, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.1"}}}},
	}}
	lower.SetFails(lower.Verdict(Medium, true))
	out = printed(t, lower)
	wants(t, "a run failing at medium", out, []string{
		"Nothing is fixable at high or critical, and every artifact was audited.\nThis audit fails (exit 1): vulnerabilities at or above medium.\n",
	}, []string{"OK:"})
	lower.SetFails(lower.Verdict(High, true))
	wants(t, "a run passing at high", printed(t, lower), []string{"OK: nothing needs your attention.\n"}, []string{"fails"})
	att.SetFails(att.Verdict(Critical, true))
	wants(t, "a run failing with findings needing attention", printed(t, att), []string{
		"4 findings and 1 artifact not audited need your attention.\nThis audit fails (exit 1): not audited: installer (darwin/arm64).\n",
	}, nil)

	// --all says what the run left out too.
	var all strings.Builder
	if err := ok.PrintAll(&all); err != nil {
		t.Fatal(err)
	}
	wants(t, "--all", all.String(), []string{
		"the release's audit gate is not applied: the release records none; nothing is accepted\n",
		"the VM's OS (the OS bundle and its disks) is not audited here: audit --os audits it\n",
	}, nil)

	// Nothing found at all.
	out = printed(t, Report{Project: "notes", Version: "1.0.0", Revision: 1, Subjects: []Subject{{Name: "api", Owner: "project", Findings: []Finding{}}}})
	wants(t, "a clean release", out, []string{"OK: nothing needs your attention.\n  1 artifact audited, no known vulnerability\n"}, []string{"audit --all", "Needs your attention"})
}
