package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/keyless"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sigverify"
)

// Workflow signs with the identity of the GitHub Actions run stowage is in (cosign-keyless).
type Workflow struct {
	ID       identity.Identity
	Service  *keyless.Service
	Tokens   *keyless.Tokens
	Registry *registry.Client
}

// NewWorkflow is the run's Workflow for id, refused when no install would trust what this run
// signs: checked before anything is written.
func NewWorkflow(ctx context.Context, id identity.Identity, tokens *keyless.Tokens, reg *registry.Client, fetch func(context.Context) (*keyless.Service, error)) (*Workflow, error) {
	w := &Workflow{ID: id, Tokens: tokens, Registry: reg}
	c, err := w.claims(ctx)
	if err != nil {
		return nil, err
	}
	// The release, and so its one tag, is told later (Releases): any tag of the form here.
	tag := c.Tag()
	if !id.OwnTag(tag) {
		tag = id.Tag
	}
	if err := c.Match(id, tag); err != nil {
		return nil, err
	}
	if w.Service, err = fetch(ctx); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Workflow) claims(ctx context.Context) (keyless.Claims, error) {
	t, err := w.Tokens.Token(ctx)
	if err != nil {
		return keyless.Claims{}, err
	}
	return keyless.ParseClaims(t)
}

// Releases refuses a run on another tag than the release's own: installs take the manifest of
// version v, revision revision, from that tag alone.
func (w *Workflow) Releases(ctx context.Context, v string, revision int) error {
	c, err := w.claims(ctx)
	if err != nil {
		return err
	}
	return c.Match(w.ID, w.ID.GitTag(v, revision))
}

// Attest signs, as an in-toto statement about d, the predicate of type predicateType, and attaches
// it to d as cosign does, after the way to the Sigstore root it verifies under: a signature an
// install finds is one it has the root of.
func (w *Workflow) Attest(ctx context.Context, d name.Digest, predicateType string, predicate []byte) error {
	st, err := json.Marshal(map[string]any{
		"_type":         "https://in-toto.io/Statement/v1",
		"subject":       []any{map[string]any{"digest": map[string]string{"sha256": strings.TrimPrefix(d.DigestStr(), "sha256:")}}},
		"predicateType": predicateType,
		"predicate":     json.RawMessage(predicate),
	})
	if err != nil {
		return fmt.Errorf("the %s of %s: %w", predicateType, d, err)
	}
	on, err := w.Registry.Get(ctx, d)
	if err != nil {
		return err
	}
	if on == nil {
		return fmt.Errorf("%s is not in the registry", d)
	}
	subject := &v1.Descriptor{MediaType: on.MediaType, Digest: on.Digest, Size: on.Size}
	b, err := w.Service.Bundle(ctx, st, w.Tokens.Token)
	if err != nil {
		return err
	}
	root, err := w.Service.Update.Encode()
	if err != nil {
		return err
	}
	if _, err := w.Registry.PushArtifact(ctx, d.Context(), registry.Artifact{Type: sigverify.RootMediaType, Data: root, Subject: subject}); err != nil {
		return err
	}
	_, err = w.Registry.PushArtifact(ctx, d.Context(), registry.Artifact{Type: sigverify.BundleType, Data: b, Subject: subject, Annotations: sigverify.BundleAnnotations(predicateType, time.Now())})
	return err
}

// errReadOnly is a signer made for a command that writes nothing.
var errReadOnly = errors.New("signing: no private key (a read-only command cannot sign)")
