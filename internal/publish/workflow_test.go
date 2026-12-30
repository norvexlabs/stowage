package publish

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/keyless"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/testutil"
	"github.com/norvexlabs/stowage/internal/testutil/sigstoretest"
)

// job is a GitHub Actions job of the project's release workflow, on tag, signing with s.
type job struct {
	e   *env
	s   *sigstoretest.Sigstore
	tag string
	srv *httptest.Server
	// fetched counts the reads of the Sigstore.
	fetched int
	// keys and pubs are the stored keys signing beside the workflow.
	keys, pubs []string
	cosign     string
}

func newJob(e *env, tag string) *job {
	e.t.Helper()
	j := &job{e: e, s: sigstoretest.New(e.t), tag: tag}
	j.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"value": sigstoretest.Run(j.tag).Token()})
	}))
	e.t.Cleanup(j.srv.Close)
	testutil.Write(e.t, e.root, "stowage.yaml", readFile(e.t, e.root+"/stowage.yaml")+"\nsigning: [{ provider: cosign-keyless, issuer: "+identity.GitHubIssuer+
		", repository: acme/hello, repository_id: 101, owner_id: 7, workflow: release.yml, tag: \"v{v}\" }]\n")
	return j
}

func (j *job) service(context.Context) (*keyless.Service, error) {
	j.fetched++
	r, tg, tr := j.s.Files()
	u := sigverify.RootUpdate{Roots: r, Targets: tg, TrustedRoot: tr}
	root, err := sigverify.OpenRoot(u)
	return &keyless.Service{Fulcio: j.s.URL, Timestamp: j.s.URL + "/tsa", Log: j.s.URL, Root: root, Update: u}, err
}

func (j *job) workflow() (*Workflow, error) {
	env := map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": j.srv.URL, "ACTIONS_ID_TOKEN_REQUEST_TOKEN": "runner"}
	return NewWorkflow(context.Background(), j.id(), &keyless.Tokens{Getenv: func(k string) string { return env[k] }}, j.e.reg, j.service)
}

func (j *job) id() identity.Identity {
	j.e.t.Helper()
	p, _ := j.e.publisher()
	id, err := providers.SigningIdentity(p.Project.Spec.Signing)
	if err != nil || id == nil {
		j.e.t.Fatalf("signing's identity: %v %v", id, err)
	}
	return *id
}

func (j *job) publisher() (*Publisher, string) {
	j.e.t.Helper()
	p, v := j.e.publisher()
	w, err := j.workflow()
	if err != nil {
		j.e.t.Fatal(err)
	}
	id := j.id()
	reg, _ := name.NewRegistry(j.e.host)
	s, err := NewCosignSigner(CosignSigner{Cosign: j.cosign, Keys: j.keys, PublicKeys: j.pubs, Identity: &id, Workflow: w, Registry: reg, WorkDir: j.e.t.TempDir(), Reader: j.e.reg})
	if err != nil {
		j.e.t.Fatal(err)
	}
	p.Signer, p.SBOM = s, &fakeSigner{}
	return p, v
}

func (j *job) ship() (*Ref, error) {
	p, v := j.publisher()
	return p.Ship(context.Background(), ShipOptions{Version: v, Channel: "stable", Revision: 1, Disks: true})
}

// trusts checks the release's manifest as an install trusting the workflow alone does.
func (j *job) trusts(r *Ref, version string) error {
	j.e.t.Helper()
	svc, err := j.service(context.Background())
	if err != nil {
		j.e.t.Fatal(err)
	}
	v, err := sigverify.NewWithRoot(map[string][]byte{"id": j.id().Encode()}, svc.Root)
	if err != nil {
		j.e.t.Fatal(err)
	}
	d, _ := name.NewDigest(j.e.host + "/acme/notes/notes-release@" + r.Digest.String())
	return v.VerifyRelease(context.Background(), j.e.reg, d, version, 1)
}

func TestShipSignsWithTheWorkflow(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	j := newJob(e, "v1.0.0")
	r, err := j.ship()
	if err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if err := j.trusts(r, "1.0.0"); err != nil {
		t.Fatalf("the release as an install checks it: %v", err)
	}
	if err := j.trusts(r, "1.0.1"); !errors.Is(err, sigverify.ErrUnsigned) {
		t.Fatalf("the manifest signed from v1.0.0 taken for 1.0.1: %v", err)
	}
	// Each signed digest carries one way to the root, however many statements it is signed with.
	d, _ := name.NewDigest(e.host + "/acme/notes/notes-api@" + r.Manifest.Artifacts.Images["api"])
	for typ, want := range map[types.MediaType]func(n int) bool{sigverify.RootMediaType: func(n int) bool { return n == 1 }, sigverify.BundleType: func(n int) bool { return n > 1 }} {
		if refs, err := e.reg.Referrers(context.Background(), d, typ); err != nil || !want(len(refs)) {
			t.Errorf("%d referrers of type %s: %v", len(refs), typ, err)
		}
	}
	// The artifacts an install is made of carry the identity it trusts.
	id := string(j.id().Encode())
	keys := chartValues(t, e.chartAt("stable", "0.1.0")).PublicKeys
	eq(t, "the chart's trust", len(keys) == 1 && keys[0] == id, true)
	pp, _ := j.publisher()
	files, err := withConfigs(t, pp, r.Manifest).installerFiles(r.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "the installer's trust", string(files[payload.Identity]), id)
	// What is signed is signed once.
	signed := j.s.Signed
	if _, err := j.ship(); err != nil {
		t.Fatal(err)
	}
	eq(t, "certificates asked by a second ship", j.s.Signed, signed)

	// The manifest a yank writes is signed from the release's own tag, or not written.
	j.tag = "v2.0.0"
	p, _ := j.publisher()
	if err := p.Yank(context.Background(), "stable", "1.0.0", 1, "bad"); err == nil || !strings.Contains(err.Error(), "on the tag v2.0.0, and this release is signed from v1.0.0") {
		t.Fatalf("yank from another tag: %v", err)
	}
	eq(t, "the release after a refused yank", e.digest("notes-release", r.Manifest.Tag), r.Digest.String())
	j.tag = "v1.0.0"
	p, _ = j.publisher()
	if err := p.Yank(context.Background(), "stable", "1.0.0", 1, "bad"); err != nil {
		t.Fatal(err)
	}
	y, err := p.readRelease(context.Background(), r.Manifest.Tag)
	if err != nil || y.Manifest.Yanked == nil {
		t.Fatalf("the yanked release: %+v %v", y, err)
	}
	if err := j.trusts(y, "1.0.0"); err != nil {
		t.Fatalf("the yanked manifest: %v", err)
	}

	// A manifest this workflow signed from another tag is no signed release.
	j.tag = "v2.0.0"
	other, _ := j.publisher()
	m := *r.Manifest
	m.Date = m.Date.Add(time.Hour)
	if _, err := other.writeRelease(context.Background(), m.Tag, &m, releaseRecords{r.AuditOverride, r.NodeInputs, r.Untracked}); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("a manifest written from another tag's run: %v", err)
	}
	eq(t, "the release after a refused write", e.digest("notes-release", m.Tag), y.Digest.String())
	raw, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := name.NewTag(e.host + "/acme/notes/notes-release:" + m.Tag)
	h, err := e.reg.PutArtifact(context.Background(), tag, registry.Artifact{Type: release.MediaType, Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Signer.Sign(context.Background(), tag.Context().Digest(h.String()), []int{0}); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Verify(context.Background(), "stable", "1.0.0", 1); err == nil || !strings.Contains(err.Error(), "notes-release@") {
		t.Fatalf("a manifest signed from v2.0.0: %v", err)
	}
	// Its own tag's run repairs it: the other tag's signature counts as none, so it signs again.
	j.tag = "v1.0.0"
	p, _ = j.publisher()
	bad, err := p.readRelease(context.Background(), r.Manifest.Tag)
	if err != nil {
		t.Fatal(err)
	}
	d, _ = name.NewDigest(e.host + "/acme/notes/notes-release@" + bad.Digest.String())
	if err := p.ensureReleaseSigned(context.Background(), d, bad.Manifest); err != nil {
		t.Fatal(err)
	}
	if err := j.trusts(bad, "1.0.0"); err != nil {
		t.Fatalf("the repaired manifest: %v", err)
	}
}

func TestShipFromAnotherTagWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	j := newJob(e, "v1.0.1")
	if _, err := j.ship(); err == nil || !strings.Contains(err.Error(), "on the tag v1.0.1, and this release is signed from v1.0.0") {
		t.Fatalf("got %v", err)
	}
	eq(t, "built", len(e.builder.built), 0)
	eq(t, "signed", j.s.Signed, 0)
}

// A run no install would trust is refused before Sigstore is even read.
func TestNewWorkflowRefusesAnUntrustedRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	j := newJob(e, "nightly")
	if _, err := j.workflow(); err == nil || !strings.Contains(err.Error(), "on the tag nightly, and this release is signed from v{v}") {
		t.Errorf("a tag of another form: %v", err)
	}
	j.tag = "v1.0.0"
	testutil.Edit(t, e.root, "stowage.yaml", "repository_id: 101", "repository_id: 102")
	if _, err := j.workflow(); err == nil || !strings.Contains(err.Error(), "repository_id 102, and the run is of 101") {
		t.Errorf("another repository: %v", err)
	}
	eq(t, "reads of Sigstore", j.fetched, 0)
}

// A crossing release is signed by both: the workflow signs a release the stored key alone signed.
func TestTheWorkflowSignsBesideAKey(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	j := newJob(e, "v1.0.0")
	key := testutil.NewKeySigner(t)
	j.keys, j.pubs = []string{"env://KEY"}, pubKeys(t, key)
	j.cosign = e.t.TempDir() + "/cosign"
	if err := testutil.WriteExecutable(j.cosign, []byte("#!/bin/sh\n[ \"$1\" = public-key ] && exec cat "+j.pubs[0]+"\nexit 1\n")); err != nil {
		t.Fatal(err)
	}
	p, _ := j.publisher()
	img, _ := amd64Image(64, 1)
	h, _ := img.Digest()
	d, _ := name.NewDigest(e.host + "/acme/notes/notes-x@" + h.String())
	if err := remote.Write(d, img); err != nil {
		t.Fatal(err)
	}
	key.Sign(t, d)
	s := p.Signer.(*CosignSigner)
	lacking, err := s.SignedByEach(context.Background(), d)
	if err != nil || len(lacking) != 1 || lacking[0] != 1 {
		t.Fatalf("lacking %v %v, want the workflow alone", lacking, err)
	}
	if err := s.Sign(context.Background(), d, lacking); err != nil {
		t.Fatal(err)
	}
	if lacking, err := s.SignedByEach(context.Background(), d); err != nil || len(lacking) != 0 {
		t.Fatalf("signed by both: lacking %v %v", lacking, err)
	}
}

// A manifest deleted takes every referrer with it, whatever its type: its signatures, its SBOM and the
// Sigstore root they name, and their fallback index; the fallback index's tag is no release.
func TestADeletedManifestLeavesNoReferrer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	j := newJob(e, "v1.0.0")
	r, err := j.ship()
	if err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	ctx := context.Background()
	p, _ := j.publisher()
	if rs, err := p.Releases(ctx, "stable"); err != nil || len(rs) != 1 {
		t.Fatalf("%d releases, %v", len(rs), err)
	}
	eq(t, "warnings", strings.Contains(e.log.String(), "warning: skipping"), false)
	api := r.Manifest.Artifacts.Images["api"]
	d := mustDigest(t, e, "notes-api", api)
	refs, err := e.reg.Referrers(ctx, d, "")
	if err != nil || len(refs) < 3 {
		t.Fatalf("%d referrers, %v", len(refs), err)
	}
	if err := p.remove(ctx, p.Project.Spec.Registry.Prefix+"/notes-api", api); err != nil {
		t.Fatal(err)
	}
	for _, ref := range refs {
		if h, err := e.reg.Head(ctx, mustDigest(t, e, "notes-api", ref.Digest.String())); err != nil || h != nil {
			t.Errorf("the referrer %s (%s) stayed: %v", ref.Digest, ref.ArtifactType, err)
		}
	}
}
