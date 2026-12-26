package install

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/testutil"
	"github.com/norvexlabs/stowage/internal/testutil/sigstoretest"
)

// Every read of a release manifest takes a workflow's signature from that release's own tag
// alone: the manifest of 1.0.0, signed from another release's tag, is unsigned.
func TestAManifestIsSignedFromItsOwnTag(t *testing.T) {
	s := sigstoretest.New(t)
	roots, targets, trustedRoot := s.Files()
	root, err := sigverify.OpenRoot(sigverify.RootUpdate{Roots: roots, Targets: targets, TrustedRoot: trustedRoot})
	if err != nil {
		t.Fatal(err)
	}
	newVerifier = func(e map[string][]byte) (*sigverify.Verifier, error) { return sigverify.NewWithRoot(e, root) }
	t.Cleanup(func() { newVerifier = sigverify.New })
	id, err := identity.New(identity.Identity{Issuer: identity.GitHubIssuer, Repository: "acme/hello", RepositoryID: 101, OwnerID: 7, Workflow: "release.yml", Tag: "v{v}"})
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string][]byte{"github-workflow.json": id.Encode()}
	trust, err := trusted("this install", keys)
	if err != nil {
		t.Fatal(err)
	}
	for tag, signed := range map[string]bool{"v1.0.0": true, "v0.9.0": false} {
		srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
		t.Cleanup(srv.Close)
		c, prefix := registry.New(authn.NewMultiKeychain()), strings.TrimPrefix(srv.URL, "http://")+"/acme/notes"
		m := &release.Manifest{SchemaVersion: release.SchemaVersion, Name: "notes", ShortName: "notes", Inputs: "x", ReleaseSeq: 1, Scheme: release.Scheme{Provider: "semver"}, ProjectVersion: "1.0.0", Revision: 1, Channel: "stable", Tag: "1.0.0", Artifacts: release.Artifacts{Installer: "sha256:" + strings.Repeat("a", 64)}}
		ref, err := c.Tag(prefix+"/notes-release", m.Tag)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := m.Encode()
		if err != nil {
			t.Fatal(err)
		}
		h, err := c.PutArtifact(context.Background(), ref, registry.Artifact{Type: release.MediaType, Data: raw})
		if err != nil {
			t.Fatal(err)
		}
		d := ref.Context().Digest(h.String())
		st, _ := json.Marshal(map[string]any{"_type": "https://in-toto.io/Statement/v1", "predicateType": sigverify.SignPredicate, "predicate": map[string]any{},
			"subject": []any{map[string]any{"digest": map[string]string{"sha256": h.Hex}}}})
		testutil.PushBundle(t, d, s.Bundle(sigstoretest.Run(tag), st), sigverify.SignPredicate, time.Now())

		if err := checkSigned(context.Background(), c, ref.Context(), h, m, trust); (err == nil) != signed || (!signed && !errors.Is(err, sigverify.ErrUnsigned)) {
			t.Errorf("signed from %s, an install: %v", tag, err)
		}
		want, _ := KeyID(id.Encode())
		if by, err := signer(context.Background(), c, d, m, keys); (by == want && err == nil) != signed {
			t.Errorf("signed from %s, resolve: %q %v", tag, by, err)
		}
		_, err = publishedInstaller(context.Background(), &auditSource{c: c, prefix: prefix, m: m, trust: trust})
		if (err == nil) != signed || (!signed && !errors.Is(err, sigverify.ErrUnsigned)) {
			t.Errorf("signed from %s, an audit: %v", tag, err)
		}
	}
}
