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
// every artifact was audited); the gate record's state and the VM's OS left out are said there
// too, the hints in the run's own command line. A module with nothing to act on is one line: its
// findings counted by standing, the high and critical among them said; those with nothing to act
// on or watch (no finding, or only findings their VEX says are not affected) share one line.
func TestPrintGivesTheVerdictFirst(t *testing.T) {
	t.Parallel()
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
				{ID: "CVE-7", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"},
					Accepted: &Accepted{Reason: "r", Expires: "2027-01-15"}},
			}},
			{Name: "backup", Owner: "stowage", Findings: []Finding{}},
			{Name: "chown", Owner: "stowage", Findings: []Finding{
				{ID: "GO-2", Severity: High, Package: "stdlib", Version: "go1.24.1", Type: "go-module", Fixed: []string{"1.24.2"}, VEX: notAff, Path: "/a"},
				{ID: "GO-2", Severity: High, Package: "stdlib", Version: "go1.24.1", Type: "go-module", Fixed: []string{"1.24.2"}, VEX: notAff, Path: "/b"},
			}},
		}}
	out := printed(t, ok)
	wants(t, "nothing needing attention", out, []string{
		"notes 1.0.0 (revision 1, stable)\nOK: nothing needs your attention.\n  4 artifacts audited\n",
		"the release's audit gate is not applied: published by Stowage 0.66.0, before releases recorded their gate; nothing is accepted\n",
		"the VM's OS (the OS bundle and its disks) is not audited here: `notes-stow audit --dir /srv/notes --os` audits it\n",
		"\n\napi, the project's image: OK; 1 fixable, lower severity; 1 fixable, not rated yet; 3 with no fix yet (1 critical); 1 with no fix coming (1 high); 1 not affected (1 high)\n" +
			"front, built by Stowage: OK; 2 accepted by the gate until 2027-01-15 (2 critical)\n" +
			"nothing to act on: backup, chown (1 finding their VEX says are not affected)\n",
		"\nEvery finding, each advisory in each file: `notes-stow audit --dir /srv/notes --all`.\n",
	}, []string{"needs your attention:", "unknown", "fixable, high or critical", "\nbackup,", "\nchown,"})

	// Fixable at high or above, not accepted: under its module, one line per source package and
	// version, its advisories counted once, its fix said; the module says, once, whose it is and
	// what fixes it. The modules needing attention come first, the most severe first; a module
	// with a subject not read says so; a module of several subjects names where each package is.
	att := Report{Project: "notes", Version: "1.0.0", Revision: 1, Gate: &ReleaseGate{FailOn: "high", FixableOnly: true},
		Subjects: []Subject{
			{Name: "backup", Owner: "stowage", Findings: []Finding{
				{ID: "GO-3", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.3.0"}},
			}},
			{Name: "installer", Platform: "linux/amd64", Owner: "stowage", Findings: []Finding{}},
			{Name: "installer", Platform: "darwin/arm64", Owner: "stowage", Error: "no SBOM"},
			{Name: "front", Owner: "stowage", Findings: []Finding{
				{ID: "GO-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"}, Path: "/usr/bin/caddy"},
				{ID: "GO-1", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.2.0"}, Path: "/usr/bin/other"},
				{ID: "GO-4", Severity: High, Package: "golang.org/x/net", Version: "0.1.0", Type: "go-module", Fixed: []string{"0.3.0"}},
				{ID: "GO-2", Severity: Critical, Package: "stdlib", Version: "go1.24.1", Type: "go-module", Fixed: []string{"1.24.2"}},
			}},
			{Name: "api", Owner: "project", Findings: []Finding{
				{ID: "CVE-9", Severity: Medium, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.1"}},
				{ID: "CVE-8", Severity: High, Package: "curl", Version: "8", Type: "deb", Fixed: []string{"8.2"}},
			}},
			{Name: "web", Owner: "project", Error: "no SBOM"},
			{Name: "postgres", Owner: "project", Findings: []Finding{
				{ID: "CVE-11", Severity: High, Package: "busybox", Version: "1.37.0-r31", Type: "apk", Fixed: []string{"1.37.0-r32"}},
				{ID: "CVE-11", Severity: High, Package: "busybox-binsh", Source: "busybox", Version: "1.37.0-r31", Type: "apk", Fixed: []string{"1.37.0-r32"}},
				{ID: "CVE-11", Severity: High, Package: "ssl_client", Source: "busybox", Version: "1.37.0-r31", Type: "apk", Fixed: []string{"1.37.0-r32"}},
				{ID: "CVE-12", Severity: High, Package: "libssl3", Source: "openssl", Version: "3.5", Type: "apk", Fixed: []string{"3.6"}},
			}},
		}}
	out = printed(t, att)
	wants(t, "findings needing attention", out, []string{
		"\n7 findings and 2 artifacts not audited need your attention.\n",
		"  5 artifacts audited\n",
		"the release's audit gate (applied): refuses fixable high or critical findings; it fails now (--fail-on gate exits 1)\n",
		"\nfront, built by Stowage: 3 findings need your attention: a Stowage release that fixes it, then a ship\n" +
			"  stdlib go1.24.1 (go-module): 1 advisory (1 critical), fixed when built with Go 1.24.2\n" +
			"  golang.org/x/net 0.1.0 (go-module): 2 advisories (2 high), fixed when built with golang.org/x/net 0.2.0 (GO-1), 0.3.0 (GO-4)\n",
		"\npostgres, the project's image: 2 findings need your attention: rebuild it with the fix, then a ship\n" +
			"  busybox 1.37.0-r31 (busybox, busybox-binsh, ssl_client): 1 advisory (1 high), a fix exists upstream (1.37.0-r32)\n" +
			"  openssl 3.5 (libssl3): 1 advisory (1 high), a fix exists upstream (3.6)\n",
		"\nbackup, built by Stowage: 1 finding needs your attention: a Stowage release that fixes it, then a ship\n" +
			"  golang.org/x/net 0.1.0 (go-module): 1 advisory (1 high), fixed when built with golang.org/x/net 0.3.0\n",
		"\napi, the project's image: 1 finding needs your attention: rebuild it with the fix, then a ship\n" +
			"  curl 8 (deb): 1 advisory (1 high), a fix exists upstream (8.2)\n  fixable, lower severity: 1 (1 medium): a fix exists: rebuild it with the fix, then a ship\n",
		"\ninstaller, built by Stowage: partly audited\n  installer (darwin/arm64): not audited: no SBOM\n",
		"\nweb, the project's image: not audited\n  web: not audited: no SBOM\n",
		"`audit --all`",
	}, []string{"not applied", "VM's OS", "OK", "next update", "nothing to act on", "rebuild of the artifact"})
	order := []string{"\nfront,", "\npostgres,", "\nbackup,", "\napi,", "\ninstaller,", "\nweb,"}
	for i := 1; i < len(order); i++ {
		if strings.Index(out, order[i-1]) > strings.Index(out, order[i]) {
			t.Errorf("%q is not before %q:\n%s", order[i-1], order[i], out)
		}
	}

	// The VM's OS (audit --os): its bundle and disks one module, a finding they share counted
	// once; the binary packages of one source counted once per advisory; a report of one module
	// prints its block, the packages with most findings without a fix named.
	kernel := func(id, pkg string) Finding {
		return Finding{ID: id, Severity: Medium, Package: pkg, Source: "linux", Version: "6.8.0-50.51", Type: "deb", State: "not-fixed"}
	}
	osRep := Report{Project: "notes", Version: "1.0.0", Revision: 1, OS: true, Subjects: []Subject{
		{Name: "os", Owner: "project", Findings: []Finding{
			{ID: "CVE-1", Severity: High, Package: "containerd", Version: "1.7", Type: "deb", Fixed: []string{"1.7.9"}},
			kernel("CVE-20", "linux-image-6.8.0-50-generic"), kernel("CVE-20", "linux-modules-6.8.0-50-generic"),
			kernel("CVE-21", "linux-image-6.8.0-50-generic"), kernel("CVE-21", "linux-modules-6.8.0-50-generic"),
			kernel("CVE-22", "linux-image-6.8.0-50-generic"),
			{ID: "CVE-23", Severity: Low, Package: "libc6", Source: "glibc", Version: "2.39", Type: "deb", State: "not-fixed"},
			{ID: "CVE-24", Severity: Low, Package: "libc-bin", Source: "glibc", Version: "2.39", Type: "deb", State: "not-fixed"},
			{ID: "CVE-25", Severity: Low, Package: "zlib1g", Source: "zlib", Version: "1.3", Type: "deb", State: "not-fixed"},
			{ID: "CVE-26", Severity: Low, Package: "bash", Version: "5", Type: "deb", State: "not-fixed"},
		}},
		{Name: "disk-qcow2", Owner: "project", disk: true, Findings: []Finding{{ID: "CVE-1", Severity: High, Package: "containerd", Version: "1.7", Type: "deb", Fixed: []string{"1.7.9"}}}},
	}}
	out = printed(t, osRep)
	wants(t, "the VM's OS", out, []string{
		"notes 1.0.0 (revision 1), the VM's OS\n1 finding needs your attention.\n",
		"\nthe VM's OS, the OS bundle and its disks: its base (the project's shapes.kairos pins) and the packages Stowage adds: 1 finding needs your attention: a newer base pin or Stowage release, then a ship\n" +
			"  containerd 1.7 (deb) in os, disk-qcow2: 1 advisory (1 high), a fix exists upstream (1.7.9)\n" +
			"  no fix published yet: 7 (3 medium, 4 low), the most: linux (3), glibc (2), bash (1)\n",
	}, []string{"audit --os` audits it", "\ndisk-qcow2,", "mostly"})
	osRep.Subjects = osRep.Subjects[:1]
	osRep.Subjects[0].Findings = osRep.Subjects[0].Findings[8:9]
	wants(t, "the VM's OS, nothing to act on", printed(t, osRep), []string{
		"\nthe VM's OS, the OS bundle and its disks: its base (the project's shapes.kairos pins) and the packages Stowage adds: OK\n" +
			"  no fix published yet: 1 (1 low), all in zlib\n",
	}, []string{"nothing to act on"})

	// A finding accepted in one artifact but not in another: the verdict counts it once, at its
	// heaviest standing; each module says its own.
	split := Report{Project: "notes", Version: "1.0.0", Revision: 1, Subjects: []Subject{
		{Name: "front", Owner: "stowage", Findings: []Finding{{ID: "CVE-6", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"}, Accepted: &Accepted{Reason: "r", Expires: "2027-01-15"}}}},
		{Name: "api", Owner: "project", Findings: []Finding{{ID: "CVE-6", Severity: Critical, Package: "openssl", Version: "3", Type: "apk", Fixed: []string{"3.1"}}}},
	}}
	out = printed(t, split)
	wants(t, "a finding accepted in one artifact alone", out, []string{
		"\n1 finding needs your attention.\n",
		"\napi, the project's image: 1 finding needs your attention",
		"\n\nfront, built by Stowage: OK; 1 accepted by the gate until 2027-01-15 (1 critical)\n",
	}, nil)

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
		"7 findings and 2 artifacts not audited need your attention.\nThis audit fails (exit 1): not audited: ",
	}, nil)

	// The gate's line says whether it passes now; under --fail-on gate, the run's exit status.
	lower.Gate = &ReleaseGate{FailOn: "high", FixableOnly: true}
	wants(t, "a gate passing", printed(t, lower), []string{"the release's audit gate (applied): refuses fixable high or critical findings; it passes now\n"}, nil)
	lower.GateRun = true
	lower.SetFails(lower.GateVerdict())
	wants(t, "a gate run passing", printed(t, lower), []string{"the release's audit gate, run now (--fail-on gate): refuses fixable high or critical findings; passes (exit 0)\n"}, []string{"now (--fail-on gate exits 1)"})
	lower.Gate = &ReleaseGate{FailOn: "medium"}
	lower.SetFails(lower.GateVerdict())
	wants(t, "a gate run failing", printed(t, lower), []string{
		"This audit fails (exit 1): vulnerabilities at or above medium, which the release's gate refuses.\n",
		"the release's audit gate, run now (--fail-on gate): refuses medium, high or critical findings; fails (exit 1)\n",
	}, nil)
	lower.Gate, lower.GateRun = &ReleaseGate{FailOn: "none"}, false
	wants(t, "a gate refusing nothing", printed(t, lower), []string{"the release's audit gate (applied): refuses no finding; it passes now\n"}, nil)
	// The gate judged the whole release; a run reading part of it says which part.
	lower.OSLeftOut = true
	wants(t, "a gate on what was read", printed(t, lower), []string{"refuses no finding; it passes now, on what this audit read (not the VM's OS)\n"}, nil)
	lower.OSLeftOut, lower.OS = false, true
	wants(t, "a gate on the VM's OS", printed(t, lower), []string{"refuses no finding; it passes now, on the VM's OS alone\n"}, nil)

	// --all says what the run left out too.
	var all strings.Builder
	if err := ok.PrintAll(&all); err != nil {
		t.Fatal(err)
	}
	wants(t, "--all", all.String(), []string{
		"the release's audit gate is not applied: published by Stowage 0.66.0, before releases recorded their gate; nothing is accepted\n",
		"the VM's OS (the OS bundle and its disks) is not audited here: `notes-stow audit --dir /srv/notes --os` audits it\n",
	}, nil)

	// Nothing found at all: the only module's block.
	out = printed(t, Report{Project: "notes", Version: "1.0.0", Revision: 1, Subjects: []Subject{{Name: "api", Owner: "project", Findings: []Finding{}}}})
	wants(t, "a clean release", out, []string{
		"OK: nothing needs your attention.\n  1 artifact audited, no known vulnerability\n\napi, the project's image: OK, no known vulnerability\n",
	}, []string{"audit --all", "nothing to act on"})
}
