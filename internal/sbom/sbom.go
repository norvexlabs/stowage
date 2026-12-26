// Package sbom makes a release's software bills of materials and scans them: syft writes an
// image's SPDX document, which ship attests with the release key, and grype matches a document
// against its vulnerability database. Both run as pinned images through the Docker CLI.
package sbom

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/norvexlabs/stowage/internal/installerbin"
)

// Syft and Grype are the pinned images that make and scan the documents on the publisher's side
// (ship, stowage audit).
const (
	Syft  = "docker.io/anchore/syft:v1.57.2@sha256:e97e20b6e6d1699c60296b66ab337941724f9bd06ac279d893eda89601fc4b2a"
	Grype = "docker.io/anchore/grype:v0.122.1@sha256:661583704a253c0448ed63998b5ea2cd9d5a76ee71eedc4aed439b8ce3e93a1c"
	// Key is the image of the scanner a signing release carries (Dockerfile), so a mirror carries
	// it to an install that audits without reaching the internet.
	Key = "audit"
)

// Dockerfile builds the scanner a signing release carries. It needs no build context.
//
//go:embed Dockerfile
var Dockerfile []byte

// PredicateType is the in-toto predicate type of an SPDX document, and CosignType the name
// `cosign attest --type` and `cosign verify-attestation --type` give it.
const (
	PredicateType = "https://spdx.dev/Document"
	CosignType    = "spdxjson"
)

// Platform is the one a release's images run on (installerbin.Target), which syft reads of an
// index.
const Platform = installerbin.Target

// MaxDocument caps a document read or written: an OS's runs to a few MiB.
const MaxDocument = 64 << 20

// MaxReport caps grype's answer for one document.
const MaxReport = 64 << 20

// Docker runs the Docker CLI with args, its standard output to stdout.
type Docker func(ctx context.Context, stdout io.Writer, args ...string) error

// DockerCLI runs the docker CLI; its error carries the end of what it wrote to stderr.
func DockerCLI(ctx context.Context, stdout io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout = stdout
	var errOut tail
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		if last := lastLines(errOut.String(), 5); last != "" {
			return fmt.Errorf("%w: %s", err, last)
		}
		return err
	}
	return nil
}

// lastLines are at most n lines of s that hold something, joined by " / ": the last line logged
// at syft's and grype's ERROR level (the cause; a line holding "] ERROR ") and the last n-1 after
// it (its detail, and how the run ended), else the last n.
func lastLines(s string, n int) string {
	var keep []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			keep = append(keep, l)
		}
	}
	for i := len(keep) - 1; i >= 0 && n > 1; i-- {
		if strings.Contains(keep[i], "] ERROR ") {
			after := keep[i+1:]
			return strings.Join(append([]string{keep[i]}, after[max(len(after)-(n-1), 0):]...), " / ")
		}
	}
	return strings.Join(keep[max(len(keep)-n, 0):], " / ")
}

// tail keeps the last 16 KiB written to it: a tool's stderr ends with its error. A line the
// limit cut is left out, unless it is all there is.
type tail struct {
	b   []byte
	cut bool
}

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - 16<<10; over > 0 {
		t.b = append(t.b[:0:0], t.b[over:]...)
		t.cut = true
	}
	return len(p), nil
}

func (t *tail) String() string {
	if t.cut {
		if i := bytes.IndexByte(t.b, '\n'); i >= 0 {
			return string(t.b[i+1:])
		}
	}
	return string(t.b)
}

// Source is where syft reads an image: a reference by digest, its image for Platform (os/arch;
// "" is the platform a release runs on), over plain HTTP for a loopback registry, with the Docker
// config in Config (a directory; "" for none).
type Source struct {
	Ref      string
	Platform string
	Insecure bool
	Config   string
	// Name is what the document names the image, when Ref is not where it is published.
	Name string
}

// Generate is the SPDX document of the image src names, as syft writes it.
func Generate(ctx context.Context, docker Docker, src Source) ([]byte, error) {
	args := []string{"run", "--rm", "--network", "host", "-e", "SYFT_CHECK_FOR_APP_UPDATE=false"}
	if src.Config != "" {
		m, err := bind(src.Config, "/config", true)
		if err != nil {
			return nil, err
		}
		args = append(args, "-e", "DOCKER_CONFIG=/config", "--mount", m)
	}
	if src.Insecure {
		args = append(args, "-e", "SYFT_REGISTRY_INSECURE_USE_HTTP=true")
	}
	// The platform a release runs on, unless the source names another (an installer index's
	// entries): an index's other platforms are none of the install's. The sbom cataloger merges the SBOM documents an image ships (what no other cataloger sees in it).
	// The kernel cataloger is left out: it lists a kernel by upstream's version, which a scanner
	// matches against fixes a distribution backports, and each module without one; the OS
	// bundle's kernel is its distribution's packages, which the package catalogers read.
	args = append(args, Syft, "registry:"+src.Ref, "--platform", cmp.Or(src.Platform, Platform), "--select-catalogers", "+sbom-cataloger,-linux-kernel-cataloger", "-o", "spdx-json")
	if src.Name != "" {
		args = append(args, "--source-name", src.Name)
	}
	out := &capped{max: MaxDocument}
	if err := docker(ctx, out, args...); err != nil {
		return nil, fmt.Errorf("syft %s: %w", src.Ref, err)
	}
	if out.over {
		return nil, fmt.Errorf("syft %s: a document of more than %d bytes", src.Ref, MaxDocument)
	}
	if err := Check(out.Bytes()); err != nil {
		return nil, fmt.Errorf("syft %s: %w", src.Ref, err)
	}
	return out.Bytes(), nil
}

// Check refuses what is not an SPDX JSON document.
func Check(doc []byte) error {
	var d struct {
		SPDXVersion string `json:"spdxVersion"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return fmt.Errorf("not an SPDX JSON document: %w", err)
	}
	if !strings.HasPrefix(d.SPDXVersion, "SPDX-") {
		return errors.New("not an SPDX JSON document: no spdxVersion")
	}
	return nil
}

// bind is a --mount of the host path src at dst: unlike -v, it takes a path holding a colon (grype's
// archives are named by their time); a comma, its own separator, is refused.
func bind(src, dst string, ro bool) (string, error) {
	if strings.Contains(src, ",") {
		return "", fmt.Errorf("%s: a path with a comma cannot be mounted", src)
	}
	m := "type=bind,src=" + src + ",dst=" + dst
	if ro {
		m += ",readonly"
	}
	return m, nil
}

// mount is a bind mount, read-only or not.
type mount struct {
	src, dst string
	ro       bool
}

// capped is a buffer that keeps at most max bytes and says when it was given more.
type capped struct {
	bytes.Buffer
	max  int
	over bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.Len(); len(p) > room {
		c.over = true
		c.Buffer.Write(p[:max(room, 0)])
		return len(p), nil
	}
	return c.Buffer.Write(p)
}

// Scanner runs grype on documents with its database in Cache, a directory of the caller's,
// which keeps it from one run to the next. User is the uid:gid grype runs as ("" for the
// image's).
type Scanner struct {
	Docker Docker
	Image  string // grype's image: Grype, or a release's copy of it
	Cache  string
	User   string
	// DB is a database archive to import first (grype's listing has them), for a host that does
	// not reach grype's servers: the scan then never fetches one.
	DB string
}

// run runs grype with everything it writes under the cache, which the image's user may write
// (its /tmp it may not).
func (s Scanner) run(ctx context.Context, stdout io.Writer, mounts []mount, args ...string) error {
	if err := os.MkdirAll(filepath.Join(s.Cache, "tmp"), 0o700); err != nil {
		return err
	}
	a := []string{"run", "--rm", "-e", "HOME=/db", "-e", "TMPDIR=/db/tmp", "-e", "GRYPE_DB_CACHE_DIR=/db/cache",
		"-e", "GRYPE_CHECK_FOR_APP_UPDATE=false"}
	if s.User != "" {
		a = append(a, "--user", s.User)
	}
	// The database is made ready once, by Import: a scan never checks for a newer one. One given
	// (--db) is the operator's choice, whatever its age.
	a = append(a, "-e", "GRYPE_DB_AUTO_UPDATE=false")
	if s.DB != "" {
		a = append(a, "-e", "GRYPE_DB_VALIDATE_AGE=false")
	}
	for _, m := range append([]mount{{s.Cache, "/db", false}}, mounts...) {
		b, err := bind(m.src, m.dst, m.ro)
		if err != nil {
			return err
		}
		a = append(a, "--mount", b)
	}
	return s.Docker(ctx, stdout, append(append(a, cmp.Or(s.Image, Grype)), args...)...)
}

// Import makes the database ready, once before the scans: s.DB loaded into the cache, else the
// cache's brought up to date from grype's servers.
func (s Scanner) Import(ctx context.Context) error {
	if s.DB == "" {
		if err := s.run(ctx, io.Discard, nil, "db", "update"); err != nil {
			return fmt.Errorf("grype db update (`--db FILE` scans offline): %w", err)
		}
		return nil
	}
	abs, err := filepath.Abs(s.DB)
	if err != nil {
		return err
	}
	if _, err := os.Stat(abs); err != nil {
		return fmt.Errorf("--db: %w", err)
	}
	if err := s.run(ctx, io.Discard, []mount{{abs, "/in/db", true}}, "db", "import", "/in/db"); err != nil {
		return fmt.Errorf("grype db import %s: %w", s.DB, err)
	}
	return nil
}

// Scan matches doc against the database: its findings, and when the database was built.
func (s Scanner) Scan(ctx context.Context, doc []byte) ([]Finding, string, error) {
	// The files the document names are read first: one that does not decode is refused before
	// grype runs.
	ev, err := Evidence(doc)
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(filepath.Join(s.Cache, "tmp"), 0o700); err != nil {
		return nil, "", err
	}
	dir, err := os.MkdirTemp(filepath.Join(s.Cache, "tmp"), "sbom-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "sbom.json"), doc, 0o644); err != nil {
		return nil, "", err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return nil, "", err
	}
	out := &capped{max: MaxReport}
	if err := s.run(ctx, out, []mount{{dir, "/in", true}}, "sbom:/in/sbom.json", "-o", "json"); err != nil {
		return nil, "", fmt.Errorf("grype: %w", err)
	}
	if out.over {
		return nil, "", fmt.Errorf("grype: an answer of more than %d bytes", MaxReport)
	}
	return ParseGrype(out.Bytes(), ev)
}

// printable is text grype's answer gives (the database's, the SBOM's), trimmed, each control or
// format rune in it ('\n' and '\t' aside when lines) a '?': it is printed to an operator's
// terminal, where an escape would restyle, move or hide what the audit says.
func printable(text string, lines bool) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if lines && (r == '\n' || r == '\t') {
			return r
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			return '?'
		}
		return r
	}, text))
}

// osPackageTypes are grype's types of a package an operating system's package database records
// (dpkg's, apk's, rpm's, pacman's, portage's). Such a package is one installed package whatever
// files its SBOM entry was evident by (the database and the package's own metadata, never the
// code), so its finding names no file.
var osPackageTypes = []string{"alpm", "apk", "deb", "portage", "rpm"}

// ParseGrype reads grype's JSON answer: its findings, sorted, and when its database was built. ev
// (Evidence of the scanned document) gives each finding the file its package was found in: a
// package found in several files (one module in two binaries, as one SPDX package or two) is a
// finding per file, so an allowance naming one file never accepts another's. A package of an OS
// package database (osPackageTypes) is one finding with no file. Identical matches are one.
func ParseGrype(raw []byte, ev map[string][]string) ([]Finding, string, error) {
	var g struct {
		Matches []struct {
			Vulnerability struct {
				ID          string `json:"id"`
				Severity    string `json:"severity"`
				Description string `json:"description"`
				Fix         struct {
					Versions []string `json:"versions"`
					State    string   `json:"state"`
				} `json:"fix"`
			} `json:"vulnerability"`
			// RelatedVulnerabilities are the advisory's records in other namespaces: its aliases
			// (a GHSA's CVE) and their descriptions.
			RelatedVulnerabilities []struct {
				ID          string `json:"id"`
				Description string `json:"description"`
			} `json:"relatedVulnerabilities"`
			Artifact struct {
				ID      string `json:"id"`
				Name    string `json:"name"`
				Version string `json:"version"`
				Type    string `json:"type"`
				// Upstreams name the source package a distribution's package is built from.
				Upstreams []struct {
					Name string `json:"name"`
				} `json:"upstreams"`
			} `json:"artifact"`
		} `json:"matches"`
		Descriptor struct {
			DB struct {
				Status struct {
					Built string `json:"built"`
				} `json:"status"`
			} `json:"db"`
		} `json:"descriptor"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, "", fmt.Errorf("grype's answer: %w", err)
	}
	out := make([]Finding, 0, len(g.Matches))
	for _, m := range g.Matches {
		fixed := make([]string, len(m.Vulnerability.Fix.Versions))
		for i, v := range m.Vulnerability.Fix.Versions {
			fixed[i] = printable(v, false)
		}
		f := Finding{ID: printable(m.Vulnerability.ID, false), Severity: ParseSeverity(m.Vulnerability.Severity),
			Package: printable(m.Artifact.Name, false), Version: printable(m.Artifact.Version, false), Type: printable(m.Artifact.Type, false),
			Fixed: fixed, State: fixState(m.Vulnerability.Fix.State), Description: printable(m.Vulnerability.Description, true)}
		if len(fixed) == 0 {
			f.Fixed = nil
		}
		for _, r := range m.RelatedVulnerabilities {
			if id := printable(r.ID, false); id != "" && id != f.ID && !slices.Contains(f.Aliases, id) {
				f.Aliases = append(f.Aliases, id)
			}
			f.Description = cmp.Or(f.Description, printable(r.Description, true))
		}
		slices.Sort(f.Aliases)
		if u := m.Artifact.Upstreams; len(u) > 0 && u[0].Name != m.Artifact.Name {
			f.Source = printable(u[0].Name, false)
		}
		paths := ev[m.Artifact.ID]
		if slices.Contains(osPackageTypes, m.Artifact.Type) {
			paths = nil
		}
		if len(paths) == 0 {
			out = append(out, f)
		}
		for _, p := range paths {
			f.Path = p
			out = append(out, f)
		}
	}
	sortFindings(out)
	// The same match more than once (from two of grype's namespaces) is one finding, at the
	// highest severity any gives (the first, as sorted) and fixed by every version any names, each
	// once, in the matches' sorted order (never compared as versions), its state the most hopeful
	// any gives (FixStates' order): a fix one of them knows is never dropped. Its aliases are every
	// match's, sorted, and its description the first any gives.
	type key struct{ id, pkg, version, typ, path string }
	at := map[key]int{}
	merged := make([]Finding, 0, len(out))
	for _, f := range out {
		k := key{f.ID, f.Package, f.Version, f.Type, f.Path}
		i, seen := at[k]
		if !seen {
			i = len(merged)
			at[k] = i
			first := f
			first.Fixed, first.Aliases = nil, nil
			merged = append(merged, first)
		}
		if slices.Index(FixStates, f.State) < slices.Index(FixStates, merged[i].State) {
			merged[i].State = f.State
		}
		for _, v := range f.Fixed {
			if !slices.Contains(merged[i].Fixed, v) {
				merged[i].Fixed = append(merged[i].Fixed, v)
			}
		}
		for _, a := range f.Aliases {
			if !slices.Contains(merged[i].Aliases, a) {
				merged[i].Aliases = append(merged[i].Aliases, a)
			}
		}
		slices.Sort(merged[i].Aliases)
		merged[i].Description = cmp.Or(merged[i].Description, f.Description)
	}
	return merged, g.Descriptor.DB.Status.Built, nil
}
