// Package sigverify checks that an artifact in a registry carries a trusted signature: a sigstore
// bundle (as cosign v3 writes it) stored as an OCI referrer of the artifact's digest, verified
// in-process against the trust entries of an install or a project. An entry is a public key, whose
// signature needs no transparency log, the key being the trust anchor; or an identity.Identity, a workflow
// whose certificate, timestamp and log entry are held to the Sigstore root this program carries.
// Nothing but the registry is read.
package sigverify

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/registry"
)

// BundleType is the artifact type of a sigstore bundle referrer.
const BundleType types.MediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// SignPredicate is the in-toto predicate type of a `cosign sign` signature: an attestation the
// same key made over the digest (an SBOM, a scan) does not approve it.
const SignPredicate = "https://sigstore.dev/cosign/sign/v1"

// maxBundles bounds the bundles read for one digest: of more candidates, the newest are read.
var maxBundles = 64

// The annotations cosign v3 writes on a bundle's referrer manifest: the in-toto predicate type
// the bundle signs, and when it was pushed.
const (
	predicateAnnotation = "dev.sigstore.bundle.predicateType"
	createdAnnotation   = "org.opencontainers.image.created"
)

// BundleAnnotations are cosign v3's on the referrer of a bundle signing a statement of predicate,
// pushed at now.
func BundleAnnotations(predicate string, now time.Time) map[string]string {
	return map[string]string{
		"dev.sigstore.bundle.content": "dsse-envelope",
		predicateAnnotation:           predicate,
		createdAnnotation:             now.UTC().Format(time.RFC3339),
	}
}

// clockSkew is how far past now a referrer's creation time may be and still order it: one dated
// later sorts as undated, so a referrer dated in the future cannot push a fresh one out.
const clockSkew = time.Hour

// candidates are the referrers a read for predicate tries, in order, at most maxBundles of them:
// those annotated with predicate, newest first (one with no creation time, or one past now and
// clockSkew, after the dated ones), then those carrying no predicate annotation (written by
// another tool), in the registry's order. A referrer annotated with another predicate (an SBOM's
// attestation beside signatures) is never one. total counts every candidate, read or not; dated
// is whether each of them had a creation time it is ordered by.
func candidates(refs []v1.Descriptor, predicate string, now time.Time) (read []v1.Descriptor, total int, dated bool) {
	type ref struct {
		d       v1.Descriptor
		created time.Time
	}
	var annotated []ref
	var bare []v1.Descriptor
	dated = true
	for _, d := range refs {
		switch p, ok := d.Annotations[predicateAnnotation]; {
		case !ok || p == "":
			bare = append(bare, d)
			dated = false
		case p == predicate:
			c, err := time.Parse(time.RFC3339, d.Annotations[createdAnnotation])
			if err != nil || c.After(now.Add(clockSkew)) {
				c, dated = time.Time{}, false // sorts as the oldest
			}
			annotated = append(annotated, ref{d, c})
		}
	}
	sort.SliceStable(annotated, func(i, j int) bool { return annotated[i].created.After(annotated[j].created) })
	for _, r := range annotated {
		read = append(read, r.d)
	}
	read = append(read, bare...)
	total = len(read)
	if total > maxBundles {
		read = read[:maxBundles]
	}
	return read, total, dated
}

// readOf says which candidates were read when some were not: the newest only when every
// candidate was dated.
func readOf(n, total int, dated bool) string {
	if dated {
		return fmt.Sprintf("newest %d of %d", n, total)
	}
	return fmt.Sprintf("%d of %d", n, total)
}

// ErrUnsigned is the answer "no signature by a trusted key", as opposed to a failure to check.
var ErrUnsigned = errors.New("no signature by a trusted key")

// ErrNotAllRead is the answer "none of the referrers read is by a trusted key, and others were
// not read" (more than are read, or one listed that could not be): a failure to check, never
// "unsigned" for a reader; a signer may sign then, as its new signature is the newest, read first.
var ErrNotAllRead = errors.New("the others were not read")

// Registry is the part of the registry client a verification reads.
type Registry interface {
	Referrers(ctx context.Context, d name.Digest, t types.MediaType) ([]v1.Descriptor, error)
	GetArtifact(ctx context.Context, ref name.Reference, want types.MediaType) (*registry.Artifact, v1.Hash, error)
}

// Verifier checks signatures against a fixed set of trust entries.
type Verifier struct {
	keys []*verify.Verifier
	ids  []identity.Identity
	root *Root // set when ids holds one
}

// New returns a verifier trusting the entries given, by name (a file name, for errors): each a PEM
// public key, or an identity.Identity's JSON.
func New(entries map[string][]byte) (*Verifier, error) { return newVerifier(entries, Builtin) }

// NewWithRoot is New, identities held to r in place of the root this program carries: a
// publisher's, which reads Sigstore's current one to sign.
func NewWithRoot(entries map[string][]byte, r *Root) (*Verifier, error) {
	return newVerifier(entries, func() (*Root, error) { return r, nil })
}

func newVerifier(pems map[string][]byte, carried func() (*Root, error)) (*Verifier, error) {
	if len(pems) == 0 {
		return nil, errors.New("no public key to verify with")
	}
	names := make([]string, 0, len(pems))
	for n := range pems {
		names = append(names, n)
	}
	sort.Strings(names)
	out := &Verifier{}
	for _, n := range names {
		if identity.Is(pems[n]) {
			id, err := identity.Parse(pems[n])
			if err != nil {
				return nil, fmt.Errorf("identity %s: %w", n, err)
			}
			if out.root, err = carried(); err != nil {
				return nil, err
			}
			out.ids = append(out.ids, id)
			continue
		}
		pub, err := cryptoutils.UnmarshalPEMToPublicKey(pems[n])
		if err != nil {
			return nil, fmt.Errorf("public key %s: %w", n, err)
		}
		sv, err := signature.LoadDefaultVerifier(pub) // the hash cosign signs with for this key type
		if err != nil {
			return nil, fmt.Errorf("public key %s: %w", n, err)
		}
		ek := root.NewExpiringKey(sv, time.Time{}, time.Time{}) // no validity window: the key is trusted while it is listed
		tm := root.NewTrustedPublicKeyMaterial(func(string) (root.TimeConstrainedVerifier, error) { return ek, nil })
		v, err := verify.NewVerifier(tm, verify.WithNoObserverTimestamps())
		if err != nil {
			return nil, fmt.Errorf("public key %s: %w", n, err)
		}
		out.keys = append(out.keys, v)
	}
	return out, nil
}

// check holds the bundles of one digest to the entries.
type check struct {
	v         *Verifier
	r         Registry
	d         name.Digest
	sum       []byte
	predicate string
	// ids are the certificates each identity is held to, by its index in v.ids.
	ids [][]verify.PolicyOption
	// updates are the later roots the digest brings, read once, when a certificate's bundle does
	// not verify under v.root; updateErr is why one could not be read.
	updates   []*Root
	updated   bool
	updateErr error
	// why is why the last bundle signed by a certificate verified by no identity.
	why error
}

// newCheck prepares the check of d. release, when set, gives each identity the one tag it is held
// to.
func (v *Verifier) newCheck(r Registry, d name.Digest, predicate string, release func(identity.Identity) string) (*check, error) {
	h, err := v1.NewHash(d.DigestStr())
	if err != nil {
		return nil, err
	}
	if h.Algorithm != "sha256" {
		return nil, fmt.Errorf("%s: only sha256 digests are verified", d)
	}
	sum, err := hex.DecodeString(h.Hex)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", d, err)
	}
	c := &check{v: v, r: r, d: d, sum: sum, predicate: predicate}
	for _, id := range v.ids {
		tag := ""
		if release != nil {
			tag = release(id)
		}
		p, err := policies(id, tag)
		if err != nil {
			return nil, fmt.Errorf("identity %s: %w", id, err)
		}
		c.ids = append(c.ids, p)
	}
	return c, nil
}

// signed reports whether b is, by an entry, a statement of the check's predicate over its digest.
func (c *check) signed(ctx context.Context, b *bundle.Bundle) bool {
	read := func(v *verify.Verifier, opts ...verify.PolicyOption) (*verify.VerificationResult, error) {
		res, err := v.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha256", c.sum), opts...))
		if err == nil && (res.Statement == nil || res.Statement.PredicateType != c.predicate) {
			err = errors.New("it signs another kind of statement")
		}
		return res, err
	}
	byRun := func(v *verify.Verifier, opts ...verify.PolicyOption) error {
		res, err := read(v, opts...)
		if err != nil {
			return err
		}
		return onItsTag(res)
	}
	for _, k := range c.v.keys {
		if _, err := read(k, verify.WithKey()); err == nil {
			return true
		}
	}
	vc, err := b.VerificationContent()
	if err != nil || vc.Certificate() == nil {
		return false // a key's bundle: no identity signed it
	}
	for _, id := range c.ids {
		if err := byRun(c.v.root.verifier, id...); err != nil {
			c.why = err
			continue
		}
		return true
	}
	for _, id := range c.ids {
		for _, r := range c.later(ctx) {
			if byRun(r.verifier, id...) == nil {
				return true
			}
		}
	}
	return false
}

// later are the roots the digest's updates move v.root to. An update that does not verify, or
// brings nothing later, is passed over: it changes nothing trusted.
func (c *check) later(ctx context.Context) []*Root {
	if c.updated {
		return c.updates
	}
	c.updated = true
	refs, err := c.r.Referrers(ctx, c.d, RootMediaType)
	if err != nil {
		c.updateErr = err
		return nil
	}
	read := 0
	for _, ref := range refs {
		if ref.ArtifactType != string(RootMediaType) && ref.Annotations[predicateAnnotation] != "" {
			continue // a signature, listed with no type of its own
		}
		if read == maxRootUpdates {
			c.updateErr = fmt.Errorf("more than %d Sigstore root updates", maxRootUpdates)
			break
		}
		read++
		a, _, err := c.r.GetArtifact(ctx, c.d.Context().Digest(ref.Digest.String()), RootMediaType)
		if errors.Is(err, registry.ErrNotArtifact) || errors.Is(err, registry.ErrTooLarge) || (err == nil && a == nil) {
			continue
		}
		if err != nil {
			c.updateErr = err
			continue
		}
		u, err := ParseRootUpdate(a.Data)
		if err != nil {
			continue
		}
		if n, err := c.v.root.Update(u); err == nil {
			c.updates = append(c.updates, n)
		}
	}
	return c.updates
}

// refused adds why the last certificate's bundle was not taken to err.
func (c *check) refused(err error) error {
	if c.why == nil {
		return err
	}
	return fmt.Errorf("%w (the last one signed by a workflow: %v)", err, c.why)
}

// Verify returns nil when d carries a signature made by one of the entries over d itself, an
// error wrapping ErrUnsigned when it carries none, and any other error when it could not tell (a
// referrer listed and not read is a failure to check, never "unsigned"; one that is not a bundle
// signs nothing and is passed over). An identity's is taken from any tag of its form, as a
// release reuses what an earlier one made and signed: a release manifest goes through
// VerifyRelease.
func (v *Verifier) Verify(ctx context.Context, r Registry, d name.Digest) error {
	return v.verify(ctx, r, d, nil)
}

// VerifyRelease is Verify of the release manifest d of version and revision: an identity's
// signature is taken from that release's own tag alone, so a run on one tag approves no other
// release.
func (v *Verifier) VerifyRelease(ctx context.Context, r Registry, d name.Digest, version string, revision int) error {
	return v.verify(ctx, r, d, func(i identity.Identity) string { return i.GitTag(version, revision) })
}

func (v *Verifier) verify(ctx context.Context, r Registry, d name.Digest, release func(identity.Identity) string) error {
	c, err := v.newCheck(r, d, SignPredicate, release)
	if err != nil {
		return err
	}
	refs, err := r.Referrers(ctx, d, BundleType)
	if err != nil {
		return fmt.Errorf("%s: cannot check signatures: %w", d, err)
	}
	refs, total, dated := candidates(refs, SignPredicate, time.Now())
	if len(refs) == 0 {
		return fmt.Errorf("%s: no signature: %w", d, ErrUnsigned)
	}
	// Every referrer is tried: one that cannot be read does not hide a valid signature beside it,
	// and is reported only when none verifies.
	var readErr error
	signatures := len(refs) // the candidates read, but those that are no signature at all
	for _, ref := range refs {
		a, _, err := r.GetArtifact(ctx, d.Context().Digest(ref.Digest.String()), BundleType)
		// A bundle larger than a signature ever is (an SBOM's attestation) signs nothing.
		if errors.Is(err, registry.ErrNotArtifact) || errors.Is(err, registry.ErrTooLarge) || (err == nil && a == nil) {
			signatures--
			continue
		}
		if err != nil {
			readErr = err
			continue
		}
		var b bundle.Bundle
		if err := b.UnmarshalJSON(a.Data); err != nil {
			continue // not a bundle this verifier reads: it signs nothing it can trust
		}
		if c.signed(ctx, &b) {
			return nil
		}
	}
	if readErr = cmp.Or(readErr, c.updateErr); readErr != nil {
		return fmt.Errorf("%s: cannot check signatures: %w (%w)", d, readErr, ErrNotAllRead)
	}
	// Candidates left unread may hold the signature: never "unsigned", which a reader passes over.
	if total > len(refs) {
		return fmt.Errorf("%s: cannot check signatures: none of the %s read is by a trusted key, and %w", d, readOf(len(refs), total, dated), ErrNotAllRead)
	}
	if signatures == 0 {
		return fmt.Errorf("%s: no signature: %w", d, ErrUnsigned)
	}
	return c.refused(fmt.Errorf("%s: %d signature(s), none by a trusted key: %w", d, signatures, ErrUnsigned))
}

// MaxAttestation caps an attestation's bundle read.
const MaxAttestation = 96 << 20

// AttestationRegistry is the part of the registry client an attestation's read uses.
type AttestationRegistry interface {
	Registry
	GetArtifactMax(ctx context.Context, ref name.Reference, want types.MediaType, limit int64) (*registry.Artifact, v1.Hash, error)
}

// ErrNoAttestation is the answer "no attestation of that type by a trusted key".
var ErrNoAttestation = errors.New("no attestation by a trusted key")

// Attestation is the predicate of an in-toto attestation of predicateType over d, signed by one
// of the entries (as `cosign attest` writes it): its JSON as signed. It is never a signature:
// Verify passes over it. An error wraps ErrNoAttestation when d carries none.
func (v *Verifier) Attestation(ctx context.Context, r AttestationRegistry, d name.Digest, predicateType string) ([]byte, error) {
	c, err := v.newCheck(r, d, predicateType, nil)
	if err != nil {
		return nil, err
	}
	refs, err := r.Referrers(ctx, d, BundleType)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot read its attestations: %w", d, err)
	}
	refs, total, dated := candidates(refs, predicateType, time.Now())
	var readErr error
	for _, ref := range refs {
		a, _, err := r.GetArtifactMax(ctx, d.Context().Digest(ref.Digest.String()), BundleType, MaxAttestation)
		if errors.Is(err, registry.ErrNotArtifact) || (err == nil && a == nil) {
			continue
		}
		if err != nil {
			readErr = err
			continue
		}
		var b bundle.Bundle
		if err := b.UnmarshalJSON(a.Data); err != nil {
			continue
		}
		env := b.GetDsseEnvelope()
		if env == nil {
			continue
		}
		if !c.signed(ctx, &b) {
			continue
		}
		// The envelope's payload is the statement the entry signed: its predicate as written.
		var st struct {
			Predicate json.RawMessage `json:"predicate"`
		}
		if err := json.Unmarshal(env.Payload, &st); err != nil || len(st.Predicate) == 0 {
			continue
		}
		return st.Predicate, nil
	}
	if readErr = cmp.Or(readErr, c.updateErr); readErr != nil {
		return nil, fmt.Errorf("%s: cannot read its attestations: %w (%w)", d, readErr, ErrNotAllRead)
	}
	if total > len(refs) {
		return nil, fmt.Errorf("%s: cannot read its attestations: no %s attestation by a trusted key among the %s read, and %w", d, predicateType, readOf(len(refs), total, dated), ErrNotAllRead)
	}
	return nil, c.refused(fmt.Errorf("%s: no %s attestation by a trusted key: %w", d, predicateType, ErrNoAttestation))
}
