package sigverify

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"github.com/theupdateframework/go-tuf/v2/metadata"
	"github.com/theupdateframework/go-tuf/v2/metadata/trustedmetadata"
)

// RootMediaType is the artifact type of a RootUpdate stored as a referrer of a digest signed
// keyless.
const RootMediaType types.MediaType = "application/vnd.stowage.sigstore-root.v1+json"

// maxRootUpdates bounds the root updates read for one digest: a digest signed again later has one
// for each change of Sigstore's root since.
const maxRootUpdates = 16

// trustedRootTarget is the name of Sigstore's trusted root among its TUF targets.
const trustedRootTarget = "trusted_root.json"

// RootUpdate is what moves an install from the Sigstore root it carries to a later one, offline:
// files of Sigstore's TUF repository as published. An install checks each root against the one
// before it, starting from its own, so a release brings a root and never vouches for it.
type RootUpdate struct {
	// Roots are TUF root.json versions, consecutive, the oldest first.
	Roots [][]byte `json:"roots"`
	// Targets is targets.json, signed by the last root's targets keys.
	Targets []byte `json:"targets"`
	// TrustedRoot is trusted_root.json, named by its digest in Targets: Sigstore's certificate
	// authorities, logs and timestamp authorities.
	TrustedRoot []byte `json:"trusted_root"`
}

// ParseRootUpdate reads a RootUpdate Encode wrote.
func ParseRootUpdate(raw []byte) (RootUpdate, error) {
	var u RootUpdate
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&u); err != nil {
		return RootUpdate{}, err
	}
	return u, nil
}

// Encode is the update's one encoding: the same files give the same artifact.
func (u RootUpdate) Encode() ([]byte, error) { return json.Marshal(u) }

// Root is a Sigstore root checked: what certificates, timestamps and log entries are held to.
type Root struct {
	raw      []byte // the last root.json
	version  int64
	targets  int64
	verifier *verify.Verifier
	Material *root.TrustedRoot
}

//go:embed sigstore/root.json
var builtinRoot []byte

// BuiltinUpdate is the root this Stowage carries, as an update from the oldest root a Stowage
// checking identities ever carried: an install of any such Stowage moves to it.
func BuiltinUpdate() (RootUpdate, error) { return ParseRootUpdate(builtinRoot) }

// Builtin is the root this Stowage carries.
var Builtin = sync.OnceValues(func() (*Root, error) {
	u, err := BuiltinUpdate()
	if err != nil {
		return nil, fmt.Errorf("the Sigstore root this program carries: %w", err)
	}
	r, err := OpenRoot(u)
	if err != nil {
		return nil, fmt.Errorf("the Sigstore root this program carries: %w", err)
	}
	return r, nil
})

// OpenRoot is u's root, its first root.json trusted as it is: for the root a program carries, never
// one read from a registry (Update).
func OpenRoot(u RootUpdate) (*Root, error) {
	if len(u.Roots) == 0 {
		return nil, errors.New("no root.json")
	}
	return (&Root{raw: u.Roots[0]}).update(u)
}

// errNotNewer is an update that holds nothing later than the root it is applied to.
var errNotNewer = errors.New("no later than the root already trusted")

// Update is the root u moves r to: each root.json after r's signed by the one before it and by
// itself, targets.json by the last one, trusted_root.json named in it. No date is checked: what an
// install reads offline cannot prove that it is the latest, and Sigstore's files expire within
// months of a release that stays installable. An older file than r's is refused instead, so what
// Sigstore withdrew before r does not come back.
func (r *Root) Update(u RootUpdate) (*Root, error) {
	n, err := r.update(u)
	if err != nil {
		return nil, err
	}
	if n.version == r.version && n.targets == r.targets {
		return nil, errNotNewer
	}
	return n, nil
}

func (r *Root) update(u RootUpdate) (*Root, error) {
	tm, err := trustedmetadata.New(r.raw)
	if err != nil {
		return nil, fmt.Errorf("root.json: %w", err)
	}
	raw := r.raw
	for _, b := range u.Roots {
		m, err := metadata.Root().FromBytes(b)
		if err != nil {
			return nil, fmt.Errorf("root.json: %w", err)
		}
		if m.Signed.Version <= tm.Root.Signed.Version {
			continue
		}
		if _, err := tm.UpdateRoot(b); err != nil {
			return nil, fmt.Errorf("root.json version %d after version %d: %w", m.Signed.Version, tm.Root.Signed.Version, err)
		}
		raw = b
	}
	t, err := metadata.Targets().FromBytes(u.Targets)
	if err != nil {
		return nil, fmt.Errorf("targets.json: %w", err)
	}
	if err := tm.Root.VerifyDelegate(metadata.TARGETS, t); err != nil {
		return nil, fmt.Errorf("targets.json: %w", err)
	}
	if t.Signed.Version < r.targets {
		return nil, fmt.Errorf("targets.json version %d is older than the one trusted, %d", t.Signed.Version, r.targets)
	}
	f, ok := t.Signed.Targets[trustedRootTarget]
	if !ok {
		return nil, fmt.Errorf("targets.json names no %s", trustedRootTarget)
	}
	if err := f.VerifyLengthHashes(u.TrustedRoot); err != nil {
		return nil, fmt.Errorf("%s: %w", trustedRootTarget, err)
	}
	tr, err := root.NewTrustedRootFromJSON(u.TrustedRoot)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", trustedRootTarget, err)
	}
	// The certificate's own log of issue, the time of the signature, and the signature's log entry:
	// each is proven by the bundle, none asked of Sigstore.
	v, err := verify.NewVerifier(tr, verify.WithSignedCertificateTimestamps(1), verify.WithSignedTimestamps(1), verify.WithTransparencyLog(1))
	if err != nil {
		return nil, err
	}
	return &Root{raw: raw, version: tm.Root.Signed.Version, targets: t.Signed.Version, verifier: v, Material: tr}, nil
}
