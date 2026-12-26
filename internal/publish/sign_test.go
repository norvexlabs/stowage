package publish

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// A stand-in cosign CLI records its arguments and the Docker config it was handed; `sign` of a
// digest naming hang or linger hangs, or succeeds leaving a child holding stderr.
const fakeCosign = `#!/bin/sh
echo "$*" >> "$FAKE_COSIGN_LOG"
cat "$DOCKER_CONFIG/config.json" > "$FAKE_COSIGN_LOG.config"
[ "$1" = public-key ] && exec cat "$FAKE_COSIGN_LOG.pub"
case "$*" in
*hang*) sleep 30 & sleep 30 ;;
*linger*) sleep 30 & exit 0 ;;
esac
`

// pubKeys writes the PEM public keys of signers as old.pub, new.pub, … and returns their files.
func pubKeys(t *testing.T, signers ...*testutil.KeySigner) []string {
	t.Helper()
	dir := t.TempDir()
	var out []string
	for i, s := range signers {
		f := filepath.Join(dir, []string{"old.pub", "new.pub", "third.pub"}[i])
		if err := os.WriteFile(f, s.PEM, 0o644); err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func newFakeCosign(t *testing.T, reg string, auth authn.Authenticator) (*CosignSigner, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "cosign")
	if err := testutil.WriteExecutable(bin, []byte(fakeCosign)); err != nil {
		t.Fatal(err)
	}
	logf := filepath.Join(dir, "log")
	t.Setenv("FAKE_COSIGN_LOG", logf)
	key := testutil.NewKeySigner(t)
	if err := os.WriteFile(logf+".pub", key.PEM, 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := name.NewRegistry(reg, name.StrictValidation)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://KEY"}, PublicKeys: pubKeys(t, key),
		Registry: r, Auth: auth, WorkDir: filepath.Join(dir, "work"), Reader: unsignedReader{}})
	if err != nil {
		t.Fatal(err)
	}
	return s, logf
}

func TestCosignSignerSignsOfflineWithCredentialsOffTheCommandLine(t *testing.T) {
	s, logf := newFakeCosign(t, "registry.example.com", &authn.Basic{Username: "publisher", Password: "s3cret"})
	d, _ := name.NewDigest("registry.example.com/acme/notes-api@sha256:" + strings.Repeat("a", 64))
	if err := s.Sign(context.Background(), d, []int{0}); err != nil {
		t.Fatal(err)
	}
	log := readFile(t, logf)
	eq(t, "args", strings.TrimSpace(log), "public-key --key env://KEY\nsign --key env://KEY --tlog-upload=false --use-signing-config=false --yes "+d.String())
	if strings.Contains(log, "s3cret") {
		t.Fatal("the password reached cosign's command line")
	}
	want := base64.StdEncoding.EncodeToString([]byte("publisher:s3cret"))
	eq(t, "docker config", readFile(t, logf+".config"), `{"auths":{"registry.example.com":{"auth":"`+want+`"}}}`)
	if left, _ := os.ReadDir(s.WorkDir); len(left) != 0 {
		t.Fatalf("the per-call Docker config was left behind: %v", left)
	}
}

// unsignedReader is a registry holding no signature.
type unsignedReader struct{}

func (unsignedReader) Referrers(context.Context, name.Digest, types.MediaType) ([]v1.Descriptor, error) {
	return nil, nil
}

func (unsignedReader) GetArtifact(context.Context, name.Reference, types.MediaType) (*registry.Artifact, v1.Hash, error) {
	return nil, v1.Hash{}, errors.New("no artifact")
}

// Each signing key signs what it has not signed yet: a digest signed by one of two keys is signed
// by the other alone, and counts as signed only once both have.
func TestCosignSignerSignsWithEachKeyThatHasNot(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	img, _ := random.Image(64, 1)
	h, _ := img.Digest()
	d, _ := name.NewDigest(strings.TrimPrefix(srv.URL, "http://") + "/acme/notes-api@" + h.String())
	if err := remote.Write(d, img); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	one, two, three := testutil.NewKeySigner(t), testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	pubs := pubKeys(t, one, two, three)
	bin := filepath.Join(dir, "cosign")
	// public-key derives each key's public key; every call is logged.
	script := "#!/bin/sh\nk=$(echo \"$*\" | sed -n 's/.*--key \\([^ ]*\\).*/\\1/p'); echo \"$1 $k\" >> " + filepath.Join(dir, "log") + "\n[ \"$1\" = public-key ] || exit 0\ncase $k in env://ONE) exec cat " + pubs[0] + ";; env://TWO) exec cat " + pubs[1] + ";; env://THREE) exec cat " + pubs[2] + ";; esac\nexit 1\n"
	if err := testutil.WriteExecutable(bin, []byte(script)); err != nil {
		t.Fatal(err)
	}
	s, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://ONE", "env://TWO"}, PublicKeys: pubs[:2], Registry: d.Registry,
		WorkDir: filepath.Join(dir, "work"), Reader: registry.New(authn.DefaultKeychain)})
	if err != nil {
		t.Fatal(err)
	}
	one.Sign(t, d)
	if err := s.Verify(context.Background(), d); err != nil {
		t.Fatalf("signed by one listed key: %v", err)
	}
	lacking, err := s.SignedByEach(context.Background(), d)
	if err != nil || !slices.Equal(lacking, []int{1}) {
		t.Fatalf("signed by one key of two: %v %v", lacking, err)
	}
	if err := s.Sign(context.Background(), d, lacking); err != nil {
		t.Fatal(err)
	}
	eq(t, "cosign calls", strings.TrimSpace(readFile(t, filepath.Join(dir, "log"))), "public-key env://ONE\npublic-key env://TWO\nsign env://TWO")
	two.Sign(t, d)
	if lacking, err := s.SignedByEach(context.Background(), d); err != nil || len(lacking) != 0 {
		t.Fatalf("signed by both: %v %v", lacking, err)
	}
	// Attestations alike: attested by one key, the other alone attests.
	const spdx = "https://spdx.dev/Document"
	doc := []byte(`{"spdxVersion":"SPDX-2.3"}`)
	att := *one
	att.Predicate, att.Body = spdx, doc
	att.Sign(t, d)
	got, lacking, err := s.AttestedByEach(context.Background(), d)
	if err != nil || !slices.Equal(lacking, []int{1}) || string(got) != string(doc) {
		t.Fatalf("attested by one key of two: %s %v %v", got, lacking, err)
	}
	if err := s.Attest(context.Background(), d, got, lacking); err != nil {
		t.Fatal(err)
	}
	eq(t, "cosign calls", strings.TrimSpace(readFile(t, filepath.Join(dir, "log"))), "public-key env://ONE\npublic-key env://TWO\nsign env://TWO\nattest env://TWO")
	att2 := *two
	att2.Predicate, att2.Body = spdx, doc
	att2.Sign(t, d)
	if got, lacking, err := s.AttestedByEach(context.Background(), d); err != nil || len(lacking) != 0 || string(got) != string(doc) {
		t.Fatalf("attested by both: %s %v %v", got, lacking, err)
	}
	// A key whose public key is none of the public keys signs nothing.
	unlisted, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://ONE", "env://THREE"}, PublicKeys: pubs[:2], Registry: d.Registry,
		WorkDir: filepath.Join(dir, "work"), Reader: registry.New(authn.DefaultKeychain)})
	if err != nil {
		t.Fatal(err)
	}
	for what, call := range map[string]func() error{
		"sign":   func() error { return unlisted.Sign(context.Background(), d, []int{1}) },
		"attest": func() error { return unlisted.Attest(context.Background(), d, doc, []int{1}) },
		"check":  func() error { _, err := unlisted.SignedByEach(context.Background(), d); return err },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "signing.keys: env://THREE is not the private key of any of signing.public_keys, so installs would not trust what it signs: list its public key there (cosign public-key --key env://THREE)") {
			t.Errorf("%s with a key not listed: %v", what, err)
		}
	}
}

// A key whose signature is not among the referrers a check reads (more than it reads, by other
// keys) lacks one: it signs, and its signature, the newest, is read first.
func TestCosignSignerSignsPastTheReferrersRead(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	img, _ := random.Image(64, 1)
	h, _ := img.Digest()
	d, _ := name.NewDigest(strings.TrimPrefix(srv.URL, "http://") + "/acme/notes-api@" + h.String())
	if err := remote.Write(d, img); err != nil {
		t.Fatal(err)
	}
	key, other := testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	pubs := pubKeys(t, key)
	for range 65 {
		other.Sign(t, d)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "cosign")
	if err := testutil.WriteExecutable(bin, []byte("#!/bin/sh\nexec cat "+pubs[0]+"\n")); err != nil {
		t.Fatal(err)
	}
	s, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://KEY"}, PublicKeys: pubs, Registry: d.Registry,
		WorkDir: filepath.Join(dir, "work"), Reader: registry.New(authn.DefaultKeychain)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(context.Background(), d); errors.Is(err, ErrUnsigned) || err == nil {
		t.Fatalf("a reader cannot tell: %v", err)
	}
	if lacking, err := s.SignedByEach(context.Background(), d); err != nil || !slices.Equal(lacking, []int{0}) {
		t.Fatalf("the signer's key past those read: %v %v", lacking, err)
	}
}

// An SBOM a key public_keys lists attested, a key that signs no more, is the one the signing
// keys attest: a digest carries one SBOM.
func TestCosignSignerAttestsTheSBOMAListedKeyAttested(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	img, _ := random.Image(64, 1)
	h, _ := img.Digest()
	d, _ := name.NewDigest(strings.TrimPrefix(srv.URL, "http://") + "/acme/notes-api@" + h.String())
	if err := remote.Write(d, img); err != nil {
		t.Fatal(err)
	}
	signing, retired := testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	pubs := pubKeys(t, signing, retired)
	dir := t.TempDir()
	bin := filepath.Join(dir, "cosign")
	if err := testutil.WriteExecutable(bin, []byte("#!/bin/sh\nexec cat "+pubs[0]+"\n")); err != nil {
		t.Fatal(err)
	}
	s, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://KEY"}, PublicKeys: pubs, Registry: d.Registry,
		WorkDir: filepath.Join(dir, "work"), Reader: registry.New(authn.DefaultKeychain)})
	if err != nil {
		t.Fatal(err)
	}
	if doc, lacking, err := s.AttestedByEach(context.Background(), d); err != nil || doc != nil || !slices.Equal(lacking, []int{0}) {
		t.Fatalf("attested by none: %s %v %v", doc, lacking, err)
	}
	att := *retired
	att.Predicate, att.Body = "https://spdx.dev/Document", []byte(`{"spdxVersion":"SPDX-2.3"}`)
	att.Sign(t, d)
	if doc, lacking, err := s.AttestedByEach(context.Background(), d); err != nil || string(doc) != `{"spdxVersion":"SPDX-2.3"}` || !slices.Equal(lacking, []int{0}) {
		t.Fatalf("attested by the retired key alone: %s %v %v", doc, lacking, err)
	}
}

// A key cosign could not derive (a KMS briefly unreachable) is derived again by the next call.
func TestCosignSignerDerivesAgainAfterAFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	key := testutil.NewKeySigner(t)
	pubs := pubKeys(t, key)
	bin := filepath.Join(dir, "cosign")
	script := "#!/bin/sh\n[ -e " + filepath.Join(dir, "once") + " ] || { : > " + filepath.Join(dir, "once") + "; exit 1; }\nexec cat " + pubs[0] + "\n"
	if err := testutil.WriteExecutable(bin, []byte(script)); err != nil {
		t.Fatal(err)
	}
	r, _ := name.NewRegistry("registry.example.com", name.StrictValidation)
	s, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://KMS"}, PublicKeys: pubs, Registry: r,
		WorkDir: filepath.Join(dir, "work"), Reader: unsignedReader{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SigningKeys(context.Background()); err == nil {
		t.Fatal("the first derivation did not fail")
	}
	if got, err := s.SigningKeys(context.Background()); err != nil || string(got[0]) != string(key.PEM) {
		t.Fatalf("derived again: %s %v", got, err)
	}
}

func TestCosignSignerTrustsAnyListedKey(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	img, _ := random.Image(64, 1)
	h, _ := img.Digest()
	d, _ := name.NewDigest(strings.TrimPrefix(srv.URL, "http://") + "/acme/notes-api@" + h.String())
	if err := remote.Write(d, img); err != nil {
		t.Fatal(err)
	}
	old, rotated, other := testutil.NewKeySigner(t), testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	s, err := NewCosignSigner(CosignSigner{Registry: d.Registry, PublicKeys: pubKeys(t, old, rotated), Reader: registry.New(authn.DefaultKeychain)})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(context.Background(), d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("no signature: got %v", err)
	}
	other.Sign(t, d)
	if err := s.Verify(context.Background(), d); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("a signature by another key: got %v", err)
	}
	rotated.Sign(t, d)
	if err := s.Verify(context.Background(), d); err != nil {
		t.Fatalf("a signature by the second listed key: %v", err)
	}
	// A registry that cannot be read is a failure to check, never "unsigned".
	srv.Close()
	if err := s.Verify(context.Background(), d); err == nil || errors.Is(err, ErrUnsigned) {
		t.Fatalf("an outage: got %v", err)
	}
}

func TestNewCosignSignerReadsThePublicKeys(t *testing.T) {
	t.Parallel()
	r, _ := name.NewRegistry("registry.example.com")
	bad := filepath.Join(t.TempDir(), "bad.pub")
	if err := os.WriteFile(bad, []byte("not a key"), 0o644); err != nil {
		t.Fatal(err)
	}
	reader := registry.New(authn.DefaultKeychain)
	for _, keys := range [][]string{{filepath.Join(t.TempDir(), "missing.pub")}, {bad}} {
		if _, err := NewCosignSigner(CosignSigner{Registry: r, PublicKeys: keys, Reader: reader}); err == nil || !strings.Contains(err.Error(), "signing.public_keys") {
			t.Errorf("%s: %v", keys[0], err)
		}
	}
	if _, err := NewCosignSigner(CosignSigner{Registry: r, PublicKeys: pubKeys(t, testutil.NewKeySigner(t))}); err == nil || !strings.Contains(err.Error(), "no registry to read signatures") {
		t.Errorf("no reader: %v", err)
	}
}

func TestCosignSignerHTTPSOnlyBeyondLoopback(t *testing.T) {
	keys, reader := pubKeys(t, testutil.NewKeySigner(t)), registry.New(authn.DefaultKeychain)
	for host, ok := range map[string]bool{
		"registry.example.com": true,
		"10.0.0.5:5000":        false,
		"192.168.1.20":         false,
		"nas.local:5000":       true,
		"reg.localhost:5000":   false,
		"localhost:5000":       true,
		"127.0.0.1:5000":       true,
		"[::1]:5000":           true,
	} {
		r, err := name.NewRegistry(host)
		if err != nil {
			t.Fatal(err)
		}
		_, err = NewCosignSigner(CosignSigner{Registry: r, Keys: []string{"k.key"}, PublicKeys: keys, Reader: reader})
		if (err == nil) != ok {
			t.Errorf("%s: %v", host, err)
		}
		if _, err := NewCosignSigner(CosignSigner{Registry: r, PublicKeys: keys, Reader: reader}); err != nil {
			t.Errorf("%s: verify-only: %v", host, err)
		}
	}
	s, logf := newFakeCosign(t, "registry.example.com", authn.Anonymous)
	s.Keys = nil
	if err := s.Sign(context.Background(), name.Digest{}, []int{0}); err == nil {
		t.Fatal("a verify-only signer signed")
	}
	if _, err := os.Stat(logf); err == nil {
		t.Fatal("a verify-only signer ran cosign sign")
	}
}

func TestACosignThatHangsIsStopped(t *testing.T) {
	s, _ := newFakeCosign(t, "registry.example.com", authn.Anonymous)
	cosignTimeout, cosignWaitDelay = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { cosignTimeout, cosignWaitDelay = 5*time.Minute, 10*time.Second })
	d, _ := name.NewDigest("registry.example.com/acme/hang@sha256:" + strings.Repeat("a", 64))
	start := time.Now()
	err := s.Sign(context.Background(), d, []int{0})
	if err == nil {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s: a child holding stderr kept the call waiting", time.Since(start))
	}
}

func TestACosignThatSucceedsAndLeavesAChildSucceeds(t *testing.T) {
	s, _ := newFakeCosign(t, "registry.example.com", authn.Anonymous)
	cosignWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { cosignWaitDelay = 10 * time.Second })
	d, _ := name.NewDigest("registry.example.com/acme/linger@sha256:" + strings.Repeat("a", 64))
	if err := s.Sign(context.Background(), d, []int{0}); err != nil {
		t.Fatal(err)
	}
}

// The public key of the signer's key: cosign public-key, which reaches no registry, is given no
// credentials.
func TestCosignSignerPublicKeyCarriesNoCredentials(t *testing.T) {
	s, logf := newFakeCosign(t, "registry.example.com", &authn.Basic{Username: "publisher", Password: "s3cret"})
	if _, err := s.SigningKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	eq(t, "args", strings.TrimSpace(readFile(t, logf)), "public-key --key env://KEY")
	if c := readFile(t, logf+".config"); strings.Contains(c, "auth") {
		t.Fatalf("cosign public-key was given the registry's credentials: %s", c)
	}
}

// A file key is read once, by the signer's first cosign call: every call reads those bytes from a
// copy in the call's own directory, removed when the call ends, so a key file replaced during the
// run signs nothing and the key a check derived is the key that signs.
func TestCosignSignerSignsWithTheKeyFileAsItReadIt(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "cosign")
	// It records, for each call, its verb and the content of the --key file it was given (a
	// URI as it is, - for its content), derives the public key FAKE_COSIGN_PUB holds, and fails
	// a signature or an attestation with env://BROKEN.
	script := "#!/bin/sh\nverb=$1\nwhile [ $# -gt 0 ]; do if [ \"$1\" = --key ]; then case $2 in env://BROKEN) [ \"$verb\" = public-key ] || exit 1;; env://*) echo \"$verb - $2\";; *) echo \"$verb $(cat \"$2\") $2\";; esac >> \"$FAKE_COSIGN_LOG\"; fi; shift; done\n[ \"$verb\" = public-key ] && exec cat \"$FAKE_COSIGN_PUB\"\nexit 0\n"
	if err := testutil.WriteExecutable(bin, []byte(script)); err != nil {
		t.Fatal(err)
	}
	logf := filepath.Join(dir, "log")
	t.Setenv("FAKE_COSIGN_LOG", logf)
	pub := pubKeys(t, testutil.NewKeySigner(t))
	t.Setenv("FAKE_COSIGN_PUB", pub[0])
	key, next := filepath.Join(dir, "release.key"), filepath.Join(dir, "next.key")
	if err := os.WriteFile(key, []byte("the-run-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, []byte("the-next-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := name.NewRegistry("registry.example.com", name.StrictValidation)
	// Each key signs and attests, in order.
	s, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{key, next, "env://KMS"}, PublicKeys: pub,
		Registry: r, WorkDir: filepath.Join(dir, "work"), Reader: unsignedReader{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SigningKeys(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{key, next} {
		if err := os.WriteFile(k, []byte("the-project-key"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := name.NewDigest("registry.example.com/acme/notes-api@sha256:" + strings.Repeat("a", 64))
	if err := s.Sign(context.Background(), d, []int{0, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.Attest(context.Background(), d, []byte("{}"), []int{0, 1, 2}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(readFile(t, logf)), "\n") {
		f := strings.Fields(l)
		if len(f) == 3 && f[1] == "-" && f[2] == "env://KMS" {
			got = append(got, f[0]+" "+f[2])
			continue
		}
		if len(f) != 3 || !strings.HasPrefix(f[2], s.WorkDir+string(filepath.Separator)+"cosign-") || filepath.Base(f[2]) != "cosign.key" {
			t.Fatalf("cosign was given %q", l)
		}
		got = append(got, f[0]+" "+f[1])
	}
	eq(t, "keys cosign read", strings.Join(got, ", "), "public-key the-run-key, public-key the-next-key, public-key env://KMS, "+
		"sign the-run-key, sign the-next-key, sign env://KMS, attest the-run-key, attest the-next-key, attest env://KMS")
	if left, _ := os.ReadDir(s.WorkDir); len(left) != 0 {
		t.Errorf("left in the signer's directory: %v", left)
	}
	// A key given as a URI is cosign's to read: passed as it is.
	if _, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://KEY"}, PublicKeys: pub,
		Registry: r, Reader: unsignedReader{}}); err != nil {
		t.Fatal(err)
	}
	absent, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{filepath.Join(dir, "absent.key")}, PublicKeys: pub,
		Registry: r, WorkDir: filepath.Join(dir, "work"), Reader: unsignedReader{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := absent.Sign(context.Background(), d, []int{0}); err == nil || !strings.Contains(err.Error(), "open "+filepath.Join(dir, "absent.key")) {
		t.Fatalf("an absent key file: %v", err)
	}
	// A key that fails is named when there are several, and stops the others.
	broken, err := NewCosignSigner(CosignSigner{Cosign: bin, Keys: []string{"env://KMS", "env://BROKEN", key}, PublicKeys: pub,
		Registry: r, WorkDir: filepath.Join(dir, "work"), Reader: unsignedReader{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logf, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for verb, call := range map[string]func() error{
		"sign":   func() error { return broken.Sign(context.Background(), d, []int{0, 1, 2}) },
		"attest": func() error { return broken.Attest(context.Background(), d, []byte("{}"), []int{0, 1, 2}) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "signing key env://BROKEN: cosign "+verb) {
			t.Errorf("%s with a broken key: %v", verb, err)
		}
	}
	for _, l := range strings.Split(readFile(t, logf), "\n") {
		if !strings.HasPrefix(l, "public-key ") && strings.Contains(l, "the-project-key") {
			t.Errorf("a key after the broken one signed: %s", l)
		}
	}
}

// Several digests signed at once call cosign one at a time: a key on a token or in a KMS may take
// one call at a time.
func TestCosignSignsOneAtATime(t *testing.T) {
	s, logf := newFakeCosign(t, "registry.example.com", nil)
	dir := filepath.Dir(logf)
	// Each call holds a directory only one can make; another meanwhile is logged.
	script := "#!/bin/sh\n[ \"$1\" = public-key ] && exec cat " + logf + ".pub\nmkdir " + dir + "/busy || echo overlap >> " + logf + "\necho \"$1\" >> " + logf + "\nsleep 0.02\nrmdir " + dir + "/busy\n"
	s.Cosign = filepath.Join(dir, "cosign-slow")
	if err := testutil.WriteExecutable(s.Cosign, []byte(script)); err != nil {
		t.Fatal(err)
	}
	var all []signing
	for i := range signers {
		d := signingDigest(t, i)
		all = append(all, signing{d, func(ctx context.Context) error {
			if err := s.Sign(ctx, d, []int{0}); err != nil {
				return err
			}
			return s.Attest(ctx, d, []byte("{}"), []int{0})
		}})
	}
	if err := signEach(context.Background(), all); err != nil {
		t.Fatal(err)
	}
	log := readFile(t, logf)
	eq(t, "overlaps", strings.Count(log, "overlap"), 0)
	eq(t, "signatures", strings.Count(log, "sign\n"), signers)
	eq(t, "attestations", strings.Count(log, "attest\n"), signers)
}
