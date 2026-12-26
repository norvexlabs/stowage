// Package keyless signs with a GitHub Actions workflow's identity: a key made for one signature, a
// certificate Sigstore's Fulcio gives it for the run's OIDC token, a signed timestamp and an entry
// in Sigstore's transparency log, in one bundle an install checks offline (identity.Identity).
package keyless

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore/pkg/httpretry"
	"github.com/theupdateframework/go-tuf/v2/metadata/fetcher"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/sigverify"
)

// KeyAlgorithm is the key each signature is made with, SHA-384 its digest.
const KeyAlgorithm = protocommon.PublicKeyDetails_PKIX_ECDSA_P384_SHA_384

// signingConfig is the TUF target listing Sigstore's current services with the second version of
// its log, which takes a P-384 attestation; the default target lists the first alone, which
// refuses one.
const signingConfig = "signing_config_rekor_v2.v0.2.json"

// logVersions are the log's API versions signed with: the list names the first too, and picking
// among both would hide a missing second behind the first's refusal.
var logVersions = []uint32{2}

// Service is the Sigstore a signature is made with: its addresses, and the root it verifies under.
type Service struct {
	Fulcio, Timestamp, Log string
	// Root checks what is signed, and Update moves an install with an older root to it.
	Root   *sigverify.Root
	Update sigverify.RootUpdate
}

// Fetch is Sigstore's current Service, read through its TUF repository from the root this
// program carries.
func Fetch(ctx context.Context) (*Service, error) { return fetch(ctx, tuf.DefaultMirror, nil) }

// recorder keeps what a TUF client downloads, by file name.
type recorder struct {
	ctx   context.Context
	from  *fetcher.DefaultFetcher
	mu    sync.Mutex
	files map[string][]byte
}

// DownloadFile holds the download to r.ctx: sigstore-go's client gives the TUF client no context,
// and a repository that never answers could not be given up.
func (r *recorder) DownloadFile(u string, limit int64, _ time.Duration) ([]byte, error) {
	b, err := r.from.DownloadFileContext(r.ctx, u, limit)
	if err == nil {
		r.mu.Lock()
		r.files[u[strings.LastIndex(u, "/")+1:]] = b
		r.mu.Unlock()
	}
	return b, err
}

func fetch(ctx context.Context, mirror string, carried *sigverify.RootUpdate) (*Service, error) {
	if carried == nil {
		u, err := sigverify.BuiltinUpdate()
		if err != nil {
			return nil, err
		}
		carried = &u
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	from := fetcher.NewDefaultFetcher()
	from.SetHTTPClient(retrying())
	rec := &recorder{ctx: ctx, from: from, files: map[string][]byte{}}
	c, err := tuf.New((&tuf.Options{Root: carried.Roots[len(carried.Roots)-1], RepositoryBaseURL: mirror, Fetcher: rec, Context: ctx}).WithDisableLocalCache())
	if err != nil {
		return nil, fmt.Errorf("sigstore's TUF repository %s: %w", mirror, err)
	}
	s := &Service{}
	s.Update.Roots = append(s.Update.Roots, carried.Roots...)
	if s.Update.TrustedRoot, err = c.GetTarget("trusted_root.json"); err != nil {
		return nil, err
	}
	// The roots after the last one carried, one version after the other.
	last, err := rootVersion(carried.Roots[len(carried.Roots)-1])
	if err != nil {
		return nil, err
	}
	for v := last + 1; ; v++ {
		b, ok := rec.files[strconv.FormatInt(v, 10)+".root.json"]
		if !ok {
			break
		}
		s.Update.Roots = append(s.Update.Roots, b)
	}
	for n, b := range rec.files {
		if strings.HasSuffix(n, ".targets.json") {
			s.Update.Targets = b
		}
	}
	// Opened as an install opens it, so what is attached to a signature is known to be readable.
	if s.Root, err = sigverify.OpenRoot(s.Update); err != nil {
		return nil, fmt.Errorf("sigstore's trusted root: %w", err)
	}
	raw, err := c.GetTarget(signingConfig)
	if err != nil {
		return nil, err
	}
	return s, s.addresses(raw, time.Now())
}

func rootVersion(raw []byte) (int64, error) {
	var m struct {
		Signed struct {
			Version int64 `json:"version"`
		} `json:"signed"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return 0, fmt.Errorf("root.json: %w", err)
	}
	return m.Signed.Version, nil
}

// addresses reads the services in use now from a signing config.
func (s *Service) addresses(raw []byte, now time.Time) error {
	cfg, err := root.NewSigningConfigFromJSON(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", signingConfig, err)
	}
	for _, x := range []struct {
		what     string
		from     []root.Service
		versions []uint32
		to       *string
	}{
		{"certificate authority", cfg.FulcioCertificateAuthorityURLs(), sign.FulcioAPIVersions, &s.Fulcio},
		{"transparency log, version 2 (the one that takes a P-384 signature)", cfg.RekorLogURLs(), logVersions, &s.Log},
		{"timestamp authority", cfg.TimestampAuthorityURLs(), sign.TimestampAuthorityAPIVersions, &s.Timestamp},
	} {
		v, err := root.SelectService(x.from, x.versions, now)
		if err != nil {
			return fmt.Errorf("%s names no %s in use: %w", signingConfig, x.what, err)
		}
		*x.to = v.URL
	}
	return nil
}

// Claims are what GitHub's OIDC token says of the run, which Fulcio writes in the certificate.
type Claims struct {
	Issuer       string `json:"iss"`
	Repository   string `json:"repository"`
	RepositoryID string `json:"repository_id"`
	OwnerID      string `json:"repository_owner_id"`
	// Workflow is the file the job is defined in: <repository>/.github/workflows/<file>@<ref>.
	Workflow string `json:"job_workflow_ref"`
	Ref      string `json:"ref"`
	Event    string `json:"event_name"`
	Runner   string `json:"runner_environment"`
	Expires  int64  `json:"exp"`
}

// ParseClaims reads a token's claims; the token is not verified, Fulcio does that.
func ParseClaims(token string) (Claims, error) {
	var c Claims
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c, errors.New("the workflow's identity token is not a JWT")
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return c, fmt.Errorf("the workflow's identity token: %w", err)
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("the workflow's identity token: %w", err)
	}
	return c, nil
}

// Tag is the git tag the run is on, empty when it is on none.
func (c Claims) Tag() string {
	t, ok := strings.CutPrefix(c.Ref, "refs/tags/")
	if !ok {
		return ""
	}
	return t
}

// Match refuses a run whose signatures no install would trust as id's from tag, naming what
// differs.
func (c Claims) Match(id identity.Identity, tag string) error {
	differs := func(key, want, got string) error {
		return fmt.Errorf("this run's signatures would not be trusted: signing's cosign-keyless names %s %s, and the run is of %s", key, want, got)
	}
	switch {
	case c.Issuer != id.Issuer:
		return differs("issuer", id.Issuer, c.Issuer)
	case c.Repository != id.Repository:
		return differs("repository", id.Repository, c.Repository)
	case c.RepositoryID != strconv.FormatUint(id.RepositoryID, 10):
		return differs("repository_id", strconv.FormatUint(id.RepositoryID, 10), c.RepositoryID)
	case c.OwnerID != strconv.FormatUint(id.OwnerID, 10):
		return differs("owner_id", strconv.FormatUint(id.OwnerID, 10), c.OwnerID)
	case c.Runner != identity.RunnerEnvironment:
		return fmt.Errorf("this run's signatures would not be trusted: it is on a %q runner, and only GitHub's own are", c.Runner)
	case !identity.Triggered(c.Event):
		return fmt.Errorf("this run's signatures would not be trusted: it was started by %s; push the tag, or start the workflow by hand on it", c.Event)
	case c.Tag() == "":
		return fmt.Errorf("this run's signatures would not be trusted: it is on %s, not on the release's tag %s; push the tag, or start the workflow by hand on it", c.Ref, tag)
	case c.Tag() != tag:
		return fmt.Errorf("this run's signatures would not be trusted: it is on the tag %s, and this release is signed from %s", c.Tag(), tag)
	case "https://github.com/"+c.Workflow != id.SAN(tag):
		return differs("workflow", id.Workflow, c.Workflow)
	}
	return nil
}

// ErrNoWorkflow is a run with no workflow identity: signing keyless is a GitHub Actions job's.
var ErrNoWorkflow = errors.New("signing's cosign-keyless signs in a GitHub Actions job alone, with `permissions: id-token: write`: this run has no workflow identity")

// retrying is the client of the small reads a ship makes from GitHub and Sigstore: a connection
// lost or a 5xx is tried again, within the request's context. Tests shorten its waits.
var retrying = httpretry.NewClient

// tokenLife is how long before its end a token is no longer used.
const tokenLife = time.Minute

// Tokens gives the run's OIDC token, asked again when the last one is about to end.
type Tokens struct {
	Getenv func(string) string
	// Audience is who the token is for, Sigstore when empty; a token for another signs nothing there.
	Audience string
	mu       sync.Mutex
	last     string
	ends     time.Time
}

// Token is a token of the run for t.Audience.
func (t *Tokens) Token(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.last != "" && time.Now().Before(t.ends.Add(-tokenLife)) {
		return t.last, nil
	}
	at, bearer := t.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"), t.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if at == "" || bearer == "" {
		return "", ErrNoWorkflow
	}
	u, err := url.Parse(at)
	if err != nil {
		return "", errors.New("ACTIONS_ID_TOKEN_REQUEST_URL is not a URL")
	}
	q := u.Query()
	q.Set("audience", cmp.Or(t.Audience, "sigstore"))
	u.RawQuery = q.Encode()
	ctx, cancel := context.WithTimeout(ctx, signTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", errors.New("ACTIONS_ID_TOKEN_REQUEST_URL is not a URL")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	res, err := retrying().Do(req)
	if err != nil {
		return "", fmt.Errorf("the workflow's identity token: %w", err)
	}
	defer res.Body.Close()
	var out struct {
		Value string `json:"value"`
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err == nil && res.StatusCode != http.StatusOK {
		err = errors.New(res.Status)
	}
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	if err == nil && out.Value == "" {
		err = errors.New("the answer holds none")
	}
	if err != nil {
		return "", fmt.Errorf("the workflow's identity token: %w", err)
	}
	c, err := ParseClaims(out.Value)
	if err != nil {
		return "", err
	}
	t.last, t.ends = out.Value, time.Unix(c.Expires, 0)
	return t.last, nil
}

// fetchTimeout bounds the read of Sigstore's TUF repository, a few small files.
const fetchTimeout = 2 * time.Minute

// signTimeout and signRetries bound each call to the certificate and timestamp authorities; the
// log's client takes neither (one try of 30 s), so Bundle signs again itself, after signWaits.
const (
	signTimeout = 90 * time.Second
	signRetries = 3
)

// signWaits are the waits before a signature that failed is made again; tests shorten them.
var signWaits = []time.Duration{2 * time.Second, 10 * time.Second, 30 * time.Second}

// Bundle signs the in-toto statement with a new key and the certificate Fulcio gives it for the
// run's token: a sigstore bundle, verified under the service's root before it is returned. A
// release makes dozens, so a failure is tried again, each time with a new key: the log refuses an
// entry it already holds.
func (s *Service) Bundle(ctx context.Context, statement []byte, token func(context.Context) (string, error)) ([]byte, error) {
	for i := 0; ; i++ {
		t, err := token(ctx) // its own errors are final: the runner's answer, not Sigstore's
		if err != nil {
			return nil, err
		}
		b, err := s.bundle(ctx, statement, t)
		if err == nil || i == len(signWaits) || ctx.Err() != nil {
			return b, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(signWaits[i]):
		}
	}
}

func (s *Service) bundle(ctx context.Context, statement []byte, token string) ([]byte, error) {
	key, err := sign.NewEphemeralKeypair(&sign.EphemeralKeypairOptions{Algorithm: KeyAlgorithm})
	if err != nil {
		return nil, err
	}
	b, err := sign.Bundle(&sign.DSSEData{Data: statement, PayloadType: "application/vnd.in-toto+json"}, key, sign.BundleOptions{
		Context: ctx, TrustedRoot: s.Root.Material,
		CertificateProvider:        sign.NewFulcio(&sign.FulcioOptions{BaseURL: s.Fulcio, Timeout: signTimeout, Retries: signRetries}),
		CertificateProviderOptions: &sign.CertificateProviderOptions{IDToken: token},
		TimestampAuthorities:       []*sign.TimestampAuthority{sign.NewTimestampAuthority(&sign.TimestampAuthorityOptions{URL: s.Timestamp, Timeout: signTimeout, Retries: signRetries})},
		TransparencyLogs:           []sign.Transparency{sign.NewRekor(&sign.RekorOptions{BaseURL: s.Log, Timeout: signTimeout, Retries: signRetries, Version: logVersions[0]})},
	})
	if err != nil {
		return nil, fmt.Errorf("sigstore: %w", err)
	}
	return protojson.Marshal(b)
}
