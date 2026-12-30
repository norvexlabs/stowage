package publish

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/backup"
	"github.com/norvexlabs/stowage/internal/chown"
	"github.com/norvexlabs/stowage/internal/cloud"
	"github.com/norvexlabs/stowage/internal/front"
	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/installerbin"
	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// fakeBuilder returns a fresh random image per build and records what it built, and the files of
// a build context (the OS bundle's) by their path in it.
type fakeBuilder struct {
	built   []BuildRequest
	context map[string][]byte
}

func (f *fakeBuilder) Build(_ context.Context, _ *project.Project, r BuildRequest) (v1.Image, func(), error) {
	f.built = append(f.built, r)
	if r.Context != "" {
		f.context = map[string][]byte{}
		err := filepath.WalkDir(r.Context, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, _ := filepath.Rel(r.Context, path)
			f.context[filepath.ToSlash(rel)], err = os.ReadFile(path)
			return err
		})
		if err != nil {
			return nil, func() {}, err
		}
	}
	img, err := amd64Image(256, 1)
	return img, func() {}, err
}

func (f *fakeBuilder) names() []string {
	var out []string
	for _, r := range f.built {
		out = append(out, r.Image)
	}
	return out
}

// fakeOSMiB is what the fake disks say Kairos takes of a disk.
const fakeOSMiB = 23000

// fakeStateMiB is the state partition the fake builder sizes.
const fakeStateMiB = 10500

// fakeDisks writes a small file per format, different for each bundle, and records what it made.
type fakeDisks struct {
	dir      string // a test's temporary directory
	made     [][]string
	requests []kairos.DiskRequest
	left     []string // the files other than the compressed ones at cleanup
	fail     bool
	noOS     bool // the builder measures nothing of what Kairos takes
	noState  bool // the builder measures no state partition
	// iso is the installer ISO made of the bundle of a digest; nil writes a file as for another
	// format (not an ISO).
	iso func(digest string) []byte
}

func (f *fakeDisks) Build(_ context.Context, r kairos.DiskRequest) (kairos.Disks, func(), error) {
	if f.fail {
		return kairos.Disks{}, func() {}, errors.New("auroraboot failed")
	}
	f.made, f.requests = append(f.made, r.Formats), append(f.requests, r)
	// As auroraboot, the bundle is read from the source with the request's account.
	ref, err := name.NewDigest(r.Source)
	if err != nil {
		return kairos.Disks{}, nil, err
	}
	if _, err := remote.Head(ref, remote.WithAuth(authn.FromConfig(r.Auth))); err != nil {
		return kairos.Disks{}, nil, fmt.Errorf("read the bundle: %w", err)
	}
	dir, err := os.MkdirTemp(f.dir, "disks-")
	if err != nil {
		return kairos.Disks{}, nil, err
	}
	out := map[string]string{}
	for _, fm := range r.Formats {
		out[fm] = filepath.Join(dir, r.Base+"."+kairos.Ext[fm])
		data := []byte(fm + " of " + ref.DigestStr())
		if fm == "iso" && f.iso != nil {
			data = f.iso(ref.DigestStr())
		}
		if err := os.WriteFile(out[fm], data, 0o600); err != nil {
			return kairos.Disks{}, nil, err
		}
	}
	osMiB, stateMiB := int64(fakeOSMiB), int64(fakeStateMiB)
	if f.noOS {
		osMiB = 0
	}
	if f.noState {
		stateMiB = 0
	}
	return kairos.Disks{Files: out, OSMiB: osMiB, StateMiB: stateMiB}, func() {
		// What ship left of the disks it made, when it is done with them.
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".zst") {
				f.left = append(f.left, e.Name())
			}
		}
		os.RemoveAll(dir)
	}, nil
}

// fakeCloud registers images by fetching their disk, as the uploader does, and records them.
type fakeCloud struct {
	dir        string // a test's temporary directory
	registered map[string]string
	uploads    []cloud.Image
	disks      [][]byte // what each upload fetched
	fail       bool
}

func (f *fakeCloud) Ensure(ctx context.Context, img cloud.Image, registering func()) (string, error) {
	if id := f.registered[img.Cloud+"/"+img.Name]; id != "" {
		return id, nil
	}
	registering()
	return f.Upload(ctx, img)
}

func (f *fakeCloud) Upload(ctx context.Context, img cloud.Image) (string, error) {
	f.uploads = append(f.uploads, img)
	file, sum, err := img.Fetch(ctx, f.dir)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	os.Remove(file)
	if h := sha256.Sum256(b); hex.EncodeToString(h[:]) != sum {
		return "", fmt.Errorf("fetched %s: sha256 %s, file %x", file, sum, h)
	}
	f.disks = append(f.disks, b)
	if f.fail {
		return "", errors.New("cloud " + img.Cloud + ": tofu apply: quota exceeded")
	}
	if f.registered == nil {
		f.registered = map[string]string{}
	}
	id := img.Cloud + "-image-" + img.Name
	f.registered[img.Cloud+"/"+img.Name] = id
	return id, nil
}

type env struct {
	t       *testing.T
	vex     VEXJudge // the publisher's, when set
	disks   *fakeDisks
	root    string
	host    string
	reg     *registry.Client
	builder *fakeBuilder
	log     *bytes.Buffer
	now     time.Time
	// failBlobs makes the registry answer 403 to every blob read; failDelete refuses deleting
	// tags containing it.
	failBlobs  bool
	failDelete string
	// private are path fragments of repositories that refuse a request without an account; set,
	// the registry asks for one (Basic), and anon is the client that reads with none.
	private []string
	anon    *registry.Client
	// privateAs404 answers a refused read as an unknown repository, as some registries do.
	privateAs404 bool
	signer       *fakeSigner // set by sign()
	// scan is the audit gate's scanner, override its --audit-override.
	scan     *sbom.Scanner
	override string
	// installer is the target's installer executable (testInstallers makes the others of it); pull
	// the baked pull account.
	installer []byte
	pull      *payload.Account
	// cloud registers cloud images with cloudVars as the publisher's settings.
	cloud     *fakeCloud
	cloudVars map[string]map[string]string
	// noDisks ships without publishing disks; refuseTagDelete makes the registry refuse deleting
	// a manifest by tag (405), as a registry deleting by digest only does.
	noDisks         bool
	refuseTagDelete bool
	// refusePush answers 403 to an upload to a path containing one of them.
	refusePush []string
	// ignorePut answers a manifest PUT to a path containing it with 201 and stores nothing.
	ignorePut string
	// indexOf maps an image digest to the manifest paths of the indexes naming it: the registry
	// refuses to delete the image while one of them is in place, as zot does, and counts each
	// refusal in refusedIndexed.
	indexOf        map[string][]string
	refusedIndexed atomic.Int32
	// heads counts the manifest HEADs the registry answered, latestHeads those of a disk's
	// latest-<format>, lists the tag listings, gets the manifest GETs, writes the PUTs and
	// POSTs (a manifest, a blob upload).
	heads, latestHeads, lists, gets, writes atomic.Int32
	// deletes counts the deletions by digest the registry was asked, by digest; getsOf the
	// manifest GETs, by digest or tag.
	deletesMu sync.Mutex
	deletes   map[string]int
	getsOf    map[string]int
	// pairReleaseReads holds each read of a release manifest by tag until two were in flight at
	// once (or a second passed); maxReleaseReads is the most in flight.
	pairReleaseReads              bool
	releaseReads, maxReleaseReads atomic.Int32
}

// fakeSigner records signatures by digest reference.
type fakeSigner struct {
	// onTag, when set, is the one release (<version>-r<revision>) the signer signs.
	onTag string
	sigs  map[string]bool
	signs int
	fail  bool
	// untrusted signs with a key whose public half is not trusted: nothing verifies.
	untrusted bool
	// down makes every check fail without an answer (registry or key store outage).
	down bool
	// downOn makes checks of the digests containing it fail the same way.
	downOn string
	onSign func(d name.Digest) // runs before a signature is recorded
	// vexes are the VEXes attested, by digest reference, newest last.
	vexes map[string][][]byte
	// gates are the gate records attested, by digest reference, newest last; gateFail fails
	// attesting one.
	gates    map[string][][]byte
	gateFail bool
	// secondDocs is the newest document of each kind the second key attested, by "<kind> <ref>";
	// trail is every document of each kind attested, by any key (a trusted key no longer signing
	// included: a test appends its own), oldest first, by "<kind> <ref>".
	secondDocs map[string][]byte
	trail      map[string][][]byte
	// goBinary: each SBOM made lists one Go program, /usr/bin/app.
	goBinary bool
	// atts are the SBOMs attested, by digest reference; sboms counts those made.
	atts          map[string][]byte
	sboms, attest int
	// platforms is the platform each SBOM made was read for, by digest reference.
	platforms map[string]string
	// verifies and reads count the signature checks and the attestation reads, by digest
	// reference.
	countMu         sync.Mutex
	verifies, reads map[string]int
	// lag is how many reads of a new signature answer unsigned before it is served; lagged
	// counts them per digest.
	lag    int
	lagged map[string]int
	// attLag is lag for a new attestation; attLagged counts its reads.
	attLag    int
	attLagged map[string]int
	// downAfterSign fails each check after a signature is made.
	downAfterSign bool
	signed        map[string]bool
	// secondKey is a second signing key's signatures: nil while there is one key, else the
	// digests it signed (Sign signs with it too).
	secondKey map[string]bool
}

// late reports whether a read of d, written, is one of the first n the registry answers as
// absent (m counts them).
func (f *fakeSigner) late(m *map[string]int, d name.Digest, n int) bool {
	f.countMu.Lock()
	defer f.countMu.Unlock()
	if *m == nil {
		*m = map[string]int{}
	}
	if (*m)[d.String()] >= n {
		return false
	}
	(*m)[d.String()]++
	return true
}

// count adds one to m[d], made when nil.
func (f *fakeSigner) count(m *map[string]int, d name.Digest) {
	f.countMu.Lock()
	defer f.countMu.Unlock()
	if *m == nil {
		*m = map[string]int{}
	}
	(*m)[d.String()]++
}

func (f *fakeSigner) SBOM(_ context.Context, d name.Digest, platform string) ([]byte, error) {
	f.sboms++
	if f.platforms == nil {
		f.platforms = map[string]string{}
	}
	f.platforms[d.String()] = platform
	if f.goBinary {
		// The SBOM of an image holding one Go program, /usr/bin/app, its golang.org/x/net found in it.
		return []byte(`{"spdxVersion":"SPDX-2.3","name":"` + d.String() + `","platform":"` + platform + `",
 "packages":[{"SPDXID":"SPDXRef-Package-net","externalRefs":[{"referenceType":"purl","referenceLocator":"pkg:golang/golang.org/x/net@v0.55.0"}]}],
 "files":[{"SPDXID":"SPDXRef-File-app","fileName":"usr/bin/app","checksums":[{"algorithm":"SHA256","checksumValue":"` + strings.Repeat("a", 64) + `"}]}],
 "relationships":[{"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-app","relationshipType":"OTHER","comment":"evident-by: x"}]}`), nil
	}
	return []byte(`{"spdxVersion":"SPDX-2.3","name":"` + d.String() + `","platform":"` + platform + `"}`), nil
}

// testInstallers is an installer per platform: exe for the target, exe after a line naming the
// platform for each other one; none without exe.
func testInstallers(exe []byte) installerbin.Set {
	if exe == nil {
		return nil
	}
	s := installerbin.Set{}
	for _, p := range installerbin.Platforms {
		s[p] = installerbin.Of(exe)
		if p != installerbin.Target {
			s[p] = installerbin.Of(append([]byte("# "+p+"\n"), exe...))
		}
	}
	return s
}

// Attest attests with key 0, the fake's own, and 1, the second key.
func (f *fakeSigner) Attest(_ context.Context, d name.Digest, doc []byte, keys []int) error {
	if f.fail {
		return errors.New("key unavailable")
	}
	f.countMu.Lock()
	defer f.countMu.Unlock()
	if f.atts == nil {
		f.atts = map[string][]byte{}
	}
	for _, k := range keys {
		switch {
		case k == 0 && !f.untrusted:
			f.atts[d.String()] = reencoded(doc)
		case k == 1:
			f.secondKey["attest "+d.String()] = true
		}
	}
	f.attest++
	return nil
}

// reencoded is doc as a signer writes it in its statement: the same values, other bytes.
func reencoded(doc []byte) []byte {
	var v any
	if json.Unmarshal(doc, &v) != nil {
		return doc
	}
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return doc
	}
	return b
}

func (f *fakeSigner) Attestation(_ context.Context, d name.Digest) ([]byte, error) {
	f.count(&f.reads, d)
	if f.down || (f.downOn != "" && strings.Contains(d.String(), f.downOn)) {
		return nil, errors.New("registry unreachable")
	}
	f.countMu.Lock()
	doc, ok := f.atts[d.String()]
	f.countMu.Unlock()
	if !ok || (f.attLag > 0 && f.late(&f.attLagged, d, f.attLag)) {
		return nil, fmt.Errorf("%s: %w", d, ErrNoAttestation)
	}
	return doc, nil
}

// kindDocs is where the documents of kind k key 0 attested are kept, by digest reference,
// newest last: vexes or gates.
func (f *fakeSigner) kindDocs(k AttestationKind) *map[string][][]byte {
	if k == GateKind {
		return &f.gates
	}
	return &f.vexes
}

// AttestAs records doc as d's newest of kind k by key 0 (vexes, gates), and by the second key
// when keys names it.
func (f *fakeSigner) AttestAs(_ context.Context, d name.Digest, k AttestationKind, doc []byte, keys []int) error {
	if f.fail || (f.gateFail && k == GateKind) {
		return errors.New("key unavailable")
	}
	f.countMu.Lock()
	defer f.countMu.Unlock()
	if f.trail == nil {
		f.trail = map[string][][]byte{}
	}
	f.trail[k.Name+" "+d.String()] = append(f.trail[k.Name+" "+d.String()], doc)
	for _, key := range keys {
		switch key {
		case 0:
			m := f.kindDocs(k)
			if *m == nil {
				*m = map[string][][]byte{}
			}
			(*m)[d.String()] = append((*m)[d.String()], doc)
		case 1:
			if f.secondDocs == nil {
				f.secondDocs = map[string][]byte{}
			}
			f.secondDocs[k.Name+" "+d.String()] = doc
		}
	}
	return nil
}

// Newest is d's newest of kind k by any trusted key (trail).
func (f *fakeSigner) Newest(_ context.Context, d name.Digest, k AttestationKind) ([]byte, error) {
	if f.down || (f.downOn != "" && strings.Contains(d.String(), f.downOn)) {
		return nil, errors.New("registry unreachable")
	}
	f.countMu.Lock()
	defer f.countMu.Unlock()
	if t := f.trail[k.Name+" "+d.String()]; len(t) > 0 {
		return t[len(t)-1], nil
	}
	return nil, fmt.Errorf("%s: %w", d, ErrNoAttestation)
}

// NewestByEach is d's newest of kind k by key 0, and by the second key when there is one.
func (f *fakeSigner) NewestByEach(_ context.Context, d name.Digest, k AttestationKind) ([][]byte, error) {
	if f.down || (f.downOn != "" && strings.Contains(d.String(), f.downOn)) {
		return nil, errors.New("registry unreachable")
	}
	f.countMu.Lock()
	defer f.countMu.Unlock()
	out := [][]byte{nil}
	if v := (*f.kindDocs(k))[d.String()]; len(v) > 0 {
		out[0] = v[len(v)-1]
	}
	if f.secondKey != nil {
		out = append(out, f.secondDocs[k.Name+" "+d.String()])
	}
	return out, nil
}

// Sign signs with key 0, the fake's own, and 1, the second key.
func (f *fakeSigner) Sign(_ context.Context, d name.Digest, keys []int) error {
	if f.fail {
		return errors.New("key unavailable")
	}
	if f.onSign != nil {
		f.onSign(d)
	}
	f.countMu.Lock()
	if f.signed == nil {
		f.signed = map[string]bool{}
	}
	f.signed[d.String()] = true
	for _, k := range keys {
		switch {
		case k == 0 && !f.untrusted:
			f.sigs[d.String()] = true
		case k == 1:
			f.secondKey[d.String()] = true
		}
	}
	f.signs++
	f.countMu.Unlock()
	return nil
}

// AttestedByEach is Attestation for key 0, and with a second key its attestation too.
func (f *fakeSigner) AttestedByEach(ctx context.Context, d name.Digest) ([]byte, []int, error) {
	doc, err := f.Attestation(ctx, d)
	var lacking []int
	if errors.Is(err, ErrNoAttestation) {
		lacking = []int{0}
	} else if err != nil {
		return nil, nil, err
	}
	f.countMu.Lock()
	defer f.countMu.Unlock()
	if f.secondKey != nil && !f.secondKey["attest "+d.String()] {
		lacking = append(lacking, 1)
	}
	return doc, lacking, nil
}

// SignedByEach is Verify for key 0, and with a second key its signature too.
func (f *fakeSigner) SignedByEach(ctx context.Context, d name.Digest) ([]int, error) {
	var lacking []int
	if err := f.Verify(ctx, d); errors.Is(err, ErrUnsigned) {
		lacking = []int{0}
	} else if err != nil {
		return nil, err
	}
	f.countMu.Lock()
	defer f.countMu.Unlock()
	if f.secondKey != nil && !f.secondKey[d.String()] {
		lacking = append(lacking, 1)
	}
	return lacking, nil
}

func (f *fakeSigner) ReleaseSignedByEach(ctx context.Context, d name.Digest, _ string, _ int) ([]int, error) {
	return f.SignedByEach(ctx, d)
}

func (f *fakeSigner) VerifyRelease(ctx context.Context, d name.Digest, _ string, _ int) error {
	return f.Verify(ctx, d)
}

func (f *fakeSigner) Releases(_ context.Context, v string, revision int) error {
	if f.onTag != "" && f.onTag != fmt.Sprintf("%s-r%d", v, revision) {
		return errors.New("not this release's tag")
	}
	return nil
}

func (f *fakeSigner) Verify(_ context.Context, d name.Digest) error {
	f.count(&f.verifies, d)
	f.countMu.Lock()
	signed, trusted := f.signed[d.String()], f.sigs[d.String()]
	f.countMu.Unlock()
	if signed && f.downAfterSign {
		return errors.New("registry unreachable")
	}
	if f.lag > 0 && trusted && f.late(&f.lagged, d, f.lag) {
		return fmt.Errorf("%s: not served yet: %w", d, ErrUnsigned)
	}
	if f.down || (f.downOn != "" && strings.Contains(d.String(), f.downOn)) {
		return errors.New("registry unreachable")
	}
	if !trusted {
		return fmt.Errorf("%s: %w", d, ErrUnsigned)
	}
	return nil
}

// sign turns signing on in the project and gives the publisher a signer.
// untagDigest deletes, in the in-memory registry h, the tags of the repository of r (a DELETE of
// a manifest by digest) that hold that digest.
func untagDigest(h http.Handler, r *http.Request) {
	repo, digest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v2/"+repo+"/tags/list", nil))
	var list struct{ Tags []string }
	if json.Unmarshal(rec.Body.Bytes(), &list) != nil {
		return
	}
	for _, t := range list.Tags {
		head := httptest.NewRequest(http.MethodHead, "/v2/"+repo+"/manifests/"+t, nil)
		head.Header.Set("Accept", "*/*")
		hr := httptest.NewRecorder()
		h.ServeHTTP(hr, head)
		if hr.Header().Get("Docker-Content-Digest") == digest {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/v2/"+repo+"/manifests/"+t, nil))
		}
	}
}

func (e *env) sign() {
	e.t.Helper()
	testutil.Write(e.t, e.root, "keys/release.pub", readFile(e.t, "../../examples/full/keys/release-2026.pub"))
	testutil.Write(e.t, e.root, "stowage.yaml", strings.Replace(readFile(e.t, e.root+"/stowage.yaml"), "images:",
		"signing: [{ provider: cosign-key, keys: [env://SIGNING_KEY], public_keys: [keys/release.pub] }]\nimages:", 1))
	e.signer = &fakeSigner{sigs: map[string]bool{}}
}

func (e *env) signedRef(repo, digest string) bool {
	return e.signer.sigs[e.host+"/acme/notes/"+repo+"@"+digest]
}

// newEnv copies the minimal example, points its registry at an in-process registry and pins its
// upstream postgres image to one pushed there.
func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, installer: []byte("#!/bin/sh\necho installer\n")}
	reg := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/manifests/sha256:") {
			e.deletesMu.Lock()
			if e.deletes == nil {
				e.deletes = map[string]int{}
			}
			e.deletes[path.Base(r.URL.Path)]++
			e.deletesMu.Unlock()
		}
		if e.failDelete != "" && r.Method == http.MethodDelete && strings.Contains(r.URL.Path, e.failDelete) {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		for _, idx := range e.indexOf[path.Base(r.URL.Path)] {
			if r.Method != http.MethodDelete {
				break
			}
			rec, head := httptest.NewRecorder(), httptest.NewRequest(http.MethodHead, idx, nil)
			head.Header.Set("Accept", "*/*")
			reg.ServeHTTP(rec, head)
			if rec.Code == http.StatusOK {
				e.refusedIndexed.Add(1)
				http.Error(w, "manifest is referenced by an index", http.StatusForbidden)
				return
			}
		}
		if r.Method == http.MethodPost && slices.ContainsFunc(e.refusePush, func(f string) bool { return strings.Contains(r.URL.Path, f) }) {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		if e.ignorePut != "" && r.Method == http.MethodPut && strings.Contains(r.URL.Path, e.ignorePut) {
			w.WriteHeader(http.StatusCreated)
			return
		}
		if r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/") {
			e.heads.Add(1)
			if strings.Contains(r.URL.Path, "-disk/manifests/latest-") {
				e.latestHeads.Add(1)
			}
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/tags/list") {
			e.lists.Add(1)
		}
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			e.writes.Add(1)
		}
		if e.pairReleaseReads && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "-release/manifests/") &&
			!strings.Contains(r.URL.Path, "/manifests/sha256:") {
			n := e.releaseReads.Add(1)
			defer e.releaseReads.Add(-1)
			for m := e.maxReleaseReads.Load(); n > m && !e.maxReleaseReads.CompareAndSwap(m, n); m = e.maxReleaseReads.Load() {
			}
			for deadline := time.Now().Add(time.Second); e.maxReleaseReads.Load() < 2 && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") {
			e.gets.Add(1)
			e.deletesMu.Lock()
			if e.getsOf == nil {
				e.getsOf = map[string]int{}
			}
			e.getsOf[path.Base(r.URL.Path)]++
			e.deletesMu.Unlock()
		}
		if e.refuseTagDelete && r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/manifests/") &&
			!strings.Contains(r.URL.Path, "/manifests/sha256:") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = io.WriteString(w, `{"errors":[{"code":"UNSUPPORTED","message":"delete a manifest by digest"}]}`)
			return
		}
		if e.private != nil && r.Header.Get("Authorization") == "" &&
			(r.URL.Path == "/v2/" || slices.ContainsFunc(e.private, func(f string) bool { return strings.Contains(r.URL.Path, f) })) {
			if e.privateAs404 && r.URL.Path != "/v2/" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry"}]}`)
				return
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if e.failBlobs && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/manifests/sha256:") {
			// A registry deletes a manifest's tags with it; the in-memory one keeps each tag as an
			// entry of its own, so they are deleted here too.
			untagDigest(reg, r)
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	root := testutil.CopyExample(t, "minimal")
	testutil.SetYAML(t, root, "stowage.yaml", []string{"registry", "prefix"}, host+"/acme/notes")
	up, err := amd64Image(128, 1)
	if err != nil {
		t.Fatal(err)
	}
	upTag, _ := name.NewTag(host + "/upstream/postgres:17")
	if err := remote.Write(upTag, up); err != nil {
		t.Fatal(err)
	}
	d, _ := up.Digest()
	testutil.SetYAML(t, root, "stowage.yaml", []string{"images", "postgres"}, map[string]any{"ref": host + "/upstream/postgres@" + d.String()})
	e.root, e.host, e.reg, e.builder, e.log = root, host, registry.New(authn.NewMultiKeychain()) /* no keychain: never the host's Docker login */, &fakeBuilder{}, &bytes.Buffer{}
	e.disks = &fakeDisks{dir: t.TempDir(), iso: func(digest string) []byte {
		return testutil.ISO(t, map[string][]byte{"/config.yaml": kairos.ISOConfig(fakeStateMiB), "/boot/kernel": []byte("iso of " + digest)})
	}}
	e.now = time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
	return e
}

// publisherOf is publisher, the configs of m's images read as a ship of m reads them.
func (e *env) publisherOf(m *release.Manifest) *Publisher {
	e.t.Helper()
	p, _ := e.publisher()
	return withConfigs(e.t, p, m)
}

func withConfigs(t *testing.T, p *Publisher, m *release.Manifest) *Publisher {
	t.Helper()
	p.imageConfigs = map[string][]byte{}
	if err := p.readImageConfigs(context.Background(), m, nil); err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *env) publisher() (*Publisher, string) {
	e.t.Helper()
	p, err := project.Open(e.root, "")
	if err != nil {
		e.t.Fatal(err)
	}
	v, err := p.Version()
	if err != nil {
		e.t.Fatal(err)
	}
	pub := &Publisher{SignedReadBack: []time.Duration{0, 0}, Project: p, Registry: e.reg, Upstream: e.reg, Builder: e.builder, StowageVersion: "0.1.0", Scan: e.scan, AuditOverride: e.override,
		Installer: testInstallers(e.installer), Pull: e.pull, Disks: e.disks, WorkDir: e.t.TempDir(), Anonymous: e.anon, Now: func() time.Time { return e.now }, Log: e.log}
	if e.signer != nil {
		pub.Signer, pub.SBOM = e.signer, e.signer
	}
	if e.vex != nil {
		pub.VEX = e.vex
	}
	if e.cloud != nil {
		pub.Cloud, pub.CloudVars = e.cloud, e.cloudVars
	}
	return pub, v
}

func (e *env) ship(channel string, revision int) (*Ref, error) {
	e.t.Helper()
	e.builder.built, e.disks.made = nil, nil
	p, v := e.publisher()
	return p.Ship(context.Background(), ShipOptions{Version: v, Channel: channel, Revision: revision, Disks: !e.noDisks})
}

func (e *env) mustShip(channel string, revision int) *Ref {
	e.t.Helper()
	r, err := e.ship(channel, revision)
	if err != nil {
		e.t.Fatalf("ship %s: %v\n%s", channel, err, e.log)
	}
	return r
}

func (e *env) changeWeb() {
	e.t.Helper()
	testutil.Write(e.t, e.root, "web/index.html", readFile(e.t, e.root+"/web/index.html")+"<!-- changed -->\n")
}

func (e *env) bump(v string) {
	e.t.Helper()
	testutil.Write(e.t, e.root, "VERSION", v+"\n")
	testutil.Write(e.t, e.root, "changes/"+v+".md", "### Fixed\n- Release "+v+".\n")
}

func (e *env) digest(repo, tag string) string {
	e.t.Helper()
	t, _ := name.NewTag(e.host + "/acme/notes/" + repo + ":" + tag)
	d, err := e.reg.Head(context.Background(), t)
	if err != nil {
		e.t.Fatal(err)
	}
	if d == nil {
		return ""
	}
	return d.Digest.String()
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", what, got, want)
	}
}

func TestShipPublishesThenSkipsEverything(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.mustShip("stable", 1)
	eq(t, "built", strings.Join(e.builder.names(), ","), "api,web,front,backup,chown,os")
	for _, r := range e.builder.built[:5] {
		eq(t, "recipe of "+r.Image, string(r.Recipe), map[string]string{front.Key: string(front.Dockerfile), backup.Key: string(backup.Dockerfile), chown.Key: string(chown.Dockerfile)}[r.Image])
	}
	m := r.Manifest
	eq(t, "tag", m.Tag, "1.0.0")
	eq(t, "seq", m.ReleaseSeq, 1)
	eq(t, "channel", m.Channel, "stable")
	eq(t, "changelog", strings.Contains(m.Changelog.Project, "First release"), true)
	eq(t, "images", len(m.Artifacts.Images), 6)
	for img, d := range m.Artifacts.Images {
		ref, _ := name.NewDigest(e.host + "/acme/notes/notes-" + img + "@" + d)
		pulled, err := remote.Image(ref)
		if err != nil {
			t.Fatal(err)
		}
		cfg, _ := pulled.ConfigName()
		eq(t, "config of "+img, m.Artifacts.Configs[img], cfg.String())
		md, _ := pulled.Digest()
		eq(t, "manifest of "+img, m.Artifacts.Manifests[img], md.String())
		eq(t, "image "+img, e.digest("notes-"+img, "1.0.0"), d)
	}
	eq(t, "pointer", e.digest("notes-release", "stable"), r.Digest.String())
	eq(t, "build passed the version to the image that reads it", e.builder.built[0].Version, "1.0.0")
	eq(t, "and not to the one that does not", e.builder.built[1].Version, "")
	if strings.Contains(e.log.String(), "not published by this stowage yet") {
		t.Fatalf("a node reported skipped:\n%s", e.log)
	}

	again := e.mustShip("stable", 1)
	eq(t, "rebuilt", len(e.builder.built), 0)
	eq(t, "release digest", again.Digest, r.Digest)
	eq(t, "date kept", again.Manifest.Date.Equal(m.Date), true)
}

func TestVersionBumpRebuildsOnlyWhatReadsIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	e.now = e.now.Add(time.Hour)
	second := e.mustShip("stable", 1)
	eq(t, "built", strings.Join(e.builder.names(), ","), "api,os")
	eq(t, "web re-tagged", second.Manifest.Artifacts.Images["web"], first.Manifest.Artifacts.Images["web"])
	eq(t, "postgres re-tagged", second.Manifest.Artifacts.Images["postgres"], first.Manifest.Artifacts.Images["postgres"])
	eq(t, "api rebuilt", second.Manifest.Artifacts.Images["api"] != first.Manifest.Artifacts.Images["api"], true)
	eq(t, "seq", second.Manifest.ReleaseSeq, 2)
	eq(t, "pointer", e.digest("notes-release", "stable"), second.Digest.String())

	// Re-shipping the older version (its disks a newer set replaced: without --disks) leaves the
	// pointer on the later release.
	e.noDisks = true
	e.bump("1.0.0")
	testutil.Write(t, e.root, "changes/1.0.0.md", "### Added\n- First release: notes with attachments, one administrator created at install.\n")
	old := e.mustShip("stable", 1)
	eq(t, "older release unchanged", old.Digest, first.Digest)
	eq(t, "pointer not moved back", e.digest("notes-release", "stable"), second.Digest.String())
}

func TestImmutableChannelRefusesNewInputsUnderAnExistingTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	before := e.digest("notes-web", "1.0.0")
	e.changeWeb()
	_, err := e.ship("stable", 1)
	if err == nil || !strings.Contains(err.Error(), "--revision 2") {
		t.Fatalf("want a refusal naming --revision 2, got %v", err)
	}
	eq(t, "nothing built", len(e.builder.built), 0)
	eq(t, "web tag untouched", e.digest("notes-web", "1.0.0"), before)
	eq(t, "release untouched", e.digest("notes-release", "1.0.0"), first.Digest.String())

	r2 := e.mustShip("stable", 2)
	eq(t, "tag", r2.Manifest.Tag, "1.0.0-r2")
	eq(t, "built", strings.Join(e.builder.names(), ","), "web,os")
	eq(t, "pointer on the revision", e.digest("notes-release", "stable"), r2.Digest.String())
	eq(t, "seq", r2.Manifest.ReleaseSeq, 2)
}

// An image tag left by a publication that never completed (no release under its tag) is replaced.
func TestALeftoverImageTagWithoutAReleaseIsReplaced(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	img, _ := amd64Image(64, 1)
	stray, _ := name.NewTag(e.host + "/acme/notes/notes-web:1.0.0")
	if err := remote.Write(stray, img); err != nil {
		t.Fatal(err)
	}
	r := e.mustShip("stable", 1)
	eq(t, "web replaced", e.digest("notes-web", "1.0.0"), r.Manifest.Artifacts.Images["web"])
}

// Under a published immutable release, an image tag that moved is refused, and nothing is written:
// every image is planned first.
func TestImmutableImageTagConflictWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	img, _ := amd64Image(64, 1)
	stray, _ := name.NewTag(e.host + "/acme/notes/notes-web:1.0.0")
	if err := remote.Write(stray, img); err != nil {
		t.Fatal(err)
	}
	strayDigest := e.digest("notes-web", "1.0.0")
	_, err := e.ship("stable", 1)
	if err == nil || !strings.Contains(err.Error(), "notes-web:1.0.0 exists with other inputs") {
		t.Fatalf("got %v", err)
	}
	eq(t, "nothing built", len(e.builder.built), 0)
	eq(t, "web not restored", e.digest("notes-web", "1.0.0"), strayDigest)
	eq(t, "release untouched", e.digest("notes-release", "1.0.0"), first.Digest.String())
}

func TestMutableChannelOverwrites(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("beta", 1)
	eq(t, "tag", first.Manifest.Tag, "beta-1.0.0")
	e.changeWeb()
	second := e.mustShip("beta", 1)
	eq(t, "built", strings.Join(e.builder.names(), ","), "web,os")
	eq(t, "new content, new number", second.Manifest.ReleaseSeq, first.Manifest.ReleaseSeq+1)
	eq(t, "pointer", e.digest("notes-release", "beta"), second.Digest.String())
	eq(t, "web overwritten", e.digest("notes-web", "beta-1.0.0"), second.Manifest.Artifacts.Images["web"])
}

func TestVerifyCatchesAMovedTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	p, _ := e.publisher()
	if _, err := p.Verify(context.Background(), "stable", "", 1); err != nil {
		t.Fatalf("positive control: %v", err)
	}
	img, _ := amd64Image(64, 1)
	moved, _ := name.NewTag(e.host + "/acme/notes/notes-web:1.0.0")
	if err := remote.Write(moved, img); err != nil {
		t.Fatal(err)
	}
	_, err := p.Verify(context.Background(), "stable", "", 1)
	if err == nil || !strings.Contains(err.Error(), "notes-web:1.0.0 is sha256:") {
		t.Fatalf("got %v", err)
	}
	_, err = p.Verify(context.Background(), "stable", "1.0.0", 1)
	if err == nil {
		t.Fatal("verify by version passed on a moved tag")
	}
}

func TestPromoteRetagsWithoutBuilding(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	beta := e.mustShip("beta", 1)
	p, v := e.publisher()
	e.builder.built = nil
	st, err := p.Promote(context.Background(), v, "beta", "stable", 1)
	if err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	eq(t, "built", len(e.builder.built), 0)
	eq(t, "tag", st.Manifest.Tag, "1.0.0")
	for img, d := range beta.Manifest.Artifacts.Images {
		eq(t, "image "+img, st.Manifest.Artifacts.Images[img], d)
		eq(t, "tag "+img, e.digest("notes-"+img, "1.0.0"), d)
	}
	eq(t, "stable pointer", e.digest("notes-release", "stable"), st.Digest.String())

	// A tree that differs from the promoted release cannot be promoted: nothing would match.
	e.changeWeb()
	p, v = e.publisher()
	_, err = p.Promote(context.Background(), v, "beta", "stable", 2)
	if err == nil {
		t.Fatal("promote of a missing revision passed")
	}
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 2, NoBuild: true, Sources: []*Ref{beta}}); err == nil ||
		!strings.Contains(err.Error(), "no published image has these inputs") {
		t.Fatalf("got %v", err)
	}
}

func TestYankMovesThePointerBackAndNeverDeletes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	second := e.mustShip("stable", 1)
	p, _ := e.publisher()
	ctx := context.Background()
	if err := p.Yank(ctx, "stable", "1.1.0", 1, "data loss on upgrade"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pointer back", e.digest("notes-release", "stable"), first.Digest.String())
	eq(t, "images kept", e.digest("notes-api", "1.1.0"), second.Manifest.Artifacts.Images["api"])
	rs, err := p.Releases(ctx, "stable")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "releases", len(rs), 2)
	eq(t, "order", rs[1].Manifest.ProjectVersion, "1.1.0")
	eq(t, "yank recorded", rs[1].Manifest.Yanked != nil && rs[1].Manifest.Yanked.Reason == "data loss on upgrade", true)

	// Shipping the yanked release again does not offer it again, and says so.
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "is yanked") {
		t.Fatalf("re-ship of a yanked release: %v", err)
	}
	eq(t, "pointer stays back", e.digest("notes-release", "stable"), first.Digest.String())

	if err := p.Yank(ctx, "stable", "1.0.0", 1, "also bad"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pointer removed", e.digest("notes-release", "stable"), "")
	if _, err := p.Verify(ctx, "stable", "", 1); err == nil {
		t.Fatal("verify passed on a channel without a pointer")
	}
}

func TestPruneDeletesOnlyMutableTags(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	old := e.mustShip("beta", 1)
	e.bump("1.1.0")
	cur := e.mustShip("beta", 1)
	p, _ := e.publisher()
	ctx := context.Background()
	if _, err := p.Prune(ctx, "stable", ""); err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("got %v", err)
	}
	pruned, err := p.Prune(ctx, "beta", "")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "pruned", strings.Join(pruned, ","), "beta-1.0.0")
	eq(t, "beta image gone", e.digest("notes-api", "beta-1.0.0"), "")
	eq(t, "stable image kept (same digest)", e.digest("notes-web", "1.0.0"), old.Manifest.Artifacts.Images["web"])
	eq(t, "pointer kept", e.digest("notes-release", "beta"), cur.Digest.String())

	pruned, err = p.Prune(ctx, "beta", "1.1.0")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "pruned", strings.Join(pruned, ","), "beta-1.1.0")
	eq(t, "pointer removed", e.digest("notes-release", "beta"), "")
	eq(t, "stable untouched", e.digest("notes-release", "stable") != "", true)
}

// On a registry that deletes no tag alone, the pointer of a channel whose last release is yanked,
// and the tags of a pruned release another tag shares, are retired: they read as absent.
func TestYankAndPruneRetireWhereNoTagDeletes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.refuseTagDelete = true
	ctx := context.Background()
	r, err := registry.RetiredDigest()
	if err != nil {
		t.Fatal(err)
	}
	e.mustShip("stable", 1)
	p, _ := e.publisher()
	if err := p.Yank(ctx, "stable", "1.0.0", 1, "bad"); err != nil {
		t.Fatal(err)
	}
	// The yank rewrote the release's tag: the pointer alone holds its manifest, deleted by digest.
	eq(t, "pointer removed", e.digest("notes-release", "stable"), "")
	eq(t, "latest retired", e.digest("notes-installer", "latest"), r.String())
	// A pointer on an incomplete release, with none to fall back to, shares that release's
	// manifest: it is retired, and is no pointer.
	e.bump("1.0.1")
	e.mustShip("stable", 1)
	gone, _ := name.NewTag(e.host + "/acme/notes/notes-web:1.0.1")
	e.refuseTagDelete = false
	if err := remote.Delete(gone); err != nil {
		t.Fatal(err)
	}
	e.refuseTagDelete = true
	if err := p.retreatPointer(ctx, "stable"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pointer retired", e.digest("notes-release", "stable"), r.String())
	if ptr, err := p.pointer(ctx, "stable"); err != nil || ptr != nil {
		t.Fatalf("a retired pointer reads as %v %v", ptr, err)
	}
	if _, err := p.Verify(ctx, "stable", "", 1); err == nil || !strings.Contains(err.Error(), "no release") {
		t.Fatalf("verify on a retired pointer: %v", err)
	}
	e.bump("1.1.0")
	second := e.mustShip("stable", 1)
	eq(t, "pointer back on a release", e.digest("notes-release", "stable"), second.Digest.String())

	old := e.mustShip("beta", 1)
	e.bump("1.2.0")
	gone12 := e.mustShip("beta", 1)
	pruned, err := p.Prune(ctx, "beta", "1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "pruned", strings.Join(pruned, ","), "beta-1.2.0")
	eq(t, "pruned release retired", e.digest("notes-release", "beta-1.2.0"), r.String())
	eq(t, "retirement logged", strings.Contains(e.log.String(), "notes-release:beta-1.2.0 retired: the registry deletes no tag alone; its content stays under beta"), true)
	// Once the pointer moved off it, nothing holds the pruned manifest: it is deleted by digest.
	if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-release", gone12.Digest.String())); d != nil {
		t.Fatal("the pruned release's manifest stayed in the registry")
	}
	// A retired tag is left as it is.
	retiredTag, err := p.Registry.Tag(p.releaseRepo(), "beta-1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.untag(ctx, retiredTag); err != nil {
		t.Fatalf("untag of a retired tag: %v", err)
	}
	eq(t, "retired once", strings.Count(e.log.String(), "notes-release:beta-1.2.0 retired"), 1)
	eq(t, "still retired", e.digest("notes-release", "beta-1.2.0"), r.String())
	// The web image is the same in both releases: retired under beta-1.2.0, it stays under beta-1.1.0.
	eq(t, "shared image", gone12.Manifest.Artifacts.Images["web"], old.Manifest.Artifacts.Images["web"])
	eq(t, "web image retired", e.digest("notes-web", "beta-1.2.0"), r.String())
	eq(t, "web image kept", e.digest("notes-web", "beta-1.1.0"), old.Manifest.Artifacts.Images["web"])
	eq(t, "pointer moved back", e.digest("notes-release", "beta"), old.Digest.String())
	rs, err := p.Releases(ctx, "beta")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "releases left", len(rs), 1)
	if _, err := p.Verify(ctx, "beta", "", 1); err != nil {
		t.Fatal(err)
	}
}

// A prune of two revisions sharing an image, on a registry that deletes no tag alone: the first
// revision's tag is retired while the second holds the image, then the second's untag deletes it;
// the sweep after skips it, gone, and the prune succeeds.
func TestAPruneSweepsContentAlreadyDeleted(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.refuseTagDelete = true
	ctx := context.Background()
	first := e.mustShip("beta", 1)
	e.mustShip("beta", 2)
	e.bump("1.1.0")
	e.changeWeb()
	e.mustShip("beta", 1)
	web := first.Manifest.Artifacts.Images["web"]
	p, _ := e.publisher()
	pruned, err := p.Prune(ctx, "beta", "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "pruned", len(pruned), 2)
	eq(t, "first retired", strings.Contains(e.log.String(), "notes-web:beta-1.0.0 retired"), true)
	if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-web", web)); d != nil {
		t.Fatal("the pruned revisions' web image stayed")
	}
	eq(t, "not swept again", strings.Count(e.log.String(), "notes-web@"+web), 0)
}

func TestSigningConfiguredRefusesToShipUnsigned(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer = nil
	_, err := e.ship("stable", 1)
	if err == nil || !strings.Contains(err.Error(), "unsigned") {
		t.Fatalf("got %v", err)
	}
	eq(t, "nothing pushed", e.digest("notes-api", "1.0.0"), "")
}

// An executable whose bytes are not its recorded sha256 is refused before anything is built or
// written: on a first ship, by the check of every executable; on a ship of a release already in
// place, by the installer index made again first, which reads each one.
func TestAShipRefusesAnExecutableOtherThanItsRecordedSum(t *testing.T) {
	t.Parallel()
	for _, kept := range []bool{false, true} {
		e := newEnv(t)
		installers := testInstallers(e.installer)
		good := embeddedFiles(t, installers)
		bad := maps.Clone(good)
		// darwin/amd64's executable is other bytes than the sum the build recorded, of the size
		// it recorded: the sum alone tells them apart.
		other, err := installers["darwin/amd64"].Executable()
		if err != nil {
			t.Fatal(err)
		}
		other = slices.Clone(other)
		other[len(other)-1] ^= 1
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(other); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		bad[installerbin.File("darwin/amd64")] = &fstest.MapFile{Data: buf.Bytes()}
		var before *Ref
		if kept {
			set, err := installerbin.Read(good)
			if err != nil {
				t.Fatal(err)
			}
			p, v := e.publisher()
			p.Installer = set
			if before, err = p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1}); err != nil {
				t.Fatal(err)
			}
		}
		built, writes := len(e.builder.built), e.writes.Load()
		set, err := installerbin.Read(bad)
		if err != nil {
			t.Fatal(err)
		}
		p, v := e.publisher()
		p.Installer = set
		if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1}); err == nil ||
			!strings.Contains(err.Error(), "the darwin/amd64 installer: its executable's sha256 is") {
			t.Fatalf("kept %v: ship: %v", kept, err)
		}
		eq(t, "nothing built", len(e.builder.built), built)
		eq(t, "nothing written", e.writes.Load(), writes)
		if kept {
			eq(t, "the release kept", e.digest("notes-release", "1.0.0"), fmt.Sprint(before.Digest))
		} else {
			eq(t, "no image", e.digest("notes-api", "1.0.0"), "")
		}
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPinnedDigestAcceptsDockerForms(t *testing.T) {
	t.Parallel()
	const d = "sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e"
	for ref, repo := range map[string]string{
		"busybox:1.37@" + d:                  "index.docker.io/library/busybox",
		"busybox@" + d:                       "index.docker.io/library/busybox",
		"ghcr.io/acme/base:1@" + d:           "ghcr.io/acme/base",
		"localhost:5000/up/postgres:17@" + d: "localhost:5000/up/postgres",
	} {
		got, err := pinnedDigest(ref)
		if err != nil || got.DigestStr() != d || got.Context().Name() != repo {
			t.Errorf("%s: %v %v", ref, got, err)
		}
	}
	if _, err := pinnedDigest("busybox:1.37"); err == nil {
		t.Error("a tag alone was accepted as pinned")
	}
}

// A stowage other than the one stowage.lock pins publishes nothing: its installer and front differ.
func TestANewerPublisherDoesNotRewriteARelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	p, v := e.publisher()
	p.StowageVersion = "9.9.9"
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1}); err == nil ||
		!strings.Contains(err.Error(), "stowage.lock pins stowage 0.1.0, this is 9.9.9") || !strings.Contains(err.Error(), "stowage lock --update") {
		t.Fatalf("got %v", err)
	}
	if _, err := p.Promote(context.Background(), v, "stable", "beta", 1); err == nil || !strings.Contains(err.Error(), "this is 9.9.9: promote with stowage 0.1.0") {
		t.Fatalf("promote: %v", err)
	}
	p.StowageVersion = "0.0.9"
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1}); err == nil ||
		!strings.Contains(err.Error(), "this is an older 0.0.9: publish with stowage 0.1.0") || strings.Contains(err.Error(), "--update") {
		t.Fatalf("an older stowage: %v", err)
	}
	p.StowageVersion = "9.9.9"
	// Moving the pin changes the release's inputs: the immutable channel asks for a new revision.
	p.Project.Lock.Stowage = "9.9.9"
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1}); err == nil || !strings.Contains(err.Error(), "--revision 2") {
		t.Fatalf("moved pin: %v", err)
	}
	p.StowageVersion = "dev"
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1}); err == nil || !strings.Contains(err.Error(), "not a release build") {
		t.Fatalf("a dev build: %v", err)
	}
	p.StowageVersion = "9.9.9"
	p.Project.Lock = nil
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1}); err == nil || !strings.Contains(err.Error(), "stowage.lock is missing") {
		t.Fatalf("without a lock: %v", err)
	}
	p, _ = e.publisher()
	again, err := p.Verify(context.Background(), "stable", v, 1)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "release digest", again.Digest, first.Digest)
	eq(t, "no beta release", e.digest("notes-api", "beta-1.0.0"), "")
}

type failingBuilder struct{ fakeBuilder }

func (f *failingBuilder) Build(ctx context.Context, p *project.Project, r BuildRequest) (v1.Image, func(), error) {
	if r.Image == "web" {
		return nil, func() {}, errors.New("boom")
	}
	return f.fakeBuilder.Build(ctx, p, r)
}

// A build that fails leaves every tag where it was, even on a mutable channel that overwrites.
func TestAFailedBuildMovesNoTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("beta", 1)
	e.changeWeb()
	testutil.Write(t, e.root, "api/notes-api", readFile(t, e.root+"/api/notes-api")+"# changed\n")
	p, v := e.publisher()
	p.Builder = &failingBuilder{}
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "beta", Revision: 1}); err == nil {
		t.Fatal("ship passed with a failing build")
	}
	eq(t, "api tag", e.digest("notes-api", "beta-1.0.0"), first.Manifest.Artifacts.Images["api"])
	if _, err := p.Verify(context.Background(), "beta", "", 1); err != nil {
		t.Fatalf("the channel no longer verifies: %v", err)
	}
}

func TestYankWorksOnABrokenRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	gone, _ := name.NewTag(e.host + "/acme/notes/notes-web:1.0.0")
	if err := remote.Delete(gone); err != nil {
		t.Fatal(err)
	}
	p, _ := e.publisher()
	if err := p.Yank(context.Background(), "stable", "1.0.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pointer removed", e.digest("notes-release", "stable"), "")
}

func TestNewContentUnderAMutableTagIsNotYanked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("beta", 1)
	p, _ := e.publisher()
	if err := p.Yank(context.Background(), "beta", "1.0.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	e.changeWeb()
	r := e.mustShip("beta", 1)
	eq(t, "yank dropped", r.Manifest.Yanked == nil, true)
	eq(t, "pointer on the fix", e.digest("notes-release", "beta"), r.Digest.String())
}

func TestFallbackSkipsAnIncompleteRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	e.bump("1.1.0")
	e.mustShip("stable", 1)
	gone, _ := name.NewTag(e.host + "/acme/notes/notes-web:1.0.0")
	if err := remote.Delete(gone); err != nil {
		t.Fatal(err)
	}
	p, _ := e.publisher()
	if err := p.Yank(context.Background(), "stable", "1.1.0", 1, "bad"); err != nil {
		t.Fatal(err)
	}
	eq(t, "no fallback to the incomplete 1.0.0", e.digest("notes-release", "stable"), "")
}

func TestPruneOfAnUnknownVersionFails(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("beta", 1)
	p, _ := e.publisher()
	if _, err := p.Prune(context.Background(), "beta", "2.0.0"); err == nil || !strings.Contains(err.Error(), "no release of 2.0.0") {
		t.Fatalf("got %v", err)
	}
	if _, err := p.Prune(context.Background(), "beta", "v1.0.0"); err == nil {
		t.Fatal("prune accepted a string the scheme refuses")
	}
}

func TestReleasesSkipsAForeignTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	img, _ := amd64Image(16, 1)
	stray, _ := name.NewTag(e.host + "/acme/notes/notes-release:sha256-abc.sig")
	if err := remote.Write(stray, img); err != nil {
		t.Fatal(err)
	}
	p, _ := e.publisher()
	rs, err := p.Releases(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "releases", len(rs), 1)
	eq(t, "warned", strings.Contains(e.log.String(), "skipping"), true)
	e.bump("1.1.0")
	eq(t, "seq still counted", e.mustShip("stable", 1).Manifest.ReleaseSeq, 2)
}

// A release a later Stowage published, needing a feature this one lacks, fails the listing: its
// release_seq is never handed out again.
func TestReleasesRefuseAReleaseNeedingAFeatureTheyLack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	p, _ := e.publisher()
	ref, err := p.Registry.Tag(p.releaseRepo(), "9.0.0-stable-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Registry.PutArtifact(context.Background(), ref, registry.Artifact{Type: release.MediaType,
		Data: []byte(`{"schemaVersion": 2, "needs": ["a-later-feature"], "stowage_version": "9.1.0", "release_seq": 2}`)}); err != nil {
		t.Fatal(err)
	}
	_, err = p.Releases(context.Background(), "")
	if !errors.As(err, new(*release.NeedsError)) || !strings.Contains(err.Error(), "stowage lock --update") {
		t.Errorf("listing: %v", err)
	}
}

func TestASeqIsNeverReusedAfterAPrune(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("beta", 1)
	e.bump("1.1.0")
	r := e.mustShip("beta", 1)
	eq(t, "seq", r.Manifest.ReleaseSeq, 2)
	p, _ := e.publisher()
	if _, err := p.Prune(context.Background(), "beta", "1.1.0"); err != nil {
		t.Fatal(err)
	}
	e.bump("1.2.0")
	eq(t, "seq after prune", e.mustShip("beta", 1).Manifest.ReleaseSeq, 3)
}

// A pointer an interrupted yank left on the yanked release is replaced by the next ship, even by
// an earlier version.
func TestShipReplacesAPointerLeftOnAYankedRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	e.bump("1.1.0")
	stale := e.mustShip("stable", 1)
	p, _ := e.publisher()
	m := *stale.Manifest
	m.Yanked = &release.Yank{Reason: "bad", Date: e.now}
	if _, err := p.writeRelease(context.Background(), m.Tag, &m, releaseRecords{}); err != nil { // yank, then "crash"
		t.Fatal(err)
	}
	eq(t, "pointer still stale", e.digest("notes-release", "stable"), stale.Digest.String())
	e.bump("1.0.1")
	fix := e.mustShip("stable", 1)
	eq(t, "pointer on the fix", e.digest("notes-release", "stable"), fix.Digest.String())
}

func TestReleasesSkipsAVersionTheSchemeNoLongerReads(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	p, _ := e.publisher()
	m := *first.Manifest
	m.ProjectVersion, m.Tag = "not-a-version", "not-a-version"
	if _, err := p.writeRelease(context.Background(), m.Tag, &m, releaseRecords{}); err != nil {
		t.Fatal(err)
	}
	rs, err := p.Releases(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "releases", len(rs), 1)
}

// After a scheme change, a pointer the new scheme cannot read does not keep the channel stuck.
func TestPointerOnAVersionTheSchemeNoLongerReadsMoves(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	p, _ := e.publisher()
	m := *first.Manifest
	m.ProjectVersion, m.Tag = "legacy", "legacy"
	old, err := p.writeRelease(context.Background(), m.Tag, &m, releaseRecords{})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.movePointer(context.Background(), "stable", &Ref{Manifest: &m, Digest: old}); err != nil {
		t.Fatal(err)
	}
	e.bump("1.1.0")
	r := e.mustShip("stable", 1)
	eq(t, "pointer moved", e.digest("notes-release", "stable"), r.Digest.String())
}

// A release that could not be read fails the listing: skipping it could hand out its number again
// or fall back past it.
func TestReleasesFailsOnAReadError(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	p, _ := e.publisher()
	e.failBlobs = true
	if _, err := p.Releases(context.Background(), ""); err == nil {
		t.Fatal("a release that could not be read was skipped")
	}
}

// Promote refuses a tree that differs from the published release in anything — here the
// changelog, which no image reads — before writing anything.
func TestPromoteRefusesATreeThatChangedSinceTheRelease(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(e *env){
		"changelog": func(e *env) {
			testutil.Write(e.t, e.root, "changes/1.0.0.md", "### Added\n- Rewritten after beta.\n")
		},
		"installer executable": func(e *env) { e.installer = []byte("another stowage") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.mustShip("beta", 1)
			change(e)
			p, v := e.publisher()
			if _, err := p.Promote(context.Background(), v, "beta", "stable", 1); err == nil || !strings.Contains(err.Error(), "the release inputs differ from beta-1.0.0 as published") ||
				!strings.Contains(err.Error(), "check out its commit; the installer's executable") {
				t.Fatalf("got %v", err)
			}
			eq(t, "no stable image tag", e.digest("notes-api", "1.0.0"), "")
			p.StowageVersion = "0.2.0"
			p.Project.Lock.Stowage = "0.2.0" // as stowage lock --update leaves it
			if _, err := p.Promote(context.Background(), v, "beta", "stable", 1); err == nil || !strings.Contains(err.Error(), "published by stowage 0.1.0, this is 0.2.0") {
				t.Fatalf("another stowage: %v", err)
			}
		})
	}
}

// A published immutable release whose image disappeared (registry retention) is not republished
// with a rebuilt image.
func TestImmutableReleaseIsNeverRepublishedWithOtherImages(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	gone, _ := name.NewTag(e.host + "/acme/notes/notes-web:1.0.0")
	gc, _ := name.NewDigest(e.host + "/acme/notes/notes-web@" + first.Manifest.Artifacts.Images["web"])
	for _, ref := range []name.Reference{gone, gc} { // retention removed the tag and the digest
		if err := remote.Delete(ref); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "--revision 2") {
		t.Fatalf("got %v", err)
	}
	eq(t, "release untouched", e.digest("notes-release", "1.0.0"), first.Digest.String())
}

// A prune that fails midway still moves the pointer off a release that lost tags.
func TestAFailedPruneStillMovesThePointer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("beta", 1)
	cur := e.mustShip("beta", 2)
	e.failDelete = "notes-release/manifests/beta-1.0.0-r2"
	p, _ := e.publisher()
	// Revision 1 is pruned first (order of the listing), then revision 2 — the pointer's — fails.
	if _, err := p.Prune(context.Background(), "beta", "1.0.0"); err == nil {
		t.Fatal("prune passed a refused delete")
	}
	eq(t, "pointer off the half-pruned release", e.digest("notes-release", "beta") != cur.Digest.String(), true)
}

func TestASignedProjectSignsEveryArtifactBeforeItsTagMoves(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.onSign = func(d name.Digest) {
		repo := strings.TrimPrefix(d.Context().RepositoryStr(), "acme/notes/")
		tag := "1.0.0"
		if strings.HasPrefix(repo, "charts/") {
			tag = "0.1.0"
		}
		if repo == "notes-disk" {
			tag = "1.0.0-qcow2"
		}
		if got := e.digest(repo, tag); got == d.DigestStr() {
			t.Errorf("%s:%s already held %s when it was signed", repo, tag, d.DigestStr())
		}
	}
	r := e.mustShip("stable", 1)
	for img, d := range r.Manifest.Artifacts.Images {
		eq(t, "image "+img+" signed", e.signedRef("notes-"+img, d), true)
	}
	eq(t, "installer signed", e.signedRef("notes-installer", r.Manifest.Artifacts.Installer), true)
	images := e.installerImages(r.Manifest.Artifacts.Installer)
	eq(t, "installer images", len(images), len(installerbin.Platforms))
	for pl, d := range images {
		eq(t, "installer "+pl+" signed", e.signedRef("notes-installer", d), true)
	}
	eq(t, "chart signed", e.signedRef("charts/notes-stable", r.Manifest.Artifacts.Chart.Digest), true)
	eq(t, "manifest signed", e.signedRef("notes-release", r.Digest.String()), true)
	eq(t, "os bundle signed", e.signedRef("notes-os", r.Manifest.Artifacts.OS), true)
	eq(t, "disk signed", e.signedRef("notes-disk", r.Manifest.Artifacts.Disks["qcow2"]), true)
	eq(t, "signatures", e.signer.signs, 17) // the scanner's, the installer's images, and the channel's disk set record

	e.mustShip("stable", 1)
	eq(t, "a re-ship signs nothing", e.signer.signs, 17)
	e.signer.onSign = nil
	delete(e.signer.sigs, e.host+"/acme/notes/notes-release@"+r.Digest.String())
	eq(t, "a lost signature is made again", e.mustShip("stable", 1).Digest, r.Digest)
	eq(t, "signatures", e.signer.signs, 18)
	// An installer image's lost signature too.
	arm := e.host + "/acme/notes/notes-installer@" + images["linux/arm64"]
	delete(e.signer.sigs, arm)
	e.mustShip("stable", 1)
	eq(t, "an installer image's lost signature is made again", e.signer.sigs[arm], true)
	eq(t, "signatures", e.signer.signs, 19)
	p, _ := e.publisher()
	if _, err := p.Verify(context.Background(), "stable", "", 1); err != nil {
		t.Fatal(err)
	}

	delete(e.signer.sigs, e.host+"/acme/notes/notes-web@"+r.Manifest.Artifacts.Images["web"])
	_, err := p.Verify(context.Background(), "stable", "", 1)
	if err == nil || !strings.Contains(err.Error(), "notes-web@") || !strings.Contains(err.Error(), "no signature") {
		t.Fatalf("verify of an unsigned image: %v", err)
	}
	e.signer.sigs[e.host+"/acme/notes/notes-web@"+r.Manifest.Artifacts.Images["web"]] = true
	delete(e.signer.sigs, e.host+"/acme/notes/notes-installer@"+r.Manifest.Artifacts.Installer)
	if _, err := p.Verify(context.Background(), "stable", "", 1); err == nil || !strings.Contains(err.Error(), "notes-installer@") {
		t.Fatalf("verify of an unsigned installer: %v", err)
	}
	e.signer.sigs[e.host+"/acme/notes/notes-installer@"+r.Manifest.Artifacts.Installer] = true
	delete(e.signer.sigs, arm)
	if _, err := p.Verify(context.Background(), "stable", "", 1); err == nil || !strings.Contains(err.Error(), images["linux/arm64"]) {
		t.Fatalf("verify of an unsigned installer image: %v", err)
	}
	e.signer.sigs[arm] = true
	delete(e.signer.sigs, e.host+"/acme/notes/charts/notes-stable@"+r.Manifest.Artifacts.Chart.Digest)
	if _, err := p.Verify(context.Background(), "stable", "", 1); err == nil || !strings.Contains(err.Error(), "charts/notes-stable@") {
		t.Fatalf("verify of an unsigned chart: %v", err)
	}
	// The chart carries the trusted keys.
	keys := chartValues(t, e.chartAt("stable", "0.1.0")).PublicKeys
	eq(t, "public keys", len(keys) == 1 && keys[0] == readFile(t, e.root+"/keys/release.pub"), true)
}

// The scanner is built from its recipe, signed, and kept by a re-ship and by a promotion.
func TestTheScannerIsBuiltFromItsRecipe(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	r := e.mustShip("stable", 1)
	d := r.Manifest.Artifacts.Images[sbom.Key]
	built := func() (n int) {
		for _, b := range e.builder.built {
			if b.Image == sbom.Key {
				if string(b.Recipe) != string(sbom.Dockerfile) || b.Context != "" {
					t.Errorf("the scanner built from %q, context %q", b.Recipe, b.Context)
				}
				n++
			}
		}
		return n
	}
	eq(t, "builds", built(), 1)
	eq(t, "the scanner signed", d != "" && e.signedRef("notes-"+sbom.Key, d), true)
	e.mustShip("stable", 1)
	eq(t, "a re-ship builds nothing", built(), 0)
	e.builder.built = nil
	p, v := e.publisher()
	st, err := p.Promote(context.Background(), v, "stable", "beta", 1)
	if err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	eq(t, "the promoted scanner", st.Manifest.Artifacts.Images[sbom.Key], d)
	eq(t, "a promotion builds nothing", built(), 0)
}

// A signing project attests the SBOM of every image, each installer image and the OS bundle, once:
// a re-ship makes none, a lost one is made again; the installer index and the disks carry the one
// they hold, the chart and the release manifest none.
func TestASignedProjectAttestsEachImagesSBOM(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	r := e.mustShip("stable", 1)
	ref := func(repo, d string) string { return e.host + "/acme/notes/" + repo + "@" + d }
	want := map[string]bool{ref("notes-os", r.Manifest.Artifacts.OS): true}
	for img, d := range r.Manifest.Artifacts.Images {
		want[ref("notes-"+img, d)] = true
	}
	// Each installer image carries its own, made for its platform.
	for pl, d := range e.installerImages(r.Manifest.Artifacts.Installer) {
		want[ref("notes-installer", d)] = true
		eq(t, "the installer "+pl+"'s SBOM read for", e.signer.platforms[ref("notes-installer", d)], pl)
	}
	for d := range want {
		if doc := e.signer.atts[d]; !strings.Contains(string(doc), d) {
			t.Errorf("%s: SBOM %q", d, doc)
		}
	}
	eq(t, "the web image's SBOM read for", e.signer.platforms[ref("notes-web", r.Manifest.Artifacts.Images["web"])], sbom.Platform)
	// The index carries its target image's, which no scan makes again.
	target := ref("notes-installer", e.installerImages(r.Manifest.Artifacts.Installer)[installerbin.Target])
	if doc := e.signer.atts[ref("notes-installer", r.Manifest.Artifacts.Installer)]; string(doc) != string(e.signer.atts[target]) {
		t.Errorf("the installer index: SBOM %q, not its %s image's", doc, installerbin.Target)
	}
	// Each disk carries its bundle's SBOM, which no scan makes again.
	osDoc := e.signer.atts[ref("notes-os", r.Manifest.Artifacts.OS)]
	for f, d := range r.Manifest.Artifacts.Disks {
		if doc := e.signer.atts[ref("notes-disk", d)]; string(doc) != string(osDoc) {
			t.Errorf("disk %s: SBOM %q, not its bundle's", f, doc)
		}
	}
	eq(t, "attested", len(e.signer.atts), len(want)+1+len(r.Manifest.Artifacts.Disks))
	// The bundle preloads the stack's images, not the scanner, which an operator runs off the VM.
	eq(t, "the scanner preloaded", strings.Contains(e.log.String(), "os bundle: preload audit\n"), false)
	eq(t, "web preloaded", strings.Contains(e.log.String(), "os bundle: preload web\n"), true)
	eq(t, "SBOMs made", e.signer.sboms, len(want))
	e.mustShip("stable", 1)
	eq(t, "a re-ship makes none", e.signer.sboms, len(want))
	web := ref("notes-web", r.Manifest.Artifacts.Images["web"])
	delete(e.signer.atts, web)
	e.mustShip("stable", 1)
	eq(t, "a lost SBOM is made again", e.signer.atts[web] != nil, true)
	eq(t, "SBOMs made", e.signer.sboms, len(want)+1)
	e.signer.downOn = "notes-web@"
	delete(e.signer.atts, web)
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("a check that cannot tell: %v", err)
	}
}

// An audit scans the SBOM of every artifact that carries one but the VM's OS, which --os scans
// alone; an artifact whose SBOM is gone is reported as not audited, never left out; a project that
// does not sign has none to audit.
func TestAuditScansEachAttestedSBOM(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	r := e.mustShip("stable", 1)
	var scanned []string
	docker := func(_ context.Context, stdout io.Writer, args ...string) error {
		if a := strings.Join(args, " "); strings.Contains(a, " sbom:") {
			scanned = append(scanned, a)
		}
		_, err := io.WriteString(stdout, `{"matches":[{"vulnerability":{"id":"CVE-1","severity":"High"},"artifact":{"name":"zlib","version":"1","type":"apk"}}],"descriptor":{"db":{"status":{"built":"b"}}}}`)
		return err
	}
	p, _ := e.publisher()
	s := sbom.Scanner{Docker: docker, Image: "grype", Cache: t.TempDir()}
	rep, err := p.Audit(context.Background(), "stable", "", 1, s, false, false)
	if err != nil {
		t.Fatal(err)
	}
	// The installer's images other than the target's are subjects of their own; the index carries
	// the target's.
	osWant := 1 + len(r.Manifest.Artifacts.Disks)
	want := len(r.Manifest.Artifacts.Images) + 1 + len(installerbin.Platforms) - 1
	eq(t, "subjects", len(rep.Subjects), want)
	eq(t, "the VM's OS left out, said", rep.OSLeftOut && !rep.OS, true)
	for _, s := range rep.Subjects {
		if s.Name == "os" || strings.HasPrefix(s.Name, "disk-") {
			t.Errorf("the VM's OS audited without --os: %s", s.Name)
		}
	}
	images := e.installerImages(r.Manifest.Artifacts.Installer)
	var platforms []string
	for _, s := range rep.Subjects {
		if s.Name == "installer" {
			platforms = append(platforms, s.Platform)
			if s.Platform != "" && s.Digest != images[s.Platform] {
				t.Errorf("the installer %s subject: %s, its image is %s", s.Platform, s.Digest, images[s.Platform])
			}
		}
	}
	eq(t, "the installer's subjects", strings.Join(platforms, " "), " linux/arm64 darwin/amd64 darwin/arm64")
	eq(t, "scanned", len(scanned), want)
	eq(t, "the release", rep.Tag, r.Manifest.Tag)
	eq(t, "the database's build", rep.DBBuilt, "b")
	out := t.TempDir()
	idx, err := p.ExportSBOMs(context.Background(), "stable", "", 1, out)
	if err != nil || len(idx.Artifacts) != want+osWant {
		t.Fatalf("export: %v %+v", err, idx)
	}
	if raw, err := os.ReadFile(filepath.Join(out, "installer.spdx.json")); err != nil || !strings.Contains(string(raw), images[installerbin.Target]) {
		t.Errorf("the installer's SBOM, its %s image's: %s %v", installerbin.Target, raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(out, "installer", "darwin-arm64.spdx.json")); err != nil || !strings.Contains(string(raw), images["darwin/arm64"]) {
		t.Errorf("the installer darwin/arm64 image's SBOM: %s %v", raw, err)
	}
	if err := rep.Verdict(sbom.High, true); err == nil {
		t.Error("a high finding passed --fail-on high")
	}
	if err := rep.Verdict(sbom.Critical, true); err != nil {
		t.Errorf("--fail-on critical: %v", err)
	}
	scanned = nil
	rep, err = p.Audit(context.Background(), "stable", "", 1, s, false, true)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "--os: the OS bundle and its disks", len(rep.Subjects), osWant)
	eq(t, "--os scanned (a disk's SBOM is its bundle's: scanned once)", len(scanned), 1)
	eq(t, "--os said", rep.OS && !rep.OSLeftOut, true)
	delete(e.signer.atts, e.host+"/acme/notes/notes-os@"+r.Manifest.Artifacts.OS)
	rep, err = p.Audit(context.Background(), "stable", "", 1, s, false, true)
	if err != nil {
		t.Fatal(err)
	}
	var bundle *sbom.Subject
	for i := range rep.Subjects {
		if rep.Subjects[i].Name == "os" {
			bundle = &rep.Subjects[i]
		}
	}
	if bundle == nil || !strings.Contains(bundle.Error, "attestation by a trusted key") {
		t.Errorf("the OS bundle without its SBOM: %+v", bundle)
	}
	if err := rep.Verdict(sbom.Critical, false); err == nil || !strings.Contains(err.Error(), "not audited: os") {
		t.Errorf("verdict: %v", err)
	}
	u := newEnv(t)
	u.mustShip("stable", 1)
	up, _ := u.publisher()
	if _, err := up.Audit(context.Background(), "stable", "", 1, s, false, false); err == nil || !strings.Contains(err.Error(), "signs no release") {
		t.Errorf("an unsigned project: %v", err)
	}
}

func TestASigningFailureMovesNoTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.fail = true
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "key unavailable") {
		t.Fatalf("got %v", err)
	}
	for _, repo := range []string{"notes-api", "notes-web", "notes-postgres", "notes-release"} {
		eq(t, repo+" tag", e.digest(repo, "1.0.0"), "")
	}
	eq(t, "pointer", e.digest("notes-release", "stable"), "")
}

// Only answers a registry's read-after-write lag gives are read again: no signature or
// attestation yet, a manifest not found, a registry busy, a network failure.
func TestMayClear(t *testing.T) {
	t.Parallel()
	for err, want := range map[error]bool{
		fmt.Errorf("x: %w", ErrUnsigned):                                                                   true,
		fmt.Errorf("x: %w", ErrNoAttestation):                                                              true,
		&transport.Error{StatusCode: http.StatusNotFound}:                                                  true,
		&transport.Error{StatusCode: http.StatusTooManyRequests}:                                           true,
		&transport.Error{StatusCode: http.StatusBadGateway}:                                                true,
		&transport.Error{StatusCode: http.StatusUnauthorized}:                                              false,
		&transport.Error{StatusCode: http.StatusForbidden}:                                                 false,
		&net.OpError{Op: "dial", Err: errors.New("refused")}:                                               true,
		&url.Error{Op: "Get", URL: "https://r", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}: true,
		&url.Error{Op: "Get", URL: "https://r", Err: x509.UnknownAuthorityError{}}:                         false,
		fmt.Errorf("x: %w", context.DeadlineExceeded):                                                      false,
		fmt.Errorf("read: %w", io.ErrUnexpectedEOF):                                                        true,
		errors.New("only sha256 digests are verified"):                                                     false,
	} {
		if got := mayClear(err); got != want {
			t.Errorf("%v: %v, want %v", err, got, want)
		}
	}
}

// A signature the registry serves only after some reads (read-after-write lag) is read again: the
// ship goes on. One never served fails it naming the lag.
func TestASignatureServedLateIsReadAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.lag = 2 // the reads before each new signature is served; SignedReadBack waits twice
	if _, err := e.ship("stable", 1); err != nil {
		t.Fatal(err)
	}
	e3 := newEnv(t)
	e3.sign()
	e3.signer.attLag = 2 // an SBOM's attestation served late too
	if _, err := e3.ship("stable", 1); err != nil {
		t.Fatal(err)
	}
	e2 := newEnv(t)
	e2.sign()
	e2.signer.lag = 3 // one read more than the waits allow
	if _, err := e2.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "the registry still serves no signature by each signing key: the registry may not serve it yet (run the ship again)") {
		t.Fatalf("got %v", err)
	}
	eq(t, "pointer", e2.digest("notes-release", "stable"), "")
	// A read that fails for good (no lag gives it) is said at once; a cancelled context ends the
	// wait.
	e5 := newEnv(t)
	e5.sign()
	e5.signer.downAfterSign = true
	if _, err := e5.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "its signature could not be read back: registry unreachable") {
		t.Fatalf("down: %v", err)
	}
	// A registry busy (503) is read again until it answers; the time waited is said.
	busy := 0
	p0, _ := e5.publisher()
	p0.SignedReadBack = []time.Duration{time.Millisecond, time.Millisecond}
	if waited, err := p0.readBack(context.Background(), func() error {
		if busy++; busy < 3 {
			return &transport.Error{StatusCode: http.StatusServiceUnavailable}
		}
		return nil
	}); err != nil || waited != 2*time.Millisecond || busy != 3 {
		t.Fatalf("busy: %v %s %d", err, waited, busy)
	}
	if waited, err := p0.readBack(context.Background(), func() error { return fmt.Errorf("x: %w", ErrUnsigned) }); err == nil || after(waited) != " after 2ms" {
		t.Fatalf("never served: %v %q", err, after(waited))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p, _ := e5.publisher()
	p.SignedReadBack = []time.Duration{time.Hour} // only the cancellation ends it
	if _, err := p.readBack(ctx, func() error { return fmt.Errorf("x: %w", ErrUnsigned) }); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestTurningSigningOnNeedsANewRevision(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	e.sign()
	// The public keys are inputs of what installs, so the release changes: a new revision.
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "--revision 2") {
		t.Fatalf("got %v", err)
	}
	r := e.mustShip("stable", 2)
	eq(t, "images kept", r.Manifest.Artifacts.Images["api"], first.Manifest.Artifacts.Images["api"])
	eq(t, "kept image signed", e.signedRef("notes-api", r.Manifest.Artifacts.Images["api"]), true)
	eq(t, "manifest signed", e.signedRef("notes-release", r.Digest.String()), true)
	eq(t, "pointer", e.digest("notes-release", "stable"), r.Digest.String())
}

func TestAYankedManifestIsSignedBeforeItsTagMoves(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.mustShip("stable", 1)
	p, v := e.publisher()
	if err := p.Yank(context.Background(), "stable", v, 1, "bad"); err != nil {
		t.Fatal(err)
	}
	d := e.digest("notes-release", "1.0.0")
	eq(t, "yanked manifest signed", e.signedRef("notes-release", d), true)

	e.signer.fail = true
	before := e.digest("notes-release", "1.0.0")
	e.bump("1.1.0")
	e.signer.fail = false
	r := e.mustShip("stable", 1)
	e.signer.fail = true
	if err := p.Yank(context.Background(), "stable", "1.1.0", 1, "bad"); err == nil {
		t.Fatal("a yank that cannot be signed succeeded")
	}
	eq(t, "1.1.0 tag unchanged", e.digest("notes-release", "1.1.0"), r.Digest.String())
	eq(t, "1.0.0 untouched", e.digest("notes-release", "1.0.0"), before)
}

// A key added to signing.keys signs and attests what the next ship publishes, the artifacts it
// reuses from an earlier release included: each carries a signature and an SBOM attestation by
// each key, though one by a trusted key was there.
func TestAnAddedKeySignsWhatAShipReuses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.mustShip("stable", 1)
	pg := e.digest("notes-postgres", "1.0.0")
	e.signer.secondKey = map[string]bool{}
	for d := range e.signer.platforms {
		if strings.HasSuffix(d, "/notes-postgres@"+pg) {
			delete(e.signer.platforms, d)
		}
	}
	e.bump("1.1.0")
	e.mustShip("stable", 1)
	eq(t, "postgres reused", e.digest("notes-postgres", "1.1.0"), pg)
	for d := range e.signer.platforms {
		if strings.HasSuffix(d, "/notes-postgres@"+pg) {
			t.Errorf("a second SBOM made of %s: the added key attests the one attested", d)
		}
	}
	signed, attested := false, false
	for d := range e.signer.secondKey {
		signed = signed || !strings.HasPrefix(d, "attest ") && strings.HasSuffix(d, "/notes-postgres@"+pg)
		attested = attested || strings.HasPrefix(d, "attest ") && strings.HasSuffix(d, "/notes-postgres@"+pg)
	}
	eq(t, "the reused postgres signed by the added key", signed, true)
	eq(t, "the reused postgres attested by the added key", attested, true)
}

func TestAKeyOutsideThePublicKeysMovesNoTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.untrusted = true
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "no signature by each signing key") {
		t.Fatalf("got %v", err)
	}
	for _, repo := range []string{"notes-api", "notes-web", "notes-postgres", "notes-release"} {
		eq(t, repo+" tag", e.digest(repo, "1.0.0"), "")
	}
}

func TestAFailureToCheckSignaturesNeverMovesThePointer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.mustShip("stable", 1)
	e.bump("1.1.0")
	r := e.mustShip("stable", 1)
	// The live release cannot be checked; the earlier one could be fallen back to.
	e.signer.downOn = r.Digest.String()
	p, _ := e.publisher()
	if err := p.retreatPointer(context.Background(), "stable"); err == nil || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("retreat during an outage: %v", err)
	}
	eq(t, "pointer kept", e.digest("notes-release", "stable"), r.Digest.String())
	if _, err := p.Verify(context.Background(), "stable", "", 1); err == nil || errors.Is(err, ErrUnsigned) {
		t.Fatalf("verify during an outage: %v", err)
	}
	// Positive control: a real missing signature does move it back.
	e.signer.downOn = ""
	delete(e.signer.sigs, e.host+"/acme/notes/notes-api@"+r.Manifest.Artifacts.Images["api"])
	if err := p.retreatPointer(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pointer back on 1.0.0", e.digest("notes-release", "stable"), e.digest("notes-release", "1.0.0"))
}

func TestTheFallbackNeverMovesToAReleaseItCouldNotCheck(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	r := e.mustShip("stable", 1)
	delete(e.signer.sigs, e.host+"/acme/notes/notes-api@"+r.Manifest.Artifacts.Images["api"])
	e.signer.downOn = first.Digest.String()
	p, _ := e.publisher()
	if err := p.retreatPointer(context.Background(), "stable"); err == nil || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("got %v", err)
	}
	eq(t, "pointer kept", e.digest("notes-release", "stable"), r.Digest.String())
}

// The fallback stops at a candidate's first missing signature, wherever it is, and never takes the
// candidate; Verify still reports each one.
func TestTheFallbackStopsAtACandidatesFirstMissingSignature(t *testing.T) {
	t.Parallel()
	for _, unsigned := range []string{"manifest", "installer"} {
		t.Run(unsigned, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.sign()
			e.mustShip("stable", 1)
			e.bump("1.1.0")
			mid := e.mustShip("stable", 1)
			e.bump("1.2.0")
			e.mustShip("stable", 1)
			manifest := e.host + "/acme/notes/notes-release@" + mid.Digest.String()
			installer := e.host + "/acme/notes/notes-installer@" + mid.Manifest.Artifacts.Installer
			delete(e.signer.sigs, installer)
			missing := 1
			if unsigned == "manifest" {
				delete(e.signer.sigs, manifest)
				missing = 2
			}
			p, _ := e.publisher()
			_, err := p.Verify(context.Background(), "stable", "1.1.0", 1)
			if !incomplete(err) || strings.Count(err.Error(), ErrUnsigned.Error()) != missing {
				t.Fatalf("verify names not each of %d missing signatures: %v", missing, err)
			}
			clear(e.signer.verifies)
			if err := p.Yank(context.Background(), "stable", "1.2.0", 1, "bad"); err != nil {
				t.Fatal(err)
			}
			eq(t, "pointer on 1.0.0", e.digest("notes-release", "stable"), e.digest("notes-release", "1.0.0"))
			eq(t, "checks of the candidate's manifest", e.signer.verifies[manifest], 1)
			// 1.0.0's installer and each of its images, and the candidate's when its manifest is signed:
			// not its images, checked after it.
			checks := 0
			for d, n := range e.signer.verifies {
				if strings.Contains(d, "/notes-installer@") {
					checks += n
				}
			}
			eq(t, "checks of the installers", checks, 1+len(installerbin.Platforms)+2-missing)
		})
	}
}

func TestAnOutageWhileShippingSignsNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.down = true
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("got %v", err)
	}
	eq(t, "signatures", e.signer.signs, 0)
}

func TestAVanishedImageIsIncompleteNotAFailureToCheck(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	r := e.mustShip("stable", 1)
	api := r.Manifest.Artifacts.Images["api"]
	tag, _ := name.NewTag(e.host + "/acme/notes/notes-api:1.1.0")
	if err := remote.Delete(tag); err != nil {
		t.Fatal(err)
	}
	// cosign cannot read a digest the registry no longer has: that must not abort the fallback.
	e.signer.downOn = api
	p, _ := e.publisher()
	if err := p.retreatPointer(context.Background(), "stable"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pointer back on 1.0.0", e.digest("notes-release", "stable"), first.Digest.String())
}

func TestAManifestNamingNoReferenceIsIncomplete(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.mustShip("stable", 1)
	m := *r.Manifest
	m.Artifacts.Images = map[string]string{"Not A Key": "sha256:x"}
	p, _ := e.publisher()
	if err := p.verifyRelease(context.Background(), &Ref{Manifest: &m, Digest: r.Digest}, m.Tag); !incomplete(err) {
		t.Fatalf("got %v", err)
	}
}

// amd64Image is a random image whose config says linux/amd64, like every image ship builds.
func amd64Image(size, layers int64) (v1.Image, error) {
	img, err := random.Image(size, layers)
	if err != nil {
		return nil, err
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", "amd64"
	return mutate.ConfigFile(img, cf)
}

// --keep prunes any channel, an immutable one too, to its latest releases and the pointer's.
// On a registry that deletes no tag alone, a prune reads each repository's tags once for its
// removals: the requests grow with the releases pruned, not with their square.
func TestAPruneReadsEachRepositoryOnce(t *testing.T) {
	t.Parallel()
	cost := func(n int) (heads, lists int32) {
		e := newEnv(t)
		e.noDisks = true
		for i := range n {
			e.bump(fmt.Sprintf("1.%d.0", i))
			e.mustShip("beta", 1)
		}
		e.refuseTagDelete = true
		p, _ := e.publisher()
		h, l := e.heads.Load(), e.lists.Load()
		pruned, err := p.Prune(context.Background(), "beta", "")
		if err != nil || len(pruned) != n-1 {
			t.Fatalf("prune of %d releases: %v %v", n, pruned, err)
		}
		return e.heads.Load() - h, e.lists.Load() - l
	}
	h3, l3 := cost(3)
	h5, l5 := cost(5)
	// Two more pruned releases: each adds its own tags' requests, not a read of every tag.
	if l5 != l3 {
		t.Errorf("tag listings: %d pruning 2 releases, %d pruning 4", l3, l5)
	}
	if perRelease := (h5 - h3) / 2; perRelease > h3/2 {
		t.Errorf("manifest HEADs: %d pruning 2 releases, %d pruning 4", h3, h5)
	}
}

func TestPruneKeepsTheLatestReleases(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	e.bump("1.1.0")
	e.mustShip("stable", 1)
	e.bump("1.2.0")
	e.mustShip("stable", 1)
	p, _ := e.publisher()
	ctx := context.Background()
	for keep, want := range map[int]string{0: "keep 1 release or more", -1: "keep 1 release or more"} {
		if _, err := p.PruneKeep(ctx, "stable", keep); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("--keep %d: %v", keep, err)
		}
	}
	if _, err := p.PruneKeep(ctx, "nightly", 1); err == nil || !strings.Contains(err.Error(), "not declared") {
		t.Errorf("an undeclared channel: %v", err)
	}
	if pruned, err := p.PruneKeep(ctx, "stable", 3); err != nil || len(pruned) != 0 {
		t.Fatalf("keeping them all: %v %v", pruned, err)
	}
	pruned, err := p.PruneKeep(ctx, "stable", 2)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "pruned", strings.Join(pruned, ","), "1.0.0")
	eq(t, "its release tag gone", e.digest("notes-release", "1.0.0"), "")
	eq(t, "its image gone", e.digest("notes-api", "1.0.0"), "")
	eq(t, "the next kept", e.digest("notes-release", "1.1.0") != "", true)
	// The pointer back on 1.1.0 (1.2.0 yanked): --keep 1 keeps the latest and the pointer's.
	if err := p.Yank(ctx, "stable", "1.2.0", 1, "bad"); err != nil {
		t.Fatal(err)
	}
	if pruned, err := p.PruneKeep(ctx, "stable", 1); err != nil || len(pruned) != 0 {
		t.Fatalf("the pointer's release: %v %v", pruned, err)
	}
	eq(t, "the pointer's release kept", e.digest("notes-release", "1.1.0") != "", true)
	eq(t, "the latest kept", e.digest("notes-release", "1.2.0") != "", true)
}

// What differs is named node by node, field by field: a node new or gone, the release's own fields
// when no node differs; nothing for a release published without the annotation, or with one that
// cannot be read.
func TestInputsDiffNamesTheNodesAndFields(t *testing.T) {
	t.Parallel()
	node := func(id, kind, inputs string, fields map[string]string) graph.Node {
		return graph.Node{ID: id, Kind: kind, Inputs: inputs, Fields: fields}
	}
	was := &graph.Graph{Nodes: []graph.Node{
		node("image/web", graph.KindImage, "a", map[string]string{"file": "1"}),
		node("installer", graph.KindInstaller, "b", map[string]string{"changelog": "1", "spec": "1"}),
		node("chart", graph.KindChart, "c", nil),
		node("release", graph.KindRelease, "r", map[string]string{"changelog": "1"}),
	}}
	ann, err := nodeInputs(was)
	if err != nil {
		t.Fatal(err)
	}
	now := &graph.Graph{Nodes: []graph.Node{
		node("image/web", graph.KindImage, "a", map[string]string{"file": "1"}),
		node("installer", graph.KindInstaller, "b2", map[string]string{"changelog": "2", "spec": "1", "pull": "1"}),
		node("os-bundle", graph.KindOSBundle, "o", nil),
		node("release", graph.KindRelease, "r2", map[string]string{"changelog": "2"}),
	}}
	eq(t, "nodes", inputsDiff(ann, now), "installer: changelog, pull; os-bundle: new; chart: gone")
	same := &graph.Graph{Nodes: append(slices.Clone(was.Nodes[:3]), node("release", graph.KindRelease, "r2", map[string]string{"changelog": "2"}))}
	eq(t, "the release alone", inputsDiff(ann, same), "release: changelog")
	eq(t, "no annotation", inputsDiff("", now), "")
	eq(t, "unreadable", inputsDiff("{", now), "")
}

// An image's untracked file enters the release: a required one absent ships nothing, one there is
// logged by its SHA-256 and recorded on the release manifest's artifact, and another content of
// it is other inputs, named so.
func TestShipTakesTheUntrackedFiles(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"images", "api"}, map[string]any{"context": "api", "dockerfile": "api/Dockerfile", "inputs": []string{"api/"},
		"untracked": []map[string]any{{"path": "api/blob.bin", "required": true}}})
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "images.api.untracked: api/blob.bin is required and absent") || len(e.builder.built) != 0 {
		t.Fatalf("absent: %v (%d built)", err, len(e.builder.built))
	}
	testutil.Write(t, e.root, "api/blob.bin", "made elsewhere")
	sum := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("made elsewhere")))
	r := e.mustShip("stable", 1)
	if !strings.Contains(e.log.String(), "image api: untracked api/blob.bin "+sum) {
		t.Errorf("not logged:\n%s", e.log)
	}
	pub, _ := e.publisher()
	got, err := pub.readRelease(context.Background(), r.Manifest.Tag)
	if err != nil || got.Untracked != `{"api/api/blob.bin":"`+sum+`"}` {
		t.Fatalf("recorded %q: %v", got.Untracked, err)
	}
	// A promotion builds nothing, and carries the record of what its release was built with.
	p, v := e.publisher()
	promoted, err := p.Promote(context.Background(), v, "stable", "beta", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := p.readRelease(context.Background(), promoted.Manifest.Tag); err != nil || got.Untracked != `{"api/api/blob.bin":"`+sum+`"}` {
		t.Fatalf("promoted record %q: %v", got.Untracked, err)
	}
	testutil.Write(t, e.root, "api/blob.bin", "made again")
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "with other inputs (image/api: file, untracked;") {
		t.Fatalf("another content: %v", err)
	}
	// An executable one is recorded so.
	if err := testutil.WriteExecutable(filepath.Join(e.root, "api", "blob.bin"), []byte("made again")); err != nil {
		t.Fatal(err)
	}
	if rec, err := pub.untracked(); err != nil || rec != fmt.Sprintf(`{"api/api/blob.bin":"sha256:%x executable"}`, sha256.Sum256([]byte("made again"))) {
		t.Fatalf("executable: %q %v", rec, err)
	}
}

// On a registry that deletes no tag alone, content whose tag was retired while another tag held
// it is marked held in the registry: a run stopped before its sweep leaves the mark, and a later
// sweep deletes the content once no other tag holds it.
func TestHeldContentIsMarkedInTheRegistry(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.refuseTagDelete = true
	ctx := context.Background()
	first := e.mustShip("beta", 1)
	e.bump("1.1.0")
	second := e.mustShip("beta", 1)
	web := first.Manifest.Artifacts.Images["web"]
	eq(t, "shared image", second.Manifest.Artifacts.Images["web"], web)
	p, _ := e.publisher()
	tag := func(repo, tag string) name.Tag {
		t.Helper()
		r, err := p.Registry.Tag(e.host+"/acme/notes/"+repo, tag)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	// A prune stopped right after its untag: the mark holds what the run's memory held.
	if err := p.untag(ctx, tag("notes-web", "beta-1.0.0")); err != nil {
		t.Fatal(err)
	}
	h, _ := v1.NewHash(web)
	mark := heldTag(h)
	eq(t, "marked", e.digest("notes-web", mark), web)
	// The mark holds nothing: the other tag does, so the sweep keeps it.
	if err := p.sweepMarked(ctx, p.imageRepo("web")); err != nil {
		t.Fatal(err)
	}
	eq(t, "kept while beta-1.1.0 holds it", e.digest("notes-web", "beta-1.1.0"), web)
	// The other tag moves (retired with no mark of its own): the next sweep deletes the content.
	if err := p.retire(ctx, tag("notes-web", "beta-1.1.0")); err != nil {
		t.Fatal(err)
	}
	if err := p.sweepMarked(ctx, p.imageRepo("web")); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-web", web)); d != nil {
		t.Fatal("the content no tag holds stayed")
	}
	eq(t, "the mark went with it", e.digest("notes-web", mark), "")
	eq(t, "deletion logged", strings.Contains(e.log.String(), "notes-web@"+web+" deleted: no tag holds it any more"), true)
}

// On a registry that deletes no tag alone, an installer :latest alone held is marked before it is
// retired, and deleted by the yank's sweep after.
func TestAnInstallerOnlyLatestHeldIsDeletedOnItsRetirement(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	rel := e.mustShip("stable", 1)
	inst := rel.Manifest.Artifacts.Installer
	images := e.installerImages(inst)
	// A prune that stopped part way, before marks: the release's installer tag gone, :latest left.
	gone, _ := name.NewTag(e.host + "/acme/notes/notes-installer:1.0.0")
	if err := remote.Delete(gone); err != nil {
		t.Fatal(err)
	}
	eq(t, "latest alone holds it", e.digest("notes-installer", "latest"), inst)
	e.refuseTagDelete = true
	p, _ := e.publisher()
	// The yank removes the pointer, retires :latest, then sweeps.
	if err := p.Yank(ctx, "stable", "1.0.0", 1, "bad"); err != nil {
		t.Fatal(err)
	}
	eq(t, "latest retired", e.digest("notes-installer", "latest"), e.retired())
	if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", inst)); d != nil {
		t.Fatal("the installer only :latest held stayed in the registry")
	}
	// Its images went with it.
	for pl, d := range images {
		if have, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", d)); have != nil {
			t.Fatalf("the installer's %s image stayed in the registry", pl)
		}
	}
}

// zotIndex makes the registry refuse, as zot does, to delete an image of the installer index inst
// while inst is in place.
func (e *env) zotIndex(inst string, images map[string]string) {
	e.indexOf = map[string][]string{}
	for _, d := range images {
		e.indexOf[d] = []string{"/v2/acme/notes/notes-installer/manifests/" + inst}
	}
}

// An installer index whose removal stops after the index went, on a registry refusing to delete
// an image an index names: its images were marked held before it, so the one left over is
// removed by the next prune's sweep.
func TestAnInstallerIndexRemovalStoppedPartWayIsSweptLater(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	rel := e.mustShip("stable", 1)
	inst := rel.Manifest.Artifacts.Installer
	images := e.installerImages(inst)
	e.zotIndex(inst, images)
	gone, _ := name.NewTag(e.host + "/acme/notes/notes-installer:1.0.0")
	if err := remote.Delete(gone); err != nil {
		t.Fatal(err)
	}
	e.refuseTagDelete = true
	arm := images["linux/arm64"]
	e.failDelete = arm
	p, _ := e.publisher()
	if err := p.Yank(ctx, "stable", "1.0.0", 1, "bad"); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", inst)); d != nil {
		t.Fatal("the installer index stayed")
	}
	h, err := v1.NewHash(arm)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "the image left over is marked held", e.digest("notes-installer", heldTag(h)), arm)
	for pl, d := range images {
		if have, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", d)); (have != nil) != (d == arm) {
			t.Fatalf("the %s image: present %v", pl, have != nil)
		}
	}
	e.failDelete = ""
	p, _ = e.publisher()
	if _, err := p.PruneKeep(ctx, "stable", 1); err != nil {
		t.Fatal(err)
	}
	if have, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", arm)); have != nil {
		t.Fatal("the prune's sweep left the image over")
	}
}

// A removal stopped before the index went leaves the index and its images marked: a sweep
// removes the index first, as the registry refuses its images before; and an image marked under
// an index a tag holds again (a re-ship) stays.
func TestTheSweepRemovesAMarkedInstallerIndexBeforeItsImages(t *testing.T) {
	t.Parallel()
	for _, retagged := range []bool{false, true} {
		e := newEnv(t)
		ctx := context.Background()
		rel := e.mustShip("stable", 1)
		inst := rel.Manifest.Artifacts.Installer
		images := e.installerImages(inst)
		if !retagged {
			e.zotIndex(inst, images)
		}
		p, _ := e.publisher()
		repo, err := name.NewRepository(e.host + "/acme/notes/notes-installer")
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range append(slices.Collect(maps.Values(images)), inst) {
			h, err := v1.NewHash(d)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.markHeld(ctx, repo, h); err != nil {
				t.Fatal(err)
			}
		}
		if !retagged {
			for _, tag := range []string{"1.0.0", "latest"} {
				gone, _ := name.NewTag(e.host + "/acme/notes/notes-installer:" + tag)
				if err := remote.Delete(gone); err != nil {
					t.Fatal(err)
				}
			}
		}
		p, _ = e.publisher()
		if err := p.sweepMarked(ctx); err != nil {
			t.Fatalf("retagged %v: %v", retagged, err)
		}
		for _, d := range append(slices.Collect(maps.Values(images)), inst) {
			have, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", d))
			if (have != nil) != retagged {
				t.Fatalf("retagged %v: %s present %v", retagged, d, have != nil)
			}
		}
	}
}

// read is how many times the registry was asked for the manifest d (a digest or a tag).
func (e *env) read(d string) int {
	e.deletesMu.Lock()
	defer e.deletesMu.Unlock()
	return e.getsOf[d]
}

// deleted is how many times the registry was asked to delete d by digest.
func (e *env) deleted(d string) int {
	e.deletesMu.Lock()
	defer e.deletesMu.Unlock()
	return e.deletes[d]
}

// A sweep of a marked installer index whose images are marked too deletes each image once, with
// the index, and logs each deletion once.
func TestASweptIndexsImagesAreDeletedAndLoggedOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	rel := e.mustShip("stable", 1)
	inst := rel.Manifest.Artifacts.Installer
	images := e.installerImages(inst)
	e.zotIndex(inst, images)
	p, _ := e.publisher()
	repo, err := name.NewRepository(e.host + "/acme/notes/notes-installer")
	if err != nil {
		t.Fatal(err)
	}
	all := append(slices.Collect(maps.Values(images)), inst)
	for _, d := range all {
		h, err := v1.NewHash(d)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.markHeld(ctx, repo, h); err != nil {
			t.Fatal(err)
		}
	}
	for _, tag := range []string{"1.0.0", "latest"} {
		gone, _ := name.NewTag(e.host + "/acme/notes/notes-installer:" + tag)
		if err := remote.Delete(gone); err != nil {
			t.Fatal(err)
		}
	}
	p, _ = e.publisher()
	if err := p.sweepMarked(ctx); err != nil {
		t.Fatal(err)
	}
	for _, d := range all {
		if have, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", d)); have != nil {
			t.Fatalf("%s stayed", d)
		}
		eq(t, d+" deletions", e.deleted(d), 1)
		eq(t, d+" deletions logged", strings.Count(e.log.String(), "notes-installer@"+d+" deleted: no tag holds it any more"), 1)
	}
}

// Removing an index, in any repository, deletes each manifest it names that nothing else holds:
// one another tagged index names, or a tag names, stays.
func TestRemovingAnIndexDeletesWhatNothingElseHolds(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	repo := e.host + "/acme/notes/notes-mirrored"
	var imgs []v1.Image
	var digests []string
	for i := range 4 {
		img, err := amd64Image(64+int64(i), 1)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := img.Digest()
		imgs, digests = append(imgs, img), append(digests, d.String())
	}
	index := func(tag string, of ...int) string {
		var adds []mutate.IndexAddendum
		for _, i := range of {
			adds = append(adds, mutate.IndexAddendum{Add: imgs[i], Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: fmt.Sprint("arch", i)}}})
		}
		idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), adds...)
		ref, _ := name.NewTag(repo + ":" + tag)
		if err := remote.WriteIndex(ref, idx); err != nil {
			t.Fatal(err)
		}
		d, _ := idx.Digest()
		return d.String()
	}
	// a names 0, 1, 2 and 3; b (tagged) names 1; 2 is tagged itself; 0 and 3 are a's alone.
	a := index("a", 0, 1, 2, 3)
	b := index("b", 1)
	two, _ := name.NewTag(repo + ":two")
	if err := remote.Write(two, imgs[2]); err != nil {
		t.Fatal(err)
	}
	for _, sweep := range []bool{false, true} {
		p, _ := e.publisher()
		gets := map[string]int{}
		for _, d := range append([]string{a, b}, digests...) {
			gets[d] = e.read(d)
		}
		if sweep {
			// The same rule, from a sweep: a marked index no tag holds.
			a = index("a", 0, 1, 2, 3)
			h, _ := v1.NewHash(a)
			r, _ := name.NewRepository(repo)
			if err := p.markHeld(ctx, r, h); err != nil {
				t.Fatal(err)
			}
			gone, _ := name.NewTag(repo + ":a")
			if err := remote.Delete(gone); err != nil {
				t.Fatal(err)
			}
			if err := p.sweepMarked(ctx, repo); err != nil {
				t.Fatal(err)
			}
		} else if err := p.remove(ctx, repo, a); err != nil {
			t.Fatal(err)
		}
		// The index b is read once; an image is read only to be marked held (0 and 3, which
		// a alone names), never to tell what it names.
		for d, want := range map[string]int{b: 1, digests[0]: 1, digests[1]: 0, digests[2]: 0, digests[3]: 1} {
			if n := e.read(d) - gets[d]; n != want {
				t.Errorf("sweep %v: %s read %d times, want %d", sweep, d, n, want)
			}
		}
		for i, want := range []bool{false, true, true, false} {
			ref, _ := name.NewDigest(repo + "@" + digests[i])
			if have, _ := e.reg.Head(ctx, ref); (have != nil) != want {
				t.Fatalf("sweep %v: image %d present %v, want %v", sweep, i, have != nil, want)
			}
		}
		ref, _ := name.NewDigest(repo + "@" + a)
		if have, _ := e.reg.Head(ctx, ref); have != nil {
			t.Fatalf("sweep %v: the index stayed", sweep)
		}
	}
	for i, want := range []int{2, 0, 0, 2} {
		eq(t, fmt.Sprint("image ", i, " deletions"), e.deleted(digests[i]), want)
	}
	eq(t, "the sweep's logged", strings.Count(e.log.String(), "notes-mirrored@"+digests[0]+" deleted: no tag holds it any more"), 1)
}

// markedIndexes pushes to repo, as a stopped removal leaves them, an index per entry of of naming
// the images (made from seeds) it lists, each marked held and its tag gone; the registry refuses
// to delete an image while an index naming it is in place (zot). It returns the indexes' and the
// images' digests.
func (e *env) markedIndexes(p *Publisher, repo string, seeds int, of ...[]int) (indexes, images []string) {
	t := e.t
	t.Helper()
	ctx := context.Background()
	var imgs []v1.Image
	for i := range seeds {
		img, err := amd64Image(96+int64(i), 1)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := img.Digest()
		imgs, images = append(imgs, img), append(images, d.String())
	}
	r, err := name.NewRepository(repo)
	if err != nil {
		t.Fatal(err)
	}
	e.indexOf = map[string][]string{}
	for n, entries := range of {
		var adds []mutate.IndexAddendum
		for _, i := range entries {
			adds = append(adds, mutate.IndexAddendum{Add: imgs[i], Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: fmt.Sprint("arch", i)}}})
		}
		idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), adds...)
		tag, _ := name.NewTag(fmt.Sprint(repo, ":i", n))
		if err := remote.WriteIndex(tag, idx); err != nil {
			t.Fatal(err)
		}
		d, _ := idx.Digest()
		if err := p.markHeld(ctx, r, d); err != nil {
			t.Fatal(err)
		}
		if err := remote.Delete(tag); err != nil {
			t.Fatal(err)
		}
		indexes = append(indexes, d.String())
		for _, i := range entries {
			e.indexOf[images[i]] = append(e.indexOf[images[i]], "/v2/"+r.RepositoryStr()+"/manifests/"+d.String())
		}
	}
	return indexes, images
}

// Two marked indexes naming one image: a sweep of one keeps the image the other still names; a
// sweep of both deletes it once, after both, and the registry never refuses a deletion.
func TestAnImageTwoMarkedIndexesNameGoesAfterBoth(t *testing.T) {
	t.Parallel()
	for _, both := range []bool{false, true} {
		e := newEnv(t)
		ctx := context.Background()
		repo := e.host + "/acme/notes/notes-mirrored"
		p, _ := e.publisher()
		// I names 0 and 2, J names 1 and 2.
		idx, imgs := e.markedIndexes(p, repo, 3, []int{0, 2}, []int{1, 2})
		only := map[string]bool{heldTag(mustHash(t, idx[0])): true}
		if both {
			only = nil
		}
		p, _ = e.publisher()
		if err := p.sweepRepo(ctx, repo, only); err != nil {
			t.Fatalf("both %v: %v", both, err)
		}
		eq(t, fmt.Sprint("both ", both, ": deletions refused"), int(e.refusedIndexed.Load()), 0)
		present := func(d string) bool {
			ref, _ := name.NewDigest(repo + "@" + d)
			have, _ := e.reg.Head(ctx, ref)
			return have != nil
		}
		for d, want := range map[string]bool{idx[0]: false, imgs[0]: false, idx[1]: !both, imgs[1]: !both, imgs[2]: !both} {
			if present(d) != want {
				t.Errorf("both %v: %s present %v, want %v", both, d, !want, want)
			}
		}
		if both {
			eq(t, "the shared image's deletions", e.deleted(imgs[2]), 1)
			log := e.log.String()
			at := func(d string) int { return strings.Index(log, "notes-mirrored@"+d+" deleted") }
			if at(imgs[2]) < at(idx[0]) || at(imgs[2]) < at(idx[1]) || at(idx[0]) < 0 || at(idx[1]) < 0 {
				t.Errorf("the shared image went before an index naming it:\n%s", log)
			}
		}
	}
}

// A candidate index gone before its round (another run deleted it) is skipped: neither judged from
// what was read of it before nor reported deleted.
func TestACandidateIndexAlreadyGoneIsSkipped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	repo := e.host + "/acme/notes/notes-mirrored"
	img, err := amd64Image(200, 1)
	if err != nil {
		t.Fatal(err)
	}
	inner := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
		mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}})
	outer := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), mutate.IndexAddendum{Add: inner})
	tag, _ := name.NewTag(repo + ":a")
	if err := remote.WriteIndex(tag, outer); err != nil {
		t.Fatal(err)
	}
	in, _ := inner.Digest()
	out, _ := outer.Digest()
	p, _ := e.publisher()
	r, _ := name.NewRepository(repo)
	// The inner index is marked held and read, then deleted behind the pass's back.
	if err := p.markHeld(ctx, r, in); err != nil {
		t.Fatal(err)
	}
	tags, err := p.readTags(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.manifestsOf(ctx, r, in); err != nil {
		t.Fatal(err)
	}
	if err := remote.Delete(r.Digest(in.String())); err != nil {
		t.Fatal(err)
	}
	deletes := e.deleted(in.String())
	deleted, err := p.removeAll(ctx, &removal{name: repo, repo: r, tags: tags}, []v1.Hash{out})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "deleted", fmt.Sprint(deleted), fmt.Sprint([]v1.Hash{out}))
	eq(t, "deletions of the index gone", e.deleted(in.String())-deletes, 0)
}

// A removal of images alone judges no holder: no tagged index is read.
func TestRemovingAnImageReadsNoIndex(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	repo := e.host + "/acme/notes/notes-mirrored"
	var imgs []v1.Image
	for i := range 2 {
		img, err := amd64Image(210+int64(i), 1)
		if err != nil {
			t.Fatal(err)
		}
		imgs = append(imgs, img)
	}
	idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
		mutate.IndexAddendum{Add: imgs[0], Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}})
	tag, _ := name.NewTag(repo + ":b")
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}
	r, _ := name.NewRepository(repo)
	d, _ := imgs[1].Digest()
	if err := remote.Write(r.Digest(d.String()), imgs[1]); err != nil {
		t.Fatal(err)
	}
	p, _ := e.publisher()
	tags, err := p.readTags(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := idx.Digest()
	gets := e.read(b.String())
	deleted, err := p.removeAll(ctx, &removal{name: repo, repo: r, tags: tags}, []v1.Hash{d})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "deleted", fmt.Sprint(deleted), fmt.Sprint([]v1.Hash{d}))
	eq(t, "reads of the tagged index", e.read(b.String())-gets, 0)
}

// A sweep's manifest reads grow with the marks it judges, never with their square: the
// repository's tags are read once for the pass, not once per index removed.
func TestASweepOfManyIndexesReadsTagsOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	repo := e.host + "/acme/notes/notes-mirrored"
	p, _ := e.publisher()
	const n = 16
	var of [][]int
	for i := range n {
		of = append(of, []int{i})
	}
	e.markedIndexes(p, repo, n, of...)
	p, _ = e.publisher()
	before := e.heads.Load()
	if err := p.sweepRepo(ctx, repo, nil); err != nil {
		t.Fatal(err)
	}
	if heads := int(e.heads.Load() - before); heads > 6*n {
		t.Fatalf("%d manifest HEADs to sweep %d indexes", heads, n)
	}
}

// mustHash is the digest d parsed.
func mustHash(t *testing.T, d string) v1.Hash {
	t.Helper()
	h, err := v1.NewHash(d)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// A mutable release shipped again without an image key or a disk format its earlier build had
// leaves no tag of them: the replaced build's tags go, the rest stay.
func TestAReplacedReleaseLeavesNoTagItDropped(t *testing.T) {
	t.Parallel()
	for _, refuse := range []bool{false, true} {
		e := newEnv(t)
		e.refuseTagDelete = refuse
		formats := func(f ...string) {
			testutil.SetYAML(t, e.root, "stowage.yaml", []string{"shapes", "kairos", "disk_formats"}, f)
		}
		var spec struct {
			Images map[string]any `yaml:"images"`
		}
		if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join(e.root, "stowage.yaml"))), &spec); err != nil {
			t.Fatal(err)
		}
		spec.Images["extra"] = spec.Images["web"]
		testutil.SetYAML(t, e.root, "stowage.yaml", []string{"images"}, spec.Images)
		formats("qcow2", "raw")
		first := e.mustShip("beta", 1)
		if first.Manifest.Artifacts.Images["extra"] == "" || first.Manifest.Artifacts.Disks["raw"] == "" {
			t.Fatalf("the first build: %+v", first.Manifest.Artifacts)
		}
		delete(spec.Images, "extra")
		testutil.SetYAML(t, e.root, "stowage.yaml", []string{"images"}, spec.Images)
		formats("qcow2")
		second := e.mustShip("beta", 1)
		for _, c := range []struct{ repo, tag string }{{"notes-extra", "beta-1.0.0"}, {"notes-disk", "beta-1.0.0-raw"}} {
			if d := e.digest(c.repo, c.tag); d != "" && !strings.HasSuffix(e.retired(), d) {
				t.Errorf("refuse %v: %s:%s is still %s", refuse, c.repo, c.tag, d)
			}
		}
		eq(t, "web kept", e.digest("notes-web", "beta-1.0.0"), second.Manifest.Artifacts.Images["web"])
		eq(t, "qcow2 kept", e.digest("notes-disk", "beta-1.0.0-qcow2"), second.Manifest.Artifacts.Disks["qcow2"])
		p, _ := e.publisher()
		if _, err := p.Verify(context.Background(), "beta", "", 1); err != nil {
			t.Fatal(err)
		}
	}
}

// A replacing ship stopped before its manifest is written has dropped the tags already, the
// content kept under its held mark; the re-run marks it again from the old manifest, writes the
// new one, and its sweep deletes the content no tag holds.
func TestAReplacingShipStoppedBeforeItsManifest(t *testing.T) {
	t.Parallel()
	for _, refuse := range []bool{false, true} {
		e := newEnv(t)
		e.refuseTagDelete = refuse
		ctx := context.Background()
		var spec struct {
			Images map[string]any `yaml:"images"`
		}
		if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join(e.root, "stowage.yaml"))), &spec); err != nil {
			t.Fatal(err)
		}
		spec.Images["extra"] = spec.Images["web"]
		testutil.SetYAML(t, e.root, "stowage.yaml", []string{"images"}, spec.Images)
		e.noDisks = true
		first := e.mustShip("beta", 1)
		extra := first.Manifest.Artifacts.Images["extra"]
		delete(spec.Images, "extra")
		testutil.SetYAML(t, e.root, "stowage.yaml", []string{"images"}, spec.Images)
		e.ignorePut = "/notes-release/manifests/beta-1.0.0"
		if _, err := e.ship("beta", 1); err == nil {
			t.Fatalf("refuse %v: a ship whose manifest the registry dropped succeeded", refuse)
		}
		e.ignorePut = ""
		if d := e.digest("notes-extra", "beta-1.0.0"); d != "" && d != e.retired() {
			t.Fatalf("refuse %v: the dropped tag is still %s", refuse, d)
		}
		if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-extra", extra)); d == nil {
			t.Fatalf("refuse %v: the content went before the new manifest was out", refuse)
		}
		e.mustShip("beta", 1)
		if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-extra", extra)); d != nil {
			t.Fatalf("refuse %v: the dropped content stayed after the re-run", refuse)
		}
	}
}

// retired is the retired artifact's digest.
func (e *env) retired() string {
	e.t.Helper()
	r, err := registry.RetiredDigest()
	if err != nil {
		e.t.Fatal(err)
	}
	return r.String()
}

// A ship or a yank sweeps only the marks its own run made: a stopped run's mark, whose content a
// run under way may be working on, is a prune's to sweep. The installer a stopped prune retired,
// held by :latest alone, stays through the ship that moves :latest off it, and goes with the
// next prune.
func TestOnlyAPruneSweepsWhatAStoppedRunMarked(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.refuseTagDelete = true
	ctx := context.Background()
	first := e.mustShip("stable", 1)
	inst := first.Manifest.Artifacts.Installer
	p, _ := e.publisher()
	tag, err := p.Registry.Tag(p.installerRepo(), "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.untag(ctx, tag); err != nil {
		t.Fatal(err)
	}
	eq(t, "latest holds it", e.digest("notes-installer", "latest"), inst)
	e.bump("1.1.0")
	e.changeWeb()
	second := e.mustShip("stable", 1)
	if second.Manifest.Artifacts.Installer == inst {
		t.Fatal("the same installer")
	}
	if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", inst)); d == nil {
		t.Fatal("a ship swept a mark another run made")
	}
	p, _ = e.publisher()
	if _, err := p.PruneKeep(ctx, "stable", 1); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-installer", inst)); d != nil {
		t.Fatal("the installer no tag holds stayed through a prune")
	}
}

// A sweep reads each tag of a repository once, whatever the number of marks it judges.
func TestASweepReadsEachTagOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.refuseTagDelete = true
	ctx := context.Background()
	var webs []string
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0"} {
		e.bump(v)
		e.changeWeb()
		webs = append(webs, e.mustShip("beta", 1).Manifest.Artifacts.Images["web"])
	}
	p, _ := e.publisher()
	repo, err := p.Registry.Repo(p.imageRepo("web"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range webs {
		h, _ := v1.NewHash(w)
		if err := p.markHeld(ctx, repo, h); err != nil {
			t.Fatal(err)
		}
	}
	tags, err := p.Registry.Tags(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	before, gets := e.heads.Load(), e.gets.Load()
	if err := p.sweepMarked(ctx, p.imageRepo("web")); err != nil {
		t.Fatal(err)
	}
	// Each tag names an image, which the sweep never reads.
	if n := e.gets.Load() - gets; n != 0 {
		t.Fatalf("%d manifest reads of images", n)
	}
	// The release and installer repositories hold no mark: listed, never read.
	if n := int(e.heads.Load() - before); n > len(tags) {
		t.Fatalf("%d manifest reads for %d tags", n, len(tags))
	}
	for _, w := range webs {
		if d, _ := e.reg.Head(ctx, mustDigest(t, e, "notes-web", w)); d == nil {
			t.Fatalf("%s, which its release tag holds, was deleted", w)
		}
	}
}

// Under a `command` scheme, as under every other, ship moves a channel only to a release the
// scheme orders after the channel's: an earlier version ships and the channel stays; a later one
// moves it. A plain upgrade, which follows the channel, relies on it.
func TestShipOrdersTheChannelByACommandScheme(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	script := `#!/bin/sh
in=$(cat)
case $in in *scheme.validate*) echo '{"valid": true}'; exit 0 ;; esac
a=$(printf '%s' "$in" | sed 's/.*"a":"\([^"]*\)".*/\1/')
b=$(printf '%s' "$in" | sed 's/.*"b":"\([^"]*\)".*/\1/')
if [ "$a" = "$b" ]; then r=0; elif [ "$(printf '%s\n%s\n' "$a" "$b" | sort -V | head -n1)" = "$a" ]; then r=-1; else r=1; fi
echo "{\"result\": $r}"
`
	if err := testutil.WriteExecutable(filepath.Join(e.root, "scheme.sh"), []byte(script)); err != nil {
		t.Fatal(err)
	}
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"version", "scheme"}, map[string]any{"provider": "command", "cmd": []string{"./scheme.sh"}})
	e.bump("1.10.0")
	later := e.mustShip("stable", 1)
	eq(t, "pointer on 1.10.0", e.digest("notes-release", "stable"), later.Digest.String())
	e.bump("1.9.0") // after 1.10.0 as a string, before it by the scheme
	e.mustShip("stable", 1)
	eq(t, "pointer stays on 1.10.0", e.digest("notes-release", "stable"), later.Digest.String())
	e.bump("1.11.0")
	next := e.mustShip("stable", 1)
	eq(t, "pointer moved to 1.11.0", e.digest("notes-release", "stable"), next.Digest.String())
}
