package sigverify

import (
	"context"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// env is an in-process registry holding one image. Its referrers are read through the tag
// fallback: the in-process registry's referrers API reports a referrer's config media type as its
// artifact type, where the OCI spec (and zot, which the end-to-end suites run) give the manifest's.
type env struct {
	c *registry.Client
	d name.Digest
}

func newEnv(t *testing.T) *env {
	t.Helper()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	return &env{c: registry.New(authn.DefaultKeychain), d: push(t, host+"/acme/notes")}
}

func push(t *testing.T, repo string) name.Digest {
	t.Helper()
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	r, err := name.NewRepository(repo)
	if err != nil {
		t.Fatal(err)
	}
	h, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	d := r.Digest(h.String())
	if err := remote.Write(d, img); err != nil {
		t.Fatal(err)
	}
	return d
}

func verifier(t *testing.T, pems ...[]byte) *Verifier {
	t.Helper()
	m := map[string][]byte{}
	for i, p := range pems {
		m[string(rune('a'+i))+".pub"] = p
	}
	v, err := New(m)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVerify(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	trusted, other := testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	ctx := context.Background()
	if err := verifier(t, trusted.PEM).Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), "no signature") {
		t.Fatalf("unsigned: %v", err)
	}
	other.Sign(t, e.d)
	if err := verifier(t, trusted.PEM).Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), "1 signature(s), none by a trusted key") {
		t.Fatalf("signed by another key: %v", err)
	}
	// A signature by the trusted key over another digest, pushed as a referrer of this one.
	elsewhere := push(t, e.d.Context().String())
	trusted.SignAs(t, e.d, elsewhere)
	if err := verifier(t, trusted.PEM).Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("a signature of another digest: %v", err)
	}
	// Any listed key verifies (rotation lists old and new).
	if err := verifier(t, trusted.PEM, other.PEM).Verify(ctx, e.c, e.d); err != nil {
		t.Fatalf("other key listed: %v", err)
	}
	// A referrer of the bundle type that holds no bundle signs nothing, and does not keep a
	// signature beside it from verifying.
	testutil.PushReferrerAs(t, e.d, BundleType, "application/json", []byte("{}"))
	if err := verifier(t, trusted.PEM).Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("a referrer that is not a bundle: %v", err)
	}
	trusted.Sign(t, e.d)
	if err := verifier(t, trusted.PEM).Verify(ctx, e.c, e.d); err != nil {
		t.Fatalf("signed: %v", err)
	}
}

// A key on each curve verifies with the hash cosign signs with for it; an attestation the
// trusted key made over the digest is no signature.
func TestVerifyKeyTypesAndPredicate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []elliptic.Curve{elliptic.P256(), elliptic.P384(), elliptic.P521()} {
		e := newEnv(t)
		k := testutil.NewKeySignerOn(t, c)
		k.Sign(t, e.d)
		if err := verifier(t, k.PEM).Verify(ctx, e.c, e.d); err != nil {
			t.Errorf("%s: %v", c.Params().Name, err)
		}
	}
	e := newEnv(t)
	k := testutil.NewKeySigner(t)
	k.Predicate = "https://cosign.sigstore.dev/attestation/vuln/v1"
	k.Sign(t, e.d)
	if err := verifier(t, k.PEM).Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("an attestation: %v", err)
	}
}

// An attestation is read only when a trusted key made it, over this digest, of the type asked;
// a signature is none, and an attestation is no signature.
func TestAttestation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEnv(t)
	const spdx = "https://spdx.dev/Document"
	doc := json.RawMessage(`{"spdxVersion":"SPDX-2.3","packages":[{"name":"zlib","versionInfo":"1.3"}]}`)
	trusted, other := testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	v := verifier(t, trusted.PEM)
	trusted.Sign(t, e.d)
	if _, err := v.Attestation(ctx, e.c, e.d, spdx); !errors.Is(err, ErrNoAttestation) {
		t.Fatalf("a signature alone: %v", err)
	}
	other.Predicate, other.Body = spdx, doc
	other.Sign(t, e.d)
	vuln := testutil.NewKeySigner(t)
	*vuln = *trusted
	vuln.Predicate, vuln.Body = "https://cosign.sigstore.dev/attestation/vuln/v1", json.RawMessage(`{"x":1}`)
	vuln.Sign(t, e.d)
	elsewhere := push(t, e.d.Context().String())
	att := *trusted
	att.Predicate, att.Body = spdx, doc
	att.SignAs(t, e.d, elsewhere)
	if _, err := v.Attestation(ctx, e.c, e.d, spdx); !errors.Is(err, ErrNoAttestation) {
		t.Fatalf("by another key, of another type, over another digest: %v", err)
	}
	att.Sign(t, e.d)
	got, err := v.Attestation(ctx, e.c, e.d, spdx)
	if err != nil || string(got) != string(doc) {
		t.Fatalf("the trusted key's: %s %v", got, err)
	}
	if err := v.Verify(ctx, e.c, e.d); err != nil {
		t.Fatalf("the signature beside it: %v", err)
	}
	e2 := newEnv(t)
	att2 := *trusted
	att2.Predicate, att2.Body = spdx, doc
	att2.Sign(t, e2.d)
	if err := v.Verify(ctx, e2.c, e2.d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("an attestation alone signs nothing: %v", err)
	}
}

// A bundle cosign v3 wrote (`cosign sign --key … --tlog-upload=false`) verifies with its key, and
// with no other.
func TestVerifiesCosignBundles(t *testing.T) {
	t.Parallel()
	read := func(f string) []byte {
		b, err := os.ReadFile("testdata/" + f)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	h, err := v1.NewHash(strings.TrimSpace(string(read("cosign-digest"))))
	if err != nil {
		t.Fatal(err)
	}
	r := fixed{bundle: read("cosign-bundle.json")}
	d, _ := name.NewDigest("registry.example/t/img@" + h.String())
	if err := verifier(t, read("cosign.pub")).Verify(context.Background(), r, d); err != nil {
		t.Fatal(err)
	}
	if err := verifier(t, testutil.NewKeySigner(t).PEM).Verify(context.Background(), r, d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("another key: %v", err)
	}
	h.Hex = strings.Repeat("0", 64)
	d, _ = name.NewDigest("registry.example/t/img@" + h.String())
	if err := verifier(t, read("cosign.pub")).Verify(context.Background(), r, d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("another digest: %v", err)
	}
}

// fixed lists one referrer holding bundle.
type fixed struct {
	bundle []byte
	err    error
	n      int
}

func (f fixed) Referrers(_ context.Context, d name.Digest, _ types.MediaType) ([]v1.Descriptor, error) {
	if f.err != nil {
		return nil, f.err
	}
	return make([]v1.Descriptor, max(f.n, 1)), nil
}

func (f fixed) GetArtifact(context.Context, name.Reference, types.MediaType) (*registry.Artifact, v1.Hash, error) {
	if f.bundle == nil {
		return nil, v1.Hash{}, errors.New("blob unknown")
	}
	return &registry.Artifact{Type: BundleType, Data: f.bundle}, v1.Hash{}, nil
}

// A failure to read is never "unsigned": an outage must not read as a missing signature.
func TestFailureToReadIsNotUnsigned(t *testing.T) {
	t.Parallel()
	d, _ := name.NewDigest("registry.example/t/img@sha256:" + strings.Repeat("a", 64))
	v := verifier(t, testutil.NewKeySigner(t).PEM)
	for what, r := range map[string]fixed{
		"list":   {err: errors.New("503")},
		"bundle": {},
	} {
		err := v.Verify(context.Background(), r, d)
		if err == nil || errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), "cannot check signatures") {
			t.Errorf("%s: %v", what, err)
		}
		// A referrer listed and not read is one not read; a listing that failed is no answer.
		if errors.Is(err, ErrNotAllRead) != (what == "bundle") {
			t.Errorf("%s: not all read: %v", what, err)
		}
	}
	// Candidates left unread may hold the signature: past the bound, none verifying is a failure
	// to check, never "unsigned"; at the bound, every one was read.
	if err := v.Verify(context.Background(), fixed{bundle: []byte("{}"), n: maxBundles + 1}, d); err == nil || errors.Is(err, ErrUnsigned) || !errors.Is(err, ErrNotAllRead) || !strings.Contains(err.Error(), "cannot check signatures") {
		t.Errorf("past the bound: %v", err)
	}
	if err := v.Verify(context.Background(), fixed{bundle: []byte("{}"), n: maxBundles}, d); !errors.Is(err, ErrUnsigned) {
		t.Errorf("at the bound: %v", err)
	}
}

// A referrer that cannot be read does not hide a valid signature listed after it.
func TestAnUnreadReferrerDoesNotHideASignature(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	k := testutil.NewKeySigner(t)
	k.Sign(t, e.d)
	r := &unreadFirst{Registry: e.c}
	if err := verifier(t, k.PEM).Verify(context.Background(), r, e.d); err != nil {
		t.Fatal(err)
	}
	if !r.failed {
		t.Fatal("the unread referrer was not tried")
	}
}

// unreadFirst lists a referrer that cannot be read before the registry's own.
type unreadFirst struct {
	Registry
	failed bool
}

func (u *unreadFirst) Referrers(ctx context.Context, d name.Digest, t types.MediaType) ([]v1.Descriptor, error) {
	refs, err := u.Registry.Referrers(ctx, d, t)
	h, _ := v1.NewHash("sha256:" + strings.Repeat("e", 64))
	ann := map[string]string{predicateAnnotation: SignPredicate, createdAnnotation: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	return append([]v1.Descriptor{{Digest: h, ArtifactType: string(t), Annotations: ann}}, refs...), err
}

func (u *unreadFirst) GetArtifact(ctx context.Context, ref name.Reference, want types.MediaType) (*registry.Artifact, v1.Hash, error) {
	if strings.HasSuffix(ref.Identifier(), strings.Repeat("e", 64)) {
		u.failed = true
		return nil, v1.Hash{}, errors.New("blob unknown")
	}
	return u.Registry.GetArtifact(ctx, ref, want)
}

func TestNewRefusesABadKey(t *testing.T) {
	t.Parallel()
	if _, err := New(nil); err == nil {
		t.Error("no key accepted")
	}
	if _, err := New(map[string][]byte{"k.pub": []byte("not a key")}); err == nil || !strings.Contains(err.Error(), "k.pub") {
		t.Errorf("bad key: %v", err)
	}
}

// An attestation larger than a signature's read cap is no signature, and is no failure to check:
// the digest is unsigned; the attestation itself reads.
func TestALargeAttestationIsNeitherASignatureNorAFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEnv(t)
	k := testutil.NewKeySigner(t)
	k.Predicate = "https://spdx.dev/Document"
	k.Body = json.RawMessage(`{"spdxVersion":"SPDX-2.3","pad":"` + strings.Repeat("x", registry.MaxArtifactBlob) + `"}`)
	k.Sign(t, e.d)
	v := verifier(t, k.PEM)
	if err := v.Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("a large attestation alone: %v", err)
	}
	if doc, err := v.Attestation(ctx, e.c, e.d, "https://spdx.dev/Document"); err != nil || len(doc) < registry.MaxArtifactBlob {
		t.Fatalf("the attestation: %d bytes, %v", len(doc), err)
	}
}

// listed lists the referrers given, each holding the bundle the map gives its digest.
type listed struct {
	refs    []v1.Descriptor
	bundles map[v1.Hash][]byte
}

func (l listed) Referrers(context.Context, name.Digest, types.MediaType) ([]v1.Descriptor, error) {
	return l.refs, nil
}

func (l listed) GetArtifact(_ context.Context, ref name.Reference, _ types.MediaType) (*registry.Artifact, v1.Hash, error) {
	h, err := v1.NewHash(ref.Identifier())
	if err != nil {
		return nil, v1.Hash{}, err
	}
	return &registry.Artifact{Type: BundleType, Data: l.bundles[h]}, h, nil
}

func (l listed) GetArtifactMax(ctx context.Context, ref name.Reference, want types.MediaType, _ int64) (*registry.Artifact, v1.Hash, error) {
	return l.GetArtifact(ctx, ref, want)
}

// signed is a registry listing k's signature of a fresh digest (as the registry lists it,
// annotations included), alone.
func signed(t *testing.T, k *testutil.KeySigner) (listed, name.Digest) {
	t.Helper()
	e := newEnv(t)
	k.Sign(t, e.d)
	refs, err := e.c.Referrers(context.Background(), e.d, BundleType)
	if err != nil || len(refs) != 1 {
		t.Fatalf("the signature: %v %v", refs, err)
	}
	a, _, err := e.c.GetArtifact(context.Background(), e.d.Context().Digest(refs[0].Digest.String()), BundleType)
	if err != nil {
		t.Fatal(err)
	}
	return listed{refs: refs, bundles: map[v1.Hash][]byte{refs[0].Digest: a.Data}}, e.d
}

// with is l with n more referrers annotated with predicate (none when empty), made at created,
// holding no valid bundle; first puts them before l's own.
func (l listed) with(n int, predicate string, created time.Time, first bool) listed {
	out := listed{bundles: map[v1.Hash][]byte{}}
	for h, b := range l.bundles {
		out.bundles[h] = b
	}
	var more []v1.Descriptor
	for range n {
		h, _ := v1.NewHash(fmt.Sprintf("sha256:%064x", len(out.bundles)+1))
		d := v1.Descriptor{Digest: h, ArtifactType: string(BundleType)}
		if predicate != "" {
			d.Annotations = map[string]string{predicateAnnotation: predicate, createdAnnotation: created.UTC().Format(time.RFC3339)}
		}
		more = append(more, d)
		out.bundles[h] = []byte("{}")
	}
	if first {
		out.refs = append(more, l.refs...)
	} else {
		out.refs = append(append(out.refs, l.refs...), more...)
	}
	return out
}

// Of more signatures than are read, the newest are: a valid one among them verifies, one older
// than all of them is not read and the answer says so. The registry's listing (here through the
// tag fallback) carries the annotations cosign writes.
func TestTheNewestSignaturesAreRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now()
	k := testutil.NewKeySigner(t)
	k.Created = now
	v := verifier(t, k.PEM)
	l, d := signed(t, k)
	if a := l.refs[0].Annotations; a[predicateAnnotation] != SignPredicate || a[createdAnnotation] != now.UTC().Format(time.RFC3339) {
		t.Fatalf("the listing's annotations: %v", a)
	}
	if err := v.Verify(ctx, l.with(maxBundles+1, SignPredicate, now.Add(-time.Hour), true), d); err != nil {
		t.Fatalf("a valid signature, the newest of %d: %v", maxBundles+2, err)
	}
	want := fmt.Sprintf("cannot check signatures: none of the newest %d of %d read is by a trusted key", maxBundles, maxBundles+1)
	if err := v.Verify(ctx, l.with(maxBundles, SignPredicate, now.Add(time.Hour), false), d); err == nil || errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), want) {
		t.Fatalf("a valid signature older than %d others: %v", maxBundles, err)
	}
	// At the bound, the oldest is read too.
	if err := v.Verify(ctx, l.with(maxBundles-1, SignPredicate, now.Add(time.Hour), false), d); err != nil {
		t.Fatalf("a valid signature, the oldest of %d: %v", maxBundles, err)
	}
}

// An attestation of another predicate (an SBOM) is no signature: it is not read for one, nor
// counted, nor pushes a signature out of those read; a signature is no attestation.
func TestAttestationsAreNotSignatures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now()
	e := newEnv(t)
	k := testutil.NewKeySigner(t)
	sbom := testutil.NewKeySigner(t)
	sbom.Predicate, sbom.Body = "https://spdx.dev/Document", json.RawMessage(`{"spdxVersion":"SPDX-2.3"}`)
	sbom.Sign(t, e.d)
	v := verifier(t, k.PEM, sbom.PEM)
	if err := v.Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), "no signature") {
		t.Fatalf("an attestation alone: %v", err)
	}
	other := testutil.NewKeySigner(t)
	other.Sign(t, e.d)
	// A referrer of no type, which the listing gives as a candidate, holding something else.
	testutil.PushReferrerAs(t, e.d, "", "application/vnd.example.other", []byte("x"))
	if refs, _ := e.c.Referrers(ctx, e.d, BundleType); len(refs) != 3 {
		t.Fatalf("listed: %v", refs)
	}
	if err := v.Verify(ctx, e.c, e.d); !errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), ": 1 signature(s), none") {
		t.Fatalf("one untrusted signature beside an attestation: %v", err)
	}
	if _, err := v.Attestation(ctx, e.c, e.d, "https://spdx.dev/Document"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Attestation(ctx, e.c, e.d, "https://example.com/other"); !errors.Is(err, ErrNoAttestation) {
		t.Fatalf("an attestation of a predicate never made: %v", err)
	}
	k.Created = now.Add(-time.Hour)
	l, d := signed(t, k)
	if err := v.Verify(ctx, l.with(maxBundles, sbom.Predicate, now, true), d); err != nil {
		t.Fatalf("a valid signature beside %d newer attestations: %v", maxBundles, err)
	}
}

// A referrer with no predicate annotation (another tool's) is read after the annotated ones, in
// the registry's order: within the bound it verifies, past it it is not read.
func TestUnannotatedReferrersAreReadLast(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	k := testutil.NewKeySigner(t)
	k.NoAnnotations = true
	l, d := signed(t, k)
	if len(l.refs[0].Annotations) != 0 {
		t.Fatalf("the unannotated signature: %v", l.refs[0].Annotations)
	}
	v := verifier(t, k.PEM)
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := v.Verify(ctx, l.with(maxBundles-1, SignPredicate, old, false), d); err != nil {
		t.Fatalf("an unannotated signature within the bound: %v", err)
	}
	if err := v.Verify(ctx, l.with(maxBundles, SignPredicate, old, false), d); err == nil || errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), fmt.Sprintf("of %d read", maxBundles+1)) {
		t.Fatalf("an unannotated signature past the bound: %v", err)
	}
	if err := v.Verify(ctx, l.with(maxBundles+5, "", old, false), d); err != nil {
		t.Fatalf("an unannotated signature listed first of unannotated ones: %v", err)
	}
}

// A creation time past now and the clock's skew orders nothing: such referrers sort after the
// dated ones, so they cannot push a fresh signature out of those read; within the skew they order.
// The note says "newest" only when every candidate was dated.
func TestAFutureDateOrdersNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now()
	k := testutil.NewKeySigner(t)
	k.Created = now
	v := verifier(t, k.PEM)
	l, d := signed(t, k)
	if err := v.Verify(ctx, l.with(maxBundles, SignPredicate, now.Add(clockSkew+time.Minute), true), d); err != nil {
		t.Fatalf("a fresh signature beside %d dated past the skew: %v", maxBundles, err)
	}
	err := v.Verify(ctx, l.with(maxBundles, SignPredicate, now.Add(clockSkew-time.Minute), true), d)
	if err == nil || errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), fmt.Sprintf("the newest %d of %d read", maxBundles, maxBundles+1)) {
		t.Fatalf("a fresh signature beside %d dated within the skew: %v", maxBundles, err)
	}
	// Undated candidates past the window: the note does not say "newest".
	unsigned := testutil.NewKeySigner(t)
	unsigned.Created = now
	l2, d2 := signed(t, unsigned)
	err = v.Verify(ctx, l2.with(maxBundles, "", now, false), d2)
	if err == nil || errors.Is(err, ErrUnsigned) || !strings.Contains(err.Error(), fmt.Sprintf("the %d of %d read", maxBundles, maxBundles+1)) {
		t.Fatalf("undated candidates past the window: %v", err)
	}
}

// An attestation's read fails closed the same way: past the bound, none by a trusted key among
// those read is a failure to read, never "no attestation"; one within them is read.
func TestAnAttestationReadPastTheBoundFailsClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now()
	k := testutil.NewKeySigner(t)
	k.Predicate, k.Body = "https://spdx.dev/Document", json.RawMessage(`{"spdxVersion":"SPDX-2.3"}`)
	k.Created = now
	v := verifier(t, k.PEM)
	l, d := signed(t, k)
	if _, err := v.Attestation(ctx, l.with(maxBundles, k.Predicate, now.Add(-time.Minute), true), d, k.Predicate); err != nil {
		t.Fatalf("the newest of %d: %v", maxBundles+1, err)
	}
	_, err := v.Attestation(ctx, l.with(maxBundles, k.Predicate, now.Add(time.Minute), true), d, k.Predicate)
	if err == nil || errors.Is(err, ErrNoAttestation) || !errors.Is(err, ErrNotAllRead) || !strings.Contains(err.Error(), "cannot read its attestations") {
		t.Fatalf("pushed out of those read: %v", err)
	}
}
