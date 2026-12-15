package publish

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"

	"github.com/sigstore/sigstore/pkg/cryptoutils"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/sigverify"
)

// Signer signs artifacts and checks their signatures, always by digest.
type Signer interface {
	// Sign signs d with the signing keys at the indices keys (SignedByEach's answer).
	Sign(ctx context.Context, d name.Digest, keys []int) error
	// SignedByEach is the indices of the signing keys whose signature d does not carry (none: d
	// is signed by each), or an error when it could not tell.
	SignedByEach(ctx context.Context, d name.Digest) ([]int, error)
	// Verify returns nil when d carries a signature made by one of the trusted keys, an error
	// wrapping ErrUnsigned when it carries none, and any other error when it could not tell (the
	// registry, the key store or the signing tool failed).
	Verify(ctx context.Context, d name.Digest) error
	// Attest attaches doc, d's SBOM (SPDX JSON), as an attestation by the signing keys at the
	// indices keys (AttestedByEach's answer).
	Attest(ctx context.Context, d name.Digest, doc []byte, keys []int) error
	// AttestedByEach is the SBOM the first signing key that attested d attested, else one a
	// trusted key attested (nil when none did: a digest carries one SBOM, which a key that has not
	// attests too), and the indices of the signing keys that did not, or an error when it could
	// not tell.
	AttestedByEach(ctx context.Context, d name.Digest) (doc []byte, lacking []int, err error)
	// Attestation is d's SBOM attested by a trusted key; an error wrapping ErrNoAttestation when
	// it carries none, any other when it could not tell.
	Attestation(ctx context.Context, d name.Digest) ([]byte, error)
	// AttestAs attaches doc, of kind k (VEXKind, GateKind), to d as an attestation by the signing
	// keys at the indices keys (NewestByEach tells which lack it).
	AttestAs(ctx context.Context, d name.Digest, k AttestationKind, doc []byte, keys []int) error
	// Newest is the newest attestation of kind k on d a trusted key made; an error wrapping
	// ErrNoAttestation when it carries none, any other when it could not tell.
	Newest(ctx context.Context, d name.Digest, k AttestationKind) ([]byte, error)
	// NewestByEach is, for each signing key in order, the newest attestation of kind k on d it
	// made (nil when none), or an error when it could not tell.
	NewestByEach(ctx context.Context, d name.Digest, k AttestationKind) ([][]byte, error)
}

// AttestationKind is a document a release's artifacts carry beside their SBOM, which each ship
// judges again: its name in messages, its in-toto predicate type, `cosign attest --type` for it,
// and the file cosign reads it from.
type AttestationKind struct{ Name, Predicate, CosignType, File string }

var (
	// VEXKind is an artifact's VEX (OpenVEX), on its digest.
	VEXKind = AttestationKind{"VEX", sbom.VEXPredicateType, sbom.VEXCosignType, "vex.openvex.json"}
	// GateKind is a release's gate record (sbom.GateRecord), on its installer's index.
	GateKind = AttestationKind{"audit gate's record", sbom.GatePredicateType, sbom.GateCosignType, "audit-gate.json"}
)

// ErrNoAttestation is the answer "no SBOM attested by a trusted key".
var ErrNoAttestation = sigverify.ErrNoAttestation

// ErrUnsigned is the answer "no signature by a trusted key", as opposed to a failure to check.
var ErrUnsigned = sigverify.ErrUnsigned

// cosignTimeout bounds one cosign call: a key store or registry that accepts a connection and never
// answers must not hang a publication. cosignWaitDelay bounds the wait for its output once it was
// stopped. Variables for tests.
var (
	cosignTimeout   = 5 * time.Minute
	cosignWaitDelay = 10 * time.Second
)

// CosignSigner signs with the cosign CLI (v3): a key-pair signature stored as an OCI referrer of
// the signed digest, with no transparency log — the trust anchor is the public keys installs
// carry. cosign reaches the registry with the credentials written to a private Docker config for
// the duration of one call, never on its command line. Signatures are checked in-process, as
// installs check them.
type CosignSigner struct {
	Cosign string // the cosign CLI; "cosign" when empty
	// Keys are the private keys, each a file, env://VAR, or a KMS/Vault URI: each signs every
	// artifact, in order. None for a verify-only signer.
	Keys       []string
	PublicKeys []string // files; a signature by any of them verifies
	Registry   name.Registry
	Auth       authn.Authenticator
	WorkDir    string             // holds the per-call Docker config; on disk, private to the user
	Reader     sigverify.Registry // reads the signatures
	verifier   *sigverify.Verifier
	// keyData holds each file key's content, read once, by the signer's first cosign call: each call
	// gets a 0600 copy of its key in its own private directory (where its Docker config is, which a
	// cosign run in a container is given too), removed when the call ends, so a file changed
	// during the run signs nothing and the key a check derived (SigningKeys) is the key that signs.
	// A run killed during a call leaves that directory, private to the user, as it leaves the
	// call's Docker config. An env:// or KMS/Vault key is no file: the environment is the process's
	// own, a KMS key is held by its service.
	// Kept once read: a failure is tried again by the next call.
	keyData map[string][]byte
	keyMu   *sync.Mutex
	// pems are the public keys cosign derives from Keys, in order, and own a verifier trusting
	// each alone, once each is one of PublicKeys; kept once derived (a failure is tried again).
	mu      *sync.Mutex
	pems    [][]byte
	own     []*sigverify.Verifier
	trusted [][]byte // PublicKeys, as DER
}

// keyURI matches the key forms cosign reads other than a file: env://, KMS and Vault URIs, pkcs11:.
var keyURI = regexp.MustCompile(`^[a-z][a-z0-9+.-]*:`)

// KeyIsURI reports whether a signing key is given as a URI cosign reads (env://, a KMS or Vault
// URI, pkcs11:), not as a file.
func KeyIsURI(key string) bool { return keyURI.MatchString(key) }

// NewCosignSigner checks that a signing cosign can be held to HTTPS. cosign falls back to plain
// HTTP for the hosts go-containerregistry treats as local (private addresses, *.localhost) when
// HTTPS fails, which would send the publisher's credentials in clear; only a loopback registry may
// use HTTP. A verify-only signer carries the pull account, which installs hold anyway.
func NewCosignSigner(s CosignSigner) (*CosignSigner, error) {
	if len(s.Keys) > 0 && s.Registry.Scheme() == "http" && !registry.Loopback(hostname(s.Registry.RegistryStr())) {
		return nil, fmt.Errorf("signing: cosign could fall back to plain HTTP for %s and send the registry credentials in clear; reach the registry by a DNS name over HTTPS", s.Registry.RegistryStr())
	}
	if len(s.PublicKeys) == 0 {
		return nil, errors.New("signing: no public key to verify with")
	}
	if s.Reader == nil {
		return nil, errors.New("signing: no registry to read signatures from")
	}
	pems := map[string][]byte{}
	for _, k := range s.PublicKeys {
		b, err := os.ReadFile(k)
		if err != nil {
			return nil, fmt.Errorf("signing.public_keys: %w", err)
		}
		pems[k] = b
		der, err := PublicKeyDER(b)
		if err != nil {
			return nil, fmt.Errorf("signing.public_keys: %s: %w", k, err)
		}
		s.trusted = append(s.trusted, der)
	}
	v, err := sigverify.New(pems)
	if err != nil {
		return nil, fmt.Errorf("signing.public_keys: %w", err)
	}
	s.verifier = v
	s.keyMu, s.mu = new(sync.Mutex), new(sync.Mutex)
	return &s, nil
}

func hostname(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return strings.Trim(hostport, "[]")
}

// Sign implements Signer.
func (s *CosignSigner) Sign(ctx context.Context, d name.Digest, keys []int) error {
	if len(s.Keys) == 0 {
		return errors.New("signing: no private key (a read-only command cannot sign)")
	}
	if _, err := s.ownVerifiers(ctx); err != nil {
		return err
	}
	for _, i := range keys {
		args := []string{"--key", s.Keys[i], "--tlog-upload=false", "--use-signing-config=false", "--yes", d.String()}
		if registry.Loopback(hostname(s.Registry.RegistryStr())) {
			args = append([]string{"--allow-http-registry"}, args...)
		}
		if err := s.run(ctx, nil, true, "sign", args...); err != nil {
			return s.keyErr(s.Keys[i], err)
		}
	}
	return nil
}

// SignedByEach implements Signer. A key whose signature is not among the referrers read
// (sigverify.ErrNotAllRead) lacks one: its new signature is the newest, which a read takes first.
func (s *CosignSigner) SignedByEach(ctx context.Context, d name.Digest) ([]int, error) {
	own, err := s.ownVerifiers(ctx)
	if err != nil {
		return nil, err
	}
	var lacking []int
	for i, v := range own {
		if err := v.Verify(ctx, s.Reader, d); errors.Is(err, ErrUnsigned) || errors.Is(err, sigverify.ErrNotAllRead) {
			lacking = append(lacking, i)
		} else if err != nil {
			return nil, s.keyErr(s.Keys[i], err)
		}
	}
	return lacking, nil
}

// AttestedByEach implements Signer, as SignedByEach.
func (s *CosignSigner) AttestedByEach(ctx context.Context, d name.Digest) ([]byte, []int, error) {
	r, ok := s.Reader.(sigverify.AttestationRegistry)
	if !ok {
		return nil, nil, errors.New("signing: the registry reader cannot read attestations")
	}
	own, err := s.ownVerifiers(ctx)
	if err != nil {
		return nil, nil, err
	}
	var lacking []int
	var doc []byte
	for i, v := range own {
		got, err := v.Attestation(ctx, r, d, sbom.PredicateType)
		switch {
		case errors.Is(err, ErrNoAttestation) || errors.Is(err, sigverify.ErrNotAllRead):
			lacking = append(lacking, i)
		case err != nil:
			return nil, nil, s.keyErr(s.Keys[i], err)
		case doc == nil:
			doc = got
		}
	}
	// A key public_keys lists and that signs no more may have attested it.
	if doc == nil && len(s.trusted) > len(s.Keys) {
		got, err := s.verifier.Attestation(ctx, r, d, sbom.PredicateType)
		switch {
		case err == nil:
			doc = got
		case !errors.Is(err, ErrNoAttestation) && !errors.Is(err, sigverify.ErrNotAllRead):
			return nil, nil, err
		}
	}
	return doc, lacking, nil
}

// keyErr names the key a call failed with when there are several; a key file that could not be
// read names itself.
func (s *CosignSigner) keyErr(k string, err error) error {
	var pe *fs.PathError
	if len(s.Keys) < 2 || errors.As(err, &pe) {
		return err
	}
	return fmt.Errorf("signing key %s: %w", k, err)
}

// keyFiles is each file key's content, read by the first call that reads them all.
func (s *CosignSigner) keyFiles() (map[string][]byte, error) {
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if s.keyData != nil {
		return s.keyData, nil
	}
	data := map[string][]byte{}
	for _, k := range s.Keys {
		if KeyIsURI(k) {
			continue
		}
		b, err := os.ReadFile(k)
		if err != nil {
			return nil, err
		}
		data[k] = b
	}
	s.keyData = data
	return data, nil
}

// SigningKeys is the PEM public key of each private key, in the order of Keys, as cosign derives
// it: what its signatures verify against, whatever form the key is given in. Kept once derived.
func (s *CosignSigner) SigningKeys(ctx context.Context) ([][]byte, error) {
	if len(s.Keys) == 0 {
		return nil, errors.New("signing: no private key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pems != nil {
		return s.pems, nil
	}
	var pems [][]byte
	for _, k := range s.Keys {
		var out bytes.Buffer
		if err := s.run(ctx, &out, false, "public-key", "--key", k); err != nil {
			return nil, s.keyErr(k, err)
		}
		pems = append(pems, out.Bytes())
	}
	s.pems = pems
	return pems, nil
}

// Unlisted is the index of the first signing key that is the pair of none of PublicKeys, -1 when
// each is one of them.
func (s *CosignSigner) Unlisted(ctx context.Context) (int, error) {
	pems, err := s.SigningKeys(ctx)
	if err != nil {
		return 0, err
	}
	for i, k := range s.Keys {
		der, err := PublicKeyDER(pems[i])
		if err != nil {
			return 0, s.keyErr(k, fmt.Errorf("its public key: %w", err))
		}
		if !slices.ContainsFunc(s.trusted, func(t []byte) bool { return bytes.Equal(t, der) }) {
			return i, nil
		}
	}
	return -1, nil
}

// ownVerifiers is a verifier trusting each signing key alone, in the order of Keys: each key
// must be one of PublicKeys, so what it signs is what installs trust.
func (s *CosignSigner) ownVerifiers(ctx context.Context) ([]*sigverify.Verifier, error) {
	i, err := s.Unlisted(ctx)
	if err != nil {
		return nil, err
	}
	if i >= 0 {
		return nil, fmt.Errorf("signing.keys: %s is not the private key of any of signing.public_keys, so installs would not trust what it signs: list its public key there (cosign public-key --key %s)", s.Keys[i], s.Keys[i])
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.own != nil {
		return s.own, nil
	}
	var own []*sigverify.Verifier
	for i, k := range s.Keys {
		v, err := sigverify.New(map[string][]byte{k: s.pems[i]})
		if err != nil {
			return nil, s.keyErr(k, fmt.Errorf("its public key: %w", err))
		}
		own = append(own, v)
	}
	s.own = own
	return own, nil
}

// PublicKeyDER is a PEM public key's key, as DER: every form installs trust (PKIX or PKCS#1).
func PublicKeyDER(raw []byte) ([]byte, error) {
	k, err := cryptoutils.UnmarshalPEMToPublicKey(raw)
	if err != nil {
		return nil, fmt.Errorf("not a PEM public key: %w", err)
	}
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		return nil, fmt.Errorf("a key of a type cosign does not sign with: %w", err)
	}
	return der, nil
}

// Verify implements Signer, in-process.
func (s *CosignSigner) Verify(ctx context.Context, d name.Digest) error {
	return s.verifier.Verify(ctx, s.Reader, d)
}

// Attest implements Signer: `cosign attest` by each key, the document in a private file of the
// call's.
func (s *CosignSigner) Attest(ctx context.Context, d name.Digest, doc []byte, keys []int) error {
	return s.attest(ctx, d, doc, keys, sbom.CosignType, "sbom.spdx.json")
}

// AttestAs implements Signer, as Attest.
func (s *CosignSigner) AttestAs(ctx context.Context, d name.Digest, k AttestationKind, doc []byte, keys []int) error {
	return s.attest(ctx, d, doc, keys, k.CosignType, k.File)
}

// Newest implements Signer, in-process.
func (s *CosignSigner) Newest(ctx context.Context, d name.Digest, k AttestationKind) ([]byte, error) {
	r, ok := s.Reader.(sigverify.AttestationRegistry)
	if !ok {
		return nil, errors.New("signing: the registry reader cannot read attestations")
	}
	return s.verifier.Attestation(ctx, r, d, k.Predicate)
}

// NewestByEach implements Signer, in-process: each signing key's verifier alone. One whose
// attestations could not all be read (sigverify.ErrNotAllRead) counts as lacking it, as in
// AttestedByEach.
func (s *CosignSigner) NewestByEach(ctx context.Context, d name.Digest, k AttestationKind) ([][]byte, error) {
	r, ok := s.Reader.(sigverify.AttestationRegistry)
	if !ok {
		return nil, errors.New("signing: the registry reader cannot read attestations")
	}
	own, err := s.ownVerifiers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, len(own))
	for i, v := range own {
		got, err := v.Attestation(ctx, r, d, k.Predicate)
		switch {
		case errors.Is(err, ErrNoAttestation) || errors.Is(err, sigverify.ErrNotAllRead):
		case err != nil:
			return nil, s.keyErr(s.Keys[i], err)
		default:
			out[i] = got
		}
	}
	return out, nil
}

// attest is `cosign attest --type typ` of doc on d by the keys at the indices keys, the document
// in a private file of the call's, named file.
func (s *CosignSigner) attest(ctx context.Context, d name.Digest, doc []byte, keys []int, typ, file string) error {
	if len(s.Keys) == 0 {
		return errors.New("signing: no private key (a read-only command cannot attest)")
	}
	if err := os.MkdirAll(s.WorkDir, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(s.WorkDir, "attest-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	pred := filepath.Join(dir, file)
	if err := os.WriteFile(pred, doc, 0o600); err != nil {
		return err
	}
	if _, err := s.ownVerifiers(ctx); err != nil {
		return err
	}
	for _, i := range keys {
		k := s.Keys[i]
		args := []string{"--key", k, "--type", typ, "--predicate", pred, "--tlog-upload=false", "--use-signing-config=false", "--yes", d.String()}
		if registry.Loopback(hostname(s.Registry.RegistryStr())) {
			args = append([]string{"--allow-http-registry"}, args...)
		}
		if err := s.run(ctx, nil, true, "attest", args...); err != nil {
			return s.keyErr(k, err)
		}
	}
	return nil
}

// Attestation implements Signer, in-process.
func (s *CosignSigner) Attestation(ctx context.Context, d name.Digest) ([]byte, error) {
	r, ok := s.Reader.(sigverify.AttestationRegistry)
	if !ok {
		return nil, errors.New("signing: the registry reader cannot read attestations")
	}
	return s.verifier.Attestation(ctx, r, d, sbom.PredicateType)
}

// SyftMaker makes an image's SBOM with syft, from the registry, which syft reaches with the
// publisher's credentials in a private Docker config of the call's.
type SyftMaker struct {
	Docker   sbom.Docker
	Registry name.Registry
	Auth     authn.Authenticator
	WorkDir  string // on disk, private to the user
}

// SBOM is the SPDX document of d's image for platform.
func (m *SyftMaker) SBOM(ctx context.Context, d name.Digest, platform string) ([]byte, error) {
	if err := os.MkdirAll(m.WorkDir, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(m.WorkDir, "syft-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	var c *authn.AuthConfig
	if m.Auth != nil {
		if c, err = m.Auth.Authorization(); err != nil {
			return nil, fmt.Errorf("sbom: registry credentials: %w", err)
		}
	}
	if err := registry.WriteDockerConfig(dir, m.Registry, c, nil); err != nil {
		return nil, err
	}
	return sbom.Generate(ctx, m.Docker, sbom.Source{Ref: d.String(), Platform: platform, Insecure: m.Registry.Scheme() == "http", Config: dir})
}

// run runs cosign's verb, with auth the registry's credentials in a private Docker config (an
// empty one without), its stdout to stdout (nil: discarded).
func (s *CosignSigner) run(ctx context.Context, stdout io.Writer, auth bool, verb string, args ...string) error {
	if err := os.MkdirAll(s.WorkDir, 0o700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(s.WorkDir, "cosign-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if auth {
		if err := s.writeDockerConfig(dir); err != nil {
			return err
		}
	}
	if len(s.Keys) > 0 {
		keyData, err := s.keyFiles()
		if err != nil {
			return err
		}
		// A file key as the first call read it, in this call's directory.
		args = slices.Clone(args)
		for i := 0; i+1 < len(args); i++ {
			if data, ok := keyData[args[i+1]]; ok && args[i] == "--key" {
				key := filepath.Join(dir, "cosign.key")
				if err := os.WriteFile(key, data, 0o600); err != nil {
					return err
				}
				args[i+1] = key
			}
		}
	}
	cosign := cmp.Or(s.Cosign, "cosign")
	ctx, cancel := context.WithTimeout(ctx, cosignTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, cosign, append([]string{verb}, args...)...)
	cmd.Env = append(withoutEnv(os.Environ(), "DOCKER_CONFIG"), "DOCKER_CONFIG="+dir)
	var out tail
	cmd.Stdout, cmd.Stderr = cmp.Or[io.Writer](stdout, io.Discard), &out
	// A child cosign left behind (a credential or KMS helper) must not keep Run waiting on the
	// stderr pipe once cosign itself was stopped.
	cmd.WaitDelay = cosignWaitDelay
	err = cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil && cmd.ProcessState.Success() {
		// cosign succeeded; only a child it left behind still held stderr.
		err = nil
	}
	if err != nil {
		return fmt.Errorf("cosign %s: %w: %s", verb, err, lastLine(out.String()))
	}
	return nil
}

// writeDockerConfig writes the registry credentials where cosign looks for them.
func (s *CosignSigner) writeDockerConfig(dir string) error {
	var c *authn.AuthConfig
	if s.Auth != nil {
		var err error
		if c, err = s.Auth.Authorization(); err != nil {
			return fmt.Errorf("signing: registry credentials: %w", err)
		}
	}
	return registry.WriteDockerConfig(dir, s.Registry, c, nil)
}

// lastLine is a tool's error line (cosign's, govulncheck's): its stderr ends with the error,
// after warnings.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func withoutEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		if !strings.HasPrefix(kv, key+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// tail keeps the last 4 KiB written to it: enough of cosign's stderr to explain a failure.
type tail struct {
	b bytes.Buffer
}

const tailMax = 4 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.b.Write(p)
	if over := t.b.Len() - tailMax; over > 0 {
		t.b.Next(over)
	}
	return len(p), nil
}

func (t *tail) String() string { return t.b.String() }
