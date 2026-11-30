package publish

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// A ship checks each artifact's signature and reads its attested SBOM at most twice — before it
// signs or attests, and back after — however many steps (the release's verification, the audit
// gate) judge it after.
func TestAShipChecksEachSignatureAndSBOMOnce(t *testing.T) {
	t.Parallel()
	e := gateEnv(t, "{ fail_on: high }", nil)
	e.mustShip("stable", 1)
	for what, counts := range map[string]map[string]int{"signature checks": e.signer.verifies, "attestation reads": e.signer.reads} {
		if len(counts) == 0 {
			t.Fatalf("no %s counted", what)
		}
		for d, n := range counts {
			if n > 2 {
				t.Errorf("%s of %s: %d", what, d, n)
			}
		}
	}
}

// The release manifest and the bundled installer record the changelog section the graph hashed:
// the provider is asked once per ship, so one that answers otherwise the next time cannot record
// a text the release's inputs did not cover.
func TestAShipAsksTheChangelogOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	testutil.SetYAML(t, e.root, "stowage.yaml", []string{"changelog"}, map[string]any{"provider": "command", "cmd": []string{"./cl.sh"}})
	script := `#!/bin/sh
grep -q changelog.section || exit 2
n=$(($(cat asked 2>/dev/null || echo 0) + 1))
echo $n > asked
printf '{"text":"answer %s"}' $n
`
	if err := testutil.WriteExecutable(filepath.Join(e.root, "cl.sh"), []byte(script)); err != nil {
		t.Fatal(err)
	}
	r := e.mustShip("stable", 1)
	eq(t, "recorded", r.Manifest.Changelog.Project, "answer 1")
	eq(t, "asked", strings.TrimSpace(readFile(t, filepath.Join(e.root, "asked"))), "1")
}

// A pinned image that is in no repository of the project is looked for once, however many
// sources record it, then copied from upstream.
func TestAPinnedImageIsLookedForOnce(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	p, v := e.publisher()
	g, err := p.Graph(v, 2, "stable")
	if err != nil {
		t.Fatal(err)
	}
	n, ok := g.Node(graph.KindImage + "/postgres")
	if !ok || n.Pinned == "" {
		t.Fatalf("no pinned postgres node: %+v", g.Nodes)
	}
	repo := p.imageRepo("postgres") + "-gone"
	tag, err := p.Registry.Tag(repo, "1")
	if err != nil {
		t.Fatal(err)
	}
	before := e.heads.Load()
	pl, err := p.planPinned(context.Background(), &imagePlan{node: n, image: "postgres", tag: tag}, repo, true, []*Ref{first, first, first})
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "action", pl.action, actCopy)
	eq(t, "HEADs (the tag, the digest)", e.heads.Load()-before, int32(2))
}

// Releases reads the release manifests concurrently, a bounded number at once.
func TestReleasesReadsConcurrently(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.mustShip("stable", 1)
	e.mustShip("stable", 2)
	e.mustShip("stable", 3)
	e.pairReleaseReads = true
	p, _ := e.publisher()
	rs, err := p.Releases(context.Background(), "stable")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "releases", len(rs), 3)
	if m := e.maxReleaseReads.Load(); m < 2 || m > releaseReaders {
		t.Fatalf("release manifests read at once: %d, want 2 to %d", m, releaseReaders)
	}
}

// A listing whose reads fail reports the first failing tag in the listing's order, whichever read
// ended first.
func TestReleasesReportsTheFirstFailingTag(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	first := e.mustShip("stable", 1)
	e.mustShip("stable", 2)
	e.mustShip("stable", 3)
	e.failBlobs = true
	p, _ := e.publisher()
	for range 5 {
		_, err := p.Releases(context.Background(), "")
		if err == nil || !strings.Contains(err.Error(), ":"+first.Manifest.Tag+":") && !strings.Contains(err.Error(), ":"+first.Manifest.Tag+" ") {
			t.Fatalf("not the first tag's (%s) error: %v", first.Manifest.Tag, err)
		}
	}
}
