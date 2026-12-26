// Package sigstoretest is a Sigstore for tests: a certificate authority that writes a GitHub
// workflow's claims in its certificates, a certificate log, a timestamp authority, a transparency
// log of the second version and the TUF repository that names them, served by one local server.
package sigstoretest

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cyberphone/json-canonicalization/go/src/webpki.org/jsoncanonicalizer"
	"github.com/digitorus/timestamp"
	ct "github.com/google/certificate-transparency-go"
	cttls "github.com/google/certificate-transparency-go/tls"
	ctx509util "github.com/google/certificate-transparency-go/x509util"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	rekortiles "github.com/sigstore/rekor-tiles/v2/pkg/generated/protobuf"
	rekornote "github.com/sigstore/rekor-tiles/v2/pkg/note"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/theupdateframework/go-tuf/v2/metadata"
	formatslog "github.com/transparency-dev/formats/log"
	"github.com/transparency-dev/merkle/rfc6962"
	"golang.org/x/mod/sumdb/note"
	"google.golang.org/protobuf/encoding/protojson"
)

// Claims are the run a certificate is for; New's Run gives a trusted one a test changes.
type Claims struct {
	Issuer       string `json:"iss"`
	Subject      string `json:"sub"`
	Repository   string `json:"repository"`
	RepositoryID string `json:"repository_id"`
	OwnerID      string `json:"repository_owner_id"`
	Workflow     string `json:"job_workflow_ref"`
	Ref          string `json:"ref"`
	Event        string `json:"event_name"`
	Runner       string `json:"runner_environment"`
	Expires      int64  `json:"exp"`
}

// Run is a run of acme/hello's release.yml pushed on tag.
func Run(tag string) Claims {
	return Claims{
		Issuer: "https://token.actions.githubusercontent.com", Subject: "repo:acme/hello:ref:refs/tags/" + tag,
		Repository: "acme/hello", RepositoryID: "101", OwnerID: "7",
		Workflow: "acme/hello/.github/workflows/release.yml@refs/tags/" + tag, Ref: "refs/tags/" + tag,
		Event: "push", Runner: "github-hosted", Expires: time.Now().Add(10 * time.Minute).Unix(),
	}
}

// Token is c as an OIDC token, unsigned: this Sigstore takes any.
func (c Claims) Token() string {
	b, _ := json.Marshal(c)
	return "e30." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
}

// Sigstore is one instance and its server.
type Sigstore struct {
	URL string
	// Fault makes the instance leave out a part of what it proves.
	Fault struct{ NoSCT, WrongTimestampKey, WrongLogKey, NoTimestamp, NoLog bool }

	// LogFails is how many requests to the log are answered 502 before one is taken.
	LogFails int

	mu        sync.Mutex
	fulcio    *root.FulcioCertificateAuthority
	fulcioKey *ecdsa.PrivateKey
	tsa       *root.SigstoreTimestampingAuthority
	tsaKey    *ecdsa.PrivateKey
	logKey    *ecdsa.PrivateKey
	ctKey     *ecdsa.PrivateKey
	t         testing.TB

	tufKey  ed25519.PrivateKey // the current root and targets key
	roots   [][]byte
	version int64 // targets.json's
	files   map[string][]byte
	// Signed counts the certificates given.
	Signed int
}

func newKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	return k
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// New starts an instance, its TUF root at version 1.
func New(t testing.TB) *Sigstore {
	t.Helper()
	s := &Sigstore{t: t, files: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	_, s.tufKey, _ = ed25519.GenerateKey(rand.Reader)
	s.services()
	s.addRoot(s.tufKey, s.tufKey)
	s.publish()
	return s
}

// services makes new authorities and logs.
func (s *Sigstore) services() {
	t := s.t
	rootCert, rootKey, err := ca.GenerateRootCa()
	must(t, err)
	inter, interKey, err := ca.GenerateFulcioIntermediate(rootCert, rootKey)
	must(t, err)
	from, to := time.Now().Add(-5*time.Hour), time.Now().Add(5*time.Hour)
	s.fulcio, s.fulcioKey = &root.FulcioCertificateAuthority{URI: s.URL, Root: rootCert, Intermediates: []*x509.Certificate{inter}, ValidityPeriodStart: from, ValidityPeriodEnd: to}, interKey
	tsaInter, tsaInterKey, err := ca.GenerateTSAIntermediate(rootCert, rootKey)
	must(t, err)
	s.tsaKey, s.logKey, s.ctKey = newKey(t), newKey(t), newKey(t)
	leaf, err := ca.GenerateTSALeafCert(time.Now().Add(-5*time.Minute), s.tsaKey, tsaInter, tsaInterKey)
	must(t, err)
	s.tsa = &root.SigstoreTimestampingAuthority{URI: s.URL + "/tsa", Root: rootCert, Intermediates: []*x509.Certificate{tsaInter}, Leaf: leaf, ValidityPeriodStart: from, ValidityPeriodEnd: to}
}

func logID(k *ecdsa.PrivateKey) [32]byte {
	der, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	return sha256.Sum256(der)
}

// addRoot signs the next root.json, listing key, with each of by.
func (s *Sigstore) addRoot(key ed25519.PrivateKey, by ...ed25519.PrivateKey) {
	t := s.t
	r := metadata.Root(time.Now().Add(time.Hour))
	r.Signed.Version = int64(len(s.roots) + 1)
	k, err := metadata.KeyFromPublicKey(key.Public())
	must(t, err)
	for _, role := range []string{metadata.ROOT, metadata.TARGETS, metadata.SNAPSHOT, metadata.TIMESTAMP} {
		must(t, r.Signed.AddKey(k, role))
	}
	seen := map[string]bool{}
	for _, p := range by {
		if !seen[string(p)] {
			signTUF(t, r, p)
		}
		seen[string(p)] = true
	}
	b, err := r.ToBytes(false)
	must(t, err)
	s.roots = append(s.roots, b)
	s.files[fmt.Sprintf("%d.root.json", len(s.roots))] = b
}

func signTUF[T metadata.Roles](t testing.TB, m *metadata.Metadata[T], k ed25519.PrivateKey) {
	t.Helper()
	sv, err := signature.LoadSigner(k, crypto.Hash(0))
	must(t, err)
	_, err = m.Sign(sv)
	must(t, err)
}

// publish writes the next targets.json, with the snapshot and timestamp that name it.
func (s *Sigstore) publish() {
	t := s.t
	s.version++
	ctID, rekorID := logID(s.ctKey), logID(s.logKey)
	start := time.Now().Add(-5 * time.Hour)
	tr, err := root.NewTrustedRoot(root.TrustedRootMediaType01, []root.CertificateAuthority{s.fulcio},
		map[string]*root.TransparencyLog{hex.EncodeToString(ctID[:]): {BaseURL: s.URL + "/ct", ID: ctID[:], ValidityPeriodStart: start, HashFunc: crypto.SHA256, PublicKey: &s.ctKey.PublicKey, SignatureHashFunc: crypto.SHA256}},
		[]root.TimestampingAuthority{s.tsa},
		map[string]*root.TransparencyLog{hex.EncodeToString(rekorID[:]): {BaseURL: s.URL, ID: rekorID[:], ValidityPeriodStart: start, HashFunc: crypto.SHA256, PublicKey: &s.logKey.PublicKey, SignatureHashFunc: crypto.SHA256}})
	must(t, err)
	trusted, err := tr.MarshalJSON()
	must(t, err)
	from := start.UTC().Format(time.RFC3339)
	service := func(u string, v int) map[string]any {
		return map[string]any{"url": u, "majorApiVersion": v, "validFor": map[string]string{"start": from}, "operator": "test"}
	}
	config, _ := json.Marshal(map[string]any{
		"mediaType": "application/vnd.dev.sigstore.signingconfig.v0.2+json",
		"caUrls":    []any{service(s.URL, 1)}, "tsaUrls": []any{service(s.URL+"/tsa", 1)},
		"rekorTlogUrls":   []any{service(s.URL, 2), service(s.URL+"/v1", 1)},
		"rekorTlogConfig": map[string]string{"selector": "ANY"}, "tsaConfig": map[string]string{"selector": "ANY"},
	})
	tg := metadata.Targets(time.Now().Add(time.Hour))
	tg.Signed.Version = s.version
	for n, b := range map[string][]byte{"trusted_root.json": trusted, "signing_config_rekor_v2.v0.2.json": config} {
		f, err := metadata.TargetFile().FromBytes(n, b, "sha256")
		must(t, err)
		tg.Signed.Targets[n] = f
		s.files[hex.EncodeToString(f.Hashes["sha256"])+"."+n] = b
	}
	s.files["trusted_root.json"] = trusted
	signTUF(t, tg, s.tufKey)
	b, err := tg.ToBytes(false)
	must(t, err)
	s.files[fmt.Sprintf("%d.targets.json", s.version)], s.files["targets.json"] = b, b
	sn := metadata.Snapshot(time.Now().Add(time.Hour))
	sn.Signed.Version = s.version
	sn.Signed.Meta["targets.json"] = metadata.MetaFile(s.version)
	signTUF(t, sn, s.tufKey)
	b, err = sn.ToBytes(false)
	must(t, err)
	s.files[fmt.Sprintf("%d.snapshot.json", s.version)] = b
	ts := metadata.Timestamp(time.Now().Add(time.Hour))
	ts.Signed.Version = s.version
	ts.Signed.Meta["snapshot.json"] = metadata.MetaFile(s.version)
	signTUF(t, ts, s.tufKey)
	b, err = ts.ToBytes(false)
	must(t, err)
	s.files["timestamp.json"] = b
}

// Rotate replaces every service and the TUF key, the next root signed by the old key and the new.
func (s *Sigstore) Rotate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, next, _ := ed25519.GenerateKey(rand.Reader)
	s.addRoot(next, s.tufKey, next)
	s.tufKey = next
	s.services()
	s.publish()
}

// Replace replaces every service, the TUF key and root kept.
func (s *Sigstore) Replace() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.services()
	s.publish()
}

// Seize is Rotate by someone without the old TUF key.
func (s *Sigstore) Seize() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, next, _ := ed25519.GenerateKey(rand.Reader)
	s.addRoot(next, next)
	s.tufKey = next
	s.services()
	s.publish()
}

// Files are the TUF files now published: every root.json, targets.json and trusted_root.json.
func (s *Sigstore) Files() (roots [][]byte, targets, trustedRoot []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte{}, s.roots...), s.files["targets.json"], s.files["trusted_root.json"]
}

// Bundle is statement signed by the run c, unchecked: what Fault leaves out is left out of it.
func (s *Sigstore) Bundle(c Claims, statement []byte) []byte {
	s.t.Helper()
	key, err := sign.NewEphemeralKeypair(&sign.EphemeralKeypairOptions{Algorithm: protocommon.PublicKeyDetails_PKIX_ECDSA_P384_SHA_384})
	must(s.t, err)
	o := sign.BundleOptions{
		Context: context.Background(), CertificateProvider: sign.NewFulcio(&sign.FulcioOptions{BaseURL: s.URL}),
		CertificateProviderOptions: &sign.CertificateProviderOptions{IDToken: c.Token()},
	}
	if !s.Fault.NoTimestamp {
		o.TimestampAuthorities = []*sign.TimestampAuthority{sign.NewTimestampAuthority(&sign.TimestampAuthorityOptions{URL: s.URL + "/tsa"})}
	}
	if !s.Fault.NoLog {
		o.TransparencyLogs = []sign.Transparency{sign.NewRekor(&sign.RekorOptions{BaseURL: s.URL, Version: 2})}
	}
	b, err := sign.Bundle(&sign.DSSEData{Data: statement, PayloadType: "application/vnd.in-toto+json"}, key, o)
	must(s.t, err)
	out, err := protojson.Marshal(b)
	must(s.t, err)
	return out
}

func (s *Sigstore) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var out []byte
	var err error
	code := http.StatusOK
	switch {
	case r.URL.Path == "/api/v2/signingCert":
		out, err = s.certificate(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), body)
	case r.URL.Path == "/tsa":
		out, err = s.stamp(body)
		code = http.StatusCreated
	case r.URL.Path == "/api/v2/log/entries" && s.LogFails > 0:
		s.LogFails--
		http.Error(w, "busy", http.StatusBadGateway)
		return
	case r.URL.Path == "/api/v2/log/entries":
		out, err = s.entry(body)
		code = http.StatusCreated
	default:
		b, ok := s.files[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		out = b
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.WriteHeader(code)
	_, _ = w.Write(out)
}

// certificate is Fulcio's answer: a certificate of the token's claims for the request's key.
func (s *Sigstore) certificate(token string, body []byte) ([]byte, error) {
	var req struct {
		PublicKeyRequest struct {
			PublicKey struct{ Content string }
		}
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	b, _ := pem.Decode([]byte(req.PublicKeyRequest.PublicKey.Content))
	if b == nil {
		return nil, fmt.Errorf("no public key")
	}
	pub, err := x509.ParsePKIXPublicKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, fmt.Errorf("no token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, err
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, err
	}
	san, err := url.Parse("https://github.com/" + c.Workflow)
	if err != nil {
		return nil, err
	}
	var ext []pkix.Extension
	for n, v := range map[int]string{8: c.Issuer, 9: san.String(), 11: c.Runner, 12: "https://github.com/" + c.Repository, 14: c.Ref, 15: c.RepositoryID, 17: c.OwnerID, 20: c.Event} {
		der, err := asn1.MarshalWithParams(v, "utf8")
		if err != nil {
			return nil, err
		}
		ext = append(ext, pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 1, n}, Value: der})
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(int64(s.Signed + 1)), URIs: []*url.URL{san}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(9 * time.Minute),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}, ExtraExtensions: ext,
	}
	issuer := s.fulcio.Intermediates[0]
	der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, pub, s.fulcioKey)
	if err != nil {
		return nil, err
	}
	if !s.Fault.NoSCT {
		pre, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, err
		}
		sct, err := s.sct(pre.RawTBSCertificate, sha256.Sum256(issuer.RawSubjectPublicKeyInfo))
		if err != nil {
			return nil, err
		}
		tmpl.ExtraExtensions = append(tmpl.ExtraExtensions, sct)
		if der, err = x509.CreateCertificate(rand.Reader, tmpl, issuer, pub, s.fulcioKey); err != nil {
			return nil, err
		}
	}
	s.Signed++
	return json.Marshal(map[string]any{"signedCertificateEmbeddedSct": map[string]any{"chain": map[string]any{
		"certificates": []string{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))},
	}}})
}

// sct is the certificate log's promise for the certificate tbs, as an extension.
func (s *Sigstore) sct(tbs []byte, issuer [32]byte) (pkix.Extension, error) {
	sct := ct.SignedCertificateTimestamp{SCTVersion: ct.V1, LogID: ct.LogID{KeyID: logID(s.ctKey)}, Timestamp: uint64(time.Now().UnixMilli())}
	in, err := ct.SerializeSCTSignatureInput(sct, ct.LogEntry{Leaf: ct.MerkleTreeLeaf{Version: ct.V1, LeafType: ct.TimestampedEntryLeafType, TimestampedEntry: &ct.TimestampedEntry{
		EntryType: ct.PrecertLogEntryType, PrecertEntry: &ct.PreCert{IssuerKeyHash: issuer, TBSCertificate: tbs},
	}}})
	if err != nil {
		return pkix.Extension{}, err
	}
	sig, err := cttls.CreateSignature(*s.ctKey, cttls.SHA256, in)
	if err != nil {
		return pkix.Extension{}, err
	}
	sct.Signature = ct.DigitallySigned(sig)
	list, err := ctx509util.MarshalSCTsIntoSCTList([]*ct.SignedCertificateTimestamp{&sct})
	if err != nil {
		return pkix.Extension{}, err
	}
	b, err := cttls.Marshal(*list)
	if err != nil {
		return pkix.Extension{}, err
	}
	v, err := asn1.Marshal(b)
	return pkix.Extension{Id: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 11129, 2, 4, 2}, Value: v}, err
}

// stamp is the timestamp authority's answer.
func (s *Sigstore) stamp(body []byte) ([]byte, error) {
	req, err := timestamp.ParseRequest(body)
	if err != nil {
		return nil, err
	}
	key := s.tsaKey
	if s.Fault.WrongTimestampKey {
		key = newKey(s.t)
	}
	ts := timestamp.Timestamp{HashAlgorithm: req.HashAlgorithm, HashedMessage: req.HashedMessage, Time: time.Now(), Policy: asn1.ObjectIdentifier{1, 3, 6, 1, 4, 1, 57264, 2}, Nonce: req.Nonce, ExtraExtensions: req.Extensions}
	return ts.CreateResponseWithOpts(s.tsa.Leaf, key, crypto.SHA256)
}

// entry is the transparency log's answer: the entry, alone in its tree.
func (s *Sigstore) entry(body []byte) ([]byte, error) {
	var req rekortiles.CreateEntryRequest
	if err := protojson.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	h := req.GetHashedRekordRequestV002()
	if h == nil {
		return nil, fmt.Errorf("not a hashedrekord")
	}
	raw, err := protojson.Marshal(&rekortiles.Entry{Kind: "hashedrekord", ApiVersion: "0.0.2", Spec: &rekortiles.Spec{Spec: &rekortiles.Spec_HashedRekordV002{HashedRekordV002: &rekortiles.HashedRekordLogEntryV002{
		Signature: h.Signature, Data: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_384, Digest: h.Digest},
	}}}})
	if err != nil {
		return nil, err
	}
	leaf, err := jsoncanonicalizer.Transform(raw)
	if err != nil {
		return nil, err
	}
	key := s.logKey
	if s.Fault.WrongLogKey {
		key = newKey(s.t)
	}
	sv, err := signature.LoadECDSASignerVerifier(key, crypto.SHA256)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(s.URL)
	if err != nil {
		return nil, err
	}
	signer, err := rekornote.NewNoteSigner(context.Background(), u.Hostname(), sv)
	if err != nil {
		return nil, err
	}
	hash := rfc6962.DefaultHasher.HashLeaf(leaf)
	point, err := note.Sign(&note.Note{Text: string(formatslog.Checkpoint{Origin: u.Hostname(), Size: 1, Hash: hash}.Marshal())}, signer)
	if err != nil {
		return nil, err
	}
	id := logID(s.logKey)
	return protojson.Marshal(&protorekor.TransparencyLogEntry{
		LogId: &protocommon.LogId{KeyId: id[:]}, KindVersion: &protorekor.KindVersion{Kind: "hashedrekord", Version: "0.0.2"},
		InclusionProof:    &protorekor.InclusionProof{TreeSize: 1, RootHash: hash, Checkpoint: &protorekor.Checkpoint{Envelope: string(point)}},
		CanonicalizedBody: leaf,
	})
}
