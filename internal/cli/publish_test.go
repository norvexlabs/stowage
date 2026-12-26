package cli

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"

	"github.com/norvexlabs/stowage/internal/cloud"
	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/installerbin"
	"github.com/norvexlabs/stowage/internal/keyless"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
	"github.com/norvexlabs/stowage/internal/testutil/sigstoretest"
)

type randomBuilder struct {
	n    int
	seen func(*project.Project) // when set, sees the project of each build
}

func (b *randomBuilder) Build(_ context.Context, p *project.Project, _ publish.BuildRequest) (v1.Image, func(), error) {
	b.n++
	if b.seen != nil {
		b.seen(p)
	}
	img, err := amd64Image(64, 1)
	return img, func() {}, err
}

// registryProject is the minimal example publishing to an in-process registry with a token, its
// upstream postgres image swapped for one built (the stand-in builder cannot mirror Docker Hub).
func registryProject(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	root := testutil.CopyExample(t, "minimal")
	host := strings.TrimPrefix(srv.URL, "http://")
	testutil.SetYAML(t, root, "stowage.yaml", []string{"registry", "prefix"}, host+"/acme/notes")
	testutil.SetYAML(t, root, "stowage.yaml", []string{"registry", "push"}, map[string]any{"provider": "token", "user": "publisher", "token_env": "NOTES_PUSH_TOKEN"})
	testutil.SetYAML(t, root, "stowage.yaml", []string{"images", "postgres"}, map[string]any{"context": "api", "dockerfile": "api/Dockerfile"})
	// The OS bundle and its disks are publish's tests' (a Docker build of Kairos is no unit test).
	testutil.SetYAML(t, root, "stowage.yaml", []string{"shapes", "kairos"}, nil)
	return root
}

func run(t *testing.T, b *randomBuilder, env map[string]string, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	o := &options{buildVersion: "0.1.0", getenv: func(k string) string { return env[k] }, builder: b, installers: testInstallers, cacheDir: t.TempDir(),
		now: func() time.Time { return time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC) }, out: &out, err: &errOut}
	cmd := newRoot(o)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

// testInstallers are an installer per platform, as a release build embeds them.
func testInstallers() (installerbin.Set, error) {
	s := installerbin.Set{}
	for _, p := range installerbin.Platforms {
		s[p] = installerbin.Of([]byte("exe " + p))
	}
	return s, nil
}

func TestPublishCommands(t *testing.T) {
	root := registryProject(t)
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}

	testutil.Edit(t, root, "deploy/compose.yaml", "${LOG_LEVEL:-info}", "${LOG_LEVEL}")
	if _, logs, err := run(t, b, env, "-C", root, "ship"); err == nil || !strings.Contains(err.Error(), "lint: 1 error(s)") || !strings.Contains(logs, "LOG_LEVEL") || b.n != 0 {
		t.Fatalf("ship with a lint error: %v (%d builds)\n%s", err, b.n, logs)
	}
	testutil.Edit(t, root, "deploy/compose.yaml", "${LOG_LEVEL}", "${LOG_LEVEL:-info}")
	if _, _, err := run(t, b, map[string]string{}, "-C", root, "ship"); err == nil || !strings.Contains(err.Error(), "NOTES_PUSH_TOKEN is not set") {
		t.Fatalf("ship without a token: %v", err)
	}
	out, logs, err := run(t, b, env, "-C", root, "ship", "--channel", "beta")
	if err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	if !strings.Contains(out, "notes 1.0.0 revision 1 · channel beta · tag beta-1.0.0 · seq 1") || !strings.Contains(out, "\ndocker: installable\nkubernetes: installable\n") || b.n != 6 {
		t.Fatalf("ship output (%d builds):\n%s", b.n, out)
	}
	// Read-only commands use the pull account (here anonymous): no publisher token needed.
	if out, _, err := run(t, b, map[string]string{}, "-C", root, "verify", "--channel", "beta"); err != nil || !strings.Contains(out, "ok") {
		t.Fatalf("verify: %v\n%s", err, out)
	}
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if _, _, err := runNoBuilder(t, "-C", root, "releases"); err != nil {
		t.Fatalf("releases without HOME: %v", err)
	}
	if _, _, err := run(t, b, map[string]string{}, "-C", root, "releases"); err != nil {
		t.Fatalf("releases without the publisher token: %v", err)
	}
	if _, _, err := run(t, b, env, "-C", root, "promote", "1.0.0", "--from", "beta", "--to", "stable"); err != nil {
		t.Fatalf("promote: %v", err)
	}
	if b.n != 6 {
		t.Fatalf("promote built %d images", b.n-6)
	}
	if _, _, err := run(t, b, env, "-C", root, "promote", "0.9.0", "--from", "beta", "--to", "stable"); err == nil || !strings.Contains(err.Error(), "the tree is at 1.0.0") {
		t.Fatalf("promote of another version: %v", err)
	}
	out, _, err = run(t, b, env, "-C", root, "releases", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rs []struct {
		Manifest struct {
			Channel string `json:"channel"`
			Tag     string `json:"tag"`
		} `json:"manifest"`
	}
	if err := json.Unmarshal([]byte(out), &rs); err != nil || len(rs) != 2 || rs[0].Manifest.Tag != "beta-1.0.0" || rs[1].Manifest.Tag != "1.0.0" {
		t.Fatalf("releases: %v\n%s", err, out)
	}
	if _, _, err := run(t, b, env, "-C", root, "yank", "1.0.0"); err == nil || !strings.Contains(err.Error(), "--reason") {
		t.Fatalf("yank without a reason: %v", err)
	}
	if _, _, err := run(t, b, env, "-C", root, "yank", "1.0.0", "--channel", "stable", "--reason", "bad"); err != nil {
		t.Fatalf("yank: %v", err)
	}
	if _, _, err := run(t, b, env, "-C", root, "verify", "--channel", "stable"); err == nil {
		t.Fatal("verify passed on a channel whose only release is yanked")
	}
	if _, _, err := run(t, b, env, "-C", root, "prune"); err == nil || !strings.Contains(err.Error(), "--channel") {
		t.Fatalf("prune without a channel: %v", err)
	}
	for args, want := range map[string]string{"--keep 1 1.0.0": "give one of them", "--keep 0": "--keep 0: keep 1 release or more"} {
		if _, _, err := run(t, b, env, append([]string{"-C", root, "prune", "--channel", "stable"}, strings.Fields(args)...)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("prune %s: %v", args, err)
		}
	}
	if out, _, err := run(t, b, env, "-C", root, "prune", "--channel", "stable", "--keep", "1"); err != nil || strings.TrimSpace(out) != "" {
		t.Fatalf("prune --keep 1 of an immutable channel of one release: %v\n%s", err, out)
	}
	if out, _, err := run(t, b, env, "-C", root, "prune", "--channel", "beta", "1.0.0"); err != nil || strings.TrimSpace(out) != "beta-1.0.0" {
		t.Fatalf("prune: %v\n%s", err, out)
	}
}

// writeKey writes data at path, its directory made.
func writeKey(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A release's report ends with the bootstrap by digest: checked with the project's key first when
// it signs, said unsigned when it does not.
func TestShipPrintsTheBootstrapByDigest(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	o := &options{out: &b}
	root := t.TempDir()
	for f, c := range map[string]elliptic.Curve{"old.pub": elliptic.P256(), "new.pub": elliptic.P384(), "p521.pub": elliptic.P521()} {
		writeKey(t, filepath.Join(root, "keys", f), testutil.NewKeySignerOn(t, c).PEM)
	}
	p := &project.Project{Root: root, Spec: &spec.Spec{Registry: spec.Registry{Prefix: "ghcr.io/acme/notes"},
		Signing: spec.Signing{{Name: "cosign-key", Config: map[string]any{"keys": []any{"env://K"}, "public_keys": []any{"keys/old.pub", "keys/new.pub", "keys/p521.pub"}}}}}}
	r := &publish.Ref{Manifest: &release.Manifest{Name: "notes", ProjectVersion: "1.4.0", Revision: 2, Artifacts: release.Artifacts{Installer: "sha256:abc"}}}
	o.printBootstrap(p, r)
	const pinned = "ghcr.io/acme/notes/notes-installer@sha256:abc"
	// Each key the installs trust, read from the project's root: in a rotation either signs. A
	// key past P-256 names the hash cosign signed with, which its verify does not take by itself.
	keys := filepath.Join(root, "keys")
	if want := "Check the installer: cosign verify --key " + keys + "/old.pub --insecure-ignore-tlog=true " + pinned +
		"\n  or, with another key: cosign verify --key " + keys + "/new.pub --signature-digest-algorithm sha384 --insecure-ignore-tlog=true " + pinned +
		"\n  or, with another key: cosign verify --key " + keys + "/p521.pub --signature-digest-algorithm sha512 --insecure-ignore-tlog=true " + pinned +
		"\nThen: docker run --rm " + pinned + " > notes.sh\n"; b.String() != want {
		t.Errorf("signed:\n%s", b.String())
	}
	// A workflow, beside the keys or alone, is checked by its name and issuer.
	keysOnly := p.Spec.Signing
	id := spec.Provider{Name: "cosign-keyless", Config: map[string]any{"issuer": "https://token.actions.githubusercontent.com", "repository": "acme/hello",
		"repository_id": 101, "owner_id": 7, "workflow": "release.yml", "tag": "v{v}"}}
	for lead, l := range map[string]spec.Signing{"Check the installer: ": {id}, "  or, by the release workflow: ": {keysOnly[0], id}} {
		b.Reset()
		p.Spec.Signing = l
		o.printBootstrap(p, r)
		if want := lead + "cosign verify --certificate-identity https://github.com/acme/hello/.github/workflows/release.yml@refs/tags/v1.4.0-r2 --certificate-github-workflow-ref refs/tags/v1.4.0-r2 --certificate-oidc-issuer https://token.actions.githubusercontent.com " + pinned + "\n"; !strings.Contains(b.String(), want) || strings.Contains(b.String(), "Not signed") {
			t.Errorf("a workflow:\n%s", b.String())
		}
	}
	p.Spec.Signing = keysOnly
	// A key file that is not a public key is said, and no command given for it.
	writeKey(t, filepath.Join(keys, "new.pub"), []byte("not a key\n"))
	b.Reset()
	if o.printBootstrap(p, r); !strings.Contains(b.String(), "Check the installer with the project's public key: signing.public_keys: "+keys+"/new.pub holds no PEM PUBLIC KEY block") || strings.Contains(b.String(), "new.pub --") {
		t.Errorf("not a key:\n%s", b.String())
	}
	// A key it cannot name is said, never taken for no signing.
	b.Reset()
	p.Spec.Signing[0].Config["public_keys"] = []any{"../outside.pub"}
	if o.printBootstrap(p, r); !strings.Contains(b.String(), "Check the installer with the project's public key: signing.public_keys: ") || strings.Contains(b.String(), "Not signed") {
		t.Errorf("an unreadable key:\n%s", b.String())
	}
	b.Reset()
	p.Spec.Signing = nil
	o.printBootstrap(p, r)
	if !strings.HasPrefix(b.String(), "Not signed (no signing): an install trusts whatever the registry serves.\nThen: docker run --rm "+pinned) {
		t.Errorf("unsigned:\n%s", b.String())
	}
	b.Reset()
	o.json = true
	if o.printBootstrap(p, r); b.Len() != 0 {
		t.Errorf("--json: %q", b.String())
	}
}

// runNoBuilder runs with the production builder selection (none injected).
func runNoBuilder(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	o := &options{buildVersion: "0.1.0", getenv: func(string) string { return "" }, now: time.Now, out: &out, err: &errOut}
	cmd := newRoot(o)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

func TestKeyURIsAreNotProjectFiles(t *testing.T) {
	for key, uri := range map[string]bool{
		"env://SIGNING_KEY": true, "hashivault://release": true, "awskms:///alias/release": true,
		"pkcs11:token=release;slot-id=0": true, "keys/release.key": false, "release.key": false,
	} {
		if publish.KeyIsURI(key) != uri {
			t.Errorf("%s: uri = %v", key, !uri)
		}
	}
}

func TestReleasesNeedsNoSigner(t *testing.T) {
	root := registryProject(t)
	b := &randomBuilder{}
	if _, logs, err := run(t, b, map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}, "-C", root, "ship", "--channel", "beta"); err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
	// Signing on, with no public key on disk, no cosign and no cache directory for its config:
	// listing still works, checking does not.
	testutil.Edit(t, root, "stowage.yaml", "images:", "signing: [{ provider: cosign-key, keys: [env://K], public_keys: [keys/gone.pub] }]\nimages:")
	t.Setenv("HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if out, _, err := run(t, b, map[string]string{"STOWAGE_COSIGN": "/nonexistent/cosign"}, "-C", root, "releases"); err != nil || !strings.Contains(out, "beta-1.0.0") {
		t.Fatalf("releases on a signed project: %v\n%s", err, out)
	}
	if _, _, err := run(t, b, map[string]string{"STOWAGE_COSIGN": "/nonexistent/cosign"}, "-C", root, "verify", "--channel", "beta"); err == nil {
		t.Fatal("verify passed without being able to check a signature")
	}
}

// amd64Image is a random image whose config says linux/amd64, like every image ship builds.
func amd64Image(size, layers int64) (v1.Image, error) {
	img, err := random.Image(size, layers)
	if err != nil {
		return nil, err
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", "amd64"
	return mutate.ConfigFile(img, cf)
}

// The pull account's password comes from the publisher's environment: ship refuses without it,
// and it is one of the installer's inputs.
func TestShipBakesThePullAccountFromTheEnvironment(t *testing.T) {
	root := registryProject(t)
	testutil.SetYAML(t, root, "stowage.yaml", []string{"registry", "pull"}, map[string]any{"provider": "token", "user": "pull", "token_env": "NOTES_PULL_TOKEN"})
	b := &randomBuilder{}
	if _, _, err := run(t, b, map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}, "-C", root, "ship", "--channel", "beta"); err == nil ||
		!strings.Contains(err.Error(), "NOTES_PULL_TOKEN is not set: the pull account's password is baked into the installer") {
		t.Fatalf("ship without the pull password: %v", err)
	}
	installer := func(pw string) string {
		t.Helper()
		out, logs, err := run(t, b, map[string]string{"NOTES_PULL_TOKEN": pw}, "-C", root, "plan", "--json")
		if err != nil {
			t.Fatalf("%v\n%s", err, logs)
		}
		var g graph.Graph
		if err := json.Unmarshal([]byte(out), &g); err != nil {
			t.Fatal(err)
		}
		n, _ := g.Node(graph.KindInstaller)
		return n.Inputs
	}
	if installer("a") == installer("b") {
		t.Fatal("the pull password does not reach the installer's inputs")
	}
	if _, logs, err := run(t, b, nil, "-C", root, "plan"); err != nil || !strings.Contains(logs, "NOTES_PULL_TOKEN is not set: the installer's inputs leave out") {
		t.Fatalf("plan without the pull password: %v\n%s", err, logs)
	}
	if _, logs, err := runNoBuilder(t, "-C", root, "plan"); err != nil || !strings.Contains(logs, "this stowage carries no installer") {
		t.Fatalf("plan without an installer: %v\n%s", err, logs)
	}
	if _, logs, err := run(t, b, nil, "-C", root, "plan"); err != nil || strings.Contains(logs, "stowage.lock") {
		t.Fatalf("plan with the pinned stowage: %v\n%s", err, logs)
	}
	testutil.Edit(t, root, "stowage.lock", "stowage: 0.1.0", "stowage: 0.2.0")
	if _, logs, err := run(t, b, nil, "-C", root, "plan"); err != nil || !strings.Contains(logs, "warning: stowage.lock pins stowage 0.2.0, this is an older 0.1.0") {
		t.Fatalf("plan with another pin: %v\n%s", err, logs)
	}
	if _, _, err := run(t, b, map[string]string{"NOTES_PUSH_TOKEN": "t0ken", "NOTES_PULL_TOKEN": "a"}, "-C", root, "ship", "--channel", "beta"); err == nil || !strings.Contains(err.Error(), "pins stowage 0.2.0") {
		t.Fatalf("ship with another pin: %v", err)
	}
	testutil.Edit(t, root, "stowage.lock", "stowage: 0.2.0", "stowage: 0.1.0")
	if _, logs, err := run(t, b, map[string]string{"NOTES_PUSH_TOKEN": "t0ken", "NOTES_PULL_TOKEN": "a"}, "-C", root, "ship", "--channel", "beta"); err != nil {
		t.Fatalf("%v\n%s", err, logs)
	}
}

// OpenTofu, which registers the cloud images, gets the clouds' credentials and never the registry
// accounts' tokens, cosign's secrets or Stowage's own settings.
func TestCloudEnvHidesStowagesSecrets(t *testing.T) {
	for k, v := range map[string]string{"REG_PUSH": "p", "REG_PULL": "q", "SIGN_KEY": "k", "COSIGN_PASSWORD": "c",
		"STOWAGE_GCP_BUCKET": "b", "GOOGLE_APPLICATION_CREDENTIALS": "/key.json", "AWS_SECRET_ACCESS_KEY": "s", "TF_DATA_DIR": "/x", "TF_CLI_ARGS_apply": "-target=x",
		"VAULT_TOKEN": "v", "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "a", "ACTIONS_ID_TOKEN_REQUEST_URL": "u"} {
		t.Setenv(k, v)
	}
	token := func(env string) spec.Provider {
		return spec.Provider{Name: "token", Config: map[string]any{"user": "u", "token_env": env}}
	}
	p := &project.Project{Spec: &spec.Spec{
		Registry: spec.Registry{Push: token("REG_PUSH"), Pull: token("REG_PULL")},
		Signing:  spec.Signing{{Name: "cosign-key", Config: map[string]any{"keys": []any{"env://SIGN_KEY"}, "public_keys": []string{"k.pub"}}}},
	}}
	got := map[string]bool{}
	for _, kv := range cloudEnv(p) {
		k, _, _ := strings.Cut(kv, "=")
		got[k] = true
	}
	// The job's identity is a cloud's own business (Azure's OIDC login) unless it signs.
	if !got["ACTIONS_ID_TOKEN_REQUEST_TOKEN"] || !got["ACTIONS_ID_TOKEN_REQUEST_URL"] {
		t.Error("ACTIONS_ID_TOKEN_* hidden from a project signing with a key")
	}
	keyless := &project.Project{Spec: &spec.Spec{Registry: p.Spec.Registry, Signing: spec.Signing{{Name: "cosign-keyless", Config: map[string]any{"issuer": "https://token.actions.githubusercontent.com",
		"repository": "acme/hello", "repository_id": 101, "owner_id": 7, "workflow": "release.yml", "tag": "v{v}"}}}}}
	for _, kv := range cloudEnv(keyless) {
		if strings.HasPrefix(kv, "ACTIONS_ID_TOKEN_") {
			t.Error("the signing identity given to OpenTofu")
		}
	}
	// Vault's token is a cloud's own business unless it signs.
	if !got["VAULT_TOKEN"] {
		t.Error("VAULT_TOKEN hidden with an env:// key")
	}
	// Any of the keys: the second one here.
	p.Spec.Signing[0].Config["keys"] = []any{"env://SIGN_KEY", "hashivault://release"}
	for _, kv := range cloudEnv(p) {
		if strings.HasPrefix(kv, "VAULT_TOKEN=") {
			t.Error("VAULT_TOKEN given to OpenTofu with a hashivault:// key")
		}
	}
	for _, k := range []string{"REG_PUSH", "REG_PULL", "SIGN_KEY", "COSIGN_PASSWORD", "STOWAGE_GCP_BUCKET", "TF_DATA_DIR", "TF_CLI_ARGS_apply"} {
		if got[k] {
			t.Errorf("%s given to OpenTofu", k)
		}
	}
	for _, k := range []string{"GOOGLE_APPLICATION_CREDENTIALS", "AWS_SECRET_ACCESS_KEY", "PATH"} {
		if !got[k] {
			t.Errorf("%s not given to OpenTofu", k)
		}
	}
}

// A cloud's settings turn its registration on: some only are refused, and so is a missing tofu,
// before anything is built.
func TestCloudSettings(t *testing.T) {
	p := &project.Project{Spec: &spec.Spec{Shapes: spec.Shapes{Kairos: &spec.KairosShape{CloudPublish: []string{"aws", "gcp"}}}}}
	env := map[string]string{"STOWAGE_GCP_PROJECT": "p"}
	o := &options{getenv: func(k string) string { return env[k] }}
	if _, _, err := o.clouds(p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "set STOWAGE_GCP_BUCKET too") {
		t.Errorf("gcp partly set: %v", err)
	}
	env["STOWAGE_GCP_BUCKET"] = "b"
	t.Setenv("PATH", t.TempDir())
	if _, _, err := o.clouds(p, t.TempDir()); err == nil || !strings.Contains(err.Error(), "tofu is not on PATH") {
		t.Errorf("no tofu: %v", err)
	}
	if err := testutil.WriteExecutable(filepath.Join(os.Getenv("PATH"), "tofu"), []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	up, vars, err := o.clouds(p, t.TempDir())
	if u, ok := up.(*cloud.Uploader); err != nil || !ok || u.Tofu == nil || vars["aws"] != nil || vars["gcp"]["bucket"] != "b" {
		t.Errorf("gcp set: %v, %v, %v", up, vars, err)
	}
	delete(env, "STOWAGE_GCP_PROJECT")
	delete(env, "STOWAGE_GCP_BUCKET")
	if up, _, err := o.clouds(p, t.TempDir()); up != nil || err != nil {
		t.Errorf("none set: %v, %v", up, err)
	}
}

// A version out of its month (version.scheme.month_guard), which lint only warns of, is not
// shipped: neither last month's nor next month's, before anything is built; this month's is, and
// once out, a ship of it again (resumed) and a later revision pass after the month's turn.
func TestShipRefusesAVersionOutOfItsMonth(t *testing.T) {
	t.Parallel()
	root := registryProject(t)
	testutil.SetYAML(t, root, "stowage.yaml", []string{"version", "scheme"}, map[string]any{"provider": "calver", "format": "YYYY.M.MICRO", "month_guard": "utc"})
	b := &randomBuilder{}
	env := map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	for _, v := range []string{"2026.9.1", "2026.11.1"} {
		testutil.Write(t, root, "VERSION", v+"\n")
		testutil.Write(t, root, "changes/"+v+".md", "- x\n")
		if _, logs, err := run(t, b, env, "-C", root, "ship"); err == nil || !strings.Contains(err.Error(), "version.scheme month_guard: version "+v+" is not in the current month (2026.10, UTC)") || b.n != 0 {
			t.Fatalf("%s: %v (%d builds)\n%s", v, err, b.n, logs)
		}
	}
	testutil.Write(t, root, "VERSION", "2026.10.1\n")
	testutil.Write(t, root, "changes/2026.10.1.md", "- x\n")
	if _, logs, err := run(t, b, env, "-C", root, "ship"); err != nil {
		t.Fatalf("this month's: %v\n%s", err, logs)
	}
	november := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)
	for _, args := range [][]string{{"ship"}, {"ship", "--revision", "2"}} {
		if _, logs, err := runAt(t, b, env, november, append([]string{"-C", root}, args...)...); err != nil {
			t.Fatalf("%v of a version out, in the next month: %v\n%s", args, err, logs)
		}
	}
	testutil.Write(t, root, "VERSION", "2026.10.2\n")
	testutil.Write(t, root, "changes/2026.10.2.md", "- x\n")
	if _, _, err := runAt(t, b, env, november, "-C", root, "ship"); err == nil || !strings.Contains(err.Error(), "month_guard") {
		t.Fatalf("a new version of last month: %v", err)
	}
}

// runAt is run at the time now.
func runAt(t *testing.T, b *randomBuilder, env map[string]string, now time.Time, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	o := &options{buildVersion: "0.1.0", getenv: func(k string) string { return env[k] }, builder: b, installers: testInstallers, cacheDir: t.TempDir(),
		now: func() time.Time { return now }, out: &out, err: &errOut}
	cmd := newRoot(o)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errOut.String(), err
}

// The summary names what each shape can install: the kairos shape's says whether vm create has
// disks to boot, and the ship that publishes them, a new revision on an immutable channel.
func TestShapeLines(t *testing.T) {
	t.Parallel()
	s, err := spec.Parse([]byte(`apiVersion: stowage/v1
name: notes
channels:
  stable: { tag: "{v}" }
  beta: { tag: "beta-{v}", mutable: true }
shapes:
  docker: {}
  kairos: { disk_formats: [qcow2] }
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		channel string
		a       release.Artifacts
		want    string
	}{
		{"own disks", "stable", release.Artifacts{Disks: map[string]string{"qcow2": "sha256:a", "raw": "sha256:b"}}, "kairos: disks raw, qcow2"},
		{"channel's disks", "stable", release.Artifacts{BootDisks: &release.BootDisks{Release: "1.0.0"}}, "kairos: no disks of its own — vm create boots 1.0.0's disks, then writes this release's OS"},
		{"none, immutable", "stable", release.Artifacts{}, "kairos: no disks — vm create refused; a ship of 1.2.0 with them publishes them (stowage ship --disks --channel stable --revision 3, from a tree at 1.2.0)"},
		{"none, mutable", "beta", release.Artifacts{}, "kairos: no disks — vm create refused; a ship of 1.2.0 with them publishes them (stowage ship --disks --channel beta --revision 2, from a tree at 1.2.0)"},
	} {
		c.a.OS = "sha256:os"
		got := shapeLines(s, &release.Manifest{ProjectVersion: "1.2.0", Channel: c.channel, Revision: 2, Artifacts: c.a})
		if want := []string{"docker: installable", c.want}; !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", c.name, got, want)
		}
	}
	// A release without an OS bundle (published before the tree declared the shape, or a build
	// that left it out) says the VM refuses it.
	if got := shapeLines(s, &release.Manifest{Channel: "stable", Revision: 2}); !slices.Equal(got, []string{"docker: installable", "kairos: no OS bundle — vm create and VM upgrades refused"}) {
		t.Errorf("no OS bundle: %q", got)
	}
	s.Shapes.Kairos.DiskFormats = nil
	if got := shapeLines(s, &release.Manifest{Channel: "stable", Revision: 2, Artifacts: release.Artifacts{OS: "sha256:os"}}); got[1] != "kairos: no disk_formats — the OS bundle alone, which upgrades a VM; vm create refused" {
		t.Errorf("no disk_formats: %q", got)
	}
}

// STOWAGE_RECIPE_CACHE sets how the builder's recipes meet the build cache; another value refuses
// ship before anything, and no command that builds nothing.
func TestRecipeCacheEnv(t *testing.T) {
	env := map[string]string{}
	at := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	o := &options{getenv: func(k string) string { return env[k] }, now: func() time.Time { return at }}
	for v, want := range map[string]publish.RecipeCache{"": publish.RecipeFresh, "day": publish.RecipeDay, "Fresh": publish.RecipeFresh} {
		env[publish.RecipeCacheEnv] = v
		if b := o.dockerBuilder(t.TempDir()); b.RecipeCache != want || !b.Now().Equal(at) {
			t.Errorf("%q: %q", v, b.RecipeCache)
		}
	}
	env[publish.RecipeCacheEnv] = "always"
	const refused = `STOWAGE_RECIPE_CACHE: "always" is no recipe cache: fresh (the default) or day`
	if _, err := o.recipeCache(); err == nil || err.Error() != refused {
		t.Errorf("%v", err)
	}
	root := registryProject(t)
	b := &randomBuilder{}
	if _, logs, err := run(t, b, map[string]string{"NOTES_PUSH_TOKEN": "t0ken", publish.RecipeCacheEnv: "always"}, "-C", root, "ship", "--channel", "beta"); err == nil || err.Error() != refused {
		t.Fatalf("%v\n%s", err, logs)
	}
	if b.n != 0 {
		t.Error("built")
	}
	// The builder carries it (a build refuses it); a command that builds nothing does not read it.
	if got := o.dockerBuilder(t.TempDir()).RecipeCache; got != "always" {
		t.Errorf("builder %q", got)
	}
	if _, logs, err := run(t, b, map[string]string{"NOTES_PUSH_TOKEN": "t0ken", publish.RecipeCacheEnv: "always"}, "-C", root, "releases"); err != nil {
		t.Errorf("releases: %v\n%s", err, logs)
	}
}

// A project signing with its workflow ships from that workflow alone; a prune, which signs
// nothing, needs none.
func TestKeylessOutsideAWorkflow(t *testing.T) {
	root := registryProject(t)
	testutil.Edit(t, root, "stowage.yaml", "\nimages:", `
signing: [{ provider: cosign-keyless, issuer: https://token.actions.githubusercontent.com, repository: acme/hello, repository_id: 101, owner_id: 7, workflow: release.yml, tag: "v{v}" }]
images:`)
	b, env := &randomBuilder{}, map[string]string{"NOTES_PUSH_TOKEN": "t0ken"}
	if _, logs, err := run(t, b, env, "-C", root, "ship"); !errors.Is(err, keyless.ErrNoWorkflow) || b.n != 0 {
		t.Fatalf("ship: %v (%d builds)\n%s", err, b.n, logs)
	}
	if _, logs, err := run(t, b, env, "-C", root, "prune", "--channel", "beta", "--keep", "3"); err != nil {
		t.Fatalf("prune: %v\n%s", err, logs)
	}
}

// A keyless project's job logging in to Azure by OIDC gives each OpenTofu run a fresh token for
// Azure, never the right to ask for one; any other project's run, or one given a token, is as it was.
func TestAzureTokenForAKeylessProject(t *testing.T) {
	t.Parallel()
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		c := sigstoretest.Run("v1.0.0")
		c.Subject = r.URL.Query().Get("audience")
		_ = json.NewEncoder(w).Encode(map[string]string{"value": c.Token()})
	}))
	t.Cleanup(srv.Close)
	keyless := spec.Signing{{Name: "cosign-keyless", Config: map[string]any{"issuer": "https://token.actions.githubusercontent.com", "repository": "acme/hello",
		"repository_id": 101, "owner_id": 7, "workflow": "release.yml", "tag": "v{v}"}}}
	for name, c := range map[string]struct {
		signing spec.Signing
		env     map[string]string
		want    int
	}{
		"keyless":                   {keyless, map[string]string{"ARM_USE_OIDC": "true"}, 2},
		"keyless, its own token":    {keyless, map[string]string{"ARM_USE_OIDC": "true", "ARM_OIDC_TOKEN_FILE_PATH": "/t"}, 0},
		"keyless, another login":    {keyless, nil, 0},
		"a project with no signing": {nil, map[string]string{"ARM_USE_OIDC": "true"}, 0},
	} {
		asked = 0
		env := map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": srv.URL, "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "runner"}
		maps.Copy(env, c.env)
		o := &options{getenv: func(k string) string { return env[k] }}
		given := 0
		run := o.azureToken(&project.Project{Spec: &spec.Spec{Signing: c.signing}}, func(_ context.Context, _, env []string, _ io.Writer) ([]byte, error) {
			for _, kv := range env {
				if tok, ok := strings.CutPrefix(kv, "ARM_OIDC_TOKEN="); ok {
					b, _ := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[1])
					if strings.Contains(string(b), "api://AzureADTokenExchange") {
						given++
					}
				}
			}
			return nil, nil
		})
		for range 2 {
			if _, err := run(context.Background(), nil, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if asked != c.want || given != c.want {
			t.Errorf("%s: %d tokens asked, %d given to OpenTofu, want %d", name, asked, given, c.want)
		}
	}
}
