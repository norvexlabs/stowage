package sbom

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
)

const grypeOut = `{"matches":[
 {"vulnerability":{"id":"CVE-2026-2","severity":"Medium","fix":{"versions":[]}},"artifact":{"name":"zlib","version":"1.3","type":"apk"}},
 {"vulnerability":{"id":"CVE-2026-1","severity":"Critical","fix":{"versions":["3.1"]}},"artifact":{"id":"Package-b","name":"golang.org/x/net","version":"0.55.0","type":"go-module"}},
 {"vulnerability":{"id":"CVE-2026-1","severity":"Critical","fix":{"versions":["3.1"]}},"artifact":{"id":"Package-a","name":"golang.org/x/net","version":"0.55.0","type":"go-module"}},
 {"vulnerability":{"id":"GHSA-x","severity":"weird","fix":{}},"artifact":{"name":"lodash","version":"4","type":"npm"}}
],"descriptor":{"db":{"status":{"schemaVersion":"v6.1.10","built":"2026-10-25T06:27:34Z","valid":true}}}}`

func TestParseGrype(t *testing.T) {
	t.Parallel()
	ev := map[string][]string{"Package-a": {"/usr/bin/a"}, "Package-b": {"/usr/bin/b", "/usr/bin/c"}}
	f, built, err := ParseGrype([]byte(grypeOut), ev)
	if err != nil {
		t.Fatal(err)
	}
	if built != "2026-10-25T06:27:34Z" || len(f) != 5 {
		t.Fatalf("%s %+v", built, f)
	}
	if f[0].ID != "CVE-2026-1" || f[0].Severity != Critical || !slices.Equal(f[0].Fixed, []string{"3.1"}) || f[3].Severity != Medium || f[4].Severity != Unknown {
		t.Errorf("sorted by severity: %+v", f)
	}
	if f[0].Path != "/usr/bin/a" || f[1].Path != "/usr/bin/b" || f[2].Path != "/usr/bin/c" || f[3].Path != "" {
		t.Errorf("one finding per file the package was found in (one SPDX package in two files is two), sorted; none where the SBOM says none: %+v", f)
	}
	// Without evidence the two matches are the same finding: one.
	if f, _, err := ParseGrype([]byte(grypeOut), nil); err != nil || len(f) != 3 {
		t.Errorf("duplicates dropped: %+v %v", f, err)
	}
	// The same match three times, at two severities, without a fix then with them: one finding,
	// at the highest severity, fixed by each version once, in the matches' sorted order.
	two := `{"matches":[
 {"vulnerability":{"id":"CVE-9","severity":"Critical","fix":{"versions":[],"state":"wont-fix"}},"artifact":{"name":"p","version":"1","type":"go-module"}},
 {"vulnerability":{"id":"CVE-9","severity":"Medium","fix":{"versions":["1.10"],"state":"Fixed"}},"artifact":{"name":"p","version":"1","type":"go-module"}},
 {"vulnerability":{"id":"CVE-9","severity":"Critical","fix":{"versions":["1.9", "1.10"],"state":"not-fixed"}},"artifact":{"name":"p","version":"1","type":"go-module"}}]}`
	if f, _, err := ParseGrype([]byte(two), nil); err != nil || len(f) != 1 || f[0].Severity != Critical || !slices.Equal(f[0].Fixed, []string{"1.9", "1.10"}) || f[0].State != "fixed" {
		t.Errorf("a fix one match names is kept, its state the most hopeful: %+v %v", f, err)
	}
	// A state grype gives in no word of FixStates, or none, is unknown; a declined fix stays one
	// beside a state no source knows.
	states := `{"matches":[
 {"vulnerability":{"id":"CVE-5","severity":"Low","fix":{"state":"wont-fix"}},"artifact":{"name":"p","version":"1","type":"deb"}},
 {"vulnerability":{"id":"CVE-5","severity":"Low","fix":{"state":"someday"}},"artifact":{"name":"p","version":"1","type":"deb"}},
 {"vulnerability":{"id":"CVE-6","severity":"Low","fix":{}},"artifact":{"name":"p","version":"1","type":"deb"}}]}`
	if f, _, err := ParseGrype([]byte(states), nil); err != nil || len(f) != 2 || f[0].State != "wont-fix" || f[1].State != "unknown" {
		t.Errorf("states: %+v %v", f, err)
	}
	// A package of an OS package database is one finding, whatever files its SBOM entry was
	// evident by (the database, the package's own metadata); a Go module in the same document
	// keeps a finding per binary.
	osPkg := `{"matches":[
 {"vulnerability":{"id":"CVE-7","severity":"High","fix":{}},"artifact":{"id":"Package-deb","name":"adduser","version":"3","type":"deb"}},
 {"vulnerability":{"id":"CVE-8","severity":"High","fix":{}},"artifact":{"id":"Package-mod","name":"golang.org/x/net","version":"0.55.0","type":"go-module"}}]}`
	ev = map[string][]string{
		"Package-deb": {"/usr/share/doc/adduser/copyright", "/var/lib/dpkg/info/adduser.list", "/var/lib/dpkg/status"},
		"Package-mod": {"/usr/bin/containerd", "/usr/bin/runc"}}
	if f, _, err := ParseGrype([]byte(osPkg), ev); err != nil || len(f) != 3 || f[0].Package != "adduser" || f[0].Path != "" || f[1].Path != "/usr/bin/containerd" || f[2].Path != "/usr/bin/runc" {
		t.Errorf("an OS package is one finding with no file, a Go module one per binary: %+v %v", f, err)
	}
	// The source package grype names is kept when it is another package's: busybox's applets,
	// a kernel's binary packages; a package that is its own source, or names none, has none.
	src := `{"matches":[
 {"vulnerability":{"id":"CVE-1","severity":"High","fix":{}},"artifact":{"name":"ssl_client","version":"1.37.0-r31","type":"apk","upstreams":[{"name":"busybox"}]}},
 {"vulnerability":{"id":"CVE-1","severity":"High","fix":{}},"artifact":{"name":"busybox","version":"1.37.0-r31","type":"apk","upstreams":[{"name":"busybox"}]}},
 {"vulnerability":{"id":"CVE-2","severity":"High","fix":{}},"artifact":{"name":"linux-image-6.8.0-50-generic","version":"6.8.0-50.51","type":"deb","upstreams":[{"name":"linux-signed","version":"6.8.0-50.51"}]}},
 {"vulnerability":{"id":"CVE-3","severity":"High","fix":{}},"artifact":{"name":"curl","version":"8","type":"deb","upstreams":[]}}]}`
	f, _, err = ParseGrype([]byte(src), nil)
	if err != nil || len(f) != 4 {
		t.Fatalf("%+v %v", f, err)
	}
	for _, x := range f {
		want := map[string]string{"ssl_client": "busybox", "busybox": "", "linux-image-6.8.0-50-generic": "linux-signed", "curl": ""}[x.Package]
		if x.Source != want {
			t.Errorf("%s: source %q, not %q", x.Package, x.Source, want)
		}
	}
	if _, _, err := ParseGrype([]byte("not json"), nil); err == nil {
		t.Error("not JSON passed")
	}
}

// spdxDoc is a syft-shaped SPDX document: a Go module found in two binaries, one in a third, a
// package with no file, and relationships Evidence must pass over.
const spdxDoc = `{"spdxVersion":"SPDX-2.3",
 "files":[{"fileName":"usr/bin/containerd","SPDXID":"SPDXRef-File-c"},{"fileName":"/usr/bin/ctr","SPDXID":"SPDXRef-File-t"},{"fileName":"usr/local/../bin/pebble","SPDXID":"SPDXRef-File-p"}],
 "relationships":[
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-t","relationshipType":"OTHER","comment":"evident-by: indicates the package's existence is evident by the given file"},
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-c","relationshipType":"OTHER","comment":"evident-by: indicates the package's existence is evident by the given file"},
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-c","relationshipType":"OTHER","comment":"evident-by: twice"},
  {"spdxElementId":"SPDXRef-Package-std","relatedSpdxElement":"SPDXRef-File-p","relationshipType":"OTHER","comment":"evident-by: indicates the package's existence is evident by the given file"},
  {"spdxElementId":"SPDXRef-Package-std","relatedSpdxElement":"SPDXRef-File-c","relationshipType":"CONTAINS"},
  {"spdxElementId":"SPDXRef-Package-std","relatedSpdxElement":"SPDXRef-File-t","relationshipType":"OTHER","comment":"something else"},
  {"spdxElementId":"SPDXRef-Package-none","relatedSpdxElement":"SPDXRef-File-missing","relationshipType":"OTHER","comment":"evident-by: x"},
  {"spdxElementId":"SPDXRef-","relatedSpdxElement":"SPDXRef-File-c","relationshipType":"OTHER","comment":"evident-by: no package"}
 ]}`

func TestEvidence(t *testing.T) {
	t.Parallel()
	ev, err := Evidence([]byte(spdxDoc))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"Package-net": {"/usr/bin/containerd", "/usr/bin/ctr"}, "Package-std": {"/usr/bin/pebble"}}
	if len(ev) != len(want) {
		t.Fatalf("%v", ev)
	}
	for k, w := range want {
		if !slices.Equal(ev[k], w) {
			t.Errorf("%s: %v, want %v", k, ev[k], w)
		}
	}
	for _, bad := range []string{"not json", `{"files":[{"fileName":1}]}`, `{"relationships":{}}`} {
		if ev, err := Evidence([]byte(bad)); err == nil || ev != nil {
			t.Errorf("%s: %v %v", bad, ev, err)
		}
	}
}

func FuzzEvidence(f *testing.F) {
	f.Add([]byte(spdxDoc))
	f.Add([]byte(`{"files":null}`))
	f.Fuzz(func(t *testing.T, doc []byte) {
		ev, _ := Evidence(doc)
		for id, ps := range ev {
			if !slices.IsSorted(ps) || len(slices.Compact(slices.Clone(ps))) != len(ps) {
				t.Errorf("%s: not sorted once each: %v", id, ps)
			}
			for _, p := range ps {
				if !strings.HasPrefix(p, "/") || filepath.Clean(p) != p {
					t.Errorf("%s: %q is not absolute and clean", id, p)
				}
			}
		}
	})
}

func FuzzParseGrype(f *testing.F) {
	f.Add([]byte(grypeOut))
	f.Add([]byte(`{"matches":null}`))
	f.Add([]byte(`{"matches":[{"vulnerability":{"id":"X\u001b[2K","description":"a\u001b]0;t\u0007\nb","fix":{"versions":["1\u009b"]}},"relatedVulnerabilities":[{"id":"Y\u202e"}],"artifact":{"name":"p\r"}}]}`))
	f.Add([]byte(`{"matches":[{"vulnerability":{"id":"X"},"relatedVulnerabilities":[{"id":"Y"},{"id":"X"},{"id":"Y"}],"artifact":{"id":"a","name":"p"}},{"vulnerability":{"id":"X"},"relatedVulnerabilities":[{"id":"A"}],"artifact":{"id":"a","name":"p"}}]}`))
	f.Add([]byte(`{"matches":[{"vulnerability":{"id":"X","fix":{"versions":["2","2"]}},"artifact":{"name":"p"}}]}`))
	f.Add([]byte(`{"matches":[{"vulnerability":{"id":"X","severity":"High","fix":{"versions":["2"]}},"artifact":{"id":"a","name":"p","version":"1"}},{"vulnerability":{"id":"X","severity":"Low","fix":{"versions":["3"]}},"artifact":{"id":"b","name":"p","version":"1"}}]}`))
	f.Fuzz(func(t *testing.T, raw []byte) {
		got, _, err := ParseGrype(raw, map[string][]string{"a": {"/x", "/y"}, "b": {"/y"}})
		if err != nil {
			return
		}
		type key struct{ id, pkg, version, typ, path string }
		seen := map[key]bool{}
		for _, f := range got {
			k := key{f.ID, f.Package, f.Version, f.Type, f.Path}
			if seen[k] {
				t.Errorf("a match twice: %+v", f)
			}
			seen[k] = true
			for i, v := range f.Fixed {
				if slices.Index(f.Fixed, v) != i {
					t.Errorf("a version twice: %v", f.Fixed)
				}
			}
			for _, text := range append([]string{f.ID, f.Package, f.Version, f.Type, f.Source, f.Description}, append(f.Fixed, f.Aliases...)...) {
				if strings.ContainsFunc(text, func(r rune) bool { return r != '\n' && r != '\t' && unicode.IsControl(r) }) {
					t.Errorf("a control rune reaches the report: %q", text)
				}
			}
			if !slices.IsSorted(f.Aliases) || slices.Contains(f.Aliases, f.ID) || len(slices.Compact(slices.Clone(f.Aliases))) != len(f.Aliases) {
				t.Errorf("aliases not sorted, distinct and other than the id: %+v", f)
			}
		}
		// Every fix version of every match survives in its finding.
		var in struct {
			Matches []struct {
				Vulnerability struct {
					ID  string `json:"id"`
					Fix struct {
						Versions []string `json:"versions"`
					} `json:"fix"`
				} `json:"vulnerability"`
				Artifact struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"artifact"`
			} `json:"matches"`
		}
		if json.Unmarshal(raw, &in) != nil {
			return
		}
		for _, m := range in.Matches {
			for _, v := range m.Vulnerability.Fix.Versions {
				if !slices.ContainsFunc(got, func(f Finding) bool {
					return f.ID == printable(m.Vulnerability.ID, false) && f.Package == printable(m.Artifact.Name, false) &&
						f.Version == printable(m.Artifact.Version, false) && slices.Contains(f.Fixed, printable(v, false))
				}) {
					t.Errorf("fix %s of %s in %s dropped: %+v", v, m.Vulnerability.ID, m.Artifact.Name, got)
				}
			}
		}
		if !slices.IsSortedFunc(got, func(a, b Finding) int { return int(b.Severity) - int(a.Severity) }) {
			t.Errorf("not sorted by severity: %+v", got)
		}
	})
}

func TestSeverities(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]Severity{"Critical": Critical, "high": High, "MEDIUM": Medium, "Low": Low, "Negligible": Negligible, "Unknown": Unknown, "": Unknown, "bad": Unknown} {
		if got := ParseSeverity(name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
	if _, on, err := FailOn("none"); on || err != nil {
		t.Errorf("none: %v %v", on, err)
	}
	if s, on, err := FailOn("High"); s != High || !on || err != nil {
		t.Errorf("high: %v %v %v", s, on, err)
	}
	for _, bad := range []string{"unknown", "severe", ""} {
		if _, _, err := FailOn(bad); err == nil {
			t.Errorf("--fail-on %q passed", bad)
		}
	}
	// Both sides of the threshold.
	r := Report{Subjects: []Subject{{Name: "web", Findings: []Finding{{ID: "a", Severity: High}}}}}
	if r.Failed(Critical, true) || !r.Failed(High, true) || r.Failed(Low, false) {
		t.Error("the threshold")
	}
	if err := r.Verdict(High, true); err == nil || !strings.Contains(err.Error(), "at or above high") {
		t.Errorf("verdict: %v", err)
	}
	r.Subjects = append(r.Subjects, Subject{Name: "os", Error: "no SBOM"})
	if err := r.Verdict(Low, false); err == nil || !strings.Contains(err.Error(), "not audited: os") {
		t.Errorf("an artifact not audited fails whatever the threshold: %v", err)
	}
}

func TestReportPrint(t *testing.T) {
	t.Parallel()
	r := Report{Project: "notes", Version: "1.0.0", Revision: 1, Channel: "stable", Tag: "stable-1.0.0", DBBuilt: "2026-10-25",
		Subjects: []Subject{
			{Name: "web", Digest: "sha256:1", Findings: []Finding{{ID: "CVE-1", Severity: Low, Package: "zlib", Version: "1", Type: "apk"}}},
			{Name: "os", Digest: "sha256:2", Findings: []Finding{{ID: "CVE-2", Severity: Critical, Package: "openssl", Version: "3", Type: "deb", Fixed: []string{"3.1"}}}},
			{Name: "installer", Digest: "sha256:3", Error: "no SBOM"},
		}}
	var b bytes.Buffer
	if err := r.PrintAll(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{"notes 1.0.0 (revision 1, stable, stable-1.0.0), vulnerability database built 2026-10-25\n", "installer  sha256:3  not audited: no SBOM",
		"critical   os        CVE-2", "openssl 3 (deb)", "fixed in 3.1", "no fix", "3 artifacts, vulnerabilities: 1 critical, 1 low\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("lacks %q:\n%s", want, out)
		}
	}
	if strings.Index(out, "CVE-2") > strings.Index(out, "CVE-1") {
		t.Errorf("not highest first:\n%s", out)
	}
	b.Reset()
	if err := r.JSON(&b); err != nil || !strings.Contains(b.String(), `"severity": "critical"`) {
		t.Errorf("JSON: %v %s", err, b.String())
	}
}

// fakeDocker records each run and answers with out (or fails).
type fakeDocker struct {
	runs [][]string
	out  map[string]string // by the word that picks it: "syft", "sbom:", "import"
	err  error
}

func (f *fakeDocker) run(_ context.Context, stdout io.Writer, args ...string) error {
	f.runs = append(f.runs, args)
	if f.err != nil {
		return f.err
	}
	for k, v := range f.out {
		if slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, k) }) {
			_, err := io.WriteString(stdout, v)
			return err
		}
	}
	return nil
}

func TestGenerate(t *testing.T) {
	t.Parallel()
	f := &fakeDocker{out: map[string]string{"syft": `{"spdxVersion":"SPDX-2.3"}`}}
	doc, err := Generate(context.Background(), f.run, Source{Ref: "localhost:5000/a/b@sha256:1", Insecure: true, Config: "/cfg"})
	if err != nil || string(doc) != `{"spdxVersion":"SPDX-2.3"}` {
		t.Fatalf("%s %v", doc, err)
	}
	args := strings.Join(f.runs[0], " ")
	for _, want := range []string{"-e DOCKER_CONFIG=/config --mount type=bind,src=/cfg,dst=/config,readonly", "SYFT_REGISTRY_INSECURE_USE_HTTP=true", Syft + " registry:localhost:5000/a/b@sha256:1 --platform linux/amd64 --select-catalogers +sbom-cataloger,-linux-kernel-cataloger -o spdx-json"} {
		if !strings.Contains(args, want) {
			t.Errorf("lacks %q: %s", want, args)
		}
	}
	// An installer index's entry is read for its own platform.
	f = &fakeDocker{out: map[string]string{"syft": `{"spdxVersion":"SPDX-2.3"}`}}
	if _, err := Generate(context.Background(), f.run, Source{Ref: "r@sha256:2", Platform: "darwin/arm64"}); err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(f.runs[0], " "); !strings.Contains(args, " registry:r@sha256:2 --platform darwin/arm64 ") {
		t.Errorf("another platform: %s", args)
	}
	f = &fakeDocker{out: map[string]string{"syft": `{"bomFormat":"CycloneDX"}`}}
	if _, err := Generate(context.Background(), f.run, Source{Ref: "r"}); err == nil || !strings.Contains(err.Error(), "not an SPDX") {
		t.Errorf("not SPDX: %v", err)
	}
	if args := strings.Join(f.runs[0], " "); strings.Contains(args, "INSECURE") || strings.Contains(args, "DOCKER_CONFIG") {
		t.Errorf("HTTPS, no config: %s", args)
	}
	// syft's -q hides its error too: never passed, so its stderr names the cause.
	if slices.Contains(f.runs[0], "-q") {
		t.Errorf("-q hides the error: %v", f.runs[0])
	}
	f = &fakeDocker{err: errors.New("boom")}
	if _, err := Generate(context.Background(), f.run, Source{Ref: "r"}); err == nil {
		t.Error("a failed syft passed")
	}
}

// A tool's failure ends with its stderr's excerpt, from its ERROR line.
func TestDockerCLINamesTheError(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\necho 'warn: something' >&2\necho '[0000] ERROR could not determine source' >&2\necho '  - registry: UNAUTHORIZED' >&2\necho 'trailing' >&2\nexit 1\n"
	if err := testutil.WriteExecutable(filepath.Join(bin, "docker"), []byte(script)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	err := DockerCLI(context.Background(), io.Discard, "run")
	if err == nil || !strings.HasSuffix(err.Error(), "exit status 1: [0000] ERROR could not determine source / - registry: UNAUTHORIZED / trailing") {
		t.Errorf("%v", err)
	}
}

// The installer's index adds each of its images but the target's after it, each for its platform,
// and an export names each file by it; a platform that could not name a file is refused.
func TestWithEntriesAddsTheInstallersImages(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	hexOf := map[string]string{"api": "a", "installer": "1", "os": "0", "amd": "2", "bar": "b", "cmac": "c"}
	ref := func(s string) name.Digest {
		d, err := name.NewDigest("r.example/p/notes-" + s + "@sha256:" + strings.Repeat(hexOf[s], 64))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	targets := []Target{{Name: "api", Digest: ref("api")}, {Name: "installer", Digest: ref("installer")}, {Name: "os", Digest: ref("os"), Optional: true}}
	entries := map[string][]Entry{ref("installer").String(): {
		{Platform: Platform, Digest: ref("amd")}, {Platform: "linux/arm64", Digest: ref("bar")}, {Platform: "darwin/arm64", Digest: ref("cmac")},
	}}
	read := func(_ context.Context, d name.Digest) ([]Entry, error) { return entries[d.String()], nil }
	got := WithEntries(ctx, targets, read)
	var names []string
	for _, g := range got {
		names = append(names, label(g.Name, g.Platform)+"="+g.Digest.DigestStr()[7:8])
	}
	if want := "api=a installer=1 installer (linux/arm64)=b installer (darwin/arm64)=c os=0"; strings.Join(names, " ") != want {
		t.Fatalf("targets %q, want %q", strings.Join(names, " "), want)
	}
	dir := t.TempDir()
	attested := func(_ context.Context, d name.Digest) ([]byte, error) {
		return []byte(`{"spdxVersion":"SPDX-2.3"}`), nil
	}
	idx, err := Export(ctx, attested, nil, got, dir, Index{})
	if err != nil {
		t.Fatal(err)
	}
	if f := idx.Artifacts[3]; f.File != "installer/darwin-arm64.spdx.json" || f.Platform != "darwin/arm64" {
		t.Errorf("the darwin/arm64 image's export: %+v", f)
	}
	if _, err := os.Stat(filepath.Join(dir, "installer", "linux-arm64.spdx.json")); err != nil {
		t.Error(err)
	}
	// An image key the platform's file would name (installer-linux-arm64 is a valid key) is
	// another file: the platforms' are in the installer's folder.
	keyed := append([]Target{{Name: "installer-linux-arm64", Digest: ref("api")}}, got...)
	docs := map[string]string{ref("api").DigestStr(): "key", ref("bar").DigestStr(): "arm"}
	byDigest := func(_ context.Context, d name.Digest) ([]byte, error) {
		return []byte(`{"spdxVersion":"SPDX-2.3","name":"` + cmp.Or(docs[d.DigestStr()], "other") + `"}`), nil
	}
	dir = t.TempDir()
	if _, err := Export(ctx, byDigest, nil, keyed, dir, Index{}); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{"installer-linux-arm64.spdx.json": "key", "installer/linux-arm64.spdx.json": "arm"} {
		if raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(file))); err != nil || !strings.Contains(string(raw), `"name":"`+want+`"`) {
			t.Errorf("%s: %s %v, want the %s document", file, raw, err, want)
		}
	}
	// A platform that could not name a file leaves the installer's images not audited, in one
	// target in their place.
	for _, bad := range []string{"../x", "linux", "Linux/amd64", "linux/amd64/v8/x"} {
		entries[ref("installer").String()] = []Entry{{Platform: bad, Digest: ref("bar")}}
		got := WithEntries(ctx, targets, read)
		if len(got) != len(targets)+1 || got[2].Platform != OtherPlatforms || !strings.Contains(got[2].Err, "is not a platform") {
			t.Errorf("%q: %+v", bad, got)
		}
	}
	// An installer that is one image adds none.
	entries[ref("installer").String()] = nil
	if got := WithEntries(ctx, targets, read); len(got) != len(targets) {
		t.Errorf("one image: %v", got)
	}
}

// An installer index that cannot be read is one target not audited, named, in the audit, its
// gate and an export: the rest of the release is read as ever.
func TestAnUnreadableInstallerIndexIsNotAuditedAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ref := func(s, hex string) name.Digest {
		d, err := name.NewDigest("r.example/p/notes-" + s + "@sha256:" + strings.Repeat(hex, 64))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	targets := WithEntries(ctx, []Target{{Name: "api", Digest: ref("api", "a")}, {Name: "installer", Digest: ref("installer", "1")}},
		func(context.Context, name.Digest) ([]Entry, error) { return nil, errors.New("registry unreachable") })
	if len(targets) != 3 || targets[2].Platform != OtherPlatforms || !strings.Contains(targets[2].Err, "registry unreachable") {
		t.Fatalf("targets %+v", targets)
	}
	var reads []string
	read := func(_ context.Context, d name.Digest) ([]byte, error) {
		reads = append(reads, d.DigestStr())
		return nil, errors.New("no SBOM")
	}
	r, err := Audit(ctx, read, nil, Scanner{}, targets, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Subjects) != 3 || r.Subjects[2].Label() != "installer (other platforms)" || !strings.Contains(r.Subjects[2].Error, "registry unreachable") {
		t.Fatalf("subjects %+v", r.Subjects)
	}
	if len(reads) != 2 {
		t.Errorf("read %v: the installer's images were read", reads)
	}
	if g := r.Judge(Policy{}, time.Now()); !slices.Contains(g.NotAudited, "installer (other platforms)") {
		t.Errorf("the gate's not audited: %v", g.NotAudited)
	}
	dir := t.TempDir()
	idx, err := Export(ctx, func(context.Context, name.Digest) ([]byte, error) { return []byte(`{"spdxVersion":"SPDX-2.3"}`), nil }, nil, targets, dir, Index{})
	if err == nil || !strings.Contains(err.Error(), "installer (other platforms)") || strings.Contains(err.Error(), "api") {
		t.Fatalf("export: %v", err)
	}
	if a := idx.Artifacts[2]; a.File != "" || !strings.Contains(a.Error, "registry unreachable") {
		t.Errorf("the export's entry: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(dir, "installer.spdx.json")); err != nil {
		t.Errorf("the installer's own SBOM: %v", err)
	}
}

func TestCappedOutput(t *testing.T) {
	t.Parallel()
	c := &capped{max: 4}
	c.Write([]byte("abc"))
	if c.over {
		t.Error("under the cap")
	}
	c.Write([]byte("de"))
	if !c.over || c.String() != "abcd" {
		t.Errorf("over the cap: %v %q", c.over, c.String())
	}
}

func TestScanner(t *testing.T) {
	t.Parallel()
	cache := t.TempDir()
	f := &fakeDocker{out: map[string]string{"sbom:": grypeOut}}
	s := Scanner{Docker: f.run, Image: "reg/notes-audit@sha256:9", Cache: cache, User: "1000:1000"}
	got, built, err := s.Scan(context.Background(), []byte(`{"spdxVersion":"SPDX-2.3"}`))
	if err != nil || len(got) != 3 || built == "" {
		t.Fatalf("%+v %s %v", got, built, err)
	}
	args := strings.Join(f.runs[0], " ")
	for _, want := range []string{"-e TMPDIR=/db/tmp", "-e GRYPE_DB_CACHE_DIR=/db/cache", "--mount type=bind,src=" + cache + ",dst=/db ", "--user 1000:1000", "reg/notes-audit@sha256:9 sbom:/in/sbom.json -o json"} {
		if !strings.Contains(args, want) {
			t.Errorf("lacks %q: %s", want, args)
		}
	}
	if slices.Contains(f.runs[0], "-q") {
		t.Errorf("-q hides grype's error: %s", args)
	}
	if !strings.Contains(args, "GRYPE_DB_AUTO_UPDATE=false") {
		t.Errorf("a scan checks for a newer database: %s", args)
	}
	if left, _ := os.ReadDir(filepath.Join(cache, "tmp")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	if err := s.Import(context.Background()); err != nil || len(f.runs) != 2 || !strings.HasSuffix(strings.Join(f.runs[1], " "), " db update") {
		t.Errorf("no --db, one update: %v %v", err, f.runs)
	}
	// grype's archives are named by their time: a colon in the path.
	db := filepath.Join(t.TempDir(), "vulnerability-db_v6_2026-10-25T00:33:23Z.tar.zst")
	if err := os.WriteFile(db, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.DB = db
	if err := s.Import(context.Background()); err != nil {
		t.Fatal(err)
	}
	if args := strings.Join(f.runs[2], " "); !strings.Contains(args, "GRYPE_DB_VALIDATE_AGE=false") || !strings.Contains(args, "--mount type=bind,src="+db+",dst=/in/db,readonly") || !strings.HasSuffix(args, "db import /in/db") || !strings.Contains(args, "GRYPE_DB_AUTO_UPDATE=false") {
		t.Errorf("import: %s", args)
	}
	s.DB = filepath.Join(t.TempDir(), "a,b")
	if err := os.WriteFile(s.DB, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Import(context.Background()); err == nil || !strings.Contains(err.Error(), "comma") {
		t.Errorf("a path with a comma: %v", err)
	}
	s.DB = filepath.Join(t.TempDir(), "missing")
	if err := s.Import(context.Background()); err == nil || !strings.Contains(err.Error(), "--db") {
		t.Errorf("a missing --db: %v", err)
	}
}

func TestTargetsAndAudit(t *testing.T) {
	t.Parallel()
	a := release.Artifacts{Images: map[string]string{"web": "sha256:" + strings.Repeat("b", 64), "api": "sha256:" + strings.Repeat("a", 64)},
		Installer: "sha256:" + strings.Repeat("c", 64), OS: "sha256:" + strings.Repeat("d", 64)}
	targets, err := Targets("reg.example/acme", "notes", a)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range targets {
		names = append(names, x.Name+"="+x.Digest.Context().String())
	}
	if want := []string{"api=reg.example/acme/notes-api", "web=reg.example/acme/notes-web", "installer=reg.example/acme/notes-installer", "os=reg.example/acme/notes-os"}; !slices.Equal(names, want) {
		t.Errorf("%v", names)
	}
	f := &fakeDocker{out: map[string]string{"sbom:": grypeOut}}
	read := func(_ context.Context, d name.Digest) ([]byte, error) {
		switch {
		case strings.Contains(d.String(), "notes-web"):
			return nil, errors.New("no SBOM attested by a trusted key")
		case strings.Contains(d.String(), "notes-installer"):
			return []byte(`{"not":"spdx"}`), nil
		}
		return []byte(`{"spdxVersion":"SPDX-2.3","name":"` + d.Context().String() + `"}`), nil
	}
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }
	r, err := Audit(context.Background(), read, nil, Scanner{Docker: f.run, Cache: t.TempDir()}, targets, logf)
	if err != nil {
		t.Fatal(err)
	}
	// Each scan is logged with the artifact's short digest (sha256: and 12 hex).
	if !slices.ContainsFunc(logs, regexp.MustCompile(`^scanning api \(sha256:[0-9a-f]{12}\)$`).MatchString) {
		t.Errorf("the scans logged: %q", logs)
	}
	if len(r.Subjects) != 4 || r.Subjects[1].Error == "" || r.Subjects[2].Error == "" || r.Subjects[0].Error != "" || len(r.Subjects[3].Findings) != 3 || r.DBBuilt == "" {
		t.Fatalf("%+v", r)
	}
	if len(f.runs) != 3 || !strings.HasSuffix(strings.Join(f.runs[0], " "), " db update") {
		t.Errorf("one update, then the two with an SBOM scanned: %v", f.runs)
	}
}

// The scanner's key is reserved: no project image takes it.
func TestTheScannersKeyIsReserved(t *testing.T) {
	t.Parallel()
	if !slices.Contains(spec.ReservedImageKeys, Key) {
		t.Errorf("%q is not in spec.ReservedImageKeys", Key)
	}
}

func TestTailKeepsTheEnd(t *testing.T) {
	t.Parallel()
	var w tail
	w.Write([]byte("first\n" + strings.Repeat("x", 20<<10)))
	w.Write([]byte("\nError: the last line\n"))
	// The line the limit cut is left out whole.
	if s := w.String(); s != "Error: the last line\n" {
		t.Errorf("%d bytes, ends %q", len(s), s[max(len(s)-30, 0):])
	}
	var one tail
	one.Write([]byte(strings.Repeat("y", 20<<10)))
	if s := one.String(); len(s) != 16<<10 {
		t.Errorf("a cut line alone: %d bytes", len(s))
	}
	var short tail
	short.Write([]byte("a\nb\n"))
	if s := short.String(); s != "a\nb\n" {
		t.Errorf("uncut: %q", s)
	}
}

func TestNothingToScanReadiesNoDatabase(t *testing.T) {
	t.Parallel()
	f := &fakeDocker{}
	read := func(context.Context, name.Digest) ([]byte, error) { return nil, errors.New("no SBOM") }
	targets, _ := Targets("r.example/a", "notes", release.Artifacts{Installer: "sha256:" + strings.Repeat("c", 64)})
	r, err := Audit(context.Background(), read, nil, Scanner{Docker: f.run, Cache: t.TempDir()}, targets, nil)
	if err != nil || len(f.runs) != 0 || r.Subjects[0].Error != "no SBOM" {
		t.Errorf("%+v %v %v", r, err, f.runs)
	}
}

func TestLastLines(t *testing.T) {
	t.Parallel()
	if got := lastLines("a\n\nb\nc\n", 2); got != "b / c" {
		t.Errorf("%q", got)
	}
	if got := lastLines("", 5); got != "" {
		t.Errorf("%q", got)
	}
	// The last line logged at ERROR, then the last n-1 after it: an earlier ERROR is not the
	// failure, and the run's end is kept.
	if got := lastLines("[0001] ERROR old\nx\n[0002] ERROR now:\n - a\n - b\n - why\n", 3); got != "[0002] ERROR now: / - b / - why" {
		t.Errorf("%q", got)
	}
	if got := lastLines("a\nb\n[0000] ERROR end\n", 5); got != "[0000] ERROR end" {
		t.Errorf("%q", got)
	}
	// ERROR elsewhere in a line is not the log level.
	if got := lastLines("a ERROR-ish name\nb\nc\n", 2); got != "b / c" {
		t.Errorf("%q", got)
	}
}

// A database that cannot be made ready leaves the SBOMs read unscanned, named, and the targets
// without one as they were.
func TestADatabaseNotReadyKeepsTheFindings(t *testing.T) {
	t.Parallel()
	f := &fakeDocker{err: errors.New("no route to grype")}
	targets, _ := Targets("r.example/a", "notes", release.Artifacts{Installer: "sha256:" + strings.Repeat("c", 64), OS: "sha256:" + strings.Repeat("d", 64)})
	read := func(_ context.Context, d name.Digest) ([]byte, error) {
		if strings.Contains(d.String(), "notes-os") {
			return nil, errors.New("no SBOM")
		}
		return []byte(`{"spdxVersion":"SPDX-2.3"}`), nil
	}
	r, err := Audit(context.Background(), read, nil, Scanner{Docker: f.run, Cache: t.TempDir()}, targets, nil)
	if err != nil || !strings.Contains(r.Subjects[0].Error, "the scan: grype db update") || r.Subjects[1].Error != "no SBOM" {
		t.Errorf("%+v %v", r, err)
	}
}

// An export writes each verified document and an index; an artifact without one is in the index
// with its error, and the export fails once the rest is written.
func TestExport(t *testing.T) {
	t.Parallel()
	targets, _ := Targets("r.example/a", "notes", release.Artifacts{Images: map[string]string{"api": "sha256:" + strings.Repeat("a", 64)},
		Installer: "sha256:" + strings.Repeat("c", 64), OS: "sha256:" + strings.Repeat("d", 64)})
	read := func(_ context.Context, d name.Digest) ([]byte, error) {
		if strings.Contains(d.String(), "notes-os") {
			return nil, errors.New("no SBOM")
		}
		return []byte(`{"spdxVersion":"SPDX-2.3","name":"` + d.String() + `"}`), nil
	}
	dir := filepath.Join(t.TempDir(), "out")
	idx, err := Export(context.Background(), read, nil, targets, dir, Index{Project: "notes", Version: "1.0.0", Revision: 1})
	if err == nil || !strings.Contains(err.Error(), "for os") {
		t.Fatalf("the OS without one: %v", err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "api.spdx.json"))
	if !strings.Contains(string(raw), "notes-api@sha256:aaa") {
		t.Errorf("api: %s", raw)
	}
	var back Index
	b, _ := os.ReadFile(filepath.Join(dir, IndexFile))
	if json.Unmarshal(b, &back) != nil || len(back.Artifacts) != 3 || back.Artifacts[2].Error != "no SBOM" || back.Artifacts[0].File != "api.spdx.json" || back.Format != "spdx-2.3+json" {
		t.Errorf("index: %s", b)
	}
	if len(idx.Artifacts) != 3 {
		t.Errorf("%+v", idx)
	}
}

// Stowage's own release makes its binary's SBOM with the syft every release's SBOMs are made with.
func TestTheReleaseWorkflowTakesThisSyft(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), Syft+" \\\n") {
		t.Errorf("release.yml does not run %s", Syft)
	}
}

// A finding in several artifacts (a bundle and its disks share their SBOM) counts once.
func TestCountsAreDistinct(t *testing.T) {
	t.Parallel()
	f := Finding{ID: "CVE-1", Severity: Critical, Package: "openssl", Version: "3", Type: "deb"}
	r := Report{Subjects: []Subject{{Name: "os", Findings: []Finding{f}}, {Name: "disk-qcow2", Findings: []Finding{f}}, {Name: "web", Findings: []Finding{{ID: "CVE-1", Severity: Critical, Package: "openssl", Version: "1.1", Type: "apk"}}}}}
	if n := r.Counts()[Critical]; n != 2 {
		t.Errorf("%d critical, want 2", n)
	}
}

// A match's related vulnerabilities are its aliases (its own id left out, each once, sorted), and
// its description is its own, else a related one's; two matches of one finding give every alias
// of both and the first description, and a finding of one file never shares another's.
func TestParseGrypeAliasesAndDescription(t *testing.T) {
	t.Parallel()
	raw := `{"matches":[
 {"vulnerability":{"id":"GHSA-1","severity":"High","description":"","fix":{"versions":["2"]}},
  "relatedVulnerabilities":[{"id":"GHSA-1"},{"id":"CVE-9"},{"id":"CVE-9"}],
  "artifact":{"id":"a","name":"p","version":"1","type":"go-module"}},
 {"vulnerability":{"id":"GHSA-1","severity":"High","description":"own","fix":{"versions":["2"]}},
  "relatedVulnerabilities":[{"id":"CVE-3"}],
  "artifact":{"id":"a","name":"p","version":"1","type":"go-module"}},
 {"vulnerability":{"id":"CVE-5","severity":"Low","description":"its own","fix":{}},
  "relatedVulnerabilities":[{"id":"CVE-5","description":"nvd's"}],
  "artifact":{"name":"q","version":"1","type":"deb"}}]}`
	f, _, err := ParseGrype([]byte(raw), map[string][]string{"a": {"/x", "/y"}})
	if err != nil || len(f) != 3 {
		t.Fatalf("%+v %v", f, err)
	}
	for _, g := range f[:2] {
		if !slices.Equal(g.Aliases, []string{"CVE-3", "CVE-9"}) || g.Description != "own" {
			t.Errorf("merged: %+v", g)
		}
	}
	f[0].Aliases[0] = "changed"
	if f[1].Aliases[0] != "CVE-3" {
		t.Error("two files' findings share their aliases")
	}
	if f[2].Aliases != nil || f[2].Description != "its own" {
		t.Errorf("its own id is no alias, its own description first: %+v", f[2])
	}
	// One match in two files, a related record's description taken (trimmed): two findings that
	// share no aliases.
	one := `{"matches":[{"vulnerability":{"id":"GO-1","fix":{}},"relatedVulnerabilities":[{"id":"CVE-1","description":" from NVD \n"}],
  "artifact":{"id":"a","name":"p","version":"1","type":"go-module"}}]}`
	f, _, err = ParseGrype([]byte(one), map[string][]string{"a": {"/x", "/y"}})
	if err != nil || len(f) != 2 || f[0].Description != "from NVD" {
		t.Fatalf("%+v %v", f, err)
	}
	f[0].Aliases[0] = "changed"
	if f[1].Aliases[0] != "CVE-1" {
		t.Error("one match's findings in two files share their aliases")
	}
}

// Text grype gives reaches the operator's terminal: each control or format rune of it is a '?',
// the description keeping its lines and tabs.
func TestParseGrypeTextIsPrintable(t *testing.T) {
	t.Parallel()
	raw := `{"matches":[{"vulnerability":{"id":"GO-1\u001b[2K","description":" a\u001b]0;t\u0007\n\tb \u202e","fix":{"versions":["2\u009b"]}},
 "relatedVulnerabilities":[{"id":"CVE-1\r"}],"artifact":{"name":"p\u2028","version":"1","type":"go-module","upstreams":[{"name":"s\u0000"}]}}]}`
	f, _, err := ParseGrype([]byte(raw), nil)
	if err != nil || len(f) != 1 {
		t.Fatalf("%+v %v", f, err)
	}
	g := f[0]
	if g.ID != "GO-1?[2K" || g.Description != "a?]0;t?\n\tb ?" || g.Fixed[0] != "2?" || g.Aliases[0] != "CVE-1?" || g.Package != "p?" || g.Source != "s?" {
		t.Errorf("%+v", g)
	}
}
