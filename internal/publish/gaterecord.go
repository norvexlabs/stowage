package publish

import (
	"context"
	"errors"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/sbom"
)

// gateRecord is the newest gate record of d (a release's installer) a trusted key attested; nil
// when none did.
func (p *Publisher) gateRecord(ctx context.Context, d name.Digest) ([]byte, error) {
	doc, err := p.Signer.Newest(ctx, d, GateKind)
	if errors.Is(err, ErrNoAttestation) {
		return nil, nil
	}
	return doc, err
}

// recordGate attests the gate a release passed, policy judged at the ship's time and published
// past it for override (none: it passed), on its installer's index d by each signing key whose
// newest record of d is not the same (attestEach): an unchanged release shipped again under the
// same gate adds none, and one shipped under a renewed allowance or a new override reaches its
// readers without a new revision.
func (p *Publisher) recordGate(ctx context.Context, d name.Digest, policy sbom.Policy, override string) error {
	doc, err := sbom.MakeGate(policy, override, p.Now())
	if err != nil {
		return err
	}
	return p.attestEach(ctx, d, GateKind, doc, sbom.SameGate)
}
