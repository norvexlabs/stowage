package publish

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/testutil"
	"github.com/norvexlabs/stowage/internal/tofupkg"
)

// lockFile is a root's lock file with a hash for each of n platforms.
func lockFile(n int) string {
	var b strings.Builder
	b.WriteString("provider \"registry.opentofu.org/norvexlabs/stowage\" {\n  version = \"0.13.0\"\n  hashes = [\n")
	for i := range n {
		b.WriteString("    \"h1:" + strings.Repeat(string(rune('a'+i)), 43) + "=\",\n")
	}
	b.WriteString("  ]\n}\n")
	return b.String()
}

// withOpenTofu gives the project a package: one root, docker, beside a file at the package's root
// and a state file never packaged; modules maps a name to a module package by digest.
func (e *env) withOpenTofu(modules map[string]string) {
	e.t.Helper()
	testutil.Write(e.t, e.root, "tofu/docker/main.tf", "output \"x\" { value = 1 }\n")
	testutil.Write(e.t, e.root, "tofu/docker/.terraform.lock.hcl", lockFile(len(tofupkg.Platforms)))
	testutil.Write(e.t, e.root, "tofu/docker/terraform.tfstate", "{}\n")
	testutil.Write(e.t, e.root, "tofu/descriptor.yaml", "product: notes\n")
	block := "opentofu:\n  dir: tofu\n"
	if len(modules) > 0 {
		block += "  modules:\n"
		for _, n := range slices.Sorted(maps.Keys(modules)) {
			block += "    " + n + ": " + modules[n] + "\n"
		}
	}
	testutil.Write(e.t, e.root, "stowage.yaml", readFile(e.t, e.root+"/stowage.yaml")+block)
}

// pushModule pushes files as an OpenTofu module package to upstream/<repo> and returns its
// reference by digest.
func (e *env) pushModule(repo string, files []tofupkg.File) string {
	e.t.Helper()
	zip, err := tofupkg.Build(files)
	if err != nil {
		e.t.Fatal(err)
	}
	r, _ := e.reg.Repo(e.host + "/upstream/" + repo)
	h, err := e.reg.PutManifest(context.Background(), r, registry.Manifest{
		ArtifactType: tofupkg.ArtifactType,
		Config:       registry.Blob{MediaType: tofupkg.ConfigMediaType, Data: []byte("{}")},
		Layers:       []registry.Blob{{MediaType: tofupkg.LayerMediaType, Data: zip}},
	}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Digest(h.String()).String()
}

// openTofuAt reads the package under notes-opentofu:<tag>: its manifest's types, and its files.
func (e *env) openTofuAt(tag string) map[string]string {
	e.t.Helper()
	ref, _ := name.NewTag(e.host + "/acme/notes/notes-opentofu:" + tag)
	d, err := remote.Get(ref)
	if err != nil {
		e.t.Fatal(err)
	}
	var m struct {
		ArtifactType string `json:"artifactType"`
		Config       struct{ MediaType string }
		Layers       []struct {
			MediaType   string
			Annotations map[string]string
		}
	}
	if err := json.Unmarshal(d.Manifest, &m); err != nil {
		e.t.Fatal(err)
	}
	if m.ArtifactType != tofupkg.ArtifactType || m.Config.MediaType != tofupkg.ConfigMediaType || len(m.Layers) != 1 ||
		m.Layers[0].MediaType != tofupkg.LayerMediaType || m.Layers[0].Annotations[registry.TitleAnnotation] != "notes-opentofu.zip" {
		e.t.Fatalf("package manifest: %s", d.Manifest)
	}
	zip, err := e.reg.GetPackage(context.Background(), ref.Context().Digest(d.Digest.String()), tofupkg.ArtifactType, tofupkg.LayerMediaType, tofupkg.MaxSize)
	if err != nil {
		e.t.Fatal(err)
	}
	files, err := tofupkg.Unpack(zip)
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, f := range files {
		out[f.Path] = string(f.Data)
	}
	return out
}

func TestShipPublishesTheOpenTofuPackage(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	vm := e.pushModule("stowage-vm", []tofupkg.File{{Path: "modules/scaleway/main.tf", Mode: 0o644, Data: []byte("# vm\n")}})
	e.withOpenTofu(map[string]string{"stowage-vm": vm})
	r := e.mustShip("beta", 1)
	d := r.Manifest.Artifacts.OpenTofu
	if d == "" {
		t.Fatalf("no package recorded:\n%s", e.log)
	}
	if strings.Contains(e.log.String(), "not published by this stowage yet") {
		t.Fatalf("the package's node reported unpublished:\n%s", e.log)
	}
	eq(t, "tag", e.digest("notes-opentofu", r.Manifest.Tag), d)
	eq(t, "signed", e.signedRef("notes-opentofu", d), true)
	files := e.openTofuAt(r.Manifest.Tag)
	eq(t, "root", files["docker/main.tf"], "output \"x\" { value = 1 }\n")
	eq(t, "file at the root", files["descriptor.yaml"], "product: notes\n")
	eq(t, "vendored", files["modules/stowage-vm/modules/scaleway/main.tf"], "# vm\n")
	if _, ok := files["docker/terraform.tfstate"]; ok {
		t.Fatal("a state file was packaged")
	}

	// The same inputs keep it; a root's change makes another.
	e.log.Reset()
	eq(t, "kept", e.mustShip("beta", 1).Manifest.Artifacts.OpenTofu, d)
	if strings.Contains(e.log.String(), "opentofu: push") {
		t.Fatalf("a re-ship pushed the package:\n%s", e.log)
	}
	testutil.Write(t, e.root, "tofu/docker/main.tf", "output \"x\" { value = 2 }\n")
	changed := e.mustShip("beta", 1).Manifest.Artifacts.OpenTofu
	if changed == d {
		t.Fatal("a changed root kept the package")
	}
	eq(t, "changed root", e.openTofuAt("beta-1.0.0")["docker/main.tf"], "output \"x\" { value = 2 }\n")

	// A promotion re-tags it: nothing is built.
	e.log.Reset()
	p, v := e.publisher()
	pr, err := p.Promote(context.Background(), v, "beta", "stable", 1)
	if err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	eq(t, "promoted", pr.Manifest.Artifacts.OpenTofu, changed)
	eq(t, "stable tag", e.digest("notes-opentofu", pr.Manifest.Tag), changed)
	if strings.Contains(e.log.String(), "opentofu: push") {
		t.Fatalf("a promotion pushed the package:\n%s", e.log)
	}
}

func TestPruneDeletesTheOpenTofuTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.withOpenTofu(nil)
	first := e.mustShip("beta", 1)
	e.bump("1.1.0")
	next := e.mustShip("beta", 1)
	p, _ := e.publisher()
	if _, err := p.Prune(context.Background(), "beta", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pruned", e.digest("notes-opentofu", first.Manifest.Tag), "")
	eq(t, "kept", e.digest("notes-opentofu", next.Manifest.Tag), next.Manifest.Artifacts.OpenTofu)
}

// An immutable channel's release is never republished with another package: not with other
// files, and not when its manifest names another package than the one its inputs make.
func TestAnOpenTofuPackageThatWouldDifferIsRefusedOnAnImmutableChannel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.withOpenTofu(nil)
	stable := e.mustShip("stable", 1)
	testutil.Write(t, e.root, "tofu/docker/variables.tf", "variable \"y\" {}\n")
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "with other inputs (opentofu: file, files; installer: opentofu)") {
		t.Fatalf("other files: %v", err)
	}
	if err := os.Remove(filepath.Join(e.root, "tofu/docker/variables.tf")); err != nil {
		t.Fatal(err)
	}
	// The manifest rewritten to name another package, with the installer that manifest makes.
	m := *stable.Manifest
	m.Artifacts.OpenTofu = stable.Manifest.Artifacts.Images["web"]
	p, _ := e.publisher()
	img, err := p.installerIndex(&m)
	if err != nil {
		t.Fatal(err)
	}
	if m.Artifacts.Installer, err = p.publishInstaller(ctx, img, m.Tag); err != nil {
		t.Fatal(err)
	}
	if _, err := p.writeRelease(ctx, m.Tag, &m, releaseRecords{}); err != nil {
		t.Fatal(err)
	}
	_, err = e.ship("stable", 1)
	if err == nil || !strings.Contains(err.Error(), "with the package "+m.Artifacts.OpenTofu+", and it would now differ; publish a new revision (--revision 2)") {
		t.Fatalf("another package named: %v", err)
	}
}

// A module that is not there, or not a module package, stops the ship, naming the module.
func TestAModuleThatCannotBeVendoredStopsTheShip(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		ref  func(e *env) string
		want string
	}{
		"missing": {ref: func(e *env) string {
			return e.host + "/upstream/vm@sha256:" + strings.Repeat("0", 64)
		}, want: "does not exist"},
		"not a package": {ref: func(e *env) string {
			t, _ := name.NewTag(e.host + "/upstream/postgres:17")
			d, err := e.reg.Head(context.Background(), t)
			if err != nil || d == nil {
				e.t.Fatal(err)
			}
			return e.host + "/upstream/postgres@" + d.Digest.String()
		}, want: "is not a " + tofupkg.ArtifactType + " artifact"},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			e.withOpenTofu(map[string]string{"vm": c.ref(e)})
			_, err := e.ship("beta", 1)
			if err == nil || !strings.Contains(err.Error(), "opentofu.modules.vm") || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("%v", err)
			}
		})
	}
}

// A root without its lock file's hashes stops the ship as lint does.
func TestARootWithoutItsHashesStopsTheShip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.withOpenTofu(nil)
	testutil.Write(t, e.root, "tofu/docker/.terraform.lock.hcl", lockFile(len(tofupkg.Platforms)-1))
	_, err := e.ship("beta", 1)
	if err == nil || !strings.Contains(err.Error(), "opentofu.dir: tofu: docker: provider registry.opentofu.org/norvexlabs/stowage has") {
		t.Fatalf("%v", err)
	}
	if e.digest("notes-opentofu", "beta-1.0.0") != "" {
		t.Fatal("a refused package was tagged")
	}
}

// The package's tag is part of the release: verify reports it missing, a re-ship puts it back.
func TestAMissingOpenTofuTagIsReportedAndPutBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.withOpenTofu(nil)
	r := e.mustShip("stable", 1)
	tag, _ := e.reg.Tag(e.host+"/acme/notes/notes-opentofu", r.Manifest.Tag)
	if err := e.reg.DeleteTag(ctx, tag); err != nil {
		t.Fatal(err)
	}
	p, _ := e.publisher()
	if _, err := p.Verify(ctx, "stable", "", 1); err == nil || !strings.Contains(err.Error(), "notes-opentofu:"+r.Manifest.Tag+" is missing") {
		t.Fatalf("verify of a release without its package's tag: %v", err)
	}
	again := e.mustShip("stable", 1)
	eq(t, "release kept", again.Digest, r.Digest)
	eq(t, "tag back", e.digest("notes-opentofu", r.Manifest.Tag), r.Manifest.Artifacts.OpenTofu)
}

// A mutable channel's release whose manifest names another package than its inputs make is
// published again naming the right one, under its number.
func TestAMutableReleaseNamingAnotherPackageIsRepublished(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.withOpenTofu(nil)
	beta := e.mustShip("beta", 1)
	m := *beta.Manifest
	m.Artifacts.OpenTofu = beta.Manifest.Artifacts.Images["web"]
	p, _ := e.publisher()
	img, err := p.installerIndex(&m)
	if err != nil {
		t.Fatal(err)
	}
	if m.Artifacts.Installer, err = p.publishInstaller(ctx, img, m.Tag); err != nil {
		t.Fatal(err)
	}
	if _, err := p.writeRelease(ctx, m.Tag, &m, releaseRecords{}); err != nil {
		t.Fatal(err)
	}
	again := e.mustShip("beta", 1)
	eq(t, "package", again.Manifest.Artifacts.OpenTofu, beta.Manifest.Artifacts.OpenTofu)
	eq(t, "number kept", again.Manifest.ReleaseSeq, beta.Manifest.ReleaseSeq)
}

// With registry.pull none, the package's repository is one an operator's tools read
// anonymously too: private once its first push made it, the release is published and no channel
// points at it; private once it exists, the next release stops before it builds anything.
func TestShipStopsAtAPrivateOpenTofuRepository(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.reg = registry.New(registry.Fixed(&authn.Basic{Username: "pub", Password: "s3cret"}))
	e.anon = registry.New(authn.NewMultiKeychain())
	e.withOpenTofu(nil)
	e.private = []string{"/acme/notes/notes-opentofu/"}
	repo := e.host + "/acme/notes/notes-opentofu"
	if _, err := e.ship("beta", 1); err == nil || !strings.Contains(err.Error(), repo+" refuse an anonymous read") ||
		!strings.Contains(err.Error(), "release beta-1.0.0 is published, no channel points at it yet") {
		t.Fatalf("%v", err)
	}
	eq(t, "beta", e.digest("notes-release", "beta"), "")
	e.private = []string{"/nothing/"}
	e.mustShip("beta", 1)
	e.private = []string{"/acme/notes/notes-opentofu/"}
	e.bump("1.1.0")
	if _, err := e.ship("beta", 1); err == nil || !strings.Contains(err.Error(), repo+" refuse an anonymous read") || !strings.HasSuffix(err.Error(), "; then ship again") {
		t.Fatalf("%v", err)
	}
	eq(t, "built", len(e.builder.built), 0)
}

// A working copy of a vendored module, kept for the project's own init and lock, is never
// packaged: the pinned package takes its place, and the copy is no input.
func TestAVendoredModulesWorkingCopyIsReplaced(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	vm := e.pushModule("vm", []tofupkg.File{{Path: "main.tf", Mode: 0o644, Data: []byte("# pinned\n")}})
	e.withOpenTofu(map[string]string{"vm": vm})
	testutil.Write(t, e.root, "tofu/modules/vm/main.tf", "# working copy\n")
	testutil.Write(t, e.root, "tofu/modules/vm/extra.tf", "# only here\n")
	r := e.mustShip("beta", 1)
	files := e.openTofuAt(r.Manifest.Tag)
	eq(t, "pinned", files["modules/vm/main.tf"], "# pinned\n")
	if _, ok := files["modules/vm/extra.tf"]; ok {
		t.Fatal("the working copy was packaged")
	}
	testutil.Write(t, e.root, "tofu/modules/vm/extra.tf", "# changed\n")
	e.log.Reset()
	eq(t, "kept", e.mustShip("beta", 1).Manifest.Artifacts.OpenTofu, r.Manifest.Artifacts.OpenTofu)
}
