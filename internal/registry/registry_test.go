package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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

	"github.com/norvexlabs/stowage/internal/spec"
)

const kind = "application/vnd.example.test.v1+json"

func serve(t *testing.T, wrap func(http.Handler) http.Handler) string {
	t.Helper()
	var h http.Handler = ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func TestArtifactRoundTripAndMisses(t *testing.T) {
	host := serve(t, nil)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	tag, _ := c.Tag(host+"/p/rel", "1")
	d, err := c.PutArtifact(ctx, tag, Artifact{Type: kind, Data: []byte(`{"a":1}`), Annotations: map[string]string{InputsAnnotation: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	a, got, err := c.GetArtifact(ctx, tag, kind)
	if err != nil || a == nil {
		t.Fatalf("%v %v", a, err)
	}
	if want, err := a.Digest(); err != nil || want != d {
		t.Fatalf("digest computed %s %v, pushed %s", want, err, d)
	}
	if got != d || string(a.Data) != `{"a":1}` || a.Annotations[InputsAnnotation] != "x" {
		t.Fatalf("round trip: %s %s %q %v", got, d, a.Data, a.Annotations)
	}
	if _, _, err := c.GetArtifact(ctx, tag, "application/other"); err == nil {
		t.Fatal("read an artifact of another type")
	}
	// A retired tag reads as absent, unless the retired artifact itself is asked for.
	r, err := c.PutArtifact(ctx, tag, Retired())
	if err != nil {
		t.Fatal(err)
	}
	if a, _, err := c.GetArtifact(ctx, tag, kind); a != nil || err != nil {
		t.Fatalf("retired tag: %v %v", a, err)
	}
	// Only a tag holding the retired artifact itself: not its digest, nor another of its type.
	if _, _, err := c.GetArtifact(ctx, tag.Context().Digest(r.String()), kind); err == nil {
		t.Fatal("read the retired artifact by digest as absent")
	}
	like, _ := c.Tag(host+"/p/rel", "like")
	if _, err := c.PutArtifact(ctx, like, Artifact{Type: RetiredMediaType, Data: []byte(`{"a":1}`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.GetArtifact(ctx, like, kind); err == nil {
		t.Fatal("read another artifact of the retired type as absent")
	}
	if a, _, err := c.GetArtifact(ctx, tag, RetiredMediaType); err != nil || a == nil || string(a.Data) != "{}" {
		t.Fatalf("the retired artifact: %v %v", a, err)
	}
	missing, _ := c.Tag(host+"/p/rel", "2")
	if a, _, err := c.GetArtifact(ctx, missing, kind); a != nil || err != nil {
		t.Fatalf("missing tag: %v %v", a, err)
	}
	img, _ := random.Image(32, 1)
	it, _ := c.Tag(host+"/p/rel", "img")
	if err := c.WriteImage(ctx, it, img); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.GetArtifact(ctx, it, kind); err == nil {
		t.Fatal("read an image as an artifact")
	}
	unknown, _ := c.Repo(host + "/nobody/here")
	if tags, err := c.Tags(ctx, unknown); err != nil || len(tags) != 0 {
		t.Fatalf("unknown repo: %v %v", tags, err)
	}
	if err := c.DeleteTag(ctx, missing); err != nil {
		t.Fatalf("deleting a missing tag: %v", err)
	}
}

// On a registry without the referrers API the fallback index is the pushing client's, and an
// entry may carry its manifest's config type in place of its artifact type: such an entry is
// listed, and the manifest's own type decides.
func TestReferrersOfAFallbackIndexAreReadByTheManifestsOwnType(t *testing.T) {
	host := serve(t, nil) // no referrers API: the tag fallback
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	repo, _ := c.Repo(host + "/p/app")
	img, _ := random.Image(32, 1)
	it, _ := c.Tag(host+"/p/app", "1")
	if err := c.WriteImage(ctx, it, img); err != nil {
		t.Fatal(err)
	}
	subject, _ := img.Digest()
	push := func(typ types.MediaType, n string) name.Digest {
		d, err := c.PushArtifact(ctx, repo, Artifact{Type: typ, Data: []byte(`{"n":"` + n + `"}`)})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	listed := push(kind, "listed")  // listed with its own type
	configT := push(kind, "config") // listed with its config's type
	untyped := push(kind, "none")   // listed with no type
	other := push("application/other", "other")
	posing := push("application/other", "posing") // another type, listed with the config's type
	entry := func(d name.Digest, at types.MediaType) map[string]any {
		return map[string]any{"mediaType": types.OCIManifestSchema1, "digest": d.DigestStr(), "size": 1, "artifactType": at}
	}
	body, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": types.OCIImageIndex, "manifests": []any{
		entry(listed, kind), entry(configT, EmptyMediaType), entry(untyped, ""), entry(other, "application/other"), entry(posing, EmptyMediaType),
	}})
	fallback, _ := c.Tag(host+"/p/app", strings.Replace(subject.String(), ":", "-", 1))
	if err := remote.Put(fallback, rawManifest{body, types.OCIImageIndex}, c.opts(ctx)...); err != nil {
		t.Fatal(err)
	}
	refs, err := c.Referrers(ctx, repo.Digest(subject.String()), kind)
	if err != nil {
		t.Fatal(err)
	}
	var read []string
	for _, r := range refs {
		a, _, err := c.GetArtifact(ctx, repo.Digest(r.Digest.String()), kind)
		switch {
		case errors.Is(err, ErrNotArtifact):
		case err != nil || a == nil:
			t.Fatalf("%s: %v %v", r.Digest, a, err)
		default:
			read = append(read, "sha256:"+r.Digest.Hex)
		}
	}
	want := listed.DigestStr() + " " + configT.DigestStr() + " " + untyped.DigestStr()
	if listed == configT || configT == untyped || len(refs) != 4 || strings.Join(read, " ") != want {
		t.Fatalf("listed %d, read %v; want 4 listed and %s read", len(refs), read, want)
	}
	if all, err := c.Referrers(ctx, repo.Digest(subject.String()), ""); err != nil || len(all) != 5 {
		t.Fatalf("of every type: %d listed, %v; want 5", len(all), err)
	}
}

// A blob served with other bytes than its digest is refused.
func TestArtifactBlobTamperingIsRefused(t *testing.T) {
	tamper := false
	host := serve(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if tamper && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
				_, _ = w.Write([]byte(`{"a":2}`))
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	tag, _ := c.Tag(host+"/p/rel", "1")
	if _, err := c.PutArtifact(ctx, tag, Artifact{Type: kind, Data: []byte(`{"a":1}`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.GetArtifact(ctx, tag, kind); err != nil {
		t.Fatalf("positive control: %v", err)
	}
	tamper = true
	if _, _, err := c.GetArtifact(ctx, tag, kind); err == nil {
		t.Fatal("tampered blob accepted")
	}
}

// A manifest whose digest the registry asserts in a header (go-containerregistry trusts it for a
// schema 1 media type) is refused unless it is its content's: a signature checked on the digest
// must cover the bytes read.
func TestADigestNotTheContentsIsRefused(t *testing.T) {
	var swap atomic.Pointer[[2]string] // tag 1 served with tag 2's body under tag 1's digest
	host := serve(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if sw := swap.Load(); sw != nil && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/manifests/1") {
				w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v1+prettyjws")
				w.Header().Set("Docker-Content-Digest", sw[0])
				_, _ = w.Write([]byte(sw[1]))
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	one, _ := c.Tag(host+"/p/rel", "1")
	two, _ := c.Tag(host+"/p/rel", "2")
	d1, err := c.PutArtifact(ctx, one, Artifact{Type: kind, Data: []byte(`{"a":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutArtifact(ctx, two, Artifact{Type: kind, Data: []byte(`{"a":2}`)}); err != nil {
		t.Fatal(err)
	}
	if _, got, err := c.GetArtifact(ctx, one, kind); err != nil || got != d1 {
		t.Fatalf("positive control: %s %v", got, err)
	}
	d, _ := c.Get(ctx, two)
	swap.Store(&[2]string{d1.String(), string(d.Manifest)})
	if _, got, err := c.GetArtifact(ctx, one, kind); err == nil || !strings.Contains(err.Error(), "whose content is") {
		t.Fatalf("another manifest accepted under %s: %v", got, err)
	}
}

func TestRetagAndDeleteTagKeepOtherTags(t *testing.T) {
	host := serve(t, nil)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	img, _ := random.Image(32, 1)
	a, _ := c.Tag(host+"/p/img", "a")
	b, _ := c.Tag(host+"/p/img", "b")
	if err := c.WriteImage(ctx, a, img); err != nil {
		t.Fatal(err)
	}
	d, _ := img.Digest()
	dg, _ := c.Digest(host+"/p/img", d.String())
	if err := c.Retag(ctx, dg, b); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteTag(ctx, a); err != nil {
		t.Fatal(err)
	}
	if h, _ := c.Head(ctx, a); h != nil {
		t.Fatal("tag a survived")
	}
	if h, _ := c.Head(ctx, b); h == nil || h.Digest != d {
		t.Fatal("deleting tag a removed tag b")
	}
}

func TestKeychain(t *testing.T) {
	env := map[string]string{"PUSH": "s3cret"}
	get := func(k string) string { return env[k] }
	tok := spec.Provider{Name: "token", Config: map[string]any{"user": "publisher", "token_env": "PUSH"}}
	kc, err := Keychain(tok, get)
	if err != nil {
		t.Fatal(err)
	}
	reg, _ := name.NewRegistry("registry.example")
	a, _ := kc.Resolve(reg)
	cfg, _ := a.Authorization()
	if cfg.Username != "publisher" || cfg.Password != "s3cret" {
		t.Fatalf("token auth: %+v", cfg)
	}
	delete(env, "PUSH")
	if _, err := Keychain(tok, get); err == nil || !strings.Contains(err.Error(), "PUSH is not set") {
		t.Fatalf("unset token: %v", err)
	}
	none, err := Keychain(spec.Provider{Name: "none"}, get)
	if err != nil {
		t.Fatal(err)
	}
	if a, _ := none.Resolve(reg); a != authn.Anonymous {
		t.Fatal("none is not anonymous")
	}
	dir := t.TempDir()
	if err := writeFile(dir+"/config.json", `{"auths":{"registry.example":{"auth":"dTpw"}}}`); err != nil {
		t.Fatal(err)
	}
	dc, err := Keychain(spec.Provider{Name: "docker-config", Config: map[string]any{"config": dir}}, get)
	if err != nil {
		t.Fatal(err)
	}
	a, err = dc.Resolve(reg)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ = a.Authorization()
	if cfg.Username != "u" || cfg.Password != "p" {
		t.Fatalf("docker-config auth: %+v", cfg)
	}
	other, _ := name.NewRegistry("elsewhere.example")
	if a, err := dc.Resolve(other); err != nil || a != authn.Anonymous {
		t.Fatalf("docker-config without an entry: %v %v, want anonymous", a, err)
	}
	if err := writeFile(dir+"/config.json", `{"auths":{"https://index.docker.io/v1/":{"auth":"dTpw"}}}`); err != nil {
		t.Fatal(err)
	}
	hub, _ := name.NewRegistry("docker.io")
	a, err = dc.Resolve(hub)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, _ = a.Authorization(); cfg.Username != "u" {
		t.Fatalf("docker hub credentials from docker login not found: %+v", cfg)
	}
}

func writeFile(p, s string) error { return os.WriteFile(p, []byte(s), 0o600) }

func TestArtifactSizeCapBothSides(t *testing.T) {
	host := serve(t, nil)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	maxArtifactBlob = 8
	t.Cleanup(func() { maxArtifactBlob = MaxArtifactBlob })
	at, _ := c.Tag(host+"/p/rel", "at")
	over, _ := c.Tag(host+"/p/rel", "over")
	if _, err := c.PutArtifact(ctx, at, Artifact{Type: kind, Data: []byte("12345678")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.PutArtifact(ctx, over, Artifact{Type: kind, Data: []byte("123456789")}); err != nil {
		t.Fatal(err)
	}
	if a, _, err := c.GetArtifact(ctx, at, kind); err != nil || a == nil {
		t.Fatalf("a blob at the cap was refused: %v", err)
	}
	if _, _, err := c.GetArtifact(ctx, over, kind); err == nil || !strings.Contains(err.Error(), "exceeds 8") {
		t.Fatalf("a blob over the cap: %v", err)
	}
}

func TestPlainHTTPOnlyToTheLoopback(t *testing.T) {
	var reached []string
	next := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reached = append(reached, r.URL.String())
		return &http.Response{StatusCode: 200, Body: http.NoBody, Request: r}, nil
	})
	c := New(authn.DefaultKeychain, WithTransport(next))
	for _, u := range []string{"http://127.0.0.1:5000/v2/", "http://localhost:5000/v2/", "http://[::1]:5000/v2/", "https://10.0.0.5:5000/v2/"} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		if _, err := c.rt.RoundTrip(req); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
	for _, u := range []string{"http://10.0.0.5:5000/v2/", "http://registry.local/v2/", "http://registry.example/v2/"} {
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		if _, err := c.rt.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "refusing plain HTTP") {
			t.Errorf("%s: %v", u, err)
		}
	}
	if len(reached) != 4 {
		t.Fatalf("reached %v", reached)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNotFoundOnlyForAnAbsentReference(t *testing.T) {
	head := &http.Request{Method: http.MethodHead}
	get := &http.Request{Method: http.MethodGet}
	for _, c := range []struct {
		err  error
		want bool
	}{
		{&transport.Error{StatusCode: 404, Request: head}, true},
		{&transport.Error{StatusCode: 404, Request: get, Errors: []transport.Diagnostic{{Code: transport.ManifestUnknownErrorCode}}}, true},
		{&transport.Error{StatusCode: 404, Request: get, Errors: []transport.Diagnostic{{Code: transport.NameUnknownErrorCode}}}, true},
		{&transport.Error{StatusCode: 404, Request: get, Errors: []transport.Diagnostic{{Code: transport.DeniedErrorCode}}}, false},
		{&transport.Error{StatusCode: 404, Request: get}, false},
		{&transport.Error{StatusCode: 401, Request: head}, false},
		{errors.New("boom"), false},
	} {
		if got := NotFound(c.err); got != c.want {
			t.Errorf("%v: got %v", c.err, got)
		}
	}
}

func TestPlatformImageRefusesAnotherPlatform(t *testing.T) {
	host := serve(t, nil)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	for arch, ok := range map[string]bool{"amd64": true, "arm64": false} {
		img, _ := random.Image(32, 1)
		cf, _ := img.ConfigFile()
		cf = cf.DeepCopy()
		cf.OS, cf.Architecture = "linux", arch
		img, _ = mutate.ConfigFile(img, cf)
		tag, _ := c.Tag(host+"/p/img", arch)
		if err := c.WriteImage(ctx, tag, img); err != nil {
			t.Fatal(err)
		}
		d, _ := img.Digest()
		ref, _ := c.Digest(host+"/p/img", d.String())
		m, cfg, err := c.PlatformImage(ctx, ref, v1.Platform{OS: "linux", Architecture: "amd64"})
		want, _ := img.ConfigName()
		if ok && (err != nil || m != d || cfg != want) {
			t.Fatalf("amd64: %v %s %s", err, m, cfg)
		}
		if !ok && (err == nil || !strings.Contains(err.Error(), "linux/arm64 image, not linux/amd64")) {
			t.Fatalf("arm64 accepted as amd64: %v", err)
		}
	}
}

// An index resolves to its entry for the platform asked, whose config must say so too; one without
// that platform is refused, naming those it has.
func TestImageForPicksTheIndexEntryOfItsPlatform(t *testing.T) {
	host := serve(t, nil)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	entry := func(os, arch string) v1.Image {
		img, _ := random.Image(32, 1)
		cf, _ := img.ConfigFile()
		cf = cf.DeepCopy()
		cf.OS, cf.Architecture = os, arch
		img, _ = mutate.ConfigFile(img, cf)
		return img
	}
	amd, arm, mac := entry("linux", "amd64"), entry("linux", "arm64"), entry("darwin", "arm64")
	idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
		mutate.IndexAddendum{Add: amd, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
		// The descriptor says darwin/amd64, the image's config darwin/arm64: refused.
		mutate.IndexAddendum{Add: mac, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "darwin", Architecture: "amd64"}}})
	h, _ := idx.Digest()
	ref, _ := c.Digest(host+"/p/installer", h.String())
	if err := c.WriteIndex(ctx, ref, idx); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]v1.Image{"linux/amd64": amd, "linux/arm64": arm} {
		pl, _ := v1.ParsePlatform(p)
		img, err := c.ImageFor(ctx, ref, *pl)
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		got, _ := img.Digest()
		if w, _ := want.Digest(); got != w {
			t.Fatalf("%s: %s, want %s", p, got, w)
		}
	}
	if _, err := c.ImageFor(ctx, ref, v1.Platform{OS: "windows", Architecture: "amd64"}); err == nil ||
		!strings.Contains(err.Error(), "has no image for windows/amd64 (it has linux/amd64, linux/arm64, darwin/amd64)") {
		t.Fatalf("a platform the index lacks: %v", err)
	}
	if _, err := c.ImageFor(ctx, ref, v1.Platform{OS: "darwin", Architecture: "amd64"}); err == nil || !strings.Contains(err.Error(), "is a darwin/arm64 image, not darwin/amd64") {
		t.Fatalf("an entry whose config names another platform: %v", err)
	}
	entries, index, err := c.Platforms(ctx, ref)
	if err != nil || !index || len(entries) != 3 || entries[1].Platform.Architecture != "arm64" {
		t.Fatalf("platforms: %v %v %v", entries, index, err)
	}
	if d, _ := arm.Digest(); entries[1].Digest != d {
		t.Fatalf("the arm64 entry: %s", entries[1].Digest)
	}
	// An image is no index.
	ad, _ := amd.Digest()
	if entries, index, err := c.Platforms(ctx, ref.Context().Digest(ad.String())); err != nil || index || entries != nil {
		t.Fatalf("an image: %v %v %v", entries, index, err)
	}
}

// Labels are read from the image of the platform asked, as ImageFor picks it: an index's entry for
// it, whose config must say so, or an image of it; one of another platform is refused, never read
// for its labels.
func TestLabelsAreTheTargetImages(t *testing.T) {
	host := serve(t, nil)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	labelled := func(os, arch, v string) v1.Image {
		img, _ := random.Image(32, 1)
		cf, _ := img.ConfigFile()
		cf = cf.DeepCopy()
		cf.OS, cf.Architecture = os, arch
		cf.Config.Labels = map[string]string{"which": v}
		img, _ = mutate.ConfigFile(img, cf)
		return img
	}
	target := &v1.Platform{OS: "linux", Architecture: "amd64"}
	arm := v1.Platform{OS: "linux", Architecture: "arm64"}
	put := func(repo string, adds ...mutate.IndexAddendum) name.Digest {
		idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), adds...)
		h, _ := idx.Digest()
		ref, _ := c.Digest(host+"/p/"+repo, h.String())
		if err := c.WriteIndex(ctx, ref, idx); err != nil {
			t.Fatal(err)
		}
		return ref
	}
	good := put("good",
		mutate.IndexAddendum{Add: labelled("linux", "arm64", "arm"), Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
		mutate.IndexAddendum{Add: labelled(target.OS, target.Architecture, "target"), Descriptor: v1.Descriptor{Platform: target}})
	if l, err := c.Labels(ctx, good, *target); err != nil || l["which"] != "target" {
		t.Fatalf("the index's target image: %v %v", l, err)
	}
	if l, err := c.Labels(ctx, good, arm); err != nil || l["which"] != "arm" {
		t.Fatalf("the index's linux/arm64 image: %v %v", l, err)
	}
	// The entry says the target, its config another platform.
	lying := put("lying", mutate.IndexAddendum{Add: labelled("linux", "arm64", "arm"), Descriptor: v1.Descriptor{Platform: target}})
	if l, err := c.Labels(ctx, lying, *target); !errors.Is(err, ErrNoPlatform) {
		t.Fatalf("an entry of another platform: %v %v", l, err)
	}
	// An image of another platform alone.
	other := labelled("linux", "arm64", "arm")
	h, _ := other.Digest()
	ref, _ := c.Digest(host+"/p/other", h.String())
	if err := remote.Write(ref, other); err != nil {
		t.Fatal(err)
	}
	if l, err := c.Labels(ctx, ref, *target); !errors.Is(err, ErrNoPlatform) {
		t.Fatalf("an image of another platform: %v %v", l, err)
	}
}

// Platforms match as an OCI client matches them: an unset variant asked takes any (an upstream
// pin of an amd64 image built for v2, alone or in an index), the architecture must match, and a
// variant asked must match.
func TestImageForMatchesAVariantOnlyWhenOneIsAsked(t *testing.T) {
	host := serve(t, nil)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	image := func(arch, variant string) v1.Image {
		img, _ := random.Image(32, 1)
		cf, _ := img.ConfigFile()
		cf = cf.DeepCopy()
		cf.OS, cf.Architecture, cf.Variant = "linux", arch, variant
		img, _ = mutate.ConfigFile(img, cf)
		return img
	}
	v2, arm := image("amd64", "v2"), image("arm64", "v8")
	idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex),
		mutate.IndexAddendum{Add: arm, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}}},
		mutate.IndexAddendum{Add: v2, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64", Variant: "v2"}}})
	h, _ := idx.Digest()
	ref, _ := c.Digest(host+"/p/up", h.String())
	if err := c.WriteIndex(ctx, ref, idx); err != nil {
		t.Fatal(err)
	}
	d2, _ := v2.Digest()
	one, _ := c.Digest(host+"/p/up", d2.String())
	amd := v1.Platform{OS: "linux", Architecture: "amd64"}
	for what, r := range map[string]name.Digest{"the index": ref, "the image": one} {
		img, err := c.ImageFor(ctx, r, amd)
		if err != nil {
			t.Fatalf("%s for linux/amd64: %v", what, err)
		}
		if got, _ := img.Digest(); got != d2 {
			t.Fatalf("%s for linux/amd64: %s", what, got)
		}
		if _, err := c.ImageFor(ctx, r, v1.Platform{OS: "linux", Architecture: "amd64", Variant: "v3"}); err == nil {
			t.Fatalf("%s: a v2 image taken for linux/amd64/v3", what)
		}
		if _, err := c.ImageFor(ctx, r, v1.Platform{OS: "linux", Architecture: "riscv64"}); err == nil {
			t.Fatalf("%s: taken for linux/riscv64", what)
		}
	}
	if _, err := c.ImageFor(ctx, one, v1.Platform{OS: "linux", Architecture: "amd64", Variant: "v3"}); err == nil ||
		!strings.Contains(err.Error(), "is a linux/amd64/v2 image, not linux/amd64/v3") {
		t.Fatalf("a variant asked: %v", err)
	}
	if _, _, err := c.PlatformImage(ctx, one, amd); err != nil {
		t.Fatalf("an upstream pin of a v2 image: %v", err)
	}
}

func TestGetLayerReadsTheOneLayerOfAManifestByDigest(t *testing.T) {
	var lie []byte // the manifest served for any manifest read, when set
	host := serve(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if lie != nil && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") {
				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				_, _ = w.Write(lie)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	repo, _ := c.Repo(host + "/p/charts/x")
	put := func(m Manifest) name.Digest {
		t.Helper()
		h, err := c.PutManifest(ctx, repo, m, nil)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Digest(h.String())
	}
	cfg, content := Blob{MediaType: "cfg", Data: []byte("{}")}, Blob{MediaType: "tgz", Data: []byte("12345678")}
	ok := put(Manifest{Config: cfg, Layers: []Blob{content}})
	if data, err := c.GetLayer(ctx, ok, "cfg", "tgz", 8); err != nil || string(data) != "12345678" {
		t.Fatalf("at the cap: %q %v", data, err)
	}
	if _, err := c.GetLayer(ctx, ok, "cfg", "tgz", 7); err == nil || !strings.Contains(err.Error(), "exceeds 7") {
		t.Errorf("over the cap: %v", err)
	}
	for _, m := range []Manifest{
		{Config: Blob{MediaType: "other", Data: []byte("{}")}, Layers: []Blob{content}},
		{Config: cfg, Layers: []Blob{content, {MediaType: "tgz", Data: []byte("2")}}},
		{Config: cfg, Layers: []Blob{{MediaType: "other", Data: []byte("1")}}},
		{Config: cfg},
	} {
		if _, err := c.GetLayer(ctx, put(m), "cfg", "tgz", 8); err == nil || !strings.Contains(err.Error(), "is not a cfg manifest with one tgz layer") {
			t.Errorf("%+v: %v", m, err)
		}
	}
	missing := repo.Digest("sha256:" + strings.Repeat("0", 64))
	if data, err := c.GetLayer(ctx, missing, "cfg", "tgz", 8); data != nil || err != nil {
		t.Errorf("missing: %q %v", data, err)
	}
	// Another manifest served for the digest asked: refused, though it is well formed.
	other := put(Manifest{Config: cfg, Layers: []Blob{{MediaType: "tgz", Data: []byte("other")}}})
	d, err := c.Get(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	lie = d.Manifest
	if data, err := c.GetLayer(ctx, ok, "cfg", "tgz", 8); err == nil {
		t.Errorf("another manifest accepted: %q", data)
	}
}

// GetPackage takes an artifact of its type whatever its config, and refuses any other.
func TestGetPackageReadsTheZipOfAModulePackage(t *testing.T) {
	host := serve(t, func(h http.Handler) http.Handler { return h })
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	repo, _ := c.Repo(host + "/p/x-opentofu")
	put := func(m Manifest) name.Digest {
		t.Helper()
		h, err := c.PutManifest(ctx, repo, m, nil)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Digest(h.String())
	}
	zip := Blob{MediaType: "archive/zip", Data: []byte("PK")}
	for _, cfg := range []Blob{{MediaType: EmptyMediaType, Data: []byte("{}")}, {MediaType: "other", Data: []byte("{}")}} {
		d := put(Manifest{ArtifactType: "pkg", Config: cfg, Layers: []Blob{zip}})
		if data, err := c.GetPackage(ctx, d, "pkg", "archive/zip", 2); err != nil || string(data) != "PK" {
			t.Fatalf("config %s: %q %v", cfg.MediaType, data, err)
		}
	}
	cfg := Blob{MediaType: EmptyMediaType, Data: []byte("{}")}
	for _, m := range []Manifest{
		{ArtifactType: "other", Config: cfg, Layers: []Blob{zip}},
		{Config: cfg, Layers: []Blob{zip}},
		{ArtifactType: "pkg", Config: cfg, Layers: []Blob{zip, zip}},
		{ArtifactType: "pkg", Config: cfg, Layers: []Blob{{MediaType: "tgz", Data: []byte("PK")}}},
	} {
		if _, err := c.GetPackage(ctx, put(m), "pkg", "archive/zip", 2); err == nil || !strings.Contains(err.Error(), "is not a pkg artifact with one archive/zip layer") {
			t.Errorf("%+v: %v", m, err)
		}
	}
	if _, err := c.GetPackage(ctx, put(Manifest{ArtifactType: "pkg", Config: cfg, Layers: []Blob{zip}}), "pkg", "archive/zip", 1); err == nil || !strings.Contains(err.Error(), "exceeds 1") {
		t.Errorf("over the cap: %v", err)
	}
}

// pushDisk pushes an artifact of one layer data, of type kind, titled title.
func pushDisk(t *testing.T, c *Client, host, title string, data []byte) name.Digest {
	t.Helper()
	repo, _ := c.Repo(host + "/p/disk")
	h, err := c.PutManifest(context.Background(), repo, Manifest{ArtifactType: kind, Config: Blob{MediaType: EmptyMediaType, Data: []byte("{}")},
		Layers: []Blob{{MediaType: kind, Data: data, Annotations: map[string]string{TitleAnnotation: title}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return repo.Digest(h.String())
}

func TestDownloadWritesTheCheckedLayerUnderItsTitle(t *testing.T) {
	var tamper atomic.Bool
	var blobs atomic.Int32
	host := serve(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
				blobs.Add(1)
			}
			if tamper.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
				_, _ = io.WriteString(w, "a tampered disk!")
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	dir := t.TempDir()
	d := pushDisk(t, c, host, "atlas.qcow2", []byte("a qcow2 disk  ..."))
	var seen int64
	p, layer, err := c.Download(ctx, d, kind, kind, dir, "fallback", func(done, total int64) { seen = done })
	if err != nil || p != filepath.Join(dir, "atlas.qcow2") || seen != 17 {
		t.Fatalf("%s %v (progress %d)", p, err, seen)
	}
	if b, _ := os.ReadFile(p); string(b) != "a qcow2 disk  ..." {
		t.Errorf("wrote %q", b)
	}
	if sum := sha256.Sum256([]byte("a qcow2 disk  ...")); layer.String() != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("layer %s is not the file's digest", layer)
	}
	// Fetched again, the file holding the layer is kept: nothing is read but the manifest.
	blobs.Store(0)
	if again, l2, err := c.Download(ctx, d, kind, kind, dir, "fallback", nil); err != nil || again != p || l2 != layer || blobs.Load() != 0 {
		t.Errorf("again: %s %v, %d blob reads", again, err, blobs.Load())
	}
	// A title that is not a plain file name is not taken.
	for _, title := range []string{"../atlas.qcow2", "/etc/x", "..", ""} {
		bad := pushDisk(t, c, host, title, []byte("disk "+title))
		if p, _, err := c.Download(ctx, bad, kind, kind, dir, "fallback-"+strings.Repeat("x", len(title)), nil); err != nil || filepath.Dir(p) != dir || !strings.HasPrefix(filepath.Base(p), "fallback") {
			t.Errorf("title %q: %s %v", title, p, err)
		}
	}
	if _, _, err := c.Download(ctx, d, "application/other", kind, dir, "f", nil); err == nil {
		t.Error("an artifact of another type was taken")
	}
	missing, _ := c.Digest(host+"/p/disk", "sha256:"+strings.Repeat("0", 64))
	if _, _, err := c.Download(ctx, missing, kind, kind, dir, "f", nil); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing: %v", err)
	}
	// A blob that is not the layer's digest is refused, and leaves no file.
	other := pushDisk(t, c, host, "other.qcow2", []byte("an honest disk!!"))
	tamper.Store(true)
	if _, _, err := c.Download(ctx, other, kind, kind, dir, "f", nil); err == nil {
		t.Error("a tampered blob was taken")
	}
	tamper.Store(false)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "other") || strings.HasPrefix(e.Name(), ".other") {
			t.Errorf("left %s", e.Name())
		}
	}
}

func TestDownloadDecompressesAZstdLayerAndChecksItsFile(t *testing.T) {
	t.Parallel()
	var blobs atomic.Int32
	host := serve(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
				blobs.Add(1)
			}
			h.ServeHTTP(w, r)
		})
	})
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	src, dir := t.TempDir(), t.TempDir()
	data := bytes.Repeat([]byte("a raw disk, mostly zeros\x00\x00\x00\x00"), 1<<15)
	path := filepath.Join(src, "atlas.raw")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := ZstdFileBlob(kind, path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	zst, _ := os.ReadFile(path + ".zst")
	if zsum := sha256.Sum256(zst); b.digest.String() != "sha256:"+hex.EncodeToString(zsum[:]) || b.size != int64(len(zst)) || b.path != path+".zst" {
		t.Errorf("blob %s, %d bytes: not the compressed file's", b.digest, b.size)
	}
	if b.MediaType != kind+ZstdSuffix || b.Annotations[TitleAnnotation] != "atlas.raw.zst" || b.Annotations[UncompressedAnnotation] != "sha256:"+hex.EncodeToString(sum[:]) || b.size >= int64(len(data))/10 {
		t.Fatalf("blob %s %v, %d bytes of %d", b.MediaType, b.Annotations, b.size, len(data))
	}
	repo, _ := c.Repo(host + "/p/disk")
	push := func(ann map[string]string) name.Digest {
		t.Helper()
		l := b
		l.Annotations = ann
		h, err := c.PutManifest(ctx, repo, Manifest{ArtifactType: kind, Config: Blob{MediaType: EmptyMediaType, Data: []byte("{}")}, Layers: []Blob{l}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return repo.Digest(h.String())
	}
	d := push(b.Annotations)
	p, h, err := c.Download(ctx, d, kind, kind, dir, "fallback", nil)
	if err != nil || p != filepath.Join(dir, "atlas.raw") || h.String() != b.Annotations[UncompressedAnnotation] {
		t.Fatalf("%s %s %v", p, h, err)
	}
	if got, _ := os.ReadFile(p); !bytes.Equal(got, data) {
		t.Error("not the file decompressed")
	}
	// Fetched again, the decompressed file is kept: no blob is read.
	blobs.Store(0)
	if again, h2, err := c.Download(ctx, d, kind, kind, dir, "fallback", nil); err != nil || again != p || h2 != h || blobs.Load() != 0 {
		t.Errorf("again: %s %v, %d blob reads", again, err, blobs.Load())
	}
	// A file digest the decompressed bytes are not, or none, is refused, and leaves no file.
	other := map[string]string{TitleAnnotation: "other.raw.zst", UncompressedAnnotation: "sha256:" + strings.Repeat("0", 64)}
	if _, _, err := c.Download(ctx, push(other), kind, kind, dir, "f", nil); err == nil || !strings.Contains(err.Error(), "decompressed, the layer is") {
		t.Errorf("a wrong file digest: %v", err)
	}
	if _, _, err := c.Download(ctx, push(map[string]string{TitleAnnotation: "none.raw.zst"}), kind, kind, dir, "f", nil); err == nil || !strings.Contains(err.Error(), UncompressedAnnotation) {
		t.Errorf("no file digest: %v", err)
	}
	// A file size that is none, or is not the decompressed file's, is refused, and leaves no file.
	real := b.Annotations[UncompressedSizeAnnotation]
	for given, want := range map[string]string{"": UncompressedSizeAnnotation, "-1": UncompressedSizeAnnotation, "x": UncompressedSizeAnnotation,
		strconv.Itoa(len(data) - 1): "decompressed, the layer is more than", strconv.Itoa(len(data) + 1): "decompressed, the layer is " + real + " bytes, not"} {
		ann := maps.Clone(b.Annotations)
		ann[TitleAnnotation], ann[UncompressedSizeAnnotation] = "sized.raw.zst", given
		if _, _, err := c.Download(ctx, push(ann), kind, kind, dir, "f", nil); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a file size of %q: %v", given, err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("left %v", entries)
	}
}

// A compressed layer's file size, when it is annotated, refuses another file of its name unread
// and is what the progress counts to; a layer without it is judged by digest and counts its
// compressed bytes.
func TestDownloadReadsACompressedLayersFileSize(t *testing.T) {
	t.Parallel()
	host := serve(t, func(h http.Handler) http.Handler { return h })
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "atlas.raw")
	data := bytes.Repeat([]byte("a raw disk, mostly zeros\x00\x00\x00\x00"), 1<<15)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := ZstdFileBlob(kind, path)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.Annotations[UncompressedSizeAnnotation]; got != strconv.Itoa(len(data)) {
		t.Fatalf("annotated with the size %q, the file has %d bytes", got, len(data))
	}
	repo, _ := c.Repo(host + "/p/disk")
	for name, tc := range map[string]struct {
		sized   bool
		total   int64
		refusal string
	}{
		"with its size":    {true, int64(len(data)), fmt.Sprintf(" (7 bytes, not %d): move it away", len(data))},
		"without its size": {false, b.size, b.Annotations[UncompressedAnnotation] + ": move it away"},
	} {
		t.Run(name, func(t *testing.T) {
			l := b
			l.Annotations = maps.Clone(b.Annotations)
			if !tc.sized {
				delete(l.Annotations, UncompressedSizeAnnotation)
			}
			h, err := c.PutManifest(ctx, repo, Manifest{ArtifactType: kind, Config: Blob{MediaType: EmptyMediaType, Data: []byte("{}")}, Layers: []Blob{l}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			d, dir := repo.Digest(h.String()), t.TempDir()
			var last, total int64
			p, _, err := c.Download(ctx, d, kind, kind, dir, "f", func(done, of int64) {
				if done < last {
					t.Errorf("progress went from %d to %d", last, done)
				}
				last, total = done, of
			})
			if err != nil {
				t.Fatal(err)
			}
			if got, _ := os.ReadFile(p); !bytes.Equal(got, data) {
				t.Error("not the file decompressed")
			}
			if last != tc.total || total != tc.total {
				t.Errorf("progress ended at %d of %d, want %d", last, total, tc.total)
			}
			if err := os.WriteFile(p, []byte("another"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, _, err := c.Download(ctx, d, kind, kind, dir, "f", nil); err == nil || !strings.HasSuffix(err.Error(), tc.refusal) {
				t.Errorf("another file of that name: %v", err)
			}
			if got, _ := os.ReadFile(p); string(got) != "another" {
				t.Error("the other file was replaced")
			}
		})
	}
}

// A frame asking for zstd's own window limit (128 MiB) is decoded; one asking for more is refused.
func TestZstdWindowBothSidesOfTheCap(t *testing.T) {
	t.Parallel()
	// A frame of one raw block, "a disk", its header asking for a window of 1<<(10+exponent) bytes.
	frame := func(exponent byte) []byte {
		return append([]byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, exponent << 3, 6<<3 | 1, 0, 0}, "a disk"...)
	}
	for _, c := range []struct {
		exponent byte
		ok       bool
	}{{17, true}, {18, false}} {
		if 1<<(10+c.exponent) > zstdMaxWindow == c.ok {
			t.Fatalf("exponent %d is not on its side of the cap", c.exponent)
		}
		dec, err := unzstd(bytes.NewReader(frame(c.exponent)))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(dec)
		dec.Close()
		if (err == nil && string(got) == "a disk") != c.ok {
			t.Errorf("window 1<<%d: %q %v", 10+c.exponent, got, err)
		}
	}
}

// ghcr makes a package at the first manifest pushed to it, and denies one that arrives while it does.
func TestAnIndexsFirstImageMakesThePackageAlone(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	made, making := map[string]bool{}, map[string]bool{}
	host := serve(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			repo, _, manifest := strings.Cut(r.URL.Path, "/manifests/")
			if r.Method != http.MethodPut || !manifest || repo == "/v2/up/src" {
				next.ServeHTTP(w, r)
				return
			}
			mu.Lock()
			first, denied := !made[repo] && !making[repo], !made[repo] && making[repo]
			making[repo] = true
			mu.Unlock()
			if denied {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"errors":[{"code":"DENIED","message":"requested access to the resource is denied"}]}`)
				return
			}
			if first {
				time.Sleep(50 * time.Millisecond) // the others arrive
			}
			next.ServeHTTP(w, r)
			mu.Lock()
			made[repo] = true
			mu.Unlock()
		})
	})
	flat, err := random.Index(64, 1, 6)
	if err != nil {
		t.Fatal(err)
	}
	nested := mutate.AppendManifests(mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: flat}), func() []mutate.IndexAddendum {
		var out []mutate.IndexAddendum
		for range 4 {
			img, err := random.Image(64, 1)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, mutate.IndexAddendum{Add: img})
		}
		return out
	}()...)
	c, ctx := New(authn.DefaultKeychain), context.Background()
	for kind, idx := range map[string]v1.ImageIndex{"flat": flat, "nested": nested, "empty": empty.Index} {
		src, _ := c.Tag(host+"/up/src", kind)
		if err := remote.WriteIndex(src, idx); err != nil {
			t.Fatal(err)
		}
		want, _ := idx.Digest()
		written, _ := c.Tag(host+"/p/written-"+kind, "1")
		if err := c.WriteIndex(ctx, written, idx); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
		copied, _ := c.Tag(host+"/p/copied-"+kind, "1")
		if err := c.Copy(ctx, src, copied, nil); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
		for _, at := range []name.Reference{written, copied} {
			if d, err := remote.Head(at); err != nil || d.Digest != want {
				t.Errorf("%s: %v %v, want %s", at, d, err, want)
			}
		}
	}
}
