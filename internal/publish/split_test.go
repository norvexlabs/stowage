package publish

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// Proxied reads the image through the proxy, as syft does, then answers as SBOM.
func (f *fakeSigner) Proxied(ctx context.Context, source string, acct authn.AuthConfig, d name.Digest, platform string) ([]byte, error) {
	ref, err := name.NewDigest(source)
	if err != nil {
		return nil, err
	}
	img, err := remote.Image(ref, remote.WithAuth(authn.FromConfig(acct)))
	if err != nil {
		return nil, err
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	for _, l := range layers {
		rc, err := l.Compressed()
		if err != nil {
			return nil, err
		}
		_, err = io.Copy(io.Discard, rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
	}
	return f.SBOM(ctx, d, platform)
}

// split is the jobs of one release: each runs on the parts of those before it, in a directory of
// its own, with a registry client that reads the parts.
type split struct {
	*env
	want map[string]string // each job's output
	dir  string
	// channel is the release's: stable unless a test sets it.
	channel string
}

func newSplit(e *env) *split {
	return &split{env: e, want: map[string]string{}, dir: e.t.TempDir(), channel: "stable"}
}

func (s *split) parts() *Parts {
	s.t.Helper()
	ps, err := OpenParts(s.dir, s.want, "0.1.0")
	if err != nil {
		s.t.Fatal(err)
	}
	return ps
}

func (s *split) job() (*Publisher, ShipOptions) {
	s.t.Helper()
	p, v := s.publisher()
	p.Parts = s.parts()
	o, err := p.Parts.Overlay()
	if err != nil {
		s.t.Fatal(err)
	}
	p.Registry = registry.New(authn.NewMultiKeychain(), registry.WithOverlay(o))
	return p, ShipOptions{Version: v, Channel: s.channel, Revision: 1}
}

func (s *split) keep(out string, made map[string]string) {
	s.t.Helper()
	for n, d := range made {
		dir := strings.ReplaceAll(n, "/", "-")
		if err := os.Rename(filepath.Join(out, dir), filepath.Join(s.dir, dir)); err != nil {
			s.t.Fatal(err)
		}
		s.want[n] = d
	}
}

func (s *split) build(nodes ...string) error {
	s.t.Helper()
	p, o := s.job()
	out := s.t.TempDir()
	made, err := p.Build(context.Background(), o, nodes, out)
	if err == nil {
		s.keep(out, made)
	}
	return err
}

func (s *split) inspect() error {
	s.t.Helper()
	p, o := s.job()
	out := s.t.TempDir()
	d, err := p.Inspect(context.Background(), o, out)
	if err == nil {
		s.keep(out, map[string]string{NodeInspect: d})
	}
	return err
}

func (s *split) publish(disks bool) (*Ref, error) {
	s.t.Helper()
	p, _ := s.publisher()
	o, err := p.UseParts(s.parts())
	if err != nil {
		return nil, err
	}
	o.Disks = disks
	return p.Ship(context.Background(), o)
}

// A release made by a job per node is the one a ship makes: every artifact the parts' own, signed
// and attested by the last job alone, which builds and reads nothing of them; no other job writes.
func TestShipSplitOverJobs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.goBinary = true
	e.vex = &fakeJudge{}
	s := newSplit(e)
	before := e.writes.Load()
	p, v := e.publisher()
	g, err := p.Graph(v, 1, "stable")
	if err != nil {
		t.Fatal(err)
	}
	nodes := SplitNodes(p.Project, g)
	for _, n := range nodes {
		if err := s.build(n); err != nil {
			t.Fatalf("%s: %v\n%s", n, err, e.log)
		}
	}
	if err := s.inspect(); err != nil {
		t.Fatalf("inspect: %v\n%s", err, e.log)
	}
	if n := e.writes.Load() - before; n != 0 || e.signer.signs+e.signer.attest != 0 {
		t.Fatalf("the building jobs wrote %d times to the registry, signed %d, attested %d", n, e.signer.signs, e.signer.attest)
	}
	built, made, sboms, judged := len(e.builder.built), len(e.disks.made), e.signer.sboms, len(e.vex.(*fakeJudge).judged)
	r, err := s.publish(true)
	if err != nil {
		t.Fatalf("publish: %v\n%s", err, e.log)
	}
	if len(e.builder.built) != built || len(e.disks.made) != made {
		t.Error("the publishing job built something")
	}
	for n, digest := range r.Manifest.Artifacts.Images {
		if part := s.parts().Node(graph.KindImage + "/" + n); part != nil && part.Digest != digest || !e.signedRef("notes-"+n, digest) {
			t.Errorf("image %s: %s, signed %v", n, digest, e.signedRef("notes-"+n, digest))
		}
	}
	if part := s.parts().Node(graph.KindOSBundle); part.Digest != r.Manifest.Artifacts.OS || !maps.Equal(part.Images, r.Manifest.Artifacts.Images) {
		t.Errorf("the bundle: %s of %v, published %s", part.Digest, part.Images, r.Manifest.Artifacts.OS)
	}
	for f, d := range r.Manifest.Artifacts.Disks {
		if s.parts().Node(NodeDisk(f)).Digest != d {
			t.Errorf("disk %s: %s", f, d)
		}
	}
	// The installer's alone are read by the job that publishes: one SBOM a platform, each listing the
	// one program judged.
	if got := e.signer.sboms - sboms; got != len(testInstallers(e.installer)) {
		t.Errorf("the publishing job made %d SBOMs, want the installers' %d", got, len(testInstallers(e.installer)))
	}
	if got := len(e.vex.(*fakeJudge).judged) - judged; judged == 0 || got > len(testInstallers(e.installer)) {
		t.Errorf("the publishing job judged %d programs, the inspection %d", got, judged)
	}
	for n, digest := range r.Manifest.Artifacts.Images {
		if len(e.signer.vexes[e.host+"/acme/notes/notes-"+n+"@"+digest]) != 1 {
			t.Errorf("image %s: no VEX attested", n)
		}
	}
	// Run again: everything is in the registry, no job makes a part, and the release stands.
	again := newSplit(e)
	for _, n := range nodes {
		if err := again.build(n); err != nil {
			t.Fatalf("again, %s: %v", n, err)
		}
	}
	if err := again.inspect(); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(again.want)); !slices.Equal(got, []string{NodeInspect, NodeRelease}) {
		t.Errorf("made again: %v", got)
	}
	if r2, err := again.publish(true); err != nil || r2.Digest != r.Digest {
		t.Errorf("again: %v", err)
	}
}

// A job is refused what it needs and was not given, naming the job that makes it, and nothing is
// written.
func TestSplitJobsNameWhatIsMissing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	s := newSplit(e)
	before := e.writes.Load()
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", what, err, want)
		}
	}
	refused("the bundle without its image", s.build(graph.KindOSBundle), "stowage build image/")
	refused("an unknown node", s.build("image/none"), "image/none is no part of this release")
	_, err := s.publish(true)
	refused("no release part", err, "stowage build release")
	if err := s.build(NodeRelease); err != nil {
		t.Fatal(err)
	}
	p, v := e.publisher()
	g, err := p.Graph(v, 1, "stable")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range SplitNodes(p.Project, g)[1:] {
		if strings.HasPrefix(n, "image/") {
			if err := s.build(n); err != nil {
				t.Fatal(err)
			}
		}
	}
	refused("a disk without its bundle", s.build("disk/qcow2"), "stowage build os-bundle")
	if err := s.build(graph.KindOSBundle); err != nil {
		t.Fatal(err)
	}
	_, err = s.publish(false)
	refused("no inspection", err, "stowage inspect")
	if err := s.inspect(); err != nil {
		t.Fatal(err)
	}
	web := s.want["image/web"]
	s.want["image/web"] = ""
	if err := os.Rename(filepath.Join(s.dir, "image-web"), filepath.Join(t.TempDir(), "gone")); err != nil || web == "" {
		t.Fatal(err)
	}
	_, err = s.publish(false)
	refused("no image part", err, "run its job again (stowage build image/web)")
	if err := s.build("image/web"); err != nil {
		t.Fatal(err)
	}
	// Another commit's part is never taken for this one's.
	e.changeWeb()
	_, err = s.publish(false)
	refused("another tree", err, "every job works from the same commit")
	if n := e.writes.Load() - before; n != 0 {
		t.Errorf("the refused jobs wrote %d times to the registry", n)
	}
}

// What the inspection did not read, the job that signs does not read in its place: an image built
// again since has no SBOM, and programs it judged none of have no VEX.
func TestThePublishingJobReadsNoBuiltContent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.goBinary = true
	s := newSplit(e)
	p, v := e.publisher()
	g, err := p.Graph(v, 1, "stable")
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range SplitNodes(p.Project, g) {
		if err := s.build(n); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.inspect(); err != nil { // with no judge: no program is judged
		t.Fatal(err)
	}
	judge := &fakeJudge{}
	e.vex = judge
	if _, err := s.publish(false); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if n := len(judge.judged); n > len(testInstallers(e.installer)) || !strings.Contains(e.log.String(), "the part inspect judged none of it") {
		t.Errorf("the publishing job judged %d programs:\n%s", n, e.log)
	}
	if _, _, err := (noBuild{}).Build(context.Background(), nil, BuildRequest{}); err == nil {
		t.Error("a build in the publishing job")
	}
	pub, _ := e.publisher()
	if _, err := pub.UseParts(s.parts()); err != nil || pub.Builder != (noBuild{}) || pub.Disks != (noDisks{}) {
		t.Errorf("the publishing job can build: %T %T %v", pub.Builder, pub.Disks, err)
	}

	e.changeWeb()
	s = newSplit(e)
	s.channel = "beta" // stable's release holds the web it was published with
	for _, n := range []string{NodeRelease, "image/web", graph.KindOSBundle} {
		if err := s.build(n); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
	if err := s.inspect(); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"image/web", graph.KindOSBundle} {
		s.want[n] = ""
		if err := os.RemoveAll(filepath.Join(s.dir, strings.ReplaceAll(n, "/", "-"))); err != nil {
			t.Fatal(err)
		}
		if err := s.build(n); err != nil {
			t.Fatal(err)
		}
	}
	ps := s.parts()
	pub, _ = e.publisher()
	o, err := pub.UseParts(ps)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.Ship(context.Background(), o); err == nil || !strings.Contains(err.Error(), "the part inspect holds none") {
		t.Errorf("an image built again since the inspection: %v", err)
	}
}

// nodes are the parts of the tree's release on the split's channel.
func (s *split) nodes() []string {
	s.t.Helper()
	p, v := s.publisher()
	g, err := p.Graph(v, 1, s.channel)
	if err != nil {
		s.t.Fatal(err)
	}
	return SplitNodes(p.Project, g)
}

// One job may build nodes that need one another: each reads those made before it in the run.
func TestOneJobBuildsNodesThatNeedOneAnother(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := newSplit(e)
	before := e.writes.Load()
	if err := s.build(s.nodes()...); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if n := e.writes.Load() - before; n != 0 || len(s.want) != len(s.nodes()) {
		t.Errorf("%d writes, made %v", n, s.want)
	}
}

// Each part missing or of another tree is refused with nothing pushed nor signed: the bundle's and a
// disk's as an image's, and the release's own values.
func TestEveryPartIsCheckedBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	s := newSplit(e)
	if err := s.build(s.nodes()...); err != nil {
		t.Fatal(err)
	}
	if err := s.inspect(); err != nil {
		t.Fatal(err)
	}
	before := e.writes.Load()
	for _, n := range s.nodes()[1:] {
		dir, away := filepath.Join(s.dir, PartDir(n)), filepath.Join(t.TempDir(), "p")
		sum := s.want[n]
		s.want[n] = ""
		if err := os.Rename(dir, away); err != nil {
			t.Fatal(err)
		}
		if _, err := s.publish(true); err == nil || !strings.Contains(err.Error(), "stowage build "+n) {
			t.Errorf("without %s: %v", n, err)
		}
		s.want[n] = sum
		if err := os.Rename(away, dir); err != nil {
			t.Fatal(err)
		}
	}
	// A change that no image, bundle nor disk reads still makes the release another.
	compose := readFile(t, e.root+"/deploy/compose.yaml")
	testutil.Write(t, e.root, "deploy/compose.yaml", compose+"\n# later\n")
	if _, err := s.publish(true); err == nil || !strings.Contains(err.Error(), "release: its part was made of the inputs") {
		t.Errorf("another tree's release: %v", err)
	}
	testutil.Write(t, e.root, "deploy/compose.yaml", compose)
	if n := e.writes.Load() - before; n != 0 || e.signer.signs+e.signer.attest != 0 {
		t.Errorf("%d writes, %d signatures, %d attestations", n, e.signer.signs, e.signer.attest)
	}
	// An account that may not write is refused as early, each repository named.
	e.refusePush = []string{"-web/", "-release/"}
	_, err := s.publish(true)
	if err == nil || !strings.Contains(err.Error(), "may not write "+e.host+"/acme/notes/notes-release, "+e.host+"/acme/notes/notes-web:") || e.signer.signs != 0 {
		t.Errorf("a refused push: %v, %d signed", err, e.signer.signs)
	}
}

// Each disk format is a job's own: it needs the bundle, and no other format.
func TestADiskJobNeedsNoOtherFormat(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"shapes", "kairos", "disk_formats"}, []string{"qcow2", "raw"})
	s := newSplit(e)
	for _, n := range s.nodes() {
		if err := s.build(n); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
	if s.want["disk/raw"] == "" || s.want["disk/qcow2"] == "" {
		t.Fatalf("made %v", s.want)
	}
	if _, err := s.publish(true); err != nil {
		t.Fatal(err)
	}
}

// A release published from parts is promoted with what was read of it: its VEX is made from it.
func TestPromoteFromPartsKeepsTheVEX(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.sign()
	e.signer.goBinary = true
	e.vex = &fakeJudge{}
	s := newSplit(e)
	s.channel = "beta"
	if err := s.build(s.nodes()...); err != nil {
		t.Fatal(err)
	}
	if err := s.inspect(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.publish(true); err != nil {
		t.Fatal(err)
	}
	s = newSplit(e)
	s.channel = "beta"
	if err := s.build(NodeRelease); err != nil {
		t.Fatal(err)
	}
	pub, _ := e.publisher()
	if _, err := pub.UseParts(s.parts()); err == nil || !strings.Contains(err.Error(), "stowage inspect") {
		t.Errorf("no inspection: %v", err)
	}
	if err := s.inspect(); err != nil {
		t.Fatal(err)
	}
	pub, _ = e.publisher()
	o, err := pub.UseParts(s.parts())
	if err != nil {
		t.Fatal(err)
	}
	e.log.Reset()
	if _, err := pub.Promote(context.Background(), o.Version, o.Channel, "stable", o.Revision); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.log.String(), "judged none of it") {
		t.Errorf("a promoted artifact has no VEX:\n%s", e.log)
	}
}

// A job builds a tag's replacement whatever the disks published under it: only the run that
// publishes says whether it makes them again.
func TestSplitJobsRebuildATagWithDisks(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	p, v := e.publisher()
	if _, err := p.Ship(context.Background(), ShipOptions{Version: v, Channel: "beta", Revision: 1, Disks: true}); err != nil {
		t.Fatal(err)
	}
	e.changeWeb()
	s := newSplit(e)
	s.channel = "beta"
	if err := s.build(NodeRelease, "image/web", graph.KindOSBundle); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if _, err := s.publish(false); err == nil || !strings.Contains(err.Error(), "ship it with --disks") {
		t.Errorf("published without its disks: %v", err)
	}
}

// A job whose installer would not be the release's stops before it builds.
func TestSplitJobsNeedThePullAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"registry", "pull"}, map[string]any{"provider": "token", "user": "r", "token_env": "NOTES_PULL"})
	s := newSplit(e)
	if err := s.build("image/web"); err == nil || !strings.Contains(err.Error(), "NOTES_PULL is not set") || len(e.builder.built) != 0 {
		t.Errorf("%v, %d built", err, len(e.builder.built))
	}
	if err := s.inspect(); err == nil {
		t.Error("inspected")
	}
}

// Docker Hub's repositories have two names: a part's is compared as a repository, not as text.
func TestAPartOfADockerHubRepository(t *testing.T) {
	t.Parallel()
	p := &Publisher{Registry: registry.New(authn.NewMultiKeychain()), Parts: &Parts{byNode: map[string]*Part{
		"image/web": {Node: "image/web", Inputs: "k", Repository: "index.docker.io/acme/web"}}}}
	if part, err := p.given("image/web", "docker.io/acme/web", "k"); err != nil || part == nil {
		t.Error(err)
	}
	if _, err := p.given("image/web", "docker.io/acme/api", "k"); err == nil {
		t.Error("another repository's part")
	}
}

// Every way a part can differ from what its job made is refused before it is used.
func TestOpenPartsRefuses(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	s := newSplit(e)
	p, v := e.publisher()
	g, err := p.Graph(v, 1, "stable")
	if err != nil {
		t.Fatal(err)
	}
	node := SplitNodes(p.Project, g)[1]
	if err := s.build(node); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.dir, strings.ReplaceAll(node, "/", "-"))
	blobs, err := filepath.Glob(filepath.Join(dir, "blobs/sha256/*"))
	if err != nil || len(blobs) == 0 {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, partFile))
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		change  func(dir string) error
		want    map[string]string
		stowage string
		refusal string
	}{
		"a blob changed": {change: func(d string) error {
			return os.WriteFile(filepath.Join(d, "blobs/sha256", filepath.Base(blobs[0])), []byte("x"), 0o600)
		}, refusal: "its content is sha256:"},
		"a blob missing": {change: func(d string) error { return os.Remove(filepath.Join(d, "blobs/sha256", filepath.Base(blobs[0]))) }, refusal: "are missing"},
		"a file more":    {change: func(d string) error { return os.WriteFile(filepath.Join(d, "extra"), nil, 0o600) }, refusal: "is not one of its files"},
		"a link": {change: func(d string) error {
			return os.Symlink("/etc/passwd", filepath.Join(d, "blobs/sha256", strings.Repeat("a", 64)))
		}, refusal: "is not one of its files"},
		"a blob a link to its content": {change: func(d string) error {
			at := filepath.Join(d, "blobs/sha256", filepath.Base(blobs[0]))
			return errors.Join(os.Remove(at), os.Symlink(blobs[0], at))
		}, refusal: "is not one of its files"},
		"its list changed":   {change: func(d string) error { return os.WriteFile(filepath.Join(d, partFile), append(raw, '\n'), 0o600) }, refusal: "and its job made"},
		"not named":          {want: map[string]string{}, refusal: "is not expected"},
		"named as none":      {want: map[string]string{node: ""}, refusal: "is not expected"},
		"another's missing":  {want: map[string]string{node: s.want[node], "disk/raw": "sha256:x"}, refusal: "no part disk/raw"},
		"another Stowage":    {stowage: "9.9.9", refusal: "every job of a release runs the same"},
		"a file beside them": {change: func(d string) error { return os.WriteFile(filepath.Join(filepath.Dir(d), "x"), nil, 0o600) }, refusal: "is no part of a release"},
	} {
		at := t.TempDir()
		if err := os.CopyFS(filepath.Join(at, "part"), os.DirFS(dir)); err != nil {
			t.Fatal(err)
		}
		want, stowage := s.want, "0.1.0"
		if c.want != nil {
			want = c.want
		}
		if c.stowage != "" {
			stowage = c.stowage
		}
		if _, err := OpenParts(at, s.want, "0.1.0"); err != nil {
			t.Fatalf("%s: before its change: %v", name, err)
		} else if c.change != nil {
			if err := c.change(filepath.Join(at, "part")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := OpenParts(at, want, stowage); err == nil || !strings.Contains(err.Error(), c.refusal) {
			t.Errorf("%s: %v, want %q", name, err, c.refusal)
		}
	}
}

// A yank while the next release is built moves the pointer whose images that one counted on: it
// stops before it writes, saying to run every job again, and that run publishes it.
func TestAYankWhileTheNextReleaseIsBuilt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	e.changeWeb()
	e.bump("1.1.0")
	e.mustShip("stable", 1)
	e.bump("1.1.1")
	s := newSplit(e)
	if err := s.build(s.nodes()...); err != nil {
		t.Fatal(err)
	}
	if s.want["image/web"] != "" {
		t.Fatal("web is 1.1.0's: it needs no part")
	}
	p, _ := e.publisher()
	if err := p.Yank(context.Background(), "stable", "1.1.0", 1, "broken"); err != nil {
		t.Fatal(err)
	}
	before := e.writes.Load()
	if _, err := s.publish(true); err == nil || !strings.Contains(err.Error(), "every job") || !strings.Contains(err.Error(), "or yanked") {
		t.Fatalf("published on a yanked release's images: %v", err)
	}
	if n := e.writes.Load() - before; n != 0 {
		t.Errorf("the refused job wrote %d times", n)
	}
	s = newSplit(e)
	if err := s.build(s.nodes()...); err != nil {
		t.Fatal(err)
	}
	if r, err := s.publish(true); err != nil || r.Manifest.ProjectVersion != "1.1.1" {
		t.Fatalf("every job again: %v", err)
	}
}
