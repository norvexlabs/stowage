package install

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// KeyID is what `openssl pkey -pubin -outform DER | sha256sum` prints of a key cosign made.
func TestKeyIDIsOpenSSLs(t *testing.T) {
	t.Parallel()
	key := `-----BEGIN PUBLIC KEY-----
MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE1aSGRYSsm00m0plxNItsWX1hVGrU
2XiW4gMscUGh74rr7cNS8lOVC1OZCM78bjBVbt5UcYYWAHuGYjbCxDGZaA==
-----END PUBLIC KEY-----
`
	if id, err := KeyID([]byte(key)); err != nil || id != "sha256:e7574300e46b21d63abd63b4c38d04842eaf1342ff6c15c4f8fd5f1de6ddfa33" {
		t.Errorf("%q %v", id, err)
	}
	if _, err := KeyID([]byte("not a key")); err == nil {
		t.Error("not a key: no error")
	}
	id, err := identity.New(identity.Identity{Issuer: identity.GitHubIssuer, Repository: "acme/hello", RepositoryID: 101, OwnerID: 7, Workflow: "release.yml", Tag: "v{v}"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := KeyID(id.Encode()); err != nil || got != "https://github.com/acme/hello/.github/workflows/release.yml@refs/tags/v{v}" {
		t.Errorf("a workflow: %q %v", got, err)
	}
	if _, err := KeyID([]byte(`{"kind":"other"}`)); err == nil {
		t.Error("an identity of another kind: no error")
	}
}

// brokenReferrer is a registry listing, beside the real referrers, one signature whose read fails.
type brokenReferrer struct{ *registry.Client }

var errBrokenRead = errors.New("read failed")

func (b brokenReferrer) Referrers(ctx context.Context, d name.Digest, t types.MediaType) ([]v1.Descriptor, error) {
	refs, err := b.Client.Referrers(ctx, d, t)
	h := v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("e", 64)}
	return append(refs, v1.Descriptor{MediaType: t, Digest: h, Size: 1}), err
}

func (b brokenReferrer) GetArtifact(ctx context.Context, ref name.Reference, want types.MediaType) (*registry.Artifact, v1.Hash, error) {
	if strings.HasSuffix(ref.Identifier(), strings.Repeat("e", 64)) {
		return nil, v1.Hash{}, errBrokenRead
	}
	return b.Client.GetArtifact(ctx, ref, want)
}

// signer names the key that signed even when another key, tried first, cannot tell (a referrer
// not read); with no key verifying, that failure is the answer, never a key.
func TestSignerTriesEveryKey(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	c := registry.New(authn.NewMultiKeychain())
	ref, err := c.Tag(strings.TrimPrefix(srv.URL, "http://")+"/acme/notes/notes-release", "1.0.0-stable-1")
	if err != nil {
		t.Fatal(err)
	}
	h, err := c.PutArtifact(context.Background(), ref, registry.Artifact{Type: release.MediaType, Data: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	d := ref.Context().Digest(h.String())
	signed, other := testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	signed.Sign(t, d)
	keys := map[string][]byte{"a.pub": other.PEM, "b.pub": signed.PEM} // a, which did not sign, first
	want, err := KeyID(signed.PEM)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := signer(context.Background(), brokenReferrer{c}, d, &release.Manifest{ProjectVersion: "1.0.0", Revision: 1}, keys); err != nil || got != want {
		t.Errorf("got %q %v, want %s", got, err, want)
	}
	if got, err := signer(context.Background(), brokenReferrer{c}, d, &release.Manifest{ProjectVersion: "1.0.0", Revision: 1}, map[string][]byte{"a.pub": other.PEM}); !errors.Is(err, errBrokenRead) || got != "" {
		t.Errorf("no key verifying: got %q %v", got, err)
	}
}
