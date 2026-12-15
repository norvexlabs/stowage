package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// appSPDX is an SBOM listing one Go binary, /usr/bin/app.
const appSPDX = `{"spdxVersion":"SPDX-2.3",
 "packages":[{"SPDXID":"SPDXRef-Package-net","externalRefs":[{"referenceType":"purl","referenceLocator":"pkg:golang/golang.org/x/net@v0.55.0"}]}],
 "files":[{"SPDXID":"SPDXRef-File-app","fileName":"usr/bin/app","checksums":[{"algorithm":"SHA256","checksumValue":"` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `"}]}],
 "relationships":[{"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-app","relationshipType":"OTHER","comment":"evident-by: x"}]}`

// appAnswer is govulncheck's answer on it: GO-1 at its module alone, or with linked, at a symbol.
func appAnswer(linked bool) []byte {
	fn := ""
	if linked {
		fn = "ServeConn"
	}
	return []byte(`{"config":{"scanner_version":"v1.11.0","db_last_modified":"2026-12-14T09:00:00Z","scan_level":"symbol","scan_mode":"binary"}}
{"osv":{"id":"GO-1","aliases":["CVE-1"]}}
{"finding":{"osv":"GO-1","fixed_version":"v0.63.0","trace":[{"module":"golang.org/x/net","version":"v0.55.0","package":"golang.org/x/net/http2","function":"` + fn + `"}]}}
`)
}

type fakeJudge struct {
	mu     sync.Mutex
	linked bool
	err    error
	hang   bool // answers as govulncheck when the database does not answer
	judged []string
}

func (f *fakeJudge) Judge(_ context.Context, b sbom.Binary, _ func(context.Context) (io.ReadCloser, error)) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.judged = append(f.judged, b.Path)
	if f.hang {
		return nil, fmt.Errorf("%w (https://vuln.go.dev): no answer in 1m30s", ErrDatabase)
	}
	if f.err != nil {
		return nil, f.err
	}
	return appAnswer(f.linked), nil
}

// Each ship judges every artifact's Go binaries again and attests its VEX only when its
// statements change; a disk carries its bundle's; what cannot be judged makes no VEX.
func TestEnsureVEXAttestsAChangedJudgementAlone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	p, _ := e.publisher()
	judge := &fakeJudge{}
	p.VEX = judge
	a := release.Artifacts{Images: map[string]string{"api": "sha256:" + strings.Repeat("1", 64)},
		OS: "sha256:" + strings.Repeat("2", 64), Disks: map[string]string{"raw": "sha256:" + strings.Repeat("3", 64)}}
	targets, err := sbom.Targets(p.Project.Spec.Registry.Prefix, p.Project.Spec.Name, a)
	if err != nil {
		t.Fatal(err)
	}
	e.signer.atts = map[string][]byte{}
	for _, tg := range targets {
		e.signer.atts[tg.Digest.String()] = []byte(appSPDX)
	}
	ctx := context.Background()
	if _, err := p.ensureVEX(ctx, a); err != nil {
		t.Fatal(err)
	}
	statusOf := func(d name.Digest) []string {
		var out []string
		for _, doc := range e.signer.vexes[d.String()] {
			var v struct {
				Statements []struct {
					Status   string `json:"status"`
					Products []struct {
						ID string `json:"@id"`
					} `json:"products"`
				} `json:"statements"`
			}
			if err := json.Unmarshal(doc, &v); err != nil || len(v.Statements) != 1 || !strings.HasSuffix(v.Statements[0].Products[0].ID, "#usr/bin/app") {
				t.Fatalf("%s: %s %v", d, doc, err)
			}
			out = append(out, v.Statements[0].Status)
		}
		return out
	}
	for _, tg := range targets {
		if got := statusOf(tg.Digest); len(got) != 1 || got[0] != sbom.VEXNotAffected {
			t.Errorf("%s: %v", tg.Name, got)
		}
	}
	// The api and the bundle carry the same SBOM here: its binary is judged once, and each
	// artifact's VEX names itself, but the disk's, its bundle's.
	if len(judge.judged) != 1 {
		t.Errorf("one SBOM judged %d times: %v", len(judge.judged), judge.judged)
	}
	subject := func(d name.Digest) string {
		var v struct {
			Statements []struct {
				Products []struct {
					ID string `json:"@id"`
				} `json:"products"`
			} `json:"statements"`
		}
		_ = json.Unmarshal(e.signer.vexes[d.String()][0], &v)
		return v.Statements[0].Products[0].ID
	}
	for i, tg := range targets {
		want := vexSubject(tg.Digest)
		if tg.Disk {
			want = vexSubject(targets[i-1].Digest)
		}
		if got := subject(tg.Digest); got != want+"#usr/bin/app" {
			t.Errorf("%s: %s, want %s", tg.Name, got, want)
		}
	}
	// The same judgement again attests nothing; another attests it.
	if _, err := p.ensureVEX(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(targets[0].Digest); len(got) != 1 {
		t.Errorf("the same statements attested again: %v", got)
	}
	judge.linked = true
	if _, err := p.ensureVEX(ctx, a); err != nil {
		t.Fatal(err)
	}
	for _, tg := range targets {
		if got := statusOf(tg.Digest); len(got) != 2 || got[1] != sbom.VEXAffected {
			t.Errorf("%s: %v", tg.Name, got)
		}
	}
	// A binary not judged is left out: no VEX made, the failure logged.
	judge.err, judge.linked = errors.New("the database is unreachable"), false
	e.log.Reset()
	if _, err := p.ensureVEX(ctx, a); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(targets[0].Digest); len(got) != 2 || !strings.Contains(e.log.String(), "the database is unreachable: no VEX is made of it") {
		t.Errorf("%v %s", got, e.log)
	}
	// An unsigned project makes none.
	p.Project.Spec.Signing = nil
	judge.judged = nil
	if _, err := p.ensureVEX(ctx, a); err != nil || len(judge.judged) != 0 {
		t.Errorf("%v %v", err, judge.judged)
	}
}

// govulncheck itself, on the toolchain's vet (a Go binary with its symbol table, which a test's
// own binary lacks), against a database of two stdlib entries: one whose symbol it links
// (fmt.Sprintf), one of a package no binary holds. The
// extract it keeps serves the next judgement without reading the binary again, and a file whose
// sha256 is not the SBOM's is refused.
func TestGovulncheckJudgesASymbolLinkedOrNot(t *testing.T) {
	t.Parallel()
	tools, err := exec.Command("go", "env", "GOTOOLDIR").Output()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(strings.TrimSpace(string(tools)), "vet")
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	db := t.TempDir()
	osv := func(id, pkg, sym string) string {
		return `{"schema_version":"1.3.1","id":"` + id + `","modified":"2026-12-01T00:00:00Z","published":"2026-12-01T00:00:00Z","aliases":["CVE-` + id[3:] + `"],
 "affected":[{"package":{"name":"stdlib","ecosystem":"Go"},"ranges":[{"type":"SEMVER","events":[{"introduced":"0"}]}],
  "ecosystem_specific":{"imports":[{"path":"` + pkg + `","symbols":["` + sym + `"]}]}}]}`
	}
	for f, body := range map[string]string{
		"index/db.json":        `{"modified":"2026-12-01T00:00:00Z"}`,
		"index/modules.json":   `[{"path":"stdlib","vulns":[{"id":"GO-9999-0001","modified":"2026-12-01T00:00:00Z"},{"id":"GO-9999-0002","modified":"2026-12-01T00:00:00Z"}]}]`,
		"ID/GO-9999-0001.json": osv("GO-9999-0001", "fmt", "Sprintf"),
		"ID/GO-9999-0002.json": osv("GO-9999-0002", "net/nosuchpackage", "Nothing"),
	} {
		testutil.Write(t, db, f, body)
	}
	g := Govulncheck{Cache: t.TempDir(), DB: "file://" + db}
	bin := sbom.Binary{Path: "/usr/bin/app", SHA256: hex.EncodeToString(sum[:])}
	opens := 0
	open := func(context.Context) (io.ReadCloser, error) {
		opens++
		return os.Open(exe)
	}
	ctx := context.Background()
	answer, err := g.Judge(ctx, bin, open)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := sbom.MakeVEX("pkg:oci/app@sha256%3Aabc", "notes", []sbom.Judged{{Binary: bin, Answer: answer}})
	if err != nil {
		t.Fatalf("%v: %s", err, answer)
	}
	for _, want := range []string{
		`{"vulnerability":{"name":"GO-9999-0001","aliases":["CVE-9999-0001"]},"products":[{"@id":"pkg:oci/app@sha256%3Aabc#usr/bin/app","subcomponents":[{"@id":"pkg:golang/stdlib@`,
		`"status":"affected"`,
		`{"vulnerability":{"name":"GO-9999-0002","aliases":["CVE-9999-0002"]}`,
		`"status":"not_affected","justification":"vulnerable_code_not_present"`,
	} {
		if !bytes.Contains(doc, []byte(want)) {
			t.Errorf("missing %s in\n%s", want, doc)
		}
	}
	if _, err := g.Judge(ctx, bin, open); err != nil || opens != 1 {
		t.Errorf("the kept extract was not used: %d reads, %v", opens, err)
	}
	other := bin
	other.SHA256 = strings.Repeat("0", 64)
	if _, err := g.Judge(ctx, other, open); err == nil || !strings.Contains(err.Error(), "not the "+other.SHA256+" its SBOM names") {
		t.Errorf("%v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(g.Cache, xvulnVersion())); len(entries) != 1 {
		t.Errorf("the refused file's extract was kept: %d", len(entries))
	}
}

// A database that does not answer stops the ship's judging: the next programs are not judged
// (each would wait as long), no VEX is made of them, and the ship goes on.
func TestEnsureVEXStopsJudgingAfterATimeout(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	p, _ := e.publisher()
	judge := &fakeJudge{hang: true}
	p.VEX = judge
	a := release.Artifacts{Images: map[string]string{"api": "sha256:" + strings.Repeat("1", 64), "web": "sha256:" + strings.Repeat("4", 64)}}
	targets, err := sbom.Targets(p.Project.Spec.Registry.Prefix, p.Project.Spec.Name, a)
	if err != nil {
		t.Fatal(err)
	}
	e.signer.atts = map[string][]byte{}
	for i, tg := range targets {
		// Two SBOMs, so each would be judged.
		e.signer.atts[tg.Digest.String()] = []byte(strings.Replace(appSPDX, "usr/bin/app", "usr/bin/app"+strconv.Itoa(i), 1))
	}
	judged, err := p.ensureVEX(context.Background(), a)
	if err != nil || len(judged) != 0 || len(judge.judged) != 1 || len(e.signer.vexes) != 0 {
		t.Errorf("%v %v judged %v, attested %d", err, judged, judge.judged, len(e.signer.vexes))
	}
	if !strings.Contains(e.log.String(), "no VEX is made of it, nor of any artifact after it") {
		t.Errorf("%s", e.log)
	}
}

// govulncheck's database step alone is bounded: a database that does not answer is
// ErrDatabase, after the program was read and its extract kept (a slow read is not
// bounded by it, and is not read again).
func TestGovulncheckBoundsTheDatabaseAlone(t *testing.T) {
	t.Parallel()
	tools, err := exec.Command("go", "env", "GOTOOLDIR").Output()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(strings.TrimSpace(string(tools)), "vet")
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-stop }))
	t.Cleanup(func() { close(stop); srv.Close() })
	g := Govulncheck{Cache: t.TempDir(), DB: srv.URL, Timeout: 50 * time.Millisecond}
	bin := sbom.Binary{Path: "/usr/bin/vet", SHA256: hex.EncodeToString(sum[:])}
	open := func(ctx context.Context) (io.ReadCloser, error) {
		select { // a read slower than the database's bound
		case <-time.After(100 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return os.Open(exe)
	}
	_, err = g.Judge(context.Background(), bin, open)
	if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "no answer in 50ms") {
		t.Fatalf("%v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(g.Cache, xvulnVersion())); len(entries) != 1 {
		t.Errorf("the extract of a program read in more than the bound was not kept: %d", len(entries))
	}
}

// A VEX is made of an artifact only when each of its programs was judged: one left unjudged makes
// none, so the newest VEX stays the last whole one; a database that answers with an error, as one
// that does not answer, stops the ship's judging.
func TestAVEXIsMadeOfEveryProgramOrNone(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	p, _ := e.publisher()
	two := strings.Replace(appSPDX, `{"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-app","relationshipType":"OTHER","comment":"evident-by: x"}`,
		`{"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-app","relationshipType":"OTHER","comment":"evident-by: x"},
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-zed","relationshipType":"OTHER","comment":"evident-by: x"}`, 1)
	two = strings.Replace(two, `"files":[`, `"files":[{"SPDXID":"SPDXRef-File-zed","fileName":"usr/bin/zed","checksums":[{"algorithm":"SHA256","checksumValue":"`+strings.Repeat("b", 64)+`"}]},`, 1)
	a := release.Artifacts{Images: map[string]string{"api": "sha256:" + strings.Repeat("1", 64), "web": "sha256:" + strings.Repeat("4", 64)}}
	targets, err := sbom.Targets(p.Project.Spec.Registry.Prefix, p.Project.Spec.Name, a)
	if err != nil {
		t.Fatal(err)
	}
	e.signer.atts = map[string][]byte{targets[0].Digest.String(): []byte(two), targets[1].Digest.String(): []byte(appSPDX)}
	judge := &failOn{path: "/usr/bin/zed", err: errors.New("cannot read it")}
	p.VEX = judge
	if _, err := p.ensureVEX(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if len(e.signer.vexes[targets[0].Digest.String()]) != 0 || len(e.signer.vexes[targets[1].Digest.String()]) != 1 {
		t.Errorf("a VEX of part of an artifact's programs, or none of a whole one: %v", e.signer.vexes)
	}
	judge.err = fmt.Errorf("%w (https://vuln.go.dev): dial tcp: i/o timeout", ErrDatabase)
	judge.calls = nil
	e.signer.vexes = nil
	if _, err := p.ensureVEX(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	// api's two programs, then nothing: web's is not judged.
	if len(e.signer.vexes) != 0 || len(judge.calls) != 2 {
		t.Errorf("judged on after the database failed: %v %v", judge.calls, e.signer.vexes)
	}
}

// failOn judges every program but path, which fails with err.
type failOn struct {
	path  string
	err   error
	calls []string
}

func (f *failOn) Judge(_ context.Context, b sbom.Binary, _ func(context.Context) (io.ReadCloser, error)) ([]byte, error) {
	f.calls = append(f.calls, b.Path)
	if b.Path == f.path {
		return nil, f.err
	}
	return appAnswer(false), nil
}

// govulncheck failing in the database step (here, no database at that address) is ErrDatabase.
func TestGovulncheckFailingInTheDatabaseIsErrDatabase(t *testing.T) {
	t.Parallel()
	tools, err := exec.Command("go", "env", "GOTOOLDIR").Output()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(strings.TrimSpace(string(tools)), "vet")
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	g := Govulncheck{Cache: t.TempDir(), DB: srv.URL}
	_, err = g.Judge(context.Background(), sbom.Binary{Path: "/usr/bin/vet", SHA256: hex.EncodeToString(sum[:])}, func(context.Context) (io.ReadCloser, error) { return os.Open(exe) })
	if !errors.Is(err, ErrDatabase) {
		t.Errorf("%v", err)
	}
}

// A program without a symbol table (this test's own: go test links it so) is not judged: govulncheck
// would take every vulnerable function of its modules as linked.
func TestGovulncheckJudgesNoProgramWithoutSymbols(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	_, err = Govulncheck{Cache: t.TempDir(), DB: "file:///nonexistent"}.Judge(context.Background(), sbom.Binary{Path: "/x", SHA256: hex.EncodeToString(sum[:])},
		func(context.Context) (io.ReadCloser, error) { return os.Open(exe) })
	if !errors.Is(err, ErrNoSymbols) {
		t.Errorf("%v", err)
	}
}

// A program not judged for want of symbols leaves its artifact's other programs judged: the VEX
// makes their statements, and none of it.
func TestAProgramWithoutSymbolsIsLeftOutOfItsVEX(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	p, _ := e.publisher()
	two := strings.Replace(appSPDX, `{"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-app","relationshipType":"OTHER","comment":"evident-by: x"}`,
		`{"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-app","relationshipType":"OTHER","comment":"evident-by: x"},
  {"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-zed","relationshipType":"OTHER","comment":"evident-by: x"}`, 1)
	two = strings.Replace(two, `"files":[`, `"files":[{"SPDXID":"SPDXRef-File-zed","fileName":"usr/bin/zed","checksums":[{"algorithm":"SHA256","checksumValue":"`+strings.Repeat("b", 64)+`"}]},`, 1)
	a := release.Artifacts{Images: map[string]string{"api": "sha256:" + strings.Repeat("1", 64)}}
	targets, err := sbom.Targets(p.Project.Spec.Registry.Prefix, p.Project.Spec.Name, a)
	if err != nil {
		t.Fatal(err)
	}
	e.signer.atts = map[string][]byte{targets[0].Digest.String(): []byte(two)}
	p.VEX = &failOn{path: "/usr/bin/zed", err: fmt.Errorf("%w", ErrNoSymbols)}
	if _, err := p.ensureVEX(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	docs := e.signer.vexes[targets[0].Digest.String()]
	if len(docs) != 1 || !strings.Contains(string(docs[0]), "#usr/bin/app") || strings.Contains(string(docs[0]), "#usr/bin/zed") {
		t.Errorf("%q", docs)
	}
	if !strings.Contains(e.log.String(), "/usr/bin/zed: no symbol table") {
		t.Errorf("%s", e.log)
	}
}
