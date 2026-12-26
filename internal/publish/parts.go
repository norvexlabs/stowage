package publish

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sbom"
)

// A release made by several jobs is handed from one to the next in parts: a directory per node of
// the release (NodeRelease, an image, the OS bundle, a disk, NodeInspect), holding partFile and the
// files it lists. A part is named by the digest of its partFile, which its job gives beside it (a
// job's output, that no other job writes): whatever carried the directory is not trusted.

// partFile is a part's own description.
const partFile = "part.json"

// partFormat is partFile's format: the jobs of one release run one Stowage.
const partFormat = 1

// The nodes of a split release that are no artifact.
const (
	// NodeRelease is the release's own values: its version and its changelog, which a project's
	// commands may answer.
	NodeRelease = "release"
	// NodeInspect is what is read from the artifacts' content: their SBOMs and what govulncheck
	// says of their programs.
	NodeInspect = "inspect"
)

// maxPartFile bounds a partFile.
const maxPartFile = 16 << 20

// Part is one job's result.
type Part struct {
	Format int    `json:"format"`
	Node   string `json:"node"`
	// Stowage is the version of the Stowage that made it.
	Stowage string `json:"stowage"`
	// Inputs is the node's inputs digest.
	Inputs string `json:"inputs,omitempty"`
	// Repository and Digest are where an artifact goes, and its manifest.
	Repository string `json:"repository,omitempty"`
	Digest     string `json:"digest,omitempty"`
	// Images are the digests of the images an OS bundle is made of.
	Images map[string]string `json:"images,omitempty"`
	// Version, Revision, Channel and Changelog are NodeRelease's.
	Version   string `json:"version,omitempty"`
	Revision  int    `json:"revision,omitempty"`
	Channel   string `json:"channel,omitempty"`
	Changelog string `json:"changelog,omitempty"`
	// Files are the part's other files: their SHA-256 by path.
	Files map[string]string `json:"files,omitempty"`

	dir string
}

var (
	partNode = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]*[a-z0-9])?(/[a-z0-9]([a-z0-9._-]*[a-z0-9])?)?$`)
	partPath = regexp.MustCompile(`^(blobs/sha256|sbom|vex)/[0-9a-f]{64}$`)
)

func blobPath(h v1.Hash) string { return "blobs/sha256/" + h.Hex }

// PartDir is the name of the directory node's part is written in.
func PartDir(node string) string { return strings.ReplaceAll(node, "/", "-") }

// partWriter writes a part in a directory of its own.
type partWriter struct {
	Part
}

// newPart starts node's part in out, a directory made when missing: a part already there is refused,
// never mixed with.
func newPart(out, node, stowage string) (*partWriter, error) {
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	dir := filepath.Join(out, PartDir(node))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("%s: %w (give --out a directory without an earlier run's parts)", node, err)
	}
	return &partWriter{Part{Format: partFormat, Node: node, Stowage: stowage, Files: map[string]string{}, dir: dir}}, nil
}

// add writes r as the part's file path; want, when set, is the SHA-256 it must have.
func (w *partWriter) add(path, want string, r io.Reader) error {
	dst := filepath.Join(w.dir, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), r)
	if err = errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf("%s: %w", dst, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if want != "" && sum != want {
		return fmt.Errorf("%s: its content is sha256:%s", dst, sum)
	}
	w.Files[path] = sum
	return nil
}

// addBlob writes what open reads as the blob h.
func (w *partWriter) addBlob(h v1.Hash, open func() (io.ReadCloser, error)) error {
	if _, ok := w.Files[blobPath(h)]; ok {
		return nil
	}
	rc, err := open()
	if err != nil {
		return err
	}
	defer rc.Close()
	return w.add(blobPath(h), h.Hex, rc)
}

// setImage makes the part img, to be published in repo.
func (w *partWriter) setImage(repo name.Repository, img v1.Image) error {
	raw, err := img.RawManifest()
	if err != nil {
		return err
	}
	d, err := img.Digest()
	if err != nil {
		return err
	}
	cn, err := img.ConfigName()
	if err != nil {
		return err
	}
	if err := w.addBlob(cn, func() (io.ReadCloser, error) {
		b, err := img.RawConfigFile()
		return io.NopCloser(bytes.NewReader(b)), err
	}); err != nil {
		return err
	}
	layers, err := img.Layers()
	if err != nil {
		return err
	}
	for _, l := range layers {
		h, err := l.Digest()
		if err != nil {
			return err
		}
		if err := w.addBlob(h, l.Compressed); err != nil {
			return err
		}
	}
	return w.setManifest(repo, d, raw)
}

// setArtifact makes the part m, to be published in repo.
func (w *partWriter) setArtifact(repo name.Repository, m registry.Manifest) (v1.Hash, error) {
	raw, d, err := m.Body()
	if err != nil {
		return v1.Hash{}, err
	}
	for _, b := range append([]registry.Blob{m.Config}, m.Layers...) {
		h, err := b.Digest()
		if err != nil {
			return v1.Hash{}, err
		}
		if err := w.addBlob(h, b.Open); err != nil {
			return v1.Hash{}, err
		}
	}
	return d, w.setManifest(repo, d, raw)
}

func (w *partWriter) setManifest(repo name.Repository, d v1.Hash, raw []byte) error {
	w.Repository, w.Digest = repo.Name(), d.String()
	return w.add(blobPath(d), d.Hex, bytes.NewReader(raw))
}

// done writes partFile and returns the part's digest.
func (w *partWriter) done() (string, error) {
	b, err := json.Marshal(w.Part)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(w.dir, partFile), b, 0o644); err != nil {
		return "", err
	}
	return partSum(b), nil
}

func partSum(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Parts are the parts other jobs made, checked.
type Parts struct {
	byNode map[string]*Part
}

// OpenParts reads the parts in dir, one per directory (whatever its name): each must be the one its
// job named (want: node → digest, "" for a node whose job made none), made by this Stowage, its files
// those it lists and no other. Everything is checked here, before any of it is used.
func OpenParts(dir string, want map[string]string, stowage string) (*Parts, error) {
	ps := &Parts{byNode: map[string]*Part{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		sub := filepath.Join(dir, e.Name())
		if !e.IsDir() {
			return nil, fmt.Errorf("%s is no part of a release: the directory holds parts alone, one directory each", sub)
		}
		part, sum, err := readPart(sub)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", sub, err)
		}
		if had := ps.byNode[part.Node]; had != nil {
			return nil, fmt.Errorf("%s and %s are both the part %s", had.dir, sub, part.Node)
		}
		switch w := want[part.Node]; {
		case w == "":
			return nil, fmt.Errorf("%s: the part %s is not expected: its job named none (--expect %s=%s)", sub, part.Node, part.Node, sum)
		case w != sum:
			return nil, fmt.Errorf("%s: the part %s is %s, and its job made %s: refused", sub, part.Node, sum, w)
		case part.Stowage != stowage:
			return nil, fmt.Errorf("%s: the part %s was made by Stowage %s, and this one is %s: every job of a release runs the same", sub, part.Node, part.Stowage, stowage)
		}
		if err := part.check(); err != nil {
			return nil, fmt.Errorf("%s: the part %s: %w", sub, part.Node, err)
		}
		ps.byNode[part.Node] = part
	}
	for _, n := range slices.Sorted(maps.Keys(want)) {
		if want[n] != "" && ps.byNode[n] == nil {
			return nil, fmt.Errorf("%s: no part %s, which its job made (%s)", dir, n, want[n])
		}
	}
	return ps, nil
}

func readPart(dir string) (*Part, string, error) {
	f, err := os.Open(filepath.Join(dir, partFile))
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxPartFile+1))
	if err != nil {
		return nil, "", err
	}
	if len(b) > maxPartFile {
		return nil, "", fmt.Errorf("%s holds more than %d bytes", partFile, maxPartFile)
	}
	var p Part
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return nil, "", fmt.Errorf("%s: %w", partFile, err)
	}
	if p.Format != partFormat || !partNode.MatchString(p.Node) {
		return nil, "", fmt.Errorf("%s: format %d, node %q: not a part this Stowage reads", partFile, p.Format, p.Node)
	}
	p.dir = dir
	return &p, partSum(b), nil
}

// check holds the directory to the files the part lists: regular files alone, each its SHA-256.
func (p *Part) check() error {
	seen := 0
	err := filepath.WalkDir(p.dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		rel, err := filepath.Rel(p.dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if rel == partFile {
			return nil
		}
		want := p.Files[rel] // "" for a file it does not list, which is no SHA-256
		if !e.Type().IsRegular() || !partPath.MatchString(rel) {
			return fmt.Errorf("%s is not one of its files", rel)
		}
		if blob, ok := strings.CutPrefix(rel, "blobs/sha256/"); ok && blob != want {
			return fmt.Errorf("%s: listed with the content sha256:%s", rel, want)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			return fmt.Errorf("%s: its content is sha256:%s, not %s", rel, got, want)
		}
		seen++
		return nil
	})
	if err != nil {
		return err
	}
	if seen != len(p.Files) {
		return fmt.Errorf("%d of its %d files are missing", len(p.Files)-seen, len(p.Files))
	}
	if p.Digest != "" {
		if _, _, err := p.manifest(); err != nil {
			return err
		}
	}
	return nil
}

func (p *Part) file(path string) string { return filepath.Join(p.dir, filepath.FromSlash(path)) }

// blob is the path of the part's blob h.
func (p *Part) blob(h v1.Hash) (string, error) {
	if h.Algorithm != "sha256" || p.Files[blobPath(h)] == "" {
		return "", fmt.Errorf("it holds no blob %s", h)
	}
	return p.file(blobPath(h)), nil
}

// manifest is the part's artifact's manifest, each blob it names held by the part.
func (p *Part) manifest() ([]byte, *v1.Manifest, error) {
	d, err := v1.NewHash(p.Digest)
	if err != nil {
		return nil, nil, err
	}
	path, err := p.blob(d)
	if err != nil {
		return nil, nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	m, err := v1.ParseManifest(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("its manifest: %w", err)
	}
	for _, b := range append([]v1.Descriptor{m.Config}, m.Layers...) {
		if _, err := p.blob(b.Digest); err != nil {
			return nil, nil, err
		}
	}
	return raw, m, nil
}

// partImage is a part's artifact as go-containerregistry reads an image.
type partImage struct {
	p   *Part
	raw []byte
	m   *v1.Manifest
}

func (i partImage) RawManifest() ([]byte, error)        { return i.raw, nil }
func (i partImage) MediaType() (types.MediaType, error) { return i.m.MediaType, nil }
func (i partImage) RawConfigFile() ([]byte, error) {
	path, err := i.p.blob(i.m.Config.Digest)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}
func (i partImage) LayerByDigest(h v1.Hash) (partial.CompressedLayer, error) {
	for _, l := range append([]v1.Descriptor{i.m.Config}, i.m.Layers...) {
		if l.Digest == h {
			path, err := i.p.blob(h)
			return partLayer{l, path}, err
		}
	}
	return nil, fmt.Errorf("no layer %s", h)
}

type partLayer struct {
	d    v1.Descriptor
	path string
}

func (l partLayer) Digest() (v1.Hash, error)            { return l.d.Digest, nil }
func (l partLayer) Compressed() (io.ReadCloser, error)  { return os.Open(l.path) }
func (l partLayer) Size() (int64, error)                { return l.d.Size, nil }
func (l partLayer) MediaType() (types.MediaType, error) { return l.d.MediaType, nil }

// image is the part's image.
func (p *Part) image() (v1.Image, error) {
	raw, m, err := p.manifest()
	if err != nil {
		return nil, err
	}
	return partial.CompressedToImage(partImage{p, raw, m})
}

// artifact is the part's artifact as registry.PutManifest pushes it, its layers read from their files.
func (p *Part) artifact() (registry.Manifest, error) {
	raw, m, err := p.manifest()
	if err != nil {
		return registry.Manifest{}, err
	}
	var typ struct {
		ArtifactType types.MediaType `json:"artifactType"`
	}
	if err := json.Unmarshal(raw, &typ); err != nil {
		return registry.Manifest{}, err
	}
	cfg, err := os.ReadFile(p.file(blobPath(m.Config.Digest)))
	if err != nil {
		return registry.Manifest{}, err
	}
	out := registry.Manifest{ArtifactType: typ.ArtifactType, Config: registry.Blob{MediaType: m.Config.MediaType, Data: cfg, Annotations: m.Config.Annotations}, Annotations: m.Annotations}
	for _, l := range m.Layers {
		b, err := registry.FileBlob(l.MediaType, p.file(blobPath(l.Digest)))
		if err != nil {
			return registry.Manifest{}, err
		}
		b.Annotations = l.Annotations
		out.Layers = append(out.Layers, b)
	}
	if _, h, err := out.Body(); err != nil {
		return registry.Manifest{}, err
	} else if h.String() != p.Digest {
		return registry.Manifest{}, fmt.Errorf("the artifact %s is not one Stowage writes: written again it is %s", p.Digest, h)
	}
	return out, nil
}

// Node is node's part, nil when none was given; ps may be nil.
func (ps *Parts) Node(node string) *Part {
	if ps == nil {
		return nil
	}
	return ps.byNode[node]
}

// Overlay is the artifacts of the parts, for a client to read as if they were published.
func (ps *Parts) Overlay() (*registry.Overlay, error) {
	o := &registry.Overlay{}
	if ps == nil {
		return o, nil
	}
	for _, n := range slices.Sorted(maps.Keys(ps.byNode)) {
		if err := ps.byNode[n].overlay(o); err != nil {
			return nil, fmt.Errorf("the part %s: %w", n, err)
		}
	}
	return o, nil
}

// overlay adds the part's artifact, when it has one, to o.
func (p *Part) overlay(o *registry.Overlay) error {
	if p.Digest == "" {
		return nil
	}
	repo, err := name.NewRepository(p.Repository, name.StrictValidation)
	if err != nil {
		return err
	}
	_, m, err := p.manifest()
	if err != nil {
		return err
	}
	d, err := v1.NewHash(p.Digest)
	if err != nil {
		return err
	}
	o.Add(repo, d, p.file(blobPath(d)), string(m.MediaType))
	for _, b := range append([]v1.Descriptor{m.Config}, m.Layers...) {
		o.Add(repo, b.Digest, p.file(blobPath(b.Digest)), "")
	}
	return nil
}

// document is the file kind/<sha256 key> of the inspection's part; nil when it has none.
func (ps *Parts) document(kind, key string) ([]byte, error) {
	p := ps.Node(NodeInspect)
	if p == nil {
		return nil, nil
	}
	path := kind + "/" + key
	if p.Files[path] == "" {
		return nil, nil
	}
	return os.ReadFile(p.file(path))
}

// sbomOf is the SBOM the inspection made of the manifest digest; nil when it made none.
func (ps *Parts) sbomOf(d name.Digest) ([]byte, error) {
	return ps.document("sbom", strings.TrimPrefix(d.DigestStr(), "sha256:"))
}

// docKey names the SBOM doc whatever its encoding: a signer writes the document again as it attests
// it, so its bytes differ before and after.
func docKey(doc []byte) string {
	d := json.NewDecoder(bytes.NewReader(doc))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err == nil {
		if b, err := json.Marshal(v); err == nil {
			doc = b
		}
	}
	sum := sha256.Sum256(doc)
	return hex.EncodeToString(sum[:])
}

// judged is what the inspection's govulncheck said of the programs the SBOM doc lists; ok is false
// when it judged none of them.
func (ps *Parts) judged(doc []byte) (out []sbom.Judged, ok bool, err error) {
	b, err := ps.document("vex", docKey(doc))
	if err != nil || b == nil {
		return nil, false, err
	}
	err = json.Unmarshal(b, &out)
	return out, err == nil, err
}
