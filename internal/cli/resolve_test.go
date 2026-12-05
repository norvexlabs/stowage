package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"

	"github.com/norvexlabs/stowage/internal/install"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// resolveEnv is an in-process registry holding notes' releases, and the key that signs them.
type resolveEnv struct {
	prefix    string
	c         *registry.Client
	signer    *testutil.KeySigner
	installer string // the installer index's digest every release names
	// onBlob, when set, is called with the path of each blob read, before it is served.
	onBlob atomic.Pointer[func(path string)]
}

func newResolveEnv(t *testing.T) *resolveEnv {
	t.Helper()
	reg := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	e := &resolveEnv{c: registry.New(authn.NewMultiKeychain()), signer: testutil.NewKeySigner(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := e.onBlob.Load(); h != nil && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			(*h)(r.URL.Path)
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	e.prefix = strings.TrimPrefix(srv.URL, "http://") + "/acme/notes"
	idx, err := random.Index(64, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := e.c.Tag(e.prefix+"/notes-installer", "1.0.0-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.c.WriteIndex(context.Background(), ref, idx); err != nil {
		t.Fatal(err)
	}
	h, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	e.installer = h.String()
	return e
}

// publish pushes release v (revision rev) of channel under its tag, signed by signers (none:
// unsigned), with mod applied to its manifest.
func (e *resolveEnv) publish(t *testing.T, v string, rev int, channel string, mod func(*release.Manifest), signers ...*testutil.KeySigner) *release.Manifest {
	t.Helper()
	m := &release.Manifest{SchemaVersion: release.SchemaVersion, Name: "notes", ShortName: "notes", ProjectVersion: v, Revision: rev, ReleaseSeq: 1,
		Channel: channel, Tag: v + "-" + channel + "-" + string(rune('0'+rev)), Date: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Inputs: "sha256:" + strings.Repeat("a", 64),
		Scheme: release.Scheme{Provider: "semver"}, StowageVersion: "0.57.0", Artifacts: release.Artifacts{Installer: e.installer}}
	if mod != nil {
		mod(m)
	}
	data, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	e.putAnnotated(t, m.Tag, data, m.Annotations(), signers...)
	return m
}

// put pushes data as a release manifest under tag, signed by signers.
func (e *resolveEnv) put(t *testing.T, tag string, data []byte, signers ...*testutil.KeySigner) {
	t.Helper()
	e.putAnnotated(t, tag, data, nil, signers...)
}

// putAnnotated is put with the release artifact's annotations (release.Manifest.Annotations).
func (e *resolveEnv) putAnnotated(t *testing.T, tag string, data []byte, ann map[string]string, signers ...*testutil.KeySigner) {
	t.Helper()
	ref, err := e.c.Tag(e.prefix+"/notes-release", tag)
	if err != nil {
		t.Fatal(err)
	}
	h, err := e.c.PutArtifact(context.Background(), ref, registry.Artifact{Type: release.MediaType, Data: data, Annotations: ann})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range signers {
		s.Sign(t, ref.Context().Digest(h.String()))
	}
}

// keyFile writes s's public key to a file, its path.
func keyFile(t *testing.T, s *testutil.KeySigner) string {
	t.Helper()
	dir := t.TempDir()
	testutil.Write(t, dir, "cosign.pub", string(s.PEM))
	return filepath.Join(dir, "cosign.pub")
}

// resolve runs `stowage resolve <prefix>/notes-installer args…`: its output, its error output and
// its exit code (0, 3 for a refusal, 1 for any other error).
func (e *resolveEnv) resolve(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	return e.run(t, append([]string{"resolve", e.prefix + "/notes-installer"}, args...)...)
}

// run runs stowage with args: its output, its error output and its exit code.
func (e *resolveEnv) run(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var out, errOut bytes.Buffer
	o := &options{buildVersion: "0.57.0", getenv: func(string) string { return "" }, login: authn.NewMultiKeychain(), now: time.Now, out: &out, err: &errOut}
	cmd := newRoot(o)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	code := 0
	var exit ExitError
	switch {
	case errors.As(err, &exit):
		code = exit.Code
	case err != nil:
		code = 1
		errOut.WriteString(err.Error())
	}
	return out.String(), errOut.String(), code
}

// keyID is `openssl pkey -pubin -outform DER | sha256sum` of a PEM public key.
func keyID(t *testing.T, pemKey []byte) string {
	t.Helper()
	b, _ := pem.Decode(pemKey)
	if b == nil {
		t.Fatal("no PEM block")
	}
	sum := sha256.Sum256(b.Bytes)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// A version's latest signed revision resolves to the installer its manifest names, signed by the
// key given, as one JSON object.
func TestResolveASignedRelease(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	e.publish(t, "2.0.0", 1, "stable", nil, e.signer)
	e.publish(t, "2.0.0", 2, "stable", func(m *release.Manifest) { m.StowageVersion = "0.58.0" }, e.signer)
	e.publish(t, "2.0.0", 3, "stable", nil) // unsigned: passed over
	out, stderr, code := e.resolve(t, "2.0.0", "--key", keyFile(t, e.signer), "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	want := map[string]any{"format": float64(install.MachineFormat), "name": "notes", "release": map[string]any{"version": "2.0.0", "revision": float64(2)},
		"channel": "stable", "installer": e.prefix + "/notes-installer@" + e.installer, "opentofu": "", "stowage_version": "0.58.0", "signed_by": keyID(t, e.signer.PEM), "yanked": false}
	if g, w := mustJSON(t, got), mustJSON(t, want); g != w {
		t.Errorf("got  %s\nwant %s", g, w)
	}
	// --revision takes that revision; the text output names the same.
	out, stderr, code = e.resolve(t, "2.0.0", "--key", keyFile(t, e.signer), "--revision", "1")
	if code != 0 || !strings.Contains(out, "notes 2.0.0 (revision 1), channel stable\n") || !strings.Contains(out, "installer  "+e.prefix+"/notes-installer@"+e.installer+"\n") ||
		!strings.Contains(out, "stowage    0.57.0\n") || !strings.Contains(out, "signed by  "+keyID(t, e.signer.PEM)) {
		t.Errorf("--revision 1: exit %d: %s%s", code, out, stderr)
	}
	// The unsigned revision 3 is refused when asked for.
	if _, stderr, code := e.resolve(t, "2.0.0", "--key", keyFile(t, e.signer), "--revision", "3"); code != 3 || !strings.Contains(stderr, "is not signed by a key given (--key)") {
		t.Errorf("--revision 3: exit %d: %s", code, stderr)
	}
}

// Of several keys given, the one whose signature the release carries is signed_by.
func TestResolveNamesTheKeyThatSigned(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	other := testutil.NewKeySigner(t)
	e.publish(t, "2.0.0", 1, "stable", nil, e.signer)
	out, stderr, code := e.resolve(t, "2.0.0", "--key", keyFile(t, other), "--key", keyFile(t, e.signer), "--json")
	var got install.Resolution
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.SignedBy != keyID(t, e.signer.PEM) || got.SignedBy == keyID(t, other.PEM) {
		t.Errorf("exit %d: %s%s", code, out, stderr)
	}
}

// Each refusal exits 3, with no object on standard output, its reason and its fix on standard error.
func TestResolveRefusals(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	other := testutil.NewKeySigner(t)
	e.publish(t, "2.0.0", 1, "stable", nil, e.signer)
	e.publish(t, "2.1.0", 1, "stable", nil, other)
	e.publish(t, "3.0.0", 1, "stable", func(m *release.Manifest) { m.Yanked = &release.Yank{Reason: "data loss", Date: m.Date} }, e.signer)
	e.publish(t, "4.0.0", 1, "beta", nil, e.signer)
	e.publish(t, "4.0.0", 1, "stable", nil, e.signer)
	e.publish(t, "5.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.Installer = "" }, e.signer)
	key := keyFile(t, e.signer)
	for _, c := range []struct {
		name string
		args []string
		want []string
	}{
		{"another key", []string{"2.1.0"}, []string{"notes 2.1.0 (revision 1, 2.1.0-stable-1) is not signed by a key given (--key)", "give --key a public key notes signs its releases with (one its project lists in signing.public_keys)"}},
		{"no such version", []string{"9.0.0"}, []string{"notes 9.0.0 is not published in", "choose a version published in"}},
		{"not on the channel", []string{"2.0.0", "--channel", "beta"}, []string{"notes 2.0.0 is not published on beta", "choose a version published on beta"}},
		{"no such revision", []string{"2.0.0", "--revision", "2"}, []string{"notes 2.0.0 (revision 2) is not published in", "choose a revision published in"}},
		{"no such revision on the channel", []string{"2.0.0", "--revision", "2", "--channel", "stable"}, []string{"notes 2.0.0 (revision 2) is not published on stable", "choose a revision published on stable"}},
		{"yanked", []string{"3.0.0"}, []string{"notes 3.0.0 (revision 1) is yanked on stable: data loss", "--allow-yanked"}},
		{"on two channels", []string{"4.0.0"}, []string{"notes 4.0.0 is published on beta, stable", "add --channel, one of beta, stable"}},
		{"no installer", []string{"5.0.0"}, []string{"was published without an installer", "choose a release published with its installer"}},
		{"a version the scheme refuses", []string{"two"}, []string{"two: not a version of notes", "give a version semver spells"}},
		{"a version the scheme refuses, on a channel", []string{"two", "--channel", "stable"}, []string{"two: not a version of notes", "give a version semver spells"}},
		{"not a channel name", []string{"2.0.0", "--channel", "Stable"}, []string{`--channel "Stable" is not a channel name`}},
	} {
		out, stderr, code := e.resolve(t, append(c.args, "--key", key, "--json")...)
		if code != 3 || out != "" {
			t.Errorf("%s: exit %d, out %q: %s", c.name, code, out, stderr)
		}
		for _, w := range c.want {
			if !strings.Contains(stderr, w) {
				t.Errorf("%s: %s, want %q", c.name, stderr, w)
			}
		}
	}
	// The yanked release with --allow-yanked, said yanked.
	out, stderr, code := e.resolve(t, "3.0.0", "--key", key, "--allow-yanked", "--json")
	var got install.Resolution
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || !got.Yanked || got.Release.Version != "3.0.0" {
		t.Errorf("--allow-yanked: exit %d: %s%s", code, out, stderr)
	}
	if out, _, code := e.resolve(t, "3.0.0", "--key", key, "--allow-yanked"); code != 0 || !strings.Contains(out, "yanked     data loss\n") {
		t.Errorf("--allow-yanked text: exit %d: %s", code, out)
	}
	// A revision on one channel alone needs no --channel.
	e.publish(t, "4.0.0", 2, "stable", nil, e.signer)
	if out, stderr, code := e.resolve(t, "4.0.0", "--key", key, "--revision", "2", "--json"); code != 0 || !strings.Contains(out, `"channel": "stable"`) {
		t.Errorf("--revision 2: exit %d: %s%s", code, out, stderr)
	}
	// Without --channel, a channel holding the version unsigned is not a choice: the one signed
	// release on another resolves.
	e.publish(t, "6.0.0", 1, "beta", nil)
	e.publish(t, "6.0.0", 1, "stable", nil, e.signer)
	if out, stderr, code := e.resolve(t, "6.0.0", "--key", key, "--json"); code != 0 || !strings.Contains(out, `"channel": "stable"`) {
		t.Errorf("6.0.0: exit %d: %s%s", code, out, stderr)
	}
	// A signed release yanked on one channel counts there: never bypassed through another channel.
	e.publish(t, "7.0.0", 1, "beta", func(m *release.Manifest) { m.Yanked = &release.Yank{Reason: "bug", Date: m.Date} }, e.signer)
	e.publish(t, "7.0.0", 1, "stable", nil, e.signer)
	if _, stderr, code := e.resolve(t, "7.0.0", "--key", key); code != 3 || !strings.Contains(stderr, "add --channel, one of beta (yanked there), stable") {
		t.Errorf("7.0.0: exit %d: %s", code, stderr)
	}
	if _, stderr, code := e.resolve(t, "7.0.0", "--key", key, "--allow-yanked"); code != 3 || !strings.Contains(stderr, "add --channel, one of beta, stable\n") {
		t.Errorf("7.0.0 --allow-yanked: exit %d: %s", code, stderr)
	}
	// Yanked on every channel: no --channel resolves it, the yank is the refusal.
	e.publish(t, "7.2.0", 1, "beta", func(m *release.Manifest) { m.Yanked = &release.Yank{Reason: "bug", Date: m.Date} }, e.signer)
	e.publish(t, "7.2.0", 1, "stable", func(m *release.Manifest) { m.Yanked = &release.Yank{Reason: "bug", Date: m.Date} }, e.signer)
	if _, stderr, code := e.resolve(t, "7.2.0", "--key", key); code != 3 || !strings.Contains(stderr, "notes 7.2.0 (revision 1) is yanked on beta: bug") {
		t.Errorf("7.2.0: exit %d: %s", code, stderr)
	}
	// A yanked revision asked: the fix names --revision.
	e.publish(t, "7.3.0", 1, "stable", func(m *release.Manifest) { m.Yanked = &release.Yank{Reason: "bug", Date: m.Date} }, e.signer)
	e.publish(t, "7.3.0", 2, "stable", nil, e.signer)
	if _, stderr, code := e.resolve(t, "7.3.0", "--key", key, "--revision", "1"); code != 3 || !strings.Contains(stderr, "choose another revision (or drop --revision for the latest one not yanked)") {
		t.Errorf("7.3.0 --revision 1: exit %d: %s", code, stderr)
	}
	// Signed and yanked on one channel, unsigned on another: the yank is the refusal.
	e.publish(t, "7.1.0", 1, "alpha", nil)
	e.publish(t, "7.1.0", 1, "beta", func(m *release.Manifest) { m.Yanked = &release.Yank{Reason: "bug", Date: m.Date} }, e.signer)
	if _, stderr, code := e.resolve(t, "7.1.0", "--key", key); code != 3 || !strings.Contains(stderr, "notes 7.1.0 (revision 1) is yanked on beta: bug") {
		t.Errorf("7.1.0: exit %d: %s", code, stderr)
	}
	// Nowhere signed: the first channel's refusal.
	e.publish(t, "8.0.0", 1, "beta", nil)
	e.publish(t, "8.0.0", 1, "stable", nil)
	if _, stderr, code := e.resolve(t, "8.0.0", "--key", key); code != 3 || !strings.Contains(stderr, "notes 8.0.0 (revision 1, 8.0.0-beta-1) is not signed by a key given") {
		t.Errorf("8.0.0: exit %d: %s", code, stderr)
	}
	// --channel chooses among two.
	if out, stderr, code := e.resolve(t, "4.0.0", "--key", key, "--channel", "beta", "--json"); code != 0 || !strings.Contains(out, `"channel": "beta"`) {
		t.Errorf("--channel beta: exit %d: %s%s", code, out, stderr)
	}
}

// A project that changed its scheme is judged by each: a version the latest scheme takes is not
// refused by an earlier one whose tag sorts after it.
func TestResolveJudgesEveryScheme(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	e.publish(t, "2025.06", 1, "stable", func(m *release.Manifest) {
		m.Scheme = release.Scheme{Provider: "calver", Config: map[string]any{"format": "YYYY.0M"}}
	}, e.signer)
	e.publish(t, "10.0.0", 1, "stable", nil, e.signer)
	key := keyFile(t, e.signer)
	if _, stderr, code := e.resolve(t, "10.1.0", "--key", key); code != 3 || !strings.Contains(stderr, "notes 10.1.0 is not published in") {
		t.Errorf("10.1.0: exit %d: %s", code, stderr)
	}
	// And one only the earlier scheme takes, its tag sorting after the latest's.
	if _, stderr, code := e.resolve(t, "2025.07", "--key", key); code != 3 || !strings.Contains(stderr, "notes 2025.07 is not published in") {
		t.Errorf("2025.07: exit %d: %s", code, stderr)
	}
	if _, stderr, code := e.resolve(t, "two", "--key", key); code != 3 || !strings.Contains(stderr, "two: not a version of notes (10.0.0-stable-1's scheme, semver)") {
		t.Errorf("two: exit %d: %s", code, stderr)
	}
	// A `command` scheme runs only where the project publishes: no version is refused by spelling.
	e.publish(t, "x-1", 1, "beta", func(m *release.Manifest) { m.Scheme = release.Scheme{Provider: "command"} }, e.signer)
	if _, stderr, code := e.resolve(t, "x-2", "--key", key); code != 3 || !strings.Contains(stderr, "notes x-2 is not published in") {
		t.Errorf("x-2 beside a command scheme: exit %d: %s", code, stderr)
	}
}

// A release manifest that does not decode, an installer the registry does not hold, an argument
// that names no installer and a key that is no public key are failures (exit 1), never a refusal.
func TestResolveFailures(t *testing.T) {
	t.Parallel()
	e := newResolveEnv(t)
	key := keyFile(t, e.signer)
	e.publish(t, "2.0.0", 1, "stable", func(m *release.Manifest) { m.Artifacts.Installer = "sha256:" + strings.Repeat("b", 64) }, e.signer)
	if _, stderr, code := e.resolve(t, "2.0.0", "--key", key); code != 1 || !strings.Contains(stderr, "its installer "+e.prefix+"/notes-installer@sha256:bbbb") {
		t.Errorf("no installer: exit %d: %s", code, stderr)
	}
	e.put(t, "1.0.0-stable-1", []byte(`{"schemaVersion": 2, "name": "notes"}`), e.signer)
	// Fail closed: the manifest not read could be the version asked, on any channel.
	for _, v := range []string{"2.0.0", "9.0.0"} {
		if _, stderr, code := e.resolve(t, v, "--key", key); code != 1 || !strings.Contains(stderr, "release manifest 1.0.0-stable-1 could not be read (from a newer Stowage? resolve with the stowage that published it)") {
			t.Errorf("malformed, %s: exit %d: %s", v, code, stderr)
		}
	}
	// A test release's flags are refused: resolve publishes nothing, and --key alone is trusted.
	for _, f := range []string{"test-registry", "test-key", "test-public-key", "shapes", "test-push", "test-pull"} {
		if _, stderr, code := e.resolve(t, "2.0.0", "--key", key, "--"+f, "x"); code != 1 || !strings.Contains(stderr, "--"+f+": resolve publishes nothing and trusts --key alone") {
			t.Errorf("--%s: exit %d: %s", f, code, stderr)
		}
	}
	dir := t.TempDir()
	testutil.Write(t, dir, "bad.pub", "not a key")
	bad := filepath.Join(dir, "bad.pub")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"2.0.0", "--key", bad}, "--key: public key " + bad},
		{[]string{"2.0.0"}, `required flag(s) "key" not set`},
		{[]string{"2.0.0", "--key", key, "--revision", "0"}, "--revision 0: a revision is 1 or more"},
	} {
		if _, stderr, code := e.resolve(t, c.args...); code != 1 || !strings.Contains(stderr, c.want) {
			t.Errorf("%v: exit %d: %s, want %q", c.args, code, stderr, c.want)
		}
	}
	var out, errOut bytes.Buffer
	cmd := newRoot(&options{getenv: func(string) string { return "" }, login: authn.NewMultiKeychain(), out: &out, err: &errOut})
	cmd.SetArgs([]string{"resolve", e.prefix + "/notes-release", "2.0.0", "--key", key})
	if err := cmd.ExecuteContext(context.Background()); err == nil || errors.As(err, new(ExitError)) || !strings.Contains(err.Error(), "is not an installer repository") {
		t.Errorf("not an installer: %v", err)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
