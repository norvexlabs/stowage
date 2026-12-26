package publish

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"golang.org/x/vuln/scan"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sbom"
)

// VEXJudge runs govulncheck on a Go binary of an artifact.
type VEXJudge interface {
	// Judge is govulncheck's JSON answer (-mode binary) on b, whose content open reads when the
	// judge has not kept what it needs of it.
	Judge(ctx context.Context, b sbom.Binary, open func(context.Context) (io.ReadCloser, error)) ([]byte, error)
}

// vex is the newest VEX of d a trusted key attested; nil when none did.
func (p *Publisher) vex(ctx context.Context, d name.Digest) ([]byte, error) {
	doc, err := p.Signer.Newest(ctx, d, VEXKind)
	if errors.Is(err, ErrNoAttestation) {
		return nil, nil
	}
	return doc, err
}

// ensureVEX judges, with p.VEX, the Go binaries each artifact of a lists in its SBOM, and attests
// the artifact's VEX by each signing key when its statements differ from the newest attested (a
// release's VEX is judged again at each ship and promotion: the vulnerability database grows,
// unlike the SBOM). A disk carries its bundle's VEX. It returns the VEX it judged of each
// artifact, by digest reference: the gate reads these alone, never an older one attested before.
// What cannot be judged (an SBOM not read, a binary not fetched, govulncheck failing) is logged
// and left out: its findings are judged without a VEX, never said not affected.
func (p *Publisher) ensureVEX(ctx context.Context, a release.Artifacts) (map[string][]byte, error) {
	judgedNow := map[string][]byte{}
	if !p.signed() || p.VEX == nil {
		return judgedNow, nil
	}
	targets, err := p.auditTargets(ctx, a)
	if err != nil {
		return nil, err
	}
	// govulncheck's answers on the binaries of one SBOM serve every artifact carrying it; a disk
	// carries its bundle's VEX (the bundle comes before its disks), every other artifact one
	// naming itself.
	answers := map[[32]byte][]sbom.Judged{}
	var bundle []byte
	j := &judging{}
	var attesting []signing
	for _, t := range targets {
		if t.Err != "" {
			continue
		}
		doc, err := p.attestation(ctx, t.Digest)
		if err != nil {
			p.logf("vex: %s: its SBOM: %v: no VEX made", t.Digest, err)
			continue
		}
		var vex []byte
		if t.Disk {
			vex = bundle
		} else {
			key := sha256.Sum256(doc)
			judged, ok := answers[key]
			if !ok {
				if judged, ok, err = p.Parts.judged(doc); err != nil {
					return nil, err
				}
			}
			// Of a release made by several jobs, this one reads the installer's programs alone.
			if !ok && p.Parts != nil && !p.isInstaller(t.Digest) {
				p.logf("vex: %s: the part %s judged none of it: no VEX made", t.Digest, NodeInspect)
				continue
			}
			if !ok {
				if judged, err = p.judgeBinaries(ctx, j, p.Registry, t.Digest, cmp.Or(t.Platform, sbom.Platform), doc); err != nil {
					return nil, err
				}
				answers[key] = judged
			}
			if vex, err = sbom.MakeVEX(vexSubject(t.Digest), p.Project.Spec.Name, judged); err != nil {
				p.logf("vex: %s: %v: no VEX made", t.Digest, err)
				vex = nil
			}
			if t.Name == "os" {
				bundle = vex
			}
		}
		if vex == nil {
			continue
		}
		attesting = append(attesting, signing{t.Digest, func(ctx context.Context) error { return p.attestVEX(ctx, t.Digest, vex) }})
		judgedNow[t.Digest.String()] = vex
	}
	if err := signEach(ctx, attesting); err != nil {
		return nil, err
	}
	return judgedNow, nil
}

// ErrDatabase is a judge's answer when the Go vulnerability database could not be read (it did
// not answer, or answered with an error): the ship judges no other program, each of which would
// fail or wait as long.
var ErrDatabase = errors.New("the Go vulnerability database could not be read")

// ErrNoSymbols is a judge's answer for a program without a symbol table: govulncheck would take
// every vulnerable function of its modules as linked, which is no judgement. Such a program is left
// out of its artifact's VEX, whose other programs are judged; its findings count as they are.
var ErrNoSymbols = errors.New("no symbol table: govulncheck cannot tell the code it links")

// judging is one ship's judgement of its programs: once the database could not be read, no other
// is judged.
type judging struct{ stopped bool }

// judgeBinaries is govulncheck's answer on every Go binary doc, the SBOM of d's image for platform
// read with from, lists: none
// when it lists none, and none when one of them could not be judged (logged), so a VEX never says
// less than the newest one attested only because a judgement failed. After a judge answers
// ErrDatabase, j judges no other.
func (p *Publisher) judgeBinaries(ctx context.Context, j *judging, from *registry.Client, d name.Digest, platform string, doc []byte) ([]sbom.Judged, error) {
	if j.stopped {
		return nil, nil
	}
	bins, err := sbom.GoBinaries(doc)
	if err != nil {
		p.logf("vex: %s: %v: no VEX made", d, err)
		return nil, nil
	}
	var judged []sbom.Judged
	for _, b := range bins {
		answer, err := p.VEX.Judge(ctx, b, func(ctx context.Context) (io.ReadCloser, error) {
			return binary(ctx, from, d, platform, b)
		})
		if errors.Is(err, ErrNoSymbols) {
			p.logf("vex: %s %s: %v: not judged", d, b.Path, err)
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, ErrDatabase) {
				j.stopped = true
				p.logf("vex: %s %s: %v: no VEX is made of it, nor of any artifact after it", d, b.Path, err)
				return nil, nil
			}
			p.logf("vex: %s %s: %v: no VEX is made of it", d, b.Path, err)
			return nil, nil
		}
		judged = append(judged, sbom.Judged{Binary: b, Answer: answer})
	}
	return judged, nil
}

// vexSubject is the package URL of the artifact d names, a VEX's products' own.
func vexSubject(d name.Digest) string {
	repo := d.Context()
	return "pkg:oci/" + path.Base(repo.RepositoryStr()) + "@" + url.PathEscape(d.DigestStr()) +
		"?repository_url=" + url.QueryEscape(repo.RegistryStr()+"/"+path.Dir(repo.RepositoryStr()))
}

// attestVEX attests vex on d by each signing key whose newest VEX of d does not make its
// statements (attestEach).
func (p *Publisher) attestVEX(ctx context.Context, d name.Digest, vex []byte) error {
	return p.attestEach(ctx, d, VEXKind, vex, sbom.SameVEX)
}

// attestEach attests doc, of kind k, on d by each signing key whose own newest attestation of k
// is not the same (same) — a key added since the last ship included, as SBOMs and signatures
// are — and by every signing key when the newest a reader takes (by any trusted key, one no
// longer signing included) is another, then reads both back: none when all are the same, so a
// ship that changes nothing adds no referrer.
func (p *Publisher) attestEach(ctx context.Context, d name.Digest, k AttestationKind, doc []byte, same func(a, b []byte) bool) error {
	lacking := func() ([]int, error) {
		each, err := p.Signer.NewestByEach(ctx, d, k)
		if err != nil {
			return nil, err
		}
		var out []int
		for i, cur := range each {
			if cur == nil || !same(cur, doc) {
				out = append(out, i)
			}
		}
		if len(out) > 0 {
			return out, nil
		}
		// What readers take: the newest by any trusted key. Attested again by every signing
		// key, doc is the newest.
		read, err := p.Signer.Newest(ctx, d, k)
		if err != nil && !errors.Is(err, ErrNoAttestation) {
			return nil, err
		}
		if read == nil || !same(read, doc) {
			for i := range each {
				out = append(out, i)
			}
		}
		return out, nil
	}
	keys, err := lacking()
	if err != nil {
		return fmt.Errorf("the %s of %s: %w", k.Name, d, err)
	}
	if len(keys) == 0 {
		return nil
	}
	if err := p.Signer.AttestAs(ctx, d, k, doc, keys); err != nil {
		return fmt.Errorf("attest the %s of %s: %w", k.Name, d, err)
	}
	if waited, err := p.readBack(ctx, func() error {
		keys, err := lacking()
		if err == nil && len(keys) > 0 {
			err = fmt.Errorf("%s: the newest %s of %d of the signing keys is not the one attested: %w", d, k.Name, len(keys), ErrNoAttestation)
		}
		return err
	}); err != nil {
		return fmt.Errorf("attested the %s of %s, and it does not read back%s (run the ship again): %w", k.Name, d, after(waited), err)
	}
	p.logf("attested the %s of %s", k.Name, d)
	return nil
}

// binary reads the file b of d's image for platform: from the layer the SBOM names, else from the
// image's layers flattened.
func binary(ctx context.Context, from *registry.Client, d name.Digest, platform string, b sbom.Binary) (io.ReadCloser, error) {
	pl, err := v1.ParsePlatform(platform)
	if err != nil {
		return nil, err
	}
	img, err := from.ImageFor(ctx, d, *pl)
	if err != nil {
		return nil, err
	}
	var rc io.ReadCloser
	if b.Layer != "" {
		layers, err := img.Layers()
		if err != nil {
			return nil, err
		}
		for _, l := range layers {
			dg, err1 := l.Digest()
			di, err2 := l.DiffID()
			if (err1 == nil && dg.String() == b.Layer) || (err2 == nil && di.String() == b.Layer) {
				if rc, err = l.Uncompressed(); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	if rc == nil {
		rc = mutate.Extract(img)
	}
	want := strings.TrimPrefix(b.Path, "/")
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if err != nil {
			rc.Close()
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("%s holds no %s", d, b.Path)
			}
			return nil, err
		}
		if h.Typeflag == tar.TypeReg && path.Clean(strings.TrimPrefix(h.Name, "./")) == want {
			return struct {
				io.Reader
				io.Closer
			}{tr, rc}, nil
		}
	}
}

// Govulncheck is the VEXJudge of govulncheck in this process (golang.org/x/vuln, the version
// go.mod pins): what it needs of a binary (-mode extract) is kept in Cache by the binary's sha256
// and govulncheck's version, so a binary judged once is not read again; each judgement reads the
// Go vulnerability database (DB: govulncheck's -db; "" its default, vuln.go.dev).
type Govulncheck struct {
	Cache string
	DB    string
	// Timeout bounds the database's answer to one judgement (DatabaseTimeout when unset):
	// govulncheck reads it with no deadline of its own. Reading the program and its extract are
	// not bounded by it.
	Timeout time.Duration
}

// DatabaseTimeout is the time the Go vulnerability database has to answer one judgement.
const DatabaseTimeout = 90 * time.Second

// MaxGovulncheckAnswer caps govulncheck's answer on one binary.
const MaxGovulncheckAnswer = 32 << 20

// Judge implements VEXJudge.
func (g Govulncheck) Judge(ctx context.Context, b sbom.Binary, open func(context.Context) (io.ReadCloser, error)) ([]byte, error) {
	dir := filepath.Join(g.Cache, xvulnVersion())
	blob := filepath.Join(dir, b.SHA256+".extract")
	if _, err := os.Stat(blob); err != nil {
		if err := g.extract(ctx, b, open, dir, blob); err != nil {
			return nil, err
		}
	}
	if ok, err := hasSymbols(blob); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNoSymbols
	}
	args := []string{"-mode", "binary", "-format", "json"}
	if g.DB != "" {
		args = append(args, "-db", g.DB)
	}
	limit := cmp.Or(g.Timeout, DatabaseTimeout)
	dctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	out := &cappedBuffer{max: MaxGovulncheckAnswer}
	// The program is read and extracted: what fails now is the database's reading.
	db := cmp.Or(g.DB, "https://vuln.go.dev")
	if err := run(dctx, out, append(args, blob)...); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		if errors.Is(dctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w (%s): no answer in %s", ErrDatabase, db, limit)
		}
		return nil, fmt.Errorf("%w (%s): %w", ErrDatabase, db, err)
	}
	if out.over {
		return nil, fmt.Errorf("govulncheck: an answer of more than %d bytes", MaxGovulncheckAnswer)
	}
	return out.Bytes(), nil
}

// extract reads b with open into a file of the work directory, checks its sha256 is the one the
// SBOM names, and keeps govulncheck's extract of it at blob, written whole or not at all.
func (g Govulncheck) extract(ctx context.Context, b sbom.Binary, open func(context.Context) (io.ReadCloser, error), dir, blob string) error {
	// The binary is read into a directory of the cache's (on disk, private to the user).
	work := filepath.Join(g.Cache, "work")
	if err := os.MkdirAll(work, 0o700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(work, "vex-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	rc, err := open(ctx)
	if err != nil {
		return fmt.Errorf("read it: %w", err)
	}
	bin := filepath.Join(tmp, "binary")
	f, err := os.OpenFile(bin, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		rc.Close()
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), rc)
	rc.Close()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("read it: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != b.SHA256 {
		return fmt.Errorf("the file read has sha256 %s, not the %s its SBOM names", got, b.SHA256)
	}
	out := &cappedBuffer{max: MaxGovulncheckAnswer}
	if err := run(ctx, out, "-mode", "extract", bin); err != nil {
		return err
	}
	if out.over {
		return fmt.Errorf("govulncheck -mode extract: more than %d bytes", MaxGovulncheckAnswer)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Written beside its name, then renamed: a rename within one directory never crosses a
	// filesystem, and a reader finds the whole file or none.
	part, err := os.CreateTemp(dir, ".extract-")
	if err != nil {
		return err
	}
	_, err = part.Write(out.Bytes())
	if cerr := part.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(part.Name(), blob)
	}
	if err != nil {
		os.Remove(part.Name())
	}
	return err
}

// hasSymbols reads govulncheck's extract at blob (a header, then the binary's description): whether
// it holds the binary's symbols.
func hasSymbols(blob string) (bool, error) {
	f, err := os.Open(blob)
	if err != nil {
		return false, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	var head struct {
		Name string `json:"name"`
	}
	var bin struct {
		PkgSymbols []json.RawMessage `json:"pkgSymbols"`
	}
	if err := dec.Decode(&head); err != nil || head.Name != "govulncheck-extract" {
		return false, fmt.Errorf("govulncheck's extract %s: not one (%v)", blob, err)
	}
	if err := dec.Decode(&bin); err != nil {
		return false, fmt.Errorf("govulncheck's extract %s: %w", blob, err)
	}
	return len(bin.PkgSymbols) > 0, nil
}

// run runs govulncheck with args, its standard output to out; its error carries the end of what
// it wrote to standard error. It returns when ctx ends, whether or not govulncheck does (it does
// not always heed its context): a run left behind writes only to buffers of its own, which no one
// reads, and ends with its last read or with the process.
func run(ctx context.Context, out io.Writer, args ...string) error {
	var stdout, stderr bytes.Buffer
	c := scan.Command(ctx, args...)
	c.Stdin, c.Stdout, c.Stderr = bytes.NewReader(nil), &stdout, &stderr
	if err := c.Start(); err != nil {
		return fmt.Errorf("govulncheck: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("govulncheck %s: %w: %s", args[1], err, lastLine(stderr.String()))
		}
		_, err = out.Write(stdout.Bytes())
		return err
	case <-ctx.Done():
		return fmt.Errorf("govulncheck %s: %w", args[1], ctx.Err())
	}
}

// xvulnVersion is the golang.org/x/vuln this binary carries ("devel" when it cannot tell): a kept
// extract is govulncheck's of one version.
func xvulnVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, m := range bi.Deps {
			if m.Path == "golang.org/x/vuln" {
				if m.Replace != nil {
					m = m.Replace
				}
				return m.Version
			}
		}
	}
	return "devel"
}

// cappedBuffer keeps what is written up to max bytes, and whether more came.
type cappedBuffer struct {
	bytes.Buffer
	max  int
	over bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.Len()+len(p) > c.max {
		c.over = true
		return len(p), nil
	}
	return c.Buffer.Write(p)
}
