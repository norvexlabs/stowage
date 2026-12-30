package publish

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/norvexlabs/stowage/internal/installerbin"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// installerAt reads the installer index under tag: one image per platform, in installerbin's
// order, each holding one file, ctl, its platform's executable with the release appended. It
// returns the target image's entrypoint and command, and the payload every image carries.
func (e *env) installerAt(tag, ctl string) (entry, cmd []string, files payload.Files) {
	e.t.Helper()
	ref, _ := name.NewTag(e.host + "/acme/notes/notes-installer:" + tag)
	idx, err := remote.Index(ref)
	if err != nil {
		e.t.Fatal(err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		e.t.Fatal(err)
	}
	if im.MediaType != types.OCIImageIndex || len(im.Manifests) != len(installerbin.Platforms) {
		e.t.Fatalf("the installer is a %s of %d manifests, not an OCI index of one image per platform", im.MediaType, len(im.Manifests))
	}
	set := testInstallers(e.installer)
	for i, pl := range installerbin.Platforms {
		d := im.Manifests[i]
		if d.Platform == nil || d.Platform.String() != pl || d.MediaType != types.OCIManifestSchema1 {
			e.t.Fatalf("installer entry %d: %s %v, want an image for %s", i, d.MediaType, d.Platform, pl)
		}
		img, err := idx.Image(d.Digest)
		if err != nil {
			e.t.Fatal(err)
		}
		cf, err := img.ConfigFile()
		if err != nil {
			e.t.Fatal(err)
		}
		if cf.OS+"/"+cf.Architecture != pl {
			e.t.Fatalf("installer %s: its config says %s/%s", pl, cf.OS, cf.Architecture)
		}
		layers, err := img.Layers()
		if err != nil || len(layers) != 1 {
			e.t.Fatalf("installer %s layers: %d %v", pl, len(layers), err)
		}
		rc, err := layers[0].Uncompressed()
		if err != nil {
			e.t.Fatal(err)
		}
		tr := tar.NewReader(rc)
		h, err := tr.Next()
		if err != nil {
			e.t.Fatal(err)
		}
		if h.Name != ctl || h.Mode != 0o755 {
			e.t.Fatalf("installer %s file %s %o", pl, h.Name, h.Mode)
		}
		exe := filepath.Join(e.t.TempDir(), ctl)
		b, err := io.ReadAll(tr)
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := tr.Next(); err != io.EOF {
			e.t.Fatalf("the installer %s layer holds more than one file: %v", pl, err)
		}
		rc.Close()
		if err := os.WriteFile(exe, b, 0o600); err != nil {
			e.t.Fatal(err)
		}
		want, err := set[pl].Executable()
		if err != nil {
			e.t.Fatal(err)
		}
		if !strings.HasPrefix(string(b), string(want)) {
			e.t.Fatalf("the installer %s file does not start with its platform's executable", pl)
		}
		got, err := payload.Read(exe)
		if err != nil {
			e.t.Fatal(err)
		}
		// Every image carries the same payload; the target's is returned.
		if pl == installerbin.Target {
			entry, cmd, files = cf.Config.Entrypoint, cf.Config.Cmd, got
		} else if !maps.EqualFunc(got, files, bytes.Equal) {
			e.t.Fatalf("the installer %s carries another payload than %s's", pl, installerbin.Target)
		}
	}
	return entry, cmd, files
}

// installerImages are the images of the installer index inst, by platform.
func (e *env) installerImages(inst string) map[string]string {
	e.t.Helper()
	ref, err := name.NewDigest(e.host + "/acme/notes/notes-installer@" + inst)
	if err != nil {
		e.t.Fatal(err)
	}
	idx, err := remote.Index(ref)
	if err != nil {
		e.t.Fatal(err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		e.t.Fatal(err)
	}
	out := map[string]string{}
	for _, m := range im.Manifests {
		out[m.Platform.String()] = m.Digest.String()
	}
	return out
}

func TestTheShortNameNamesTheInstaller(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.Write(t, e.root, "stowage.yaml", strings.Replace(readFile(t, e.root+"/stowage.yaml"), "\nname: notes\n", "\nname: notes\nshort_name: nt\n", 1))
	r := e.mustShip("stable", 1)
	eq(t, "manifest short_name", r.Manifest.ShortName, "nt")
	entry, _, _ := e.installerAt("1.0.0", "nt-stow")
	eq(t, "entrypoint", strings.Join(entry, " "), "/nt-stow")
}

// A published release's installer is made again with its images' configs: an image mirrored from
// upstream and gone is read there and put back; a built one gone is built again on a mutable
// channel, and on an immutable one refused, before anything is written.
func TestAReshipWithAnImageGone(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ channel, image, want string }{
		"mirrored, immutable": {"stable", "postgres", ""},
		"mirrored, mutable":   {"beta", "postgres", ""},
		"built, mutable":      {"beta", "api", ""},
		"built, immutable":    {"stable", "api", "publish a new revision (--revision 2)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			r := e.mustShip(c.channel, 1)
			d := r.Manifest.Artifacts.Images[c.image]
			if err := e.reg.DeleteManifest(context.Background(), mustDigest(t, e, "notes-"+c.image, d)); err != nil {
				t.Fatal(err)
			}
			again, err := e.ship(c.channel, 1)
			if c.want != "" {
				if err == nil || !strings.Contains(err.Error(), "image "+c.image) || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("%v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.image == "postgres" {
				eq(t, "installer", again.Manifest.Artifacts.Installer, r.Manifest.Artifacts.Installer)
			}
			if m, err := e.reg.Get(context.Background(), mustDigest(t, e, "notes-"+c.image, again.Manifest.Artifacts.Images[c.image])); err != nil || m == nil {
				t.Errorf("not put back: %v", err)
			}
		})
	}
}

// An install keeps its installer under one name, so a release that renames it onto a channel
// already holding a release is refused at ship; the same name ships.
func TestARenamedInstallerIsRefusedAtShip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	e.bump("1.1.0")
	testutil.Write(t, e.root, "stowage.yaml", strings.Replace(readFile(t, e.root+"/stowage.yaml"), "\nname: notes\n", "\nname: notes\nshort_name: nt\n", 1))
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "does not rename it") {
		t.Fatalf("a renamed installer shipped: %v", err)
	}
	testutil.Write(t, e.root, "stowage.yaml", strings.Replace(readFile(t, e.root+"/stowage.yaml"), "\nshort_name: nt\n", "\nshort_name: notes\n", 1))
	e.mustShip("stable", 1)
}

func TestShipPublishesTheInstallerWithTheRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.mustShip("stable", 1)
	inst := r.Manifest.Artifacts.Installer
	eq(t, "installer tag", e.digest("notes-installer", "1.0.0"), inst)
	eq(t, "installer latest", e.digest("notes-installer", "latest"), inst)
	entry, cmd, files := e.installerAt("1.0.0", "notes-stow")
	eq(t, "entrypoint", strings.Join(entry, " "), "/notes-stow")
	eq(t, "command", strings.Join(cmd, " "), payload.ScriptCommand)
	carried, err := release.Decode(files[payload.Release])
	if err != nil {
		t.Fatal(err)
	}
	want := *r.Manifest
	want.Artifacts.Installer = ""
	got, _ := json.Marshal(carried)
	wantJSON, _ := json.Marshal(&want)
	eq(t, "carried manifest", string(got), string(wantJSON))
	eq(t, "compose", string(files[payload.Compose]), readFile(t, e.root+"/deploy/compose.yaml"))
	if _, ok := files[payload.Spec]; !ok {
		t.Fatal("no spec in the payload")
	}
	if len(r.Manifest.Artifacts.Configs) == 0 {
		t.Fatal("no image in the release")
	}
	for k, want := range r.Manifest.Artifacts.Configs {
		eq(t, "config of "+k, fmt.Sprintf("sha256:%x", sha256.Sum256(files[payload.ConfigsDir+k+".json"])), want)
	}
	if _, ok := files[payload.Pull]; ok {
		t.Fatal("a project without a pull account has one baked in")
	}

	e.log.Reset()
	again := e.mustShip("stable", 1)
	eq(t, "the same release makes the same installer", again.Manifest.Artifacts.Installer, inst)
	if strings.Contains(e.log.String(), "installer:") {
		t.Fatalf("a re-ship wrote the installer:\n%s", e.log)
	}
}

// The installer index of a release made again is the one made last, not built anew; one of
// another release, or of other executables, is made.
func TestTheSameInstallerIndexIsMadeOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.mustShip("stable", 1)
	p := e.publisherOf(r.Manifest)
	first, err := p.installerIndex(r.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := p.installerIndex(r.Manifest); err != nil || again != first {
		t.Fatalf("made again: %v", err)
	}
	h, err := first.Digest()
	if err != nil || h.String() != r.Manifest.Artifacts.Installer {
		t.Fatalf("the index made is %s, the release's %s (%v)", h, r.Manifest.Artifacts.Installer, err)
	}
	other := *r.Manifest
	other.Tag = "1.0.1"
	if idx, err := p.installerIndex(&other); err != nil || idx == first {
		t.Fatalf("another release's: %v", err)
	}
	if _, err := p.installerIndex(r.Manifest); err != nil {
		t.Fatal(err)
	}
	p.Installer = testInstallers([]byte("#!/bin/sh\necho other\n"))
	idx, err := p.installerIndex(r.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := idx.Digest(); d == h {
		t.Fatal("other executables made the index of the first")
	}
}

// An installer index made from embedded installers keeps no executable: each image's layer's tar
// is streamed from its compressed installer on each read; the index made once keeps its digests
// and its compressed stream alone.
func TestTheInstallerIndexKeepsNoExecutable(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.mustShip("stable", 1)
	files := embeddedFiles(t, testInstallers(e.installer))
	set, err := installerbin.Read(files)
	if err != nil {
		t.Fatal(err)
	}
	p := e.publisherOf(r.Manifest)
	p.Installer = set
	idx, err := p.installerIndex(r.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if h, err := idx.Digest(); err != nil || h.String() != r.Manifest.Artifacts.Installer {
		t.Fatalf("the index streamed is %s, the release's %s (%v)", h, r.Manifest.Artifacts.Installer, err)
	}
	for pl := range set {
		delete(files, installerbin.File(pl))
	}
	again, err := p.installerIndex(r.Manifest)
	if err != nil || again != idx {
		t.Fatalf("made again: %v", err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range im.Manifests {
		img, err := idx.Image(d.Digest)
		if err != nil {
			t.Fatal(err)
		}
		layers, err := img.Layers()
		if err != nil || len(layers) != 1 {
			t.Fatalf("%s: %d layers %v", d.Platform, len(layers), err)
		}
		rc, err := layers[0].Uncompressed()
		if err == nil {
			_, err = io.Copy(io.Discard, rc)
			rc.Close()
		}
		if err == nil {
			t.Fatalf("the %s layer's tar was read without its compressed installer: it is kept", d.Platform)
		}
	}
}

// embeddedFiles is set as a release build embeds it: each executable gzip-compressed (File) with
// its sha256 (SumFile) and its size (SizeFile).
func embeddedFiles(t *testing.T, set installerbin.Set) fstest.MapFS {
	t.Helper()
	files := fstest.MapFS{}
	for pl, inst := range set {
		exe, err := inst.Executable()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(exe); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		files[installerbin.File(pl)] = &fstest.MapFile{Data: buf.Bytes()}
		files[installerbin.SumFile(pl)] = &fstest.MapFile{Data: fmt.Appendf(nil, "%x", sha256.Sum256(exe))}
		files[installerbin.SizeFile(pl)] = &fstest.MapFile{Data: fmt.Appendf(nil, "%d", len(exe))}
	}
	return files
}

// countingFS counts the opens of each of its files.
type countingFS struct {
	fs.FS
	mu    sync.Mutex
	opens map[string]int
}

func (c *countingFS) Open(n string) (fs.File, error) {
	c.mu.Lock()
	c.opens[n]++
	c.mu.Unlock()
	return c.FS.Open(n)
}

func (c *countingFS) count(n string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opens[n]
}

// An installer image's layer is read and compressed once per run for one content, which makes its
// digests and the bytes its push sends: each executable is streamed, never kept. A ship of a new
// release reads each executable twice: its check before anything is written, and that pass.
func TestAnInstallerLayerIsReadAndCompressedOncePerRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	r := e.mustShip("stable", 1)
	files := &countingFS{FS: embeddedFiles(t, testInstallers(e.installer)), opens: map[string]int{}}
	set, err := installerbin.Read(files)
	if err != nil {
		t.Fatal(err)
	}
	p := e.publisherOf(r.Manifest)
	p.Installer = set
	extra := map[string]int{} // reads beside the installer's, by platform
	step := func(what string, want int, f func() error) {
		t.Helper()
		before := map[string]int{}
		for _, pl := range installerbin.Platforms {
			before[pl] = files.count(installerbin.File(pl))
		}
		if err := f(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for _, pl := range installerbin.Platforms {
			if n := files.count(installerbin.File(pl)) - before[pl]; n != want+extra[pl] {
				t.Errorf("%s: the %s executable read %d times, want %d", what, pl, n, want+extra[pl])
			}
		}
	}
	idx := func(m *release.Manifest) (v1.ImageIndex, error) { return p.installerIndex(m) }
	// Its digests in one pass: its size is the one its build recorded.
	step("the release's index made", 1, func() error { _, err := idx(r.Manifest); return err })
	other := *r.Manifest
	other.Tag = "1.0.1"
	var made v1.ImageIndex
	step("another release's index made", 1, func() (err error) { made, err = idx(&other); return err })
	step("the first index made again", 0, func() error { _, err := idx(r.Manifest); return err })
	step("another release's index pushed", 0, func() error { _, err := p.pushInstaller(ctx, made); return err })
	step("pushed again", 0, func() error { _, err := p.pushInstaller(ctx, made); return err })
	e.bump("1.1.0")
	p, v := e.publisher()
	p.Installer = set
	extra[installerbin.Target] = 1 // the OS bundle's <short>-stow
	step("a new release shipped", 2, func() error {
		_, err := p.Ship(ctx, ShipOptions{Version: v, Channel: "stable", Revision: 1})
		return err
	})
}

// The payload the index's key hashes is the one each image ships, byte for byte.
func TestTheInstallerKeyHashesThePayloadShipped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.mustShip("stable", 1)
	ref, _ := name.NewTag(e.host + "/acme/notes/notes-installer:1.0.0")
	img, err := remote.Image(ref)
	if err != nil {
		t.Fatal(err)
	}
	layers, err := img.Layers()
	if err != nil || len(layers) != 1 {
		t.Fatalf("%d layers %v", len(layers), err)
	}
	rc, err := layers[0].Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	file, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	shipped, ok := bytes.CutPrefix(file, e.installer)
	if !ok {
		t.Fatal("the target image's file does not start with its executable")
	}
	p := e.publisherOf(r.Manifest)
	if _, err := p.installerIndex(r.Manifest); err != nil {
		t.Fatal(err)
	}
	if p.lastIndex.key != installerKey(shipped, p.Installer) {
		t.Fatal("the index's key hashes another payload than the one its images ship")
	}
}

func TestAMissingInstallerTagIsPutBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	r := e.mustShip("stable", 1)
	tag, _ := e.reg.Tag(e.host+"/acme/notes/notes-installer", "1.0.0")
	if err := e.reg.DeleteTag(context.Background(), tag); err != nil {
		t.Fatal(err)
	}
	p, _ := e.publisher()
	if _, err := p.Verify(context.Background(), "stable", "", 1); err == nil || !strings.Contains(err.Error(), "notes-installer:1.0.0 is missing") {
		t.Fatalf("verify of a release without its installer tag: %v", err)
	}
	again := e.mustShip("stable", 1)
	eq(t, "release kept", again.Digest, r.Digest)
	eq(t, "installer tag back", e.digest("notes-installer", "1.0.0"), r.Manifest.Artifacts.Installer)
}

func TestTheInstallerExecutableIsAReleaseInput(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	e.installer = []byte("#!/bin/sh\necho another installer\n")
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "--revision 2") {
		t.Fatalf("another installer under a published stable tag: %v", err)
	}
	r := e.mustShip("stable", 2)
	_, _, files := e.installerAt("1.0.0-r2", "notes-stow")
	eq(t, "revision carried", strings.Contains(string(files[payload.Release]), `"revision": 2`), true)
	eq(t, "latest follows", e.digest("notes-installer", "latest"), r.Manifest.Artifacts.Installer)

	e.installer = nil
	if _, err := e.ship("stable", 3); err == nil || !strings.Contains(err.Error(), "carries no installer") {
		t.Fatalf("ship without an installer executable: %v", err)
	}
}

func TestThePullAccountIsBakedIntoTheInstaller(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"registry", "pull"},
		map[string]any{"provider": "token", "user": "notes-pull", "token_env": "NOTES_PULL_TOKEN"})
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "NOTES_PULL_TOKEN is not set") {
		t.Fatalf("ship without the pull account's password: %v", err)
	}
	if e.digest("notes-release", "1.0.0") != "" || e.digest("notes-installer", "1.0.0") != "" {
		t.Fatal("a refused ship wrote a release or an installer")
	}
	e.pull = &payload.Account{User: "notes-pull", Password: "s3cret"}
	e.mustShip("stable", 1)
	_, _, files := e.installerAt("1.0.0", "notes-stow")
	var a payload.Account
	if err := json.Unmarshal(files[payload.Pull], &a); err != nil || a != *e.pull {
		t.Fatalf("baked account %+v %v", a, err)
	}
	// A rotated password is another installer: a new revision on an immutable channel, the
	// refusal naming the node and the field that differ.
	e.pull = &payload.Account{User: "notes-pull", Password: "rotated"}
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "with other inputs (os-bundle: pull; disks: os; installer: os, pull); publish a new revision (--revision 2)") {
		t.Fatalf("a rotated pull password under a published stable tag: %v", err)
	}
}

func TestLatestFollowsOnlyTheChannelThatMovesIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("beta", 1)
	eq(t, "latest after a beta ship", e.digest("notes-installer", "latest"), "")
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	second := e.mustShip("stable", 1)
	eq(t, "latest on the newest", e.digest("notes-installer", "latest"), second.Manifest.Artifacts.Installer)

	p, _ := e.publisher()
	ctx := context.Background()
	if err := p.Yank(ctx, "stable", "1.1.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	eq(t, "latest back with the pointer", e.digest("notes-installer", "latest"), first.Manifest.Artifacts.Installer)
	if err := p.Yank(ctx, "stable", "1.0.0", 1, "broken too"); err != nil {
		t.Fatal(err)
	}
	eq(t, "no latest without a release", e.digest("notes-installer", "latest"), "")
}

func TestVerifyComparesLatestByDigest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	beta := e.mustShip("beta", 1)
	stable := e.mustShip("stable", 1)
	ctx := context.Background()
	src, _ := e.reg.Digest(e.host+"/acme/notes/notes-installer", beta.Manifest.Artifacts.Installer)
	latest, _ := e.reg.Tag(e.host+"/acme/notes/notes-installer", "latest")
	if err := e.reg.Retag(ctx, src, latest); err != nil {
		t.Fatal(err)
	}
	p, _ := e.publisher()
	if _, err := p.Verify(ctx, "stable", "", 1); err == nil || !strings.Contains(err.Error(), "notes-installer:latest is "+beta.Manifest.Artifacts.Installer) {
		t.Fatalf("verify of a stale latest: %v", err)
	}
	if _, err := p.Verify(ctx, "beta", "", 1); err != nil {
		t.Fatalf("beta does not move latest: %v", err)
	}
	e.mustShip("stable", 1)
	eq(t, "a re-ship puts latest back", e.digest("notes-installer", "latest"), stable.Manifest.Artifacts.Installer)
}

func TestPruneDeletesTheInstallerTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("beta", 1)
	p, _ := e.publisher()
	e.bump("1.1.0")
	e.mustShip("beta", 1)
	if _, err := p.Prune(context.Background(), "beta", "1.0.0"); err != nil {
		t.Fatal(err)
	}
	eq(t, "pruned installer tag", e.digest("notes-installer", "beta-1.0.0"), "")
	if e.digest("notes-installer", "beta-1.1.0") == "" {
		t.Fatal("prune deleted the pointer release's installer")
	}
}

// A published release naming another installer than the one it makes (a release of an older
// stowage, a hand edit) is never rewritten on an immutable channel; a mutable one re-publishes it
// under its number.
func TestAnInstallerThatWouldDifferIsRefusedOnAnImmutableChannel(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	other := func(r *Ref) {
		t.Helper()
		m := *r.Manifest
		m.Artifacts.Installer = r.Manifest.Artifacts.Images["web"]
		p, _ := e.publisher()
		if _, err := p.writeRelease(ctx, m.Tag, &m, releaseRecords{}); err != nil {
			t.Fatal(err)
		}
	}
	stable := e.mustShip("stable", 1)
	other(stable)
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "would now be "+stable.Manifest.Artifacts.Installer) {
		t.Fatalf("an immutable release with another installer: %v", err)
	}
	beta := e.mustShip("beta", 1)
	other(beta)
	again := e.mustShip("beta", 1)
	eq(t, "installer", again.Manifest.Artifacts.Installer, beta.Manifest.Artifacts.Installer)
	eq(t, "number kept", again.Manifest.ReleaseSeq, beta.Manifest.ReleaseSeq)
}

func TestLatestIsRepairedAfterAnInterruptedRun(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	second := e.mustShip("stable", 1)

	// A ship stopped between the pointer and latest; any later ship, of any release, repairs it.
	src, _ := e.reg.Digest(e.host+"/acme/notes/notes-installer", first.Manifest.Artifacts.Installer)
	latest, _ := e.reg.Tag(e.host+"/acme/notes/notes-installer", "latest")
	if err := e.reg.Retag(ctx, src, latest); err != nil {
		t.Fatal(err)
	}
	e.bump("1.0.0")
	e.mustShip("stable", 2)
	eq(t, "latest repaired by a ship of an earlier release", e.digest("notes-installer", "latest"), second.Manifest.Artifacts.Installer)

	// A yank of the last releases stopped after removing the pointer: yanking again removes latest.
	p, _ := e.publisher()
	for _, v := range []struct {
		v   string
		rev int
	}{{"1.1.0", 1}, {"1.0.0", 2}} {
		if err := p.Yank(ctx, "stable", v.v, v.rev, "broken"); err != nil {
			t.Fatal(err)
		}
	}
	e.failDelete = "notes-installer"
	if err := p.Yank(ctx, "stable", "1.0.0", 1, "broken"); err == nil {
		t.Fatal("the yank removed latest through a refused delete")
	}
	eq(t, "pointer removed", e.digest("notes-release", "stable"), "")
	if _, err := p.Verify(ctx, "stable", "", 1); err == nil || !strings.Contains(err.Error(), "yank or prune again") {
		t.Fatalf("verify of a channel with no release and a latest left: %v", err)
	}
	e.failDelete = ""
	if err := p.Yank(ctx, "stable", "1.0.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	eq(t, "latest removed by the second yank", e.digest("notes-installer", "latest"), "")
}

// A fallback to a release that has no installer removes latest rather than leave the yanked one's.
func TestAFallbackToAReleaseWithoutAnInstallerRemovesLatest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	old := e.mustShip("stable", 1)
	m := *old.Manifest
	m.Artifacts.Installer = ""
	p, _ := e.publisher()
	if _, err := p.writeRelease(ctx, m.Tag, &m, releaseRecords{}); err != nil {
		t.Fatal(err)
	}
	e.bump("1.1.0")
	e.mustShip("stable", 1)
	if err := p.Yank(ctx, "stable", "1.1.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	eq(t, "latest", e.digest("notes-installer", "latest"), "")
	if _, err := p.Verify(ctx, "stable", "", 1); err != nil {
		t.Fatalf("verify of a pointer on a release without an installer: %v", err)
	}
	src, _ := e.reg.Digest(e.host+"/acme/notes/notes-installer", e.digest("notes-installer", "1.1.0"))
	latest, _ := e.reg.Tag(e.host+"/acme/notes/notes-installer", "latest")
	if err := e.reg.Retag(ctx, src, latest); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Verify(ctx, "stable", "", 1); err == nil || !strings.Contains(err.Error(), "has no installer") {
		t.Fatalf("verify of a latest left on a yanked release: %v", err)
	}
}

// A ship of a yanked release moves nothing forward, and puts the channel right as a yank would.
func TestAShipOfAYankedReleaseRepairsLatest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	second := e.mustShip("stable", 1)
	p, _ := e.publisher()
	if err := p.Yank(ctx, "stable", "1.1.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	src, _ := e.reg.Digest(e.host+"/acme/notes/notes-installer", second.Manifest.Artifacts.Installer)
	latest, _ := e.reg.Tag(e.host+"/acme/notes/notes-installer", "latest")
	if err := e.reg.Retag(ctx, src, latest); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "is yanked") {
		t.Fatalf("ship of a yanked release: %v", err)
	}
	eq(t, "latest back on the pointer's release", e.digest("notes-installer", "latest"), first.Manifest.Artifacts.Installer)
}

// When the pointer stays on a later release that is incomplete, an earlier release still ships;
// latest is left for verify to report.
func TestAnIncompleteLaterPointerDoesNotFailAShip(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.bump("1.1.0")
	e.mustShip("stable", 1)
	tag, _ := e.reg.Tag(e.host+"/acme/notes/notes-installer", "1.1.0")
	if err := e.reg.DeleteTag(context.Background(), tag); err != nil {
		t.Fatal(err)
	}
	e.bump("1.0.0")
	e.mustShip("stable", 1)
	if !strings.Contains(e.log.String(), "warning: :latest tags not checked: 1.1.0") {
		t.Fatalf("no warning:\n%s", e.log)
	}
}

// A ship of a yanked release never moves the pointer, even off a later release that is incomplete.
func TestAShipOfAYankedReleaseMovesNoPointer(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	e.mustShip("stable", 1)
	e.bump("1.1.0")
	later := e.mustShip("stable", 1)
	p, _ := e.publisher()
	if err := p.Yank(ctx, "stable", "1.0.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	tag, _ := e.reg.Tag(e.host+"/acme/notes/notes-installer", "1.1.0")
	if err := e.reg.DeleteTag(ctx, tag); err != nil {
		t.Fatal(err)
	}
	testutil.Write(t, e.root, "VERSION", "1.0.0\n")
	e.noDisks = true // its disks a newer set replaced
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "is yanked") {
		t.Fatalf("ship of a yanked release: %v", err)
	}
	eq(t, "pointer", e.digest("notes-release", "stable"), later.Digest.String())
	eq(t, "latest left for verify", e.digest("notes-installer", "latest"), later.Manifest.Artifacts.Installer)
}

// An installer that would differ is refused before anything is written, images included.
func TestAnInstallerRefusalWritesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	r := e.mustShip("stable", 1)
	m := *r.Manifest
	m.Artifacts.Installer = ""
	p, _ := e.publisher()
	if _, err := p.writeRelease(ctx, m.Tag, &m, releaseRecords{}); err != nil {
		t.Fatal(err)
	}
	tag, _ := e.reg.Tag(e.host+"/acme/notes/notes-postgres", "1.0.0")
	if err := e.reg.DeleteTag(ctx, tag); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "with the installer none, and it would now be") {
		t.Fatalf("an immutable release recording no installer: %v", err)
	}
	eq(t, "image tag not put back", e.digest("notes-postgres", "1.0.0"), "")
}

// A prune stopped after removing the pointer of the channel that moves latest: the next prune
// removes latest.
func TestAPruneWithNoPointerLeftRemovesLatest(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"channels", "stable", "latest"}, false)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"channels", "beta"}, map[string]any{"tag": "beta-{v}", "mutable": true, "latest": true})
	e.mustShip("beta", 1)
	eq(t, "latest on beta", e.digest("notes-installer", "latest") != "", true)
	p, _ := e.publisher()
	ctx := context.Background()
	e.failDelete = "manifests/latest"
	if _, err := p.Prune(ctx, "beta", "1.0.0"); err == nil {
		t.Fatal("prune removed latest through a refused delete")
	}
	eq(t, "pointer removed", e.digest("notes-release", "beta"), "")
	e.failDelete = ""
	if _, err := p.Prune(ctx, "beta", ""); err != nil {
		t.Fatal(err)
	}
	eq(t, "latest removed", e.digest("notes-installer", "latest"), "")
}

// A yank that stopped after writing the yanked manifest left the pointer and latest on it: a ship
// of that release moves them back as the yank would have.
func TestAShipOfAYankedReleaseFinishesAnInterruptedYank(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := context.Background()
	first := e.mustShip("stable", 1)
	e.bump("1.1.0")
	second := e.mustShip("stable", 1)
	m := *second.Manifest
	m.Yanked = &release.Yank{Reason: "broken", Date: e.now}
	p, _ := e.publisher()
	if _, err := p.writeRelease(ctx, m.Tag, &m, releaseRecords{}); err != nil {
		t.Fatal(err)
	}
	eq(t, "pointer still on the yanked release", e.digest("notes-release", "stable"), second.Digest.String())
	if _, err := e.ship("stable", 1); err == nil || !strings.Contains(err.Error(), "is yanked") {
		t.Fatalf("ship of a yanked release: %v", err)
	}
	eq(t, "pointer back", e.digest("notes-release", "stable"), first.Digest.String())
	eq(t, "latest back", e.digest("notes-installer", "latest"), first.Manifest.Artifacts.Installer)
}

// A prune killed after deleting the pointer's release, before moving the pointer: the next prune
// moves it, and latest with it.
func TestAPruneFinishesAPointerLeftOnADeletedRelease(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"channels", "stable", "latest"}, false)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"channels", "beta"}, map[string]any{"tag": "beta-{v}", "mutable": true, "latest": true})
	first := e.mustShip("beta", 1)
	e.bump("1.1.0")
	e.mustShip("beta", 1)
	ctx := context.Background()
	for _, repo := range []string{"notes-installer", "notes-release"} {
		tag, _ := e.reg.Tag(e.host+"/acme/notes/"+repo, "beta-1.1.0")
		if err := e.reg.DeleteTag(ctx, tag); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := e.publisher()
	if _, err := p.Prune(ctx, "beta", "1.1.0"); err == nil {
		t.Fatal("pruned a version with no release left")
	}
	eq(t, "pointer moved", e.digest("notes-release", "beta"), first.Digest.String())
	eq(t, "latest moved", e.digest("notes-installer", "latest"), first.Manifest.Artifacts.Installer)
}
