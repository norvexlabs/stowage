package sbom

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The OpenVEX document a release's artifact carries beside its SBOM: what govulncheck, reading
// each Go program the SBOM lists, found linked of the vulnerable code the Go vulnerability
// database knows. ship attests it with the release keys by `cosign attest --type openvex`, whose
// in-toto predicate type is OpenVEX's namespace (OpenVEX's ATTESTING.md; cosign v3's
// attestation.OpenVexNamespace); the document itself is of the v0.2.0 context. An audit reads
// the newest a trusted key attested.
const (
	VEXPredicateType = "https://openvex.dev/ns"
	VEXCosignType    = "openvex"
	vexContext       = "https://openvex.dev/ns/v0.2.0"
)

// The statuses a VEX gives a finding, and the one justification a not-affected one carries here:
// the binary does not link the vulnerable code (govulncheck finds none of its symbols, only the
// module, or its package without them).
const (
	VEXAffected      = "affected"
	VEXNotAffected   = "not_affected"
	VEXCodeNotLinked = "vulnerable_code_not_present"
)

// VEX is what an artifact's VEX says of a finding.
type VEX struct {
	Status        string `json:"status"`
	Justification string `json:"justification,omitempty"`
}

// NotAffected: the artifact's VEX says the finding's binary does not link its vulnerable code.
func (f Finding) NotAffected() bool {
	return f.VEX != nil && f.VEX.Status == VEXNotAffected
}

// Binary is a Go program an SBOM lists: its path in the artifact (absolute, cleaned), the sha256
// of its content, and the layer the SBOM says holds it ("" when it says none).
type Binary struct {
	Path   string
	SHA256 string
	Layer  string
}

var (
	hex64     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	layerNote = regexp.MustCompile(`(?:^|\s)layerID: (sha256:[0-9a-f]{64})(?:\s|$)`)
)

// GoBinaries are the files the SBOM says its Go modules were found in (their evident-by
// relationships), each with the sha256 the document records, sorted by path. A file the document
// gives no sha256 for is left out: it cannot be told apart from another of its path.
func GoBinaries(doc []byte) ([]Binary, error) {
	var d struct {
		Packages []struct {
			ID   string `json:"SPDXID"`
			Refs []struct {
				Type    string `json:"referenceType"`
				Locator string `json:"referenceLocator"`
			} `json:"externalRefs"`
		} `json:"packages"`
		Files []struct {
			ID        string `json:"SPDXID"`
			Name      string `json:"fileName"`
			Comment   string `json:"comment"`
			Checksums []struct {
				Algorithm string `json:"algorithm"`
				Value     string `json:"checksumValue"`
			} `json:"checksums"`
		} `json:"files"`
		Relationships []struct {
			From    string `json:"spdxElementId"`
			To      string `json:"relatedSpdxElement"`
			Type    string `json:"relationshipType"`
			Comment string `json:"comment"`
		} `json:"relationships"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("the SBOM's packages, files and relationships: %w", err)
	}
	golang := map[string]bool{}
	for _, p := range d.Packages {
		for _, r := range p.Refs {
			if r.Type == "purl" && strings.HasPrefix(r.Locator, "pkg:golang/") {
				golang[p.ID] = true
			}
		}
	}
	files := map[string]Binary{}
	for _, f := range d.Files {
		b := Binary{Path: path.Clean("/" + f.Name)}
		for _, c := range f.Checksums {
			if c.Algorithm == "SHA256" && hex64.MatchString(c.Value) {
				b.SHA256 = c.Value
			}
		}
		if m := layerNote.FindStringSubmatch(f.Comment); m != nil {
			b.Layer = m[1]
		}
		if f.ID != "" && f.Name != "" && b.SHA256 != "" {
			files[f.ID] = b
		}
	}
	seen := map[string]bool{}
	var out []Binary
	for _, r := range d.Relationships {
		if r.Type != "OTHER" || !strings.HasPrefix(r.Comment, evidentBy) || !golang[r.From] {
			continue
		}
		b, ok := files[r.To]
		if !ok || seen[b.Path] {
			continue
		}
		seen[b.Path] = true
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b Binary) int { return cmp.Compare(a.Path, b.Path) })
	return out, nil
}

// Judged is govulncheck's JSON answer (-mode binary -format json) on one Binary.
type Judged struct {
	Binary Binary
	Answer []byte
}

type vexDoc struct {
	Context    string         `json:"@context"`
	ID         string         `json:"@id"`
	Author     string         `json:"author"`
	Timestamp  string         `json:"timestamp"`
	Version    int            `json:"version"`
	Tooling    string         `json:"tooling,omitempty"`
	Statements []vexStatement `json:"statements"`
}

type vexStatement struct {
	Vulnerability   vexVuln      `json:"vulnerability"`
	Products        []vexProduct `json:"products"`
	Status          string       `json:"status"`
	Justification   string       `json:"justification,omitempty"`
	ActionStatement string       `json:"action_statement,omitempty"`
}

type vexVuln struct {
	Name    string   `json:"name"`
	Aliases []string `json:"aliases,omitempty"`
}

type vexProduct struct {
	ID            string      `json:"@id"`
	Subcomponents []vexSubcom `json:"subcomponents,omitempty"`
}

type vexSubcom struct {
	ID string `json:"@id"`
}

// govulncheck's JSON messages, as far as a VEX reads them.
type govulnMessage struct {
	Config *struct {
		ScanMode       string     `json:"scan_mode"`
		ScanLevel      string     `json:"scan_level"`
		ScannerVersion string     `json:"scanner_version"`
		DBLastModified *time.Time `json:"db_last_modified"`
	} `json:"config"`
	SBOM *struct {
		GoVersion string `json:"go_version"`
		Modules   []struct {
			Path    string `json:"path"`
			Version string `json:"version"`
		} `json:"modules"`
	} `json:"SBOM"`
	OSV *struct {
		ID       string   `json:"id"`
		Aliases  []string `json:"aliases"`
		Affected []struct {
			Package struct {
				Name string `json:"name"`
			} `json:"package"`
		} `json:"affected"`
	} `json:"osv"`
	Finding *struct {
		OSV          string `json:"osv"`
		FixedVersion string `json:"fixed_version"`
		Trace        []struct {
			Module   string `json:"module"`
			Version  string `json:"version"`
			Package  string `json:"package"`
			Function string `json:"function"`
		} `json:"trace"`
	} `json:"finding"`
}

// MakeVEX is the OpenVEX document of the artifact subject names (pkg:oci/<name>@<digest>), by
// author, from govulncheck's answers on its Go binaries: a statement per binary, vulnerability and
// module it reports — affected when it finds one of the vulnerable symbols in the binary, not
// affected (vulnerable_code_not_present) when it finds only the module, or the package without
// them. A binary whose answer did not read is left out: what is not judged is never said not
// affected. Its timestamp is when the vulnerability database was last modified, and its @id the
// digest of its statements, so the same judgement is the same document. No binary judged: nil.
func MakeVEX(subject, author string, judged []Judged) ([]byte, error) {
	var stmts []vexStatement
	var last time.Time
	var tooling string
	for _, j := range judged {
		s, at, version, err := statements(subject+"#"+strings.TrimPrefix(j.Binary.Path, "/"), j.Answer)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", j.Binary.Path, err)
		}
		stmts = append(stmts, s...)
		if at.After(last) {
			last = at
		}
		tooling = cmp.Or(tooling, version)
	}
	if len(judged) == 0 {
		return nil, nil
	}
	slices.SortFunc(stmts, func(a, b vexStatement) int {
		return cmp.Or(cmp.Compare(a.Products[0].ID, b.Products[0].ID), cmp.Compare(a.Vulnerability.Name, b.Vulnerability.Name),
			cmp.Compare(a.Products[0].Subcomponents[0].ID, b.Products[0].Subcomponents[0].ID))
	})
	body, err := json.Marshal(stmts)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	if stmts == nil {
		stmts = []vexStatement{}
	}
	if tooling != "" {
		tooling = "govulncheck " + tooling
	}
	return json.Marshal(vexDoc{Context: vexContext, ID: "urn:sha256:" + hex.EncodeToString(sum[:]), Author: author,
		Timestamp: last.UTC().Format(time.RFC3339), Version: 1, Tooling: tooling, Statements: stmts})
}

// statements reads one govulncheck answer: the statements of product, when its database was last
// modified, and govulncheck's version. A finding is the module's that owns its package (the
// longest module path the package path is in, the standard library's when its first element has
// no dot), as Go resolves a package, never the module govulncheck's trace names, which it picks
// among nested modules (go.opentelemetry.io/otel, …/otel/sdk) differently from run to run: the
// same binary and database make the same statements. A module is at the version the binary links
// (its SBOM message), and a vulnerability govulncheck read for a module the binary links but found
// nowhere in it (its versions or platforms are not the binary's) is not affected, when govulncheck
// matched that module at all. An answer of another mode than binary, another scan level than
// symbol, or without its database's time, is refused.
func statements(product string, answer []byte) ([]vexStatement, time.Time, string, error) {
	type key struct{ osv, module string }
	level := map[key]int{}
	fixed := map[key]string{}
	traced := map[string]string{} // a module's version as the findings name it
	aliases := map[string][]string{}
	read := map[string][]string{} // a vulnerability's modules, as its entry names them
	linked := map[string]string{} // the binary's modules, path → version
	var at time.Time
	var version string
	mode, scan := "", ""
	type found struct {
		osv, fixed, module, version, pkg string
		l                                int
	}
	var findings []found
	dec := json.NewDecoder(bytes.NewReader(answer))
	for {
		var m govulnMessage
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, at, "", fmt.Errorf("govulncheck's answer: %w", err)
		}
		switch {
		case m.Config != nil:
			mode, scan, version = m.Config.ScanMode, m.Config.ScanLevel, m.Config.ScannerVersion
			if m.Config.DBLastModified != nil {
				at = *m.Config.DBLastModified
			}
		case m.SBOM != nil:
			for _, mod := range m.SBOM.Modules {
				linked[mod.Path] = mod.Version
			}
		case m.OSV != nil:
			aliases[m.OSV.ID] = m.OSV.Aliases
			for _, a := range m.OSV.Affected {
				read[m.OSV.ID] = append(read[m.OSV.ID], a.Package.Name)
			}
		case m.Finding != nil && len(m.Finding.Trace) > 0:
			t := m.Finding.Trace[0]
			l := 1
			switch {
			case t.Function != "":
				l = 3
			case t.Package != "":
				l = 2
			}
			findings = append(findings, found{m.Finding.OSV, m.Finding.FixedVersion, t.Module, t.Version, t.Package, l})
		}
	}
	if mode != "binary" {
		return nil, at, "", fmt.Errorf("govulncheck's answer is of mode %q, not binary", mode)
	}
	if scan != "symbol" { // a lower level names no function: every finding would read as not linked
		return nil, at, "", fmt.Errorf("govulncheck's answer is of scan level %q, not symbol", scan)
	}
	if at.IsZero() {
		return nil, at, "", errors.New("govulncheck's answer names no database time")
	}
	for _, f := range findings {
		mod := f.module
		if f.pkg != "" {
			mod = owner(f.pkg, linked, f.module)
		}
		k := key{f.osv, mod}
		level[k] = max(level[k], f.l)
		if f.module == mod && f.version != "" {
			traced[mod] = f.version
		}
		if f.l == 1 && f.module == mod && f.fixed != "" {
			fixed[k] = f.fixed
		}
	}
	// A vulnerability read for a module the binary links, and found nowhere: not affected — only
	// for a module govulncheck matched against the database (one finding of it at least): it
	// matches none of a module whose version it cannot read ("(devel)", none) or that the binary
	// replaces with another path, and its silence there says nothing.
	matched := map[string]bool{}
	for k := range level {
		matched[k.module] = true
	}
	for id, mods := range read {
		for _, mod := range mods {
			if _, ok := linked[mod]; ok && matched[mod] {
				if _, judged := level[key{id, mod}]; !judged {
					level[key{id, mod}] = 0
				}
			}
		}
	}
	var out []vexStatement
	for k, l := range level {
		if k.osv == "" || k.module == "" {
			continue
		}
		v := cmp.Or(linked[k.module], traced[k.module])
		if k.module == "stdlib" && strings.HasPrefix(v, "go") {
			v = "v" + strings.TrimPrefix(v, "go")
		}
		s := vexStatement{
			Vulnerability: vexVuln{Name: k.osv, Aliases: slices.Sorted(slices.Values(aliases[k.osv]))},
			Products:      []vexProduct{{ID: product, Subcomponents: []vexSubcom{{ID: "pkg:golang/" + k.module + "@" + v}}}},
			Status:        VEXNotAffected, Justification: VEXCodeNotLinked,
		}
		if l == 3 {
			s.Status, s.Justification = VEXAffected, ""
			s.ActionStatement = "no fixed version of " + k.module + " is published"
			if fixed[k] != "" {
				s.ActionStatement = "update " + k.module + " to " + fixed[k]
			}
		}
		out = append(out, s)
	}
	return out, at, version, nil
}

// owner is the module of the binary's (linked) that holds the package pkg: the longest module path
// pkg is in, the standard library's for a package whose first path element has no dot; named,
// when none holds it, the module govulncheck gave.
func owner(pkg string, linked map[string]string, named string) string {
	first, _, _ := strings.Cut(pkg, "/")
	if !strings.Contains(first, ".") {
		return "stdlib"
	}
	best := ""
	for m := range linked {
		if (pkg == m || strings.HasPrefix(pkg, m+"/")) && len(m) > len(best) {
			best = m
		}
	}
	return cmp.Or(best, named)
}

// SameVEX: a and b make the same statements (their times and @ids aside).
func SameVEX(a, b []byte) bool {
	var x, y vexDoc
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	sx, _ := json.Marshal(x.Statements)
	sy, _ := json.Marshal(y.Statements)
	return bytes.Equal(sx, sy)
}

// ApplyVEX gives each Go module finding with a file the VEX statement doc makes of it: the one
// whose product names that file, whose subcomponent names the finding's module, and whose
// vulnerability is the finding's id or one of its aliases (no version is compared: a binary links
// one version of a module). Only an affected statement and a not-affected one for code not
// linked are taken; when two disagree, affected wins. A document that does not read is an error,
// and changes no finding.
func ApplyVEX(findings []Finding, doc []byte) error {
	var d vexDoc
	if err := json.Unmarshal(doc, &d); err != nil {
		return fmt.Errorf("the VEX: %w", err)
	}
	if d.Context != vexContext {
		return fmt.Errorf("the VEX: @context %q, not %q", d.Context, vexContext)
	}
	type key struct{ path, module, id string }
	said := map[key]string{}
	for _, s := range d.Statements {
		if s.Status != VEXAffected && (s.Status != VEXNotAffected || s.Justification != VEXCodeNotLinked) {
			continue
		}
		ids := append([]string{s.Vulnerability.Name}, s.Vulnerability.Aliases...)
		for _, p := range s.Products {
			_, sub, ok := strings.Cut(p.ID, "#")
			if !ok || sub == "" {
				continue
			}
			for _, c := range p.Subcomponents {
				mod, ok := strings.CutPrefix(c.ID, "pkg:golang/")
				if at := strings.LastIndex(mod, "@"); ok && at > 0 {
					mod = mod[:at]
				} else {
					continue
				}
				for _, id := range ids {
					k := key{path.Clean("/" + sub), mod, id}
					if said[k] != VEXAffected {
						said[k] = s.Status
					}
				}
			}
		}
	}
	for i, f := range findings {
		if f.Type != "go-module" || f.Path == "" {
			continue
		}
		switch said[key{f.Path, f.Package, f.ID}] {
		case VEXAffected:
			findings[i].VEX = &VEX{Status: VEXAffected}
		case VEXNotAffected:
			findings[i].VEX = &VEX{Status: VEXNotAffected, Justification: VEXCodeNotLinked}
		}
	}
	return nil
}

// ToolVEX restates vex, an artifact's attested OpenVEX (its statements per Go program, the
// program's path in each product's @id), for the tools that match a statement's product against a
// package of the SBOM (grype --vex, trivy --vex): a not-affected statement per vulnerability and
// Go package of doc (the artifact's SPDX SBOM), whose product is the package's purl as doc gives
// it, made only when vex says the vulnerability is not affected (code not linked) in every
// program doc finds that purl in, and affected in none — under its name or any alias, as ApplyVEX
// reads it. Nothing else is restated: an affected
// finding stays a finding, and a package doc names no program of is never judged. No statement:
// nil.
func ToolVEX(doc, vex []byte) ([]byte, error) {
	var v vexDoc
	if err := json.Unmarshal(vex, &v); err != nil {
		return nil, fmt.Errorf("the VEX: %w", err)
	}
	if v.Context != vexContext {
		return nil, fmt.Errorf("the VEX: @context %q, not %q", v.Context, vexContext)
	}
	var d struct {
		Packages []struct {
			ID   string `json:"SPDXID"`
			Name string `json:"name"`
			Refs []struct {
				Type    string `json:"referenceType"`
				Locator string `json:"referenceLocator"`
			} `json:"externalRefs"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("the SBOM's packages: %w", err)
	}
	ev, err := Evidence(doc)
	if err != nil {
		return nil, err
	}
	// What vex says of each vulnerability, by program and module (ApplyVEX's reading), and its
	// aliases.
	type key struct{ path, module, id string }
	said := map[key]string{}
	aliases := map[string][]string{}
	ids := map[string][]string{} // a module's vulnerabilities, by its name
	for _, s := range v.Statements {
		if s.Status != VEXAffected && (s.Status != VEXNotAffected || s.Justification != VEXCodeNotLinked) {
			continue
		}
		id := s.Vulnerability.Name
		aliases[id] = s.Vulnerability.Aliases
		names := append([]string{id}, s.Vulnerability.Aliases...)
		for _, p := range s.Products {
			_, sub, ok := strings.Cut(p.ID, "#")
			if !ok || sub == "" {
				continue
			}
			for _, c := range p.Subcomponents {
				mod, ok := strings.CutPrefix(c.ID, "pkg:golang/")
				at := strings.LastIndex(mod, "@")
				if !ok || at <= 0 {
					continue
				}
				mod = mod[:at]
				// Under its name and each alias, affected winning, as ApplyVEX reads it: a
				// finding grype names by an alias is affected if any statement naming it says so.
				for _, n := range names {
					k := key{path.Clean("/" + sub), mod, n}
					if said[k] != VEXAffected {
						said[k] = s.Status
					}
				}
				if !slices.Contains(ids[mod], id) {
					ids[mod] = append(ids[mod], id)
				}
			}
		}
	}
	// Each Go package's purl, its module (the package's name, as grype names a finding's), and the
	// programs doc finds it in: one purl may be several packages (a module in two programs).
	type pkg struct {
		module string
		files  []string
	}
	purls := map[string]*pkg{}
	for _, p := range d.Packages {
		for _, r := range p.Refs {
			if r.Type != "purl" || !strings.HasPrefix(r.Locator, "pkg:golang/") {
				continue
			}
			x := purls[r.Locator]
			if x == nil {
				x = &pkg{module: p.Name}
				purls[r.Locator] = x
			}
			for _, f := range ev[strings.TrimPrefix(p.ID, "SPDXRef-")] {
				if !slices.Contains(x.files, f) {
					x.files = append(x.files, f)
				}
			}
		}
	}
	var stmts []vexStatement
	for _, purl := range slices.Sorted(maps.Keys(purls)) {
		x := purls[purl]
		if len(x.files) == 0 {
			continue
		}
		for _, id := range ids[x.module] {
			all := true
			for _, f := range x.files {
				for _, n := range append([]string{id}, aliases[id]...) {
					if said[key{f, x.module, n}] != VEXNotAffected {
						all = false
					}
				}
			}
			if all {
				stmts = append(stmts, vexStatement{
					Vulnerability: vexVuln{Name: id, Aliases: aliases[id]},
					Products:      []vexProduct{{ID: purl}},
					Status:        VEXNotAffected, Justification: VEXCodeNotLinked,
				})
			}
		}
	}
	if len(stmts) == 0 {
		return nil, nil
	}
	slices.SortFunc(stmts, func(a, b vexStatement) int {
		return cmp.Or(cmp.Compare(a.Products[0].ID, b.Products[0].ID), cmp.Compare(a.Vulnerability.Name, b.Vulnerability.Name))
	})
	body, err := json.Marshal(stmts)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	return json.MarshalIndent(vexDoc{Context: vexContext, ID: "urn:sha256:" + hex.EncodeToString(sum[:]), Author: v.Author,
		Timestamp: v.Timestamp, Version: 1, Tooling: v.Tooling, Statements: stmts}, "", "  ")
}
