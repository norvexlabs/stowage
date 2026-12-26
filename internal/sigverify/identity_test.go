package sigverify_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"regexp"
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

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/testutil"
	"github.com/norvexlabs/stowage/internal/testutil/sigstoretest"
)

var acme = identity.Identity{Kind: "github-workflow", Issuer: identity.GitHubIssuer, Repository: "acme/hello", RepositoryID: 101, OwnerID: 7, Workflow: "release.yml", Tag: "v{v}"}

// world is a registry holding one image, and a Sigstore.
type world struct {
	t    *testing.T
	c    *registry.Client
	d    name.Digest
	s    *sigstoretest.Sigstore
	root *sigverify.Root // the one the install carries
}

func newWorld(t *testing.T) *world {
	t.Helper()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	h, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	r, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/acme/hello")
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, c: registry.New(authn.DefaultKeychain), d: r.Digest(h.String()), s: sigstoretest.New(t)}
	if err := remote.Write(w.d, img); err != nil {
		t.Fatal(err)
	}
	if w.root, err = sigverify.OpenRoot(w.update()); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) update() sigverify.RootUpdate {
	r, tg, tr := w.s.Files()
	return sigverify.RootUpdate{Roots: r, Targets: tg, TrustedRoot: tr}
}

// pushUpdate attaches the Sigstore root update u to the image.
func (w *world) pushUpdate(u sigverify.RootUpdate) {
	w.t.Helper()
	b, err := u.Encode()
	if err != nil {
		w.t.Fatal(err)
	}
	testutil.PushReferrer(w.t, w.d, sigverify.RootMediaType, b)
}

// sign attaches a signature by run over subject to the image, made with the Sigstore's current
// services.
func (w *world) sign(run sigstoretest.Claims, subject, predicate string, body any) {
	w.t.Helper()
	st, _ := json.Marshal(map[string]any{
		"_type": "https://in-toto.io/Statement/v1", "predicateType": predicate, "predicate": body,
		"subject": []any{map[string]any{"digest": map[string]string{"sha256": strings.TrimPrefix(subject, "sha256:")}}},
	})
	testutil.PushBundle(w.t, w.d, w.s.Bundle(run, st), predicate, time.Now())
}

func (w *world) signed(run sigstoretest.Claims) {
	w.t.Helper()
	w.sign(run, w.d.DigestStr(), sigverify.SignPredicate, map[string]any{})
}

func (w *world) verifier(ids ...identity.Identity) *sigverify.Verifier {
	w.t.Helper()
	e := map[string][]byte{}
	for i, id := range ids {
		e[fmt.Sprintf("id%d", i)] = id.Encode()
	}
	v, err := sigverify.NewWithRoot(e, w.root)
	if err != nil {
		w.t.Fatal(err)
	}
	return v
}

func (w *world) verify(ids ...identity.Identity) error {
	w.t.Helper()
	return w.verifier(ids...).Verify(context.Background(), w.c, w.d)
}

func TestIdentity(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		run  func(*sigstoretest.Claims)
		id   func(*identity.Identity)
		want bool
	}{
		"its release":                                {want: true},
		"started by hand":                            {run: func(c *sigstoretest.Claims) { c.Event = "workflow_dispatch" }, want: true},
		"a pull request's run":                       {run: func(c *sigstoretest.Claims) { c.Event = "pull_request" }},
		"a scheduled run":                            {run: func(c *sigstoretest.Claims) { c.Event = "schedule" }},
		"the tag's workflow called from a branch":    {run: func(c *sigstoretest.Claims) { c.Ref = "refs/heads/main" }},
		"the tag's workflow called from another tag": {run: func(c *sigstoretest.Claims) { c.Ref = "refs/tags/v2.0.0" }},
		"a self-hosted runner":                       {run: func(c *sigstoretest.Claims) { c.Runner = "self-hosted" }},
		"another issuer":                             {run: func(c *sigstoretest.Claims) { c.Issuer = "https://issuer.example" }},
		"a repository made again":                    {run: func(c *sigstoretest.Claims) { c.RepositoryID = "102" }},
		"an owner made again":                        {run: func(c *sigstoretest.Claims) { c.OwnerID = "8" }},
		"a fork":                                     {run: func(c *sigstoretest.Claims) { c.Workflow = "eve/hello/.github/workflows/release.yml@refs/tags/v1.0.0" }},
		"another workflow":                           {run: func(c *sigstoretest.Claims) { c.Workflow = "acme/hello/.github/workflows/ci.yml@refs/tags/v1.0.0" }},
		"a branch": {run: func(c *sigstoretest.Claims) {
			c.Workflow = "acme/hello/.github/workflows/release.yml@refs/heads/v1.0.0"
		}},
		"a pull request's ref": {run: func(c *sigstoretest.Claims) {
			c.Workflow = "acme/hello/.github/workflows/release.yml@refs/pull/1/merge"
		}},
		"another tag form": {run: func(c *sigstoretest.Claims) { c.Workflow = "acme/hello/.github/workflows/release.yml@refs/tags/x1.0.0" }},
		"a tag under the form": {run: func(c *sigstoretest.Claims) {
			c.Workflow = "acme/hello/.github/workflows/release.yml@refs/tags/v1/evil"
		}},
		"text before the name": {run: func(c *sigstoretest.Claims) {
			c.Workflow = "eve/https://github.com/acme/hello/.github/workflows/release.yml@refs/tags/v1.0.0"
		}},
		"a suffix the form has":   {id: func(i *identity.Identity) { i.Tag = "v{v}-rel" }},
		"a dot that is not a dot": {run: func(c *sigstoretest.Claims) { c.Workflow = "acme/hello/.github/workflows/releaseXyml@refs/tags/v1.0.0" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			run, id := sigstoretest.Run("v1.0.0"), acme
			if c.run != nil {
				c.run(&run)
			}
			if c.id != nil {
				c.id(&id)
			}
			w.signed(run)
			err := w.verify(id)
			if c.want && err != nil {
				t.Fatal(err)
			}
			if !c.want && !errors.Is(err, sigverify.ErrUnsigned) {
				t.Fatalf("got %v, want ErrUnsigned", err)
			}
		})
	}
}

// A release manifest is taken from the tag of its own version and revision alone.
func TestVerifyRelease(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		tag, version string
		revision     int
		want         bool
	}{
		{"v1.0.0", "1.0.0", 1, true},
		{"v1.0.0-r2", "1.0.0", 2, true},
		{"v1.0.0", "1.0.0", 2, false},
		{"v1.0.0-r2", "1.0.0", 1, false},
		{"v1.0.0", "1.0.1", 1, false},
		{"v1.0.0", "1.0", 1, false},
		{"v1x0.0", "1.0.0", 1, false},
	} {
		w := newWorld(t)
		w.signed(sigstoretest.Run(c.tag))
		v := w.verifier(acme)
		if err := v.Verify(context.Background(), w.c, w.d); err != nil {
			t.Fatalf("%s: any tag of the form: %v", c.tag, err)
		}
		err := v.VerifyRelease(context.Background(), w.c, w.d, c.version, c.revision)
		if (err == nil) != c.want || (err != nil && !errors.Is(err, sigverify.ErrUnsigned)) {
			t.Errorf("tag %s, version %s revision %d: %v", c.tag, c.version, c.revision, err)
		}
	}
}

func TestSignatureProofs(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]func(*sigstoretest.Sigstore){
		"no certificate log":         func(s *sigstoretest.Sigstore) { s.Fault.NoSCT = true },
		"a timestamp of another key": func(s *sigstoretest.Sigstore) { s.Fault.WrongTimestampKey = true },
		"a log entry of another key": func(s *sigstoretest.Sigstore) { s.Fault.WrongLogKey = true },
		"no timestamp":               func(s *sigstoretest.Sigstore) { s.Fault.NoTimestamp = true },
		"no log entry":               func(s *sigstoretest.Sigstore) { s.Fault.NoLog = true },
	} {
		w := newWorld(t)
		fault(w.s)
		w.signed(sigstoretest.Run("v1.0.0"))
		if err := w.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
			t.Errorf("%s: got %v, want ErrUnsigned", name, err)
		}
	}
}

func TestIdentitySignsItsDigestAndAsASignatureAlone(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.sign(sigstoretest.Run("v1.0.0"), strings.Repeat("a", 64), sigverify.SignPredicate, map[string]any{})
	if err := w.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Errorf("a signature over another digest: %v", err)
	}
	const sbom = "https://spdx.dev/Document"
	w.sign(sigstoretest.Run("v1.0.0"), w.d.DigestStr(), sbom, map[string]any{"name": "x"})
	if err := w.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Errorf("an SBOM alone: %v", err)
	}
	st, _ := json.Marshal(map[string]any{
		"_type": "https://in-toto.io/Statement/v1", "predicateType": sbom, "predicate": map[string]any{},
		"subject": []any{map[string]any{"digest": map[string]string{"sha256": strings.TrimPrefix(w.d.DigestStr(), "sha256:")}}},
	})
	testutil.PushBundle(t, w.d, w.s.Bundle(sigstoretest.Run("v1.0.0"), st), sigverify.SignPredicate, time.Now())
	if err := w.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Errorf("an SBOM annotated as a signature: %v", err)
	}
	doc, err := w.verifier(acme).Attestation(context.Background(), w.c, w.d, sbom)
	if err != nil || string(doc) != `{"name":"x"}` {
		t.Errorf("the SBOM: %s, %v", doc, err)
	}
	other := acme
	other.RepositoryID = 9
	if _, err := w.verifier(other).Attestation(context.Background(), w.c, w.d, sbom); !errors.Is(err, sigverify.ErrNoAttestation) {
		t.Errorf("another repository's SBOM: %v", err)
	}
}

// Any entry is enough, whichever signed: what a project moving from a key to a workflow lists.
func TestAKeyAndAnIdentity(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	k := testutil.NewKeySigner(t)
	both, err := sigverify.NewWithRoot(map[string][]byte{"key": k.PEM, "id": acme.Encode()}, w.root)
	if err != nil {
		t.Fatal(err)
	}
	w.signed(sigstoretest.Run("v1.0.0"))
	if err := both.Verify(context.Background(), w.c, w.d); err != nil {
		t.Errorf("signed by the workflow: %v", err)
	}
	key, err := sigverify.New(map[string][]byte{"key": k.PEM})
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Verify(context.Background(), w.c, w.d); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Errorf("an install trusting the key alone: %v", err)
	}
	w2 := newWorld(t)
	k.Sign(t, w2.d)
	both, _ = sigverify.NewWithRoot(map[string][]byte{"key": k.PEM, "id": acme.Encode()}, w2.root)
	if err := both.Verify(context.Background(), w2.c, w2.d); err != nil {
		t.Errorf("signed by the key: %v", err)
	}
	if err := w2.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Errorf("an install trusting the workflow alone: %v", err)
	}
}

// An install keeps its root while Sigstore changes everything: a later release brings the way to
// the new root, checked from the one the install has.
func TestRootUpdate(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.s.Rotate()
	w.s.Rotate()
	w.signed(sigstoretest.Run("v2.0.0"))
	if err := w.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Fatalf("without the update: %v", err)
	}
	w.pushUpdate(w.update())
	if err := w.verify(acme); err != nil {
		t.Fatalf("with the update: %v", err)
	}
	if err := w.verifier(acme).VerifyRelease(context.Background(), w.c, w.d, "2.0.1", 1); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Fatalf("the update let another tag through: %v", err)
	}
}

func TestRootUpdateRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change func(*sigstoretest.Sigstore)
		edit   func(*sigverify.RootUpdate)
	}{
		"a root its predecessor did not sign": {func(s *sigstoretest.Sigstore) { s.Seize() }, nil},
		"a root missing between two":          {func(s *sigstoretest.Sigstore) { s.Rotate(); s.Rotate() }, func(u *sigverify.RootUpdate) { u.Roots = u.Roots[2:] }},
		"the new root left out":               {func(s *sigstoretest.Sigstore) { s.Rotate() }, func(u *sigverify.RootUpdate) { u.Roots = u.Roots[:1] }},
		"a trusted root targets do not name": {func(s *sigstoretest.Sigstore) { s.Rotate() }, func(u *sigverify.RootUpdate) {
			u.TrustedRoot = append([]byte(" "), u.TrustedRoot...)
		}},
		"no targets": {func(s *sigstoretest.Sigstore) { s.Rotate() }, func(u *sigverify.RootUpdate) { u.Targets = nil }},
	} {
		w := newWorld(t)
		c.change(w.s)
		w.signed(sigstoretest.Run("v2.0.0"))
		u := w.update()
		if c.edit != nil {
			c.edit(&u)
		}
		if _, err := w.root.Update(u); err == nil {
			t.Errorf("%s: the update was taken", name)
		}
		w.pushUpdate(u)
		if err := w.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
			t.Errorf("%s: got %v, want ErrUnsigned", name, err)
		}
	}
}

// What Sigstore withdrew before the root an install carries does not come back with an older file.
func TestAnOlderRootIsRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	old := w.update()
	w.signed(sigstoretest.Run("v1.0.0")) // by the services withdrawn next
	w.s.Rotate()
	now := w.update()
	var err error
	if w.root, err = sigverify.OpenRoot(now); err != nil {
		t.Fatal(err)
	}
	for name, u := range map[string]sigverify.RootUpdate{
		"the old files":                      old,
		"the old targets under the new root": {Roots: now.Roots, Targets: old.Targets, TrustedRoot: old.TrustedRoot},
	} {
		if _, err := w.root.Update(u); err == nil {
			t.Errorf("%s were taken", name)
		}
	}
	if _, err := w.root.Update(now); err == nil {
		t.Error("the root already trusted counts as an update")
	}
	w.pushUpdate(old)
	if err := w.verify(acme); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Errorf("signed by a withdrawn authority: %v", err)
	}
}

// The same under one root.json, whose keys signed both targets.json.
func TestOlderTargetsAreRefused(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	old := w.update()
	w.s.Replace()
	now, err := w.root.Update(w.update())
	if err != nil {
		t.Fatalf("later targets under the same root: %v", err)
	}
	if _, err := now.Update(old); err == nil {
		t.Error("the older targets were taken")
	}
}

// broken fails to read, or to list, the Sigstore root updates.
type broken struct {
	*registry.Client
	list bool
}

func (b broken) Referrers(ctx context.Context, d name.Digest, t types.MediaType) ([]v1.Descriptor, error) {
	if b.list && t == sigverify.RootMediaType {
		return nil, errors.New("registry busy")
	}
	return b.Client.Referrers(ctx, d, t)
}

func (b broken) GetArtifact(ctx context.Context, ref name.Reference, t types.MediaType) (*registry.Artifact, v1.Hash, error) {
	if t == sigverify.RootMediaType {
		return nil, v1.Hash{}, errors.New("registry busy")
	}
	return b.Client.GetArtifact(ctx, ref, t)
}

func TestAnUnreadRootUpdateIsNotUnsigned(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	w.s.Rotate()
	w.signed(sigstoretest.Run("v2.0.0"))
	w.pushUpdate(w.update())
	for _, list := range []bool{true, false} {
		err := w.verifier(acme).Verify(context.Background(), broken{w.c, list}, w.d)
		if err == nil || errors.Is(err, sigverify.ErrUnsigned) || !strings.Contains(err.Error(), "registry busy") {
			t.Errorf("list %v: got %v", list, err)
		}
	}
}

func TestParseIdentity(t *testing.T) {
	t.Parallel()
	got, err := identity.Parse(acme.Encode())
	if err != nil || got != acme {
		t.Fatalf("%+v, %v", got, err)
	}
	for name, raw := range map[string]string{
		"an unknown field": strings.Replace(string(acme.Encode()), `{"kind"`, `{"x":1,"kind"`, 1),
		"two of them":      string(acme.Encode()) + string(acme.Encode()),
		"another kind":     strings.Replace(string(acme.Encode()), "github-workflow", "gitlab", 1),
	} {
		if _, err := identity.Parse([]byte(raw)); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
	for name, edit := range map[string]func(*identity.Identity){
		"no issuer":           func(i *identity.Identity) { i.Issuer = "" },
		"a repository's URL":  func(i *identity.Identity) { i.Repository = "https://github.com/acme/hello" },
		"no repository id":    func(i *identity.Identity) { i.RepositoryID = 0 },
		"no owner id":         func(i *identity.Identity) { i.OwnerID = 0 },
		"a workflow's path":   func(i *identity.Identity) { i.Workflow = ".github/workflows/release.yml" },
		"a tag with no {v}":   func(i *identity.Identity) { i.Tag = "release" },
		"a tag with two":      func(i *identity.Identity) { i.Tag = "{v}{v}" },
		"a pattern for a tag": func(i *identity.Identity) { i.Tag = "v{v}.*" },
	} {
		i := acme
		edit(&i)
		if err := i.Check(); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}

// The pattern goes to cosign as it is, and stays anchored whatever the version.
func FuzzSANPattern(f *testing.F) {
	f.Add("1.0.0", 1)
	f.Add("2026.12.1+x", 3)
	f.Fuzz(func(t *testing.T, v string, rev int) {
		re := regexp.MustCompile(acme.SANPattern())
		san := acme.SAN(acme.GitTag(v, rev))
		if want := v != "" && !strings.ContainsAny(v, "/ \t\n\r\f\v"); want && !re.MatchString(san) {
			t.Fatalf("%q is not matched", san)
		}
		if re.MatchString("x"+san) || re.MatchString(san+"/x") {
			t.Fatalf("%q is matched with text around it", san)
		}
	})
}

// The root this Stowage carries opens, and is its own oldest.
func TestBuiltinRoot(t *testing.T) {
	t.Parallel()
	r, err := sigverify.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	u, err := sigverify.BuiltinUpdate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Update(u); err == nil {
		t.Error("the carried root is an update of itself")
	}
	if len(r.Material.RekorLogs()) < 2 || len(r.Material.TimestampingAuthorities()) == 0 {
		t.Error("the carried root names no second log, or no timestamp authority")
	}
}
