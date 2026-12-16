package sbom

import "strings"

// AuditLong is `audit --help`'s text for the program prog runs it as (stowage, <short>-stow):
// what it prints, examples, and the standard formats for a tool of the operator's own.
func AuditLong(prog string) string {
	return strings.ReplaceAll(`Check a release's SBOMs are attested by a trusted key and scan them for known vulnerabilities.

It prints a verdict first: what needs your attention (a fixable high or critical finding that the
release's gate does not accept and its VEX does not say is not affected, or an artifact not
audited), then a block per artifact with something to act on (whose it is, what fixes it, and a
table of its advisories: severity, advisory, the CVEs it aliases, package, installed version,
fix, standing and description), a line per other artifact, and one line naming those with
nothing to act on. The VM's OS (the OS bundle and its disks) is audited apart, with --os.

Examples:
  PROG audit                      the verdict
  PROG audit --all                every finding, each advisory in each file, with its CVEs
  PROG audit --os                 the VM's OS alone
  PROG audit --fail-on gate       exit 1 where the release's own gate refuses now
  PROG audit --fail-on high       exit 1 on a finding at high or above
  PROG audit --json               the report as JSON, in Stowage's own shape, aliases included
  PROG audit --sarif              the report as SARIF 2.1.0, for a code-scanning view

--sarif gives every finding as a result, its rule the advisory; a finding the release's gate
accepts (the allowance's reason and expiry) or its VEX says is not affected carries a
suppression, one that needs looking at none; an artifact not audited is an error notification.
The exit status is the same as without it.

For a scanner or a dashboard of your own, take the standard formats:
PROG sbom export DIR writes each artifact's SBOM (SPDX) and its VEX (OpenVEX), verified, e.g.
  grype sbom:DIR/api.spdx.json --vex DIR/api.openvex.json -o sarif
  trivy sbom --vex DIR/api.openvex.json DIR/api.spdx.json`, "PROG", prog)
}

// ExportLong is `sbom export --help`'s text for the program prog runs it as.
func ExportLong(prog string) string {
	return strings.ReplaceAll(`Write each artifact's SBOM (SPDX 2.3 JSON) and, when it carries one, its VEX (OpenVEX), both
verified as attested by a trusted key, into DIR, with index.json naming them: the standard
formats, for a tool of your own (Dependency-Track, grype, Trivy).

The VEX says which findings of a Go program are not affected (its binary does not link the
vulnerable code), as PROG audit judges them; given to grype (--vex) or Trivy (--vex), it leaves
out the same findings.

Examples:
  PROG sbom export ./sbom
  grype sbom:./sbom/api.spdx.json --vex ./sbom/api.openvex.json -o sarif

PROG audit scans the same documents and prints a verdict.`, "PROG", prog)
}
