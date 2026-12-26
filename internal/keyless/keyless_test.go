package keyless

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore/pkg/httpretry"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/testutil/sigstoretest"
)

func service(t *testing.T, s *sigstoretest.Sigstore, carried sigverify.RootUpdate) *Service {
	t.Helper()
	svc, err := fetch(context.Background(), s.URL, &carried)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func update(s *sigstoretest.Sigstore) sigverify.RootUpdate {
	r, tg, tr := s.Files()
	return sigverify.RootUpdate{Roots: r, Targets: tg, TrustedRoot: tr}
}

func TestBundleIsSignedOnP384(t *testing.T) {
	t.Parallel()
	s := sigstoretest.New(t)
	svc := service(t, s, update(s))
	raw, err := svc.Bundle(context.Background(), []byte(`{"_type":"https://in-toto.io/Statement/v1"}`), token)
	if err != nil {
		t.Fatal(err)
	}
	var b bundle.Bundle
	if err := b.UnmarshalJSON(raw); err != nil {
		t.Fatal(err)
	}
	vc, err := b.VerificationContent()
	if err != nil {
		t.Fatal(err)
	}
	if k, ok := vc.Certificate().PublicKey.(*ecdsa.PublicKey); !ok || k.Curve != elliptic.P384() {
		t.Fatalf("the certificate's key is %T, not on P-384", vc.Certificate().PublicKey)
	}
}

// The update a publisher attaches holds every root since the oldest one a Stowage carried, so an
// install of that Stowage moves to the current one.
func TestFetchKeepsEveryRoot(t *testing.T) {
	t.Parallel()
	s := sigstoretest.New(t)
	carried := update(s)
	old, err := sigverify.OpenRoot(carried)
	if err != nil {
		t.Fatal(err)
	}
	s.Rotate()
	s.Rotate()
	svc := service(t, s, carried)
	if n := len(svc.Update.Roots); n != 3 {
		t.Fatalf("%d roots, want 3", n)
	}
	if _, err := old.Update(svc.Update); err != nil {
		t.Fatalf("an install with the first root: %v", err)
	}
}

func TestFetchRefusesARootTheCarriedOneDidNotSign(t *testing.T) {
	t.Parallel()
	s := sigstoretest.New(t)
	carried := update(s)
	s.Seize()
	if _, err := fetch(context.Background(), s.URL, &carried); err == nil {
		t.Fatal("a root signed by another key was taken")
	}
}

func TestSigningConfigWithoutTheSecondLogIsRefused(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"mediaType":"application/vnd.dev.sigstore.signingconfig.v0.2+json",
"caUrls":[{"url":"https://ca","majorApiVersion":1,"validFor":{"start":"2020-01-01T00:00:00Z"}}],
"tsaUrls":[{"url":"https://tsa","majorApiVersion":1,"validFor":{"start":"2020-01-01T00:00:00Z"}}],
"rekorTlogUrls":[{"url":"https://log","majorApiVersion":1,"validFor":{"start":"2020-01-01T00:00:00Z"}}],
"rekorTlogConfig":{"selector":"ANY"},"tsaConfig":{"selector":"ANY"}}`)
	err := (&Service{}).addresses(raw, time.Now())
	if err == nil || !strings.Contains(err.Error(), "version 2") {
		t.Fatalf("got %v", err)
	}
}

var acme = identity.Identity{Kind: "github-workflow", Issuer: identity.GitHubIssuer, Repository: "acme/hello", RepositoryID: 101, OwnerID: 7, Workflow: "release.yml", Tag: "v{v}"}

func TestMatch(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		edit func(*sigstoretest.Claims)
		want string // empty: taken
	}{
		"the release's run":    {func(*sigstoretest.Claims) {}, ""},
		"by hand on the tag":   {func(c *sigstoretest.Claims) { c.Event = "workflow_dispatch" }, ""},
		"another issuer":       {func(c *sigstoretest.Claims) { c.Issuer = "https://gitlab.com" }, "issuer"},
		"a fork":               {func(c *sigstoretest.Claims) { c.Repository = "eve/hello" }, "repository"},
		"a repository re-made": {func(c *sigstoretest.Claims) { c.RepositoryID = "102" }, "repository_id"},
		"an owner re-made":     {func(c *sigstoretest.Claims) { c.OwnerID = "8" }, "owner_id"},
		"their own runner":     {func(c *sigstoretest.Claims) { c.Runner = "self-hosted" }, "runner"},
		"a pull request":       {func(c *sigstoretest.Claims) { c.Event = "pull_request" }, "started by pull_request"},
		"a branch":             {func(c *sigstoretest.Claims) { c.Ref = "refs/heads/main" }, "not on the release's tag"},
		"another tag":          {func(c *sigstoretest.Claims) { *c = sigstoretest.Run("v1.0.1") }, "on the tag v1.0.1"},
		"another workflow": {func(c *sigstoretest.Claims) {
			c.Workflow = "acme/hello/.github/workflows/ci.yml@refs/tags/v1.0.0"
		}, "workflow"},
	} {
		r := sigstoretest.Run("v1.0.0")
		c.edit(&r)
		got, err := ParseClaims(r.Token())
		if err != nil {
			t.Fatal(err)
		}
		err = got.Match(acme, "v1.0.0")
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
}

func TestTokens(t *testing.T) {
	t.Parallel()
	asked, life := 0, 10*time.Minute
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer runner" || r.URL.Query().Get("audience") != "sigstore" || r.URL.Query().Get("api") != "1" {
			// With a token of its own: the status alone refuses it.
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"value": sigstoretest.Run("v1.0.0").Token()})
			return
		}
		asked++
		c := sigstoretest.Run("v1.0.0")
		c.Expires = time.Now().Add(life).Unix()
		_ = json.NewEncoder(w).Encode(map[string]string{"value": c.Token()})
	}))
	defer srv.Close()
	env := map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": srv.URL + "/?api=1", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "runner"}
	get := func(k string) string { return env[k] }
	twice := func() int {
		asked = 0
		tk := &Tokens{Getenv: get}
		for range 2 {
			if _, err := tk.Token(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		return asked
	}
	if n := twice(); n != 1 {
		t.Errorf("a token with 10 minutes left was asked %d times, want 1", n)
	}
	life = 30 * time.Second
	if n := twice(); n != 2 {
		t.Errorf("a token about to end was asked %d times, want 2", n)
	}
	env["ACTIONS_ID_TOKEN_REQUEST_TOKEN"] = "wrong"
	if _, err := (&Tokens{Getenv: get}).Token(context.Background()); err == nil || strings.Contains(err.Error(), "wrong") {
		t.Errorf("a refused request: %v", err)
	}
	if _, err := (&Tokens{Getenv: func(string) string { return "" }}).Token(context.Background()); !errors.Is(err, ErrNoWorkflow) {
		t.Errorf("outside a workflow: %v", err)
	}
}

func token(context.Context) (string, error) { return sigstoretest.Run("v1.0.0").Token(), nil }

// The log's client tries once: a failure is signed again, and one that lasts is returned.
func TestBundleTriesAgain(t *testing.T) {
	was := signWaits
	signWaits = []time.Duration{0, 0}
	t.Cleanup(func() { signWaits = was })
	s := sigstoretest.New(t)
	svc := service(t, s, update(s))
	st := []byte(`{"_type":"https://in-toto.io/Statement/v1"}`)
	s.LogFails = 2
	if _, err := svc.Bundle(context.Background(), st, token); err != nil {
		t.Errorf("a log failing twice: %v", err)
	}
	s.LogFails = 3
	if _, err := svc.Bundle(context.Background(), st, token); err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("a log failing on: %v", err)
	}
	asked := 0
	_, err := svc.Bundle(context.Background(), st, func(context.Context) (string, error) { asked++; return "", ErrNoWorkflow })
	if !errors.Is(err, ErrNoWorkflow) || asked != 1 {
		t.Errorf("no token: %v, asked %d times", err, asked)
	}
}

// A repository that takes the connection and never answers is given up with the command.
func TestFetchStopsWithItsContext(t *testing.T) {
	t.Parallel()
	s := sigstoretest.New(t)
	u := update(s)
	hold, asked := make(chan struct{}), make(chan struct{}, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked <- struct{}{}; <-hold }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hold) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := fetch(ctx, srv.URL, &u); done <- err }()
	<-asked
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("fetched from a repository that never answers")
		}
	case <-time.After(5 * time.Second):
		t.Error("still waiting after its context ended")
	}
}

// A token's or a root's read that fails once is tried again, within the command's context.
func TestReadsAreTriedAgain(t *testing.T) {
	was := retrying
	retrying = quick
	t.Cleanup(func() { retrying = was })
	s := sigstoretest.New(t)
	up, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	failed := map[string]bool{}
	var mu sync.Mutex
	audience := ""
	proxy := httputil.NewSingleHostReverseProxy(up)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		first := !failed[r.URL.Path]
		failed[r.URL.Path] = true
		mu.Unlock()
		switch {
		case first:
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/token":
			audience = r.URL.Query().Get("audience")
			_ = json.NewEncoder(w).Encode(map[string]string{"value": sigstoretest.Run("v1.0.0").Token()})
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	u := update(s)
	if _, err := fetch(context.Background(), srv.URL, &u); err != nil {
		t.Errorf("the root: %v", err)
	}
	env := map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": srv.URL + "/token", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "runner"}
	if _, err := (&Tokens{Getenv: func(k string) string { return env[k] }, Audience: "api://other"}).Token(context.Background()); err != nil || audience != "api://other" {
		t.Errorf("a token: %v, for %q", err, audience)
	}
}

// quick is retrying without its waits.
func quick() *http.Client {
	tr := httpretry.NewTransport(nil)
	tr.WaitMin, tr.WaitMax = time.Millisecond, time.Millisecond
	return &http.Client{Transport: tr}
}
