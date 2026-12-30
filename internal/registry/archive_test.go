package registry

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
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
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// referrers serves a registry with the Referrers API.
func referrers(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)), ggcrregistry.WithReferrersSupport(true)))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// published pushes under prefix what a release holds: an index of two images (tagged), an
// artifact (tagged) and a signature-like referrer of the index. It returns the entries to export
// and the referrer's digest.
func published(t *testing.T, c *Client, prefix string) ([]Entry, v1.Hash) {
	t.Helper()
	ctx := context.Background()
	a, _ := random.Image(64, 2)
	b, _ := random.Image(64, 1)
	idx := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: a}, mutate.IndexAddendum{Add: b})
	tag, _ := c.Tag(prefix+"/notes-api", "beta-1.0.0")
	if err := remote.WriteIndex(tag, idx, c.opts(ctx)...); err != nil {
		t.Fatal(err)
	}
	ih, _ := idx.Digest()
	rtag, _ := c.Tag(prefix+"/notes-release", "beta-1.0.0")
	rh, err := c.PutArtifact(ctx, rtag, Artifact{Type: kind, Data: []byte(`{"r":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	// A referrer: an artifact manifest whose subject is the index.
	isz, _ := idx.Size()
	imt, _ := idx.MediaType()
	repo, _ := c.Repo(prefix + "/notes-api")
	sh := refer(t, c, repo, v1.Descriptor{MediaType: imt, Digest: ih, Size: isz}, `{"sig":1}`)
	return []Entry{
		{Repo: "notes-api", Tag: "beta-1.0.0", Digest: ih.String()},
		{Repo: "notes-release", Tag: "beta-1.0.0", Digest: rh.String()},
		{Repo: "notes-release", Tag: "beta", Digest: rh.String()},
	}, sh
}

// refer pushes into repo a signature-like referrer of subject, an artifact manifest holding data,
// and returns its digest.
func refer(t *testing.T, c *Client, repo name.Repository, subject v1.Descriptor, data string) v1.Hash {
	t.Helper()
	return referOf(t, c, repo, subject, data, "p")
}

// referOf is refer, the referrer annotated as an attestation of predicate.
func referOf(t *testing.T, c *Client, repo name.Repository, subject v1.Descriptor, data, predicate string) v1.Hash {
	t.Helper()
	ctx := context.Background()
	sig := Manifest{ArtifactType: kind, Config: Blob{MediaType: EmptyMediaType, Data: []byte("{}")}, Layers: []Blob{{MediaType: kind, Data: []byte(data)}}}
	body, _, err := sig.Body()
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(body, &raw)
	raw["subject"] = subject
	raw["annotations"] = map[string]string{"dev.sigstore.bundle.predicateType": predicate}
	body, _ = json.Marshal(raw)
	for _, bl := range append([]Blob{sig.Config}, sig.Layers...) {
		if err := remote.WriteLayer(repo, bl.layer(), c.opts(ctx)...); err != nil {
			t.Fatal(err)
		}
	}
	sh, _, _ := v1.SHA256(bytes.NewReader(body))
	if err := remote.Put(repo.Digest(sh.String()), rawManifest{body, "application/vnd.oci.image.manifest.v1+json"}, c.opts(ctx)...); err != nil {
		t.Fatal(err)
	}
	return sh
}

// Each image of the installer's index is signed and attested on its own digest: an export of it
// (Children) carries the referrers of the index and of every image it names, and an import puts
// each back on its subject.
func TestExportCarriesTheReferrersOfAnIndexsImages(t *testing.T) {
	src, dst := referrers(t), referrers(t)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	repo, _ := c.Repo(src + "/p/notes-installer")
	amd, _ := random.Image(64, 1)
	arm, _ := random.Image(64, 1)
	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: amd, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}})
	tag, _ := c.Tag(repo.String(), "1.0.0")
	if err := c.WriteIndex(ctx, tag, idx); err != nil {
		t.Fatal(err)
	}
	desc := func(m interface {
		Digest() (v1.Hash, error)
		Size() (int64, error)
		MediaType() (types.MediaType, error)
	}) v1.Descriptor {
		h, _ := m.Digest()
		sz, _ := m.Size()
		mt, _ := m.MediaType()
		return v1.Descriptor{MediaType: mt, Digest: h, Size: sz}
	}
	onIndex := refer(t, c, repo, desc(idx), `{"sig":"index"}`)
	// The release's gate record: another attestation of the index, of its own predicate type.
	onIndexGate := referOf(t, c, repo, desc(idx), `{"gate":"index"}`, "https://github.com/norvexlabs/stowage/attestation/audit-gate/v1")
	onArm := refer(t, c, repo, desc(arm), `{"sig":"arm64"}`)
	sorted := func(h []v1.Hash) []v1.Hash {
		return slices.SortedFunc(slices.Values(h), func(a, b v1.Hash) int { return strings.Compare(a.String(), b.String()) })
	}
	ih, _ := idx.Digest()
	// An index whose images are not signed on their own (an upstream image's) carries its own
	// referrers alone: its images' are not read.
	a, err := ReadArchive(export(t, c, src+"/p", []Entry{{Repo: "notes-installer", Tag: "1.0.0", Digest: ih.String()}}))
	if err != nil {
		t.Fatal(err)
	}
	var own []v1.Hash
	for _, m := range a.Manifests {
		own = append(own, m.Digest)
	}
	a.Close()
	if !slices.Equal(own[:1], []v1.Hash{ih}) || !slices.Equal(sorted(own[1:]), sorted([]v1.Hash{onIndex, onIndexGate})) {
		t.Fatalf("an index without Children: top level %v, want it and its own referrers", own)
	}
	a, err = ReadArchive(export(t, c, src+"/p", []Entry{{Repo: "notes-installer", Tag: "1.0.0", Digest: ih.String(), Children: true}}))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var top []v1.Hash
	for _, m := range a.Manifests {
		top = append(top, m.Digest)
	}
	if !slices.Equal(top[:1], []v1.Hash{ih}) || !slices.Equal(sorted(top[1:]), sorted([]v1.Hash{onIndex, onIndexGate, onArm})) {
		t.Fatalf("top level %v, want the index and the referrers of the index and of its arm64 image", top)
	}
	if _, err := c.Import(ctx, a, dst+"/site", nil, nil); err != nil {
		t.Fatal(err)
	}
	for subject, want := range map[v1.Hash][]v1.Hash{ih: {onIndex, onIndexGate}, desc(arm).Digest: {onArm}} {
		refs, err := c.Referrers(ctx, mustDigest(t, dst+"/site/notes-installer@"+subject.String()), kind)
		var got []v1.Hash
		for _, r := range refs {
			got = append(got, r.Digest)
			if r.Digest == onIndexGate && r.Annotations["dev.sigstore.bundle.predicateType"] != "https://github.com/norvexlabs/stowage/attestation/audit-gate/v1" {
				t.Errorf("the gate record's annotations at the mirror: %v", r.Annotations)
			}
		}
		if err != nil || !slices.Equal(sorted(got), sorted(want)) {
			t.Fatalf("the referrers of %s at the mirror: %v %v", subject, refs, err)
		}
	}
}

func mustDigest(t *testing.T, ref string) name.Digest {
	t.Helper()
	d, err := name.NewDigest(ref)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func export(t *testing.T, c *Client, prefix string, entries []Entry) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "r.oci.tar")
	f, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Export(context.Background(), prefix, entries, f, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestExportImportKeepsDigestsTagsAndReferrers(t *testing.T) {
	src, dst := referrers(t), referrers(t)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	entries, sig := published(t, c, src+"/p")
	file := export(t, c, src+"/p", entries)
	a, err := ReadArchive(file)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	// Three tagged entries and the referrer, untagged.
	if len(a.Manifests) != 4 || a.Manifests[1].Annotations[RefNameAnnotation] != "" || a.Manifests[1].Digest != sig {
		t.Fatalf("top level: %+v", a.Manifests)
	}
	st, err := c.Import(ctx, a, dst+"/site/notes", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The index, its two images, the release artifact and the referrer.
	if st.Manifests != 5 {
		t.Fatalf("stats %+v", st)
	}
	for _, e := range entries {
		ref, _ := c.Tag(dst+"/site/notes/"+e.Repo, e.Tag)
		d, err := c.Head(ctx, ref)
		if err != nil || d == nil || d.Digest.String() != e.Digest {
			t.Fatalf("%s: %v %v, want %s", ref, d, err, e.Digest)
		}
	}
	idx, _ := name.NewDigest(dst + "/site/notes/notes-api@" + entries[0].Digest)
	if img, err := remote.Index(idx); err != nil {
		t.Fatal(err)
	} else if _, err := img.IndexManifest(); err != nil {
		t.Fatal(err)
	}
	refs, err := remote.Referrers(idx)
	if err != nil {
		t.Fatal(err)
	}
	im, _ := refs.IndexManifest()
	if len(im.Manifests) != 1 || im.Manifests[0].Digest != sig {
		t.Fatalf("referrers at the mirror: %+v", im.Manifests)
	}
	// Again: everything is there, and nothing changes.
	if _, err := c.Import(ctx, a, dst+"/site/notes", nil, nil); err != nil {
		t.Fatal(err)
	}
}

// An archive read under a prefix lists a manifest's referrers as the registry it was exported from
// does (their annotations; their type the manifest's own, as the OCI spec gives it, where this
// test registry lists the config's), reads them by digest, and holds nothing else.
func TestAnArchiveReadsAsTheRegistryItCameFrom(t *testing.T) {
	src := referrers(t)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	entries, sig := published(t, c, src+"/p")
	a, err := ReadArchive(export(t, c, src+"/p", entries))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	from, _ := name.NewDigest(src + "/p/notes-api@" + entries[0].Digest)
	want, err := c.Referrers(ctx, from, kind)
	if err != nil || len(want) != 1 {
		t.Fatalf("the registry's referrers: %+v %v", want, err)
	}
	r := a.Under("mirror.example/site/notes/")
	idx, _ := name.NewDigest("mirror.example/site/notes/notes-api@" + entries[0].Digest)
	got, err := r.Referrers(ctx, idx, kind)
	if err != nil || len(got) != 1 || got[0].Digest != sig || got[0].ArtifactType != string(kind) || got[0].Annotations["dev.sigstore.bundle.predicateType"] != "p" || got[0].Size != want[0].Size {
		t.Fatalf("referrers %+v %v, want %+v", got, err, want)
	}
	if got, err := r.Referrers(ctx, idx, "application/other"); err != nil || len(got) != 0 {
		t.Errorf("another type: %+v %v", got, err)
	}
	// The release's digest has no referrer; another prefix's repository holds nothing.
	rel, _ := name.NewDigest("mirror.example/site/notes/notes-release@" + entries[1].Digest)
	if got, err := r.Referrers(ctx, rel, kind); err != nil || len(got) != 0 {
		t.Errorf("the release's referrers: %+v %v", got, err)
	}
	other, _ := name.NewDigest("other.example/x/notes-api@" + entries[0].Digest)
	if got, err := r.Referrers(ctx, other, kind); err != nil || len(got) != 0 {
		t.Errorf("another prefix: %+v %v", got, err)
	}
	art, h, err := r.GetArtifact(ctx, idx.Context().Digest(sig.String()), kind)
	if err != nil || art == nil || string(art.Data) != `{"sig":1}` || h != sig {
		t.Fatalf("the referrer: %+v %v %v", art, h, err)
	}
	if _, _, err := r.GetArtifact(ctx, idx.Context().Digest(sig.String()), "application/other"); !errors.Is(err, ErrNotArtifact) {
		t.Errorf("another type: %v", err)
	}
	missing := idx.Context().Digest("sha256:" + strings.Repeat("0", 64))
	if art, _, err := r.GetArtifact(ctx, missing, kind); err != nil || art != nil {
		t.Errorf("a digest not held: %+v %v", art, err)
	}
	if art, _, err := r.GetArtifact(ctx, other.Context().Digest(sig.String()), kind); err != nil || art != nil {
		t.Errorf("another prefix: %+v %v", art, err)
	}
}

// rewrite copies the archive at file, passing each entry's content through edit.
func rewrite(t *testing.T, file string, edit func(h *tar.Header, data []byte) []byte) string {
	t.Helper()
	in, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out := filepath.Join(t.TempDir(), "edited.tar")
	f, _ := os.Create(out)
	tw := tar.NewWriter(f)
	tr := tar.NewReader(in)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		data = edit(h, data)
		h.Size = int64(len(data))
		_ = tw.WriteHeader(h)
		_, _ = tw.Write(data)
	}
	_ = tw.Close()
	_ = f.Close()
	return out
}

func TestImportRefusesTamperedOrUnnamedContent(t *testing.T) {
	src := referrers(t)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	entries, _ := published(t, c, src+"/p")
	file := export(t, c, src+"/p", entries)
	// The control: the archive as written imports.
	ok, err := ReadArchive(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Import(ctx, ok, referrers(t)+"/m", nil, nil); err != nil {
		t.Fatal(err)
	}
	ok.Close()
	for name, edit := range map[string]func(*tar.Header, []byte) []byte{
		"a layer's byte": func(h *tar.Header, d []byte) []byte {
			if strings.HasPrefix(h.Name, blobDir) && len(d) > 0 && d[0] == 0x1f { // a gzip layer
				d = bytes.Clone(d)
				d[0] ^= 1
			}
			return d
		},
		"no repository": func(h *tar.Header, d []byte) []byte {
			if h.Name == indexFile {
				return bytes.ReplaceAll(d, []byte(RepositoryAnnotation), []byte("dev.other"))
			}
			return d
		},
		"an escaping repository": func(h *tar.Header, d []byte) []byte {
			if h.Name == indexFile {
				return bytes.ReplaceAll(d, []byte(`"notes-api"`), []byte(`"../notes-api"`))
			}
			return d
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, err := ReadArchive(rewrite(t, file, edit))
			if err != nil {
				t.Fatal(err)
			}
			defer a.Close()
			if _, err := c.Import(ctx, a, referrers(t)+"/m", nil, nil); err == nil {
				t.Fatal("imported")
			}
		})
	}
	// The archive's own check, before any registry's: a tampered blob fails as it is read.
	tampered, err := ReadArchive(rewrite(t, file, func(h *tar.Header, d []byte) []byte {
		if strings.HasPrefix(h.Name, blobDir) && len(d) > 0 && d[0] == 0x1f {
			d = bytes.Clone(d)
			d[len(d)-1] ^= 1
		}
		return d
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer tampered.Close()
	checked := 0
	for hexd := range tampered.blobs {
		h := v1.Hash{Algorithm: "sha256", Hex: hexd}
		r, size, err := tampered.open(h)
		if err != nil {
			t.Fatal(err)
		}
		// Read as an upload reads it: to the size, never to EOF.
		if _, err := io.Copy(io.Discard, io.LimitReader(r, size)); err != nil {
			if !strings.Contains(err.Error(), "not the one its digest names") {
				t.Fatal(err)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Error("a tampered blob read without error")
	}
	if _, err := ReadArchive(rewrite(t, file, func(h *tar.Header, d []byte) []byte {
		if h.Name == layoutFile {
			return []byte(`{"imageLayoutVersion":"2.0.0"}`)
		}
		return d
	})); err == nil {
		t.Fatal("read a layout of another version")
	}
}

// An import pushes a blob over the smallest chunk as a ship pushes a disk: in chunks, resumed from
// the last byte acknowledged, its content checked before any of it goes up.
func TestAnImportsLargeBlobsGoUpInChunksAndResume(t *testing.T) {
	unit, lo, hi := uploadUnit, chunkMin, chunkMax
	uploadUnit, chunkMin, chunkMax = time.Millisecond, 1<<10, 4<<10
	t.Cleanup(func() { uploadUnit, chunkMin, chunkMax = unit, lo, hi })
	ctx := context.Background()
	src := referrers(t)
	sc := New(authn.DefaultKeychain)
	data := make([]byte, 20<<10)
	_, _ = rand.Read(data)
	at, _ := sc.Tag(src+"/p/disk", "a")
	h, err := sc.PutArtifact(ctx, at, Artifact{Type: kind, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	file := export(t, sc, src+"/p", []Entry{{Repo: "disk", Tag: "a", Digest: h.String()}})
	// importTo imports file into f's registry and returns the client and the prefix.
	importTo := func(t *testing.T, f *faulty, c *Client, repo, file string) (string, error) {
		t.Helper()
		a, err := ReadArchive(file)
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		prefix := strings.TrimSuffix(repo, "/disk")
		_, err = c.Import(ctx, a, prefix, nil, nil)
		return prefix, err
	}
	held := func(t *testing.T, c *Client, prefix string) {
		t.Helper()
		tag, _ := c.Tag(prefix+"/disk", "a")
		if got, gh, err := c.GetArtifact(ctx, tag, kind); err != nil || got == nil || gh != h || !bytes.Equal(got.Data, data) {
			t.Fatalf("the registry does not hold the blob whole: %v", err)
		}
	}

	t.Run("resumed after a broken chunk", func(t *testing.T) {
		f, c, out, repo, _ := uploadFixture(t)
		f.patch = func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 1 || n == 4 {
				drop(w, r)
			}
			return false
		}
		prefix, err := importTo(t, f, c, repo, file)
		if err != nil {
			t.Fatal(err)
		}
		held(t, c, prefix)
		// One session for the blob; the config, a chunk at most, goes in its own one stream.
		if f.posts != 2 || f.streams != 1 || f.chunks < 7 {
			t.Errorf("%d sessions, %d streams, %d chunks", f.posts, f.streams, f.chunks)
		}
		if !strings.Contains(out.String(), "from the last byte acknowledged") {
			t.Errorf("the log:\n%s", out)
		}
	})

	t.Run("in one stream where chunks are refused", func(t *testing.T) {
		f, c, _, repo, _ := uploadFixture(t)
		f.patch = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return true
		}
		prefix, err := importTo(t, f, c, repo, file)
		if err != nil {
			t.Fatal(err)
		}
		held(t, c, prefix)
		if f.streams != 2 || f.chunks != 1 {
			t.Errorf("%d streams, %d chunks", f.streams, f.chunks)
		}
	})

	t.Run("held already, not sent", func(t *testing.T) {
		f, c, _, repo, _ := uploadFixture(t)
		prefix, err := importTo(t, f, c, repo, file)
		if err != nil {
			t.Fatal(err)
		}
		posts := f.posts
		if _, err := importTo(t, f, c, repo, file); err != nil || f.posts != posts {
			t.Errorf("%d sessions the second time: %v", f.posts-posts, err)
		}
		held(t, c, prefix)
	})

	large := func(h *tar.Header) bool { return h.Size == int64(len(data)) }
	for name, tc := range map[string]struct {
		edit func(h *tar.Header, d []byte) []byte
		want string
	}{
		"another content": {func(h *tar.Header, d []byte) []byte {
			if large(h) {
				d = bytes.Clone(d)
				d[len(d)-1] ^= 1
			}
			return d
		}, "not the one its digest names"},
		"another size": {func(h *tar.Header, d []byte) []byte {
			if large(h) {
				return d[:len(d)-1]
			}
			return d
		}, "bytes in the archive, its manifest says"},
	} {
		t.Run(name+" is refused before any of it is sent", func(t *testing.T) {
			f, c, _, repo, _ := uploadFixture(t)
			// A registry that takes whatever it is sent.
			f.put = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusCreated); return true }
			f.head = func(w http.ResponseWriter, _ *http.Request) bool { w.WriteHeader(http.StatusNotFound); return true }
			if _, err := importTo(t, f, c, repo, rewrite(t, file, tc.edit)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v", err)
			}
			if f.posts != 1 || f.chunks != 0 { // the config's alone
				t.Errorf("%d sessions, %d chunks", f.posts, f.chunks)
			}
		})
	}
}

func TestRootCAsLeaveAGivenTransportAlone(t *testing.T) {
	t.Parallel()
	caPEM, _ := testCA(t)
	pool, _ := CertPool(caPEM)
	given := &http.Transport{}
	New(authn.DefaultKeychain, WithRootCAs(pool), WithTransport(given))
	New(authn.DefaultKeychain, WithTransport(given), WithRootCAs(pool))
	if given.TLSClientConfig != nil {
		t.Error("a given transport was changed")
	}
}

func TestImportPushesADigestThatIsBothABlobAndAManifest(t *testing.T) {
	t.Parallel()
	src, dst := referrers(t), referrers(t)
	c := New(authn.DefaultKeychain)
	ctx := context.Background()
	img, _ := random.Image(32, 1)
	raw, _ := img.RawManifest()
	ih, _ := img.Digest()
	// An artifact whose one layer is the image's manifest, byte for byte; exported first.
	at, _ := c.Tag(src+"/p/x", "a")
	ah, err := c.PutArtifact(ctx, at, Artifact{Type: kind, Data: raw})
	if err != nil {
		t.Fatal(err)
	}
	it, _ := c.Tag(src+"/p/x", "b")
	if err := c.WriteImage(ctx, it, img); err != nil {
		t.Fatal(err)
	}
	// In either order, the blob and the manifest are both pushed.
	for i, entries := range [][]Entry{
		{{Repo: "x", Tag: "a", Digest: ah.String()}, {Repo: "x", Tag: "b", Digest: ih.String()}},
		{{Repo: "x", Tag: "b", Digest: ih.String()}, {Repo: "x", Tag: "a", Digest: ah.String()}},
	} {
		a, err := ReadArchive(export(t, c, src+"/p", entries))
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		to := fmt.Sprintf("%s/m%d", dst, i)
		if _, err := c.Import(ctx, a, to, nil, nil); err != nil {
			t.Fatal(err)
		}
		art, _ := c.Tag(to+"/x", "a")
		if got, _, err := c.GetArtifact(ctx, art, kind); err != nil || got == nil || !bytes.Equal(got.Data, raw) {
			t.Fatalf("order %d: the artifact's layer: %v", i, err)
		}
	}
	dst += "/m0"
	b, _ := c.Tag(dst+"/x", "b")
	got, err := c.Image(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	ls, _ := got.Layers()
	for _, l := range ls {
		rc, err := l.Compressed()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, rc); err != nil {
			t.Fatalf("a layer of the image is missing: %v", err)
		}
		rc.Close()
	}
}

func TestImportWritesOnlyTheRepositoriesAllowed(t *testing.T) {
	t.Parallel()
	src, dst := referrers(t), referrers(t)
	c := New(authn.DefaultKeychain)
	entries, _ := published(t, c, src+"/p")
	a, err := ReadArchive(export(t, c, src+"/p", entries))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx := context.Background()
	_, err = c.Import(ctx, a, dst+"/m", func(repo string) bool { return repo != "notes-api" }, nil)
	if err == nil || !strings.Contains(err.Error(), "goes to notes-api") {
		t.Fatalf("err = %v", err)
	}
	// Nothing was pushed, not even what was allowed.
	ref, _ := c.Tag(dst+"/m/notes-release", "beta-1.0.0")
	if d, err := c.Head(ctx, ref); err != nil || d != nil {
		t.Errorf("pushed before refusing: %v %v", d, err)
	}
}

// testCA makes a CA and a server certificate it signs for the loopback.
func testCA(t *testing.T) (caPEM []byte, srv *httptest.Server) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	ca, _ = x509.ParseCertificate(der)
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	srv = httptest.NewUnstartedServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshakes
	srv.StartTLS()
	t.Cleanup(srv.Close)
	// Replace the server's own certificate with one the CA signs.
	skey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, IPAddresses: srv.TLS.Certificates[0].Leaf.IPAddresses, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	if srv.TLS.Certificates[0].Leaf == nil {
		t.Fatal("no leaf")
	}
	lder, _ := x509.CreateCertificate(rand.Reader, leaf, ca, &skey.PublicKey, key)
	srv.TLS.Certificates[0].Certificate = [][]byte{lder}
	srv.TLS.Certificates[0].PrivateKey = skey
	srv.TLS.Certificates[0].Leaf, _ = x509.ParseCertificate(lder)
	return caPEM, srv
}

func TestRootCAsTrustTheMirrorsCA(t *testing.T) {
	caPEM, srv := testCA(t)
	host := strings.TrimPrefix(srv.URL, "https://")
	ctx := context.Background()
	repo := host + "/m/x"
	tag, _ := name.NewTag(repo + ":1")
	if _, err := New(authn.DefaultKeychain).Head(ctx, tag); err == nil {
		t.Fatal("trusted an unknown CA")
	}
	pool, err := CertPool(caPEM)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(authn.DefaultKeychain, WithRootCAs(pool)).Head(ctx, tag); err != nil {
		t.Fatalf("with the CA: %v", err)
	}
}

func TestReadCARefusesAnythingButCertificates(t *testing.T) {
	t.Parallel()
	caPEM, _ := testCA(t)
	dir := t.TempDir()
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}})
	for name, c := range map[string]struct {
		data []byte
		ok   bool
	}{
		"a certificate":        {caPEM, true},
		"two":                  {append(bytes.Clone(caPEM), caPEM...), true},
		"a key with it":        {append(bytes.Clone(caPEM), key...), false},
		"nothing":              {[]byte("hello"), false},
		"a broken certificate": {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1}}), false},
		"more than the cap":    {append(bytes.Clone(caPEM), make([]byte, maxCA)...), false},
		"just under the cap":   {append(bytes.Clone(caPEM), make([]byte, maxCA-len(caPEM))...), true},
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		_ = os.WriteFile(p, c.data, 0o644)
		_, err := ReadCA(p)
		if (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
		if name == "a key with it" && (err == nil || !strings.Contains(err.Error(), "a PRIVATE KEY block: a CA file holds certificates only")) {
			t.Errorf("a key: %v", err)
		}
	}
}
