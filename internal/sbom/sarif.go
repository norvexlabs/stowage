package sbom

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
)

// SARIFUsage is audit --sarif's help line, the operator's and the installer's.
const SARIFUsage = "the report as SARIF 2.1.0, for a code-scanning view: every finding, accepted and not affected ones as suppressions"

// SARIF 2.1.0 (OASIS), as audit --sarif writes it for a code-scanning view.
const (
	sarifVersion = "2.1.0"
	sarifSchema  = "https://docs.oasis-open.org/sarif/sarif/v2.1.0/errata01/os/schemas/sarif-schema-2.1.0.json"
	// sarifFingerprint is the partialFingerprints key of a finding's identity across runs
	// (findingHash); it is also given as primaryLocationLineHash, the one key GitHub reads, as no
	// source line holds a finding.
	sarifFingerprint = "stowageFinding/v1"
)

type sarifLog struct {
	Version string     `json:"version"`
	Schema  string     `json:"$schema"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool              sarifTool          `json:"tool"`
	AutomationDetails sarifAutomation    `json:"automationDetails"`
	Invocations       []sarifInvocation  `json:"invocations"`
	Results           []sarifResult      `json:"results"`
	Properties        sarifRunProperties `json:"properties"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	Version        string      `json:"version,omitempty"`
	InformationURI string      `json:"informationUri"`
	Rules          []sarifRule `json:"rules"`
}

type sarifText struct {
	Text string `json:"text"`
}

type sarifRule struct {
	ID               string              `json:"id"`
	ShortDescription sarifText           `json:"shortDescription"`
	FullDescription  sarifText           `json:"fullDescription"`
	Help             sarifText           `json:"help"`
	HelpURI          string              `json:"helpUri,omitempty"`
	Default          sarifRuleConfig     `json:"defaultConfiguration"`
	Properties       sarifRuleProperties `json:"properties"`
}

type sarifRuleConfig struct {
	Level string `json:"level"`
}

type sarifRuleProperties struct {
	Tags []string `json:"tags"`
	// SecuritySeverity is GitHub's score of the rule, a number from 0.1 to 10 as a string;
	// absent for an advisory not rated yet.
	SecuritySeverity string `json:"security-severity,omitempty"`
	// Aliases are the advisory's other ids (a GHSA's CVE), sorted; absent when it has none.
	Aliases []string `json:"aliases,omitempty"`
}

type sarifAutomation struct {
	ID string `json:"id"`
}

type sarifInvocation struct {
	ExecutionSuccessful bool                `json:"executionSuccessful"`
	Notifications       []sarifNotification `json:"toolExecutionNotifications,omitempty"`
}

type sarifNotification struct {
	Level   string    `json:"level"`
	Message sarifText `json:"message"`
}

type sarifRunProperties struct {
	Project  string `json:"project"`
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	Channel  string `json:"channel,omitempty"`
	Tag      string `json:"tag,omitempty"`
	DBBuilt  string `json:"dbBuilt,omitempty"`
	OS       bool   `json:"os"`
}

type sarifResult struct {
	RuleID              string             `json:"ruleId"`
	RuleIndex           int                `json:"ruleIndex"`
	Level               string             `json:"level"`
	Message             sarifText          `json:"message"`
	Locations           []sarifLocation    `json:"locations"`
	PartialFingerprints map[string]string  `json:"partialFingerprints"`
	Suppressions        []sarifSuppression `json:"suppressions,omitempty"`
	Properties          sarifResultProps   `json:"properties"`
}

type sarifLocation struct {
	PhysicalLocation sarifPhysical  `json:"physicalLocation"`
	LogicalLocations []sarifLogical `json:"logicalLocations"`
}

type sarifPhysical struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifLogical struct {
	Name               string `json:"name"`
	FullyQualifiedName string `json:"fullyQualifiedName"`
	Kind               string `json:"kind"`
}

type sarifSuppression struct {
	Kind          string                `json:"kind"`
	Status        string                `json:"status"`
	Justification string                `json:"justification"`
	Properties    *sarifSuppressionProp `json:"properties,omitempty"`
}

type sarifSuppressionProp struct {
	Expires string `json:"expires"`
}

type sarifResultProps struct {
	Artifact string   `json:"artifact"`
	Digest   string   `json:"digest"`
	Owner    string   `json:"owner"`
	Package  string   `json:"package"`
	Version  string   `json:"installedVersion"`
	Type     string   `json:"type"`
	Source   string   `json:"source,omitempty"`
	Path     string   `json:"path,omitempty"`
	Severity Severity `json:"severity"`
	FixState string   `json:"fixState"`
	Fixed    []string `json:"fixedIn,omitempty"`
	Standing string   `json:"standing"`
}

// standingNames are the words a SARIF result's properties.standing takes, per standing.
var standingNames = map[standing]string{
	notAffected: "not-affected", accepted: "accepted", attention: "attention",
	fixableUnrated: "fixable-unrated", fixableLower: "fixable-lower", wontFix: "wont-fix", noFix: "no-fix",
}

// sarifLevel is a result's level for a finding of s: error at high and above, warning at medium,
// note below.
func sarifLevel(s Severity) string {
	switch {
	case s >= High:
		return "error"
	case s == Medium:
		return "warning"
	}
	return "note"
}

// securitySeverity is GitHub's score for a rule of s, in its bands (critical over 9.0, high 7.0 to
// 8.9, medium 4.0 to 6.9, low 0.1 to 3.9); "" for one not rated yet, which GitHub then rates none.
func securitySeverity(s Severity) string {
	switch s {
	case Critical:
		return "9.5"
	case High:
		return "8.0"
	case Medium:
		return "5.5"
	case Low:
		return "2.0"
	case Negligible:
		return "0.5"
	}
	return ""
}

// advisoryURI is the page of an advisory, for the id schemes with one canonical page: CVE (NVD),
// GHSA (GitHub) and GO (the Go vulnerability database); "" for another.
func advisoryURI(id string) string {
	switch {
	case strings.HasPrefix(id, "CVE-"):
		return "https://nvd.nist.gov/vuln/detail/" + url.PathEscape(id)
	case strings.HasPrefix(id, "GHSA-"):
		return "https://github.com/advisories/" + url.PathEscape(id)
	case strings.HasPrefix(id, "GO-"):
		return "https://pkg.go.dev/vuln/" + url.PathEscape(id)
	}
	return ""
}

// artifactURI is where a finding of s is, as a relative URI: the artifact's name, its platform,
// then the file the finding's package was found in when the SBOM says (each segment escaped).
func artifactURI(s Subject, path string) string {
	var segs []string
	for _, p := range []string{s.Name, s.Platform, path} {
		for seg := range strings.SplitSeq(p, "/") {
			if seg != "" {
				segs = append(segs, url.PathEscape(seg))
			}
		}
	}
	return strings.Join(segs, "/")
}

// findingHash is a finding's identity across runs: its artifact (and platform), advisory,
// package, type and file — not the installed version, so a finding kept by an upgrade that did
// not fix it stays one alert.
func findingHash(s Subject, f Finding) string {
	h := sha256.New()
	for _, p := range []string{s.Name, s.Platform, f.ID, f.Package, f.Type, f.Path} {
		fmt.Fprintf(h, "%d:%s;", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// suppressionsOf are a finding's SARIF suppressions, by its standing: not affected (the
// artifact's VEX) or accepted by the release's gate (its allowance's reason and expiry); none for
// another, which needs looking at.
func suppressionsOf(f Finding) []sarifSuppression {
	switch standingOf(f) {
	case notAffected:
		why := "not affected: the artifact's VEX says the binary does not link the vulnerable code"
		if f.VEX.Justification != "" {
			why += " (" + f.VEX.Justification + ")"
		}
		return []sarifSuppression{{Kind: "external", Status: "accepted", Justification: why}}
	case accepted:
		return []sarifSuppression{{Kind: "external", Status: "accepted",
			Justification: "accepted by the release's gate: " + strings.TrimSpace(f.Accepted.Reason),
			Properties:    &sarifSuppressionProp{Expires: f.Accepted.Expires}}}
	}
	return nil
}

// sarifMessage says a finding for people: the advisory, the package, its version and type, the
// artifact and file, and its fix.
func sarifMessage(s Subject, f Finding) string {
	return fmt.Sprintf("%s (%s) in %s %s (%s) in %s%s: %s", f.ID, plainSeverity(f.Severity), f.Package, f.Version, f.Type,
		s.Label(), inText(f), fixText(f))
}

// SARIF writes r as one SARIF 2.1.0 run of the tool stowage at toolVersion ("" leaves it out):
// a rule per advisory, at its findings' highest severity; a result per finding in each artifact,
// its standing as a suppression (not affected, accepted by the release's gate) or none (it needs
// looking at); an artifact not audited as an error notification of the invocation, which then did
// not succeed. Rules and results are sorted: the same report gives the same bytes.
func (r Report) SARIF(w io.Writer, toolVersion string) error {
	type item struct {
		s Subject
		f Finding
	}
	var items []item
	top := map[string]Severity{}
	inv := sarifInvocation{ExecutionSuccessful: true}
	for _, s := range r.Subjects {
		if s.Error != "" {
			inv.ExecutionSuccessful = false
			inv.Notifications = append(inv.Notifications, sarifNotification{Level: "error",
				Message: sarifText{Text: fmt.Sprintf("%s (%s): not audited: %s", s.Label(), s.Digest, s.Error)}})
			continue
		}
		for _, f := range s.Findings {
			items = append(items, item{s, f})
			top[f.ID] = max(top[f.ID], f.Severity)
		}
	}
	slices.SortFunc(inv.Notifications, func(a, b sarifNotification) int { return cmp.Compare(a.Message.Text, b.Message.Text) })
	slices.SortStableFunc(items, func(a, b item) int {
		return cmp.Or(cmp.Compare(a.s.Name, b.s.Name), cmp.Compare(a.s.Platform, b.s.Platform), cmp.Compare(a.f.ID, b.f.ID),
			cmp.Compare(a.f.Package, b.f.Package), cmp.Compare(a.f.Version, b.f.Version), cmp.Compare(a.f.Type, b.f.Type),
			cmp.Compare(a.f.Path, b.f.Path))
	})

	// Each advisory's aliases, every finding's, and its description, the first the sorted
	// findings give.
	aliases, about := map[string][]string{}, map[string]string{}
	for _, x := range items {
		aliases[x.f.ID] = union(aliases[x.f.ID], x.f.Aliases)
		about[x.f.ID] = cmp.Or(about[x.f.ID], x.f.Description)
	}
	ids := make([]string, 0, len(top))
	for id := range top {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	rules := make([]sarifRule, len(ids))
	index := make(map[string]int, len(ids))
	for i, id := range ids {
		index[id] = i
		sev := top[id]
		text := fmt.Sprintf("%s: a known vulnerability (%s)", id, plainSeverity(sev))
		help := text
		if u := advisoryURI(id); u != "" {
			help += ", described at " + u
		}
		full := cmp.Or(about[id], text)
		rules[i] = sarifRule{ID: id, ShortDescription: sarifText{text}, FullDescription: sarifText{full}, Help: sarifText{help},
			HelpURI: advisoryURI(id), Default: sarifRuleConfig{sarifLevel(sev)},
			Properties: sarifRuleProperties{Tags: []string{"security", "vulnerability"}, SecuritySeverity: securitySeverity(sev),
				Aliases: slices.Sorted(slices.Values(aliases[id]))}}
	}

	results := make([]sarifResult, len(items))
	for i, x := range items {
		hash := findingHash(x.s, x.f)
		results[i] = sarifResult{
			RuleID: x.f.ID, RuleIndex: index[x.f.ID], Level: sarifLevel(x.f.Severity),
			Message: sarifText{sarifMessage(x.s, x.f)},
			Locations: []sarifLocation{{
				PhysicalLocation: sarifPhysical{sarifArtifactLocation{artifactURI(x.s, x.f.Path)}},
				LogicalLocations: []sarifLogical{{Name: x.f.Package, FullyQualifiedName: x.s.Label() + "/" + x.f.Package, Kind: "module"}},
			}},
			PartialFingerprints: map[string]string{sarifFingerprint: hash, "primaryLocationLineHash": hash},
			Suppressions:        suppressionsOf(x.f),
			Properties: sarifResultProps{Artifact: x.s.Label(), Digest: x.s.Digest, Owner: x.s.Owner, Package: x.f.Package,
				Version: x.f.Version, Type: x.f.Type, Source: x.f.Source, Path: x.f.Path, Severity: x.f.Severity,
				FixState: x.f.State, Fixed: x.f.Fixed, Standing: standingNames[standingOf(x.f)]},
		}
	}

	// The category: a code-scanning view replaces a category's alerts with its latest upload's,
	// so the VM's OS (audit --os) is a category apart from the rest.
	category := "stowage-audit/" + r.Project + "/"
	if r.OS {
		category = "stowage-audit/" + r.Project + "/os/"
	}
	log := sarifLog{Version: sarifVersion, Schema: sarifSchema, Runs: []sarifRun{{
		Tool: sarifTool{sarifDriver{Name: "stowage", Version: toolVersion,
			InformationURI: "https://github.com/norvexlabs/stowage", Rules: rules}},
		AutomationDetails: sarifAutomation{category},
		Invocations:       []sarifInvocation{inv},
		Results:           results,
		Properties: sarifRunProperties{Project: r.Project, Version: r.Version, Revision: r.Revision, Channel: r.Channel,
			Tag: r.Tag, DBBuilt: r.DBBuilt, OS: r.OS},
	}}}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(log)
}
