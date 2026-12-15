// Command self-audit is the vulnerability gate of Stowage's own release: it builds every image
// Stowage supplies to a release (the front, the backup runner, the volume helper, the scanner)
// from the recipes this tree embeds, makes the SBOM of each and of Stowage's binaries (stowage,
// stowage-install, which the OS bundle carries), scans them with the pinned scanner and refuses,
// exit 1, on a fixable finding at or above high that no allowance in force accepts, each Go
// program judged by govulncheck as a ship judges a release's (a finding in a program that does not
// link its vulnerable code is not counted). It runs where
// Docker does: `make self-audit`, and the release workflow before anything is published. On every
// run it also judges each stopgap: a module a recipe forces over its upstream's release
// (overrides.go) and an Alpine package a Dockerfile raises over its base (raises.go), the recipes'
// and the examples'. One the upstream's release or the base already carries is stale and fails
// the run; a live one is printed with a reminder.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/sbom"
)

func main() {
	bin := flag.String("bin", "bin", "the directory holding stowage and stowage-install")
	allow := flag.String("allow", "audit-allow.yaml", "the allowlist file (sbom.ParseAllowances)")
	db := flag.String("db", "", "a grype database archive to scan with (default: grype's servers)")
	cache := flag.String("cache", "", "the scanner's database directory (default: the user cache's stowage/grype)")
	examples := flag.String("examples", "examples", "the directory whose Dockerfiles' package raises are judged with the recipes'")
	flag.Parse()
	if err := run(context.Background(), *bin, *allow, *db, *cache, *examples); err != nil {
		fmt.Fprintln(os.Stderr, "self-audit:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, bin, allowFile, db, cache, examples string) (err error) {
	// The recipes meet the build cache as a ship's do: refused before anything when unknown.
	rc, err := publish.ParseRecipeCache(os.Getenv(publish.RecipeCacheEnv))
	if err != nil {
		return fmt.Errorf("%s: %w", publish.RecipeCacheEnv, err)
	}
	// Deferred: a run that fails, a recipe that no longer builds included, judges them too, and a
	// stopgap may be what to change.
	defer func() { err = errors.Join(err, stopgaps(ctx, os.Stderr, recipes, examples, proxyMod, dockerProbe)) }()
	now := time.Now().UTC()
	doc, err := os.ReadFile(allowFile)
	if err != nil {
		return err
	}
	allow, err := sbom.ParseAllowances(doc, now)
	if err != nil {
		return fmt.Errorf("%s: %w", allowFile, err)
	}
	if cache == "" {
		dir, err := os.UserCacheDir()
		if err != nil {
			return err
		}
		cache = filepath.Join(dir, "stowage", "grype")
	}
	// The images' archives are kept on disk beside the database, never in a RAM-backed TMPDIR.
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	work, err := os.MkdirTemp(filepath.Dir(cache), "self-audit-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)

	// Each subject: its name as a release names it, and what syft reads.
	type subject struct{ name, file, source, tag string }
	var subjects []subject
	for _, r := range recipes {
		tag := "stowage-self-audit/" + r.key + ":latest"
		fmt.Fprintf(os.Stderr, "building %s\n", r.key)
		file, args, err := buildArgs(rc, r.file, tag, time.Now()) // each build reads the clock, as a ship's does
		if err != nil {
			return fmt.Errorf("build %s: %w", r.key, err)
		}
		if err := docker(ctx, bytes.NewReader(file), nil, args...); err != nil {
			return fmt.Errorf("build %s: %w", r.key, err)
		}
		archive := r.key + ".tar"
		if err := docker(ctx, nil, nil, "image", "save", "-o", filepath.Join(work, archive), tag); err != nil {
			return fmt.Errorf("save %s: %w", r.key, err)
		}
		subjects = append(subjects, subject{r.key, archive, "docker-archive:/in/" + archive, tag})
	}
	for _, b := range []string{"stowage", "stowage-install"} {
		data, err := os.ReadFile(filepath.Join(bin, b))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(work, b), data, 0o644); err != nil {
			return err
		}
		subjects = append(subjects, subject{b, b, "file:/in/" + b, ""})
	}
	if err := os.Chmod(work, 0o755); err != nil {
		return err
	}

	docs := map[string][]byte{}
	// Each subject's Go programs are judged as a ship judges a release's (publish.Govulncheck,
	// its extracts kept beside the scanner's database), and the gate applies the VEX made.
	j := &judging{judge: publish.Govulncheck{Cache: filepath.Join(filepath.Dir(cache), "govulncheck"), DB: os.Getenv("STOWAGE_GOVULN_DB")},
		docker: func(ctx context.Context, stdout *bytes.Buffer, args ...string) error {
			return docker(ctx, nil, stdout, args...)
		},
		logf: func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) }}
	vexes := map[string][]byte{}
	var targets []sbom.Target
	for _, s := range subjects {
		fmt.Fprintf(os.Stderr, "making the SBOM of %s\n", s.name)
		var out bytes.Buffer
		if err := docker(ctx, nil, &out, "run", "--rm", "-e", "SYFT_CHECK_FOR_APP_UPDATE=false",
			"--mount", "type=bind,src="+work+",dst=/in,readonly", sbom.Syft, s.source,
			"--select-catalogers", "-linux-kernel-cataloger", "-o", "spdx-json"); err != nil {
			return fmt.Errorf("syft %s: %w", s.name, err)
		}
		// A target is named by the document's own digest: nothing here is in a registry.
		sum := sha256.Sum256(out.Bytes())
		d, err := name.NewDigest(fmt.Sprintf("stowage.local/self-audit/%s@sha256:%x", s.name, sum))
		if err != nil {
			return err
		}
		docs[d.String()] = out.Bytes()
		targets = append(targets, sbom.Target{Name: s.name, Digest: d})
		vexes[d.String()] = j.vex(ctx, s.name, d, out.Bytes(), s.tag, filepath.Join(work, s.file))
	}
	read := func(_ context.Context, d name.Digest) ([]byte, error) { return docs[d.String()], nil }
	readVEX := func(_ context.Context, d name.Digest) ([]byte, error) { return vexes[d.String()], nil }
	s := sbom.Scanner{Docker: sbom.DockerCLI, Cache: cache, User: fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), DB: db}
	rep, err := sbom.Audit(ctx, read, readVEX, s, targets, func(f string, a ...any) { fmt.Fprintf(os.Stderr, f+"\n", a...) })
	if err != nil {
		return err
	}
	// The binaries are Stowage's too.
	for i := range rep.Subjects {
		rep.Subjects[i].Owner = "stowage"
	}
	rep.Project, rep.Version = "stowage", "self-audit"
	if err := rep.Print(os.Stdout); err != nil {
		return err
	}
	p := sbom.Policy{FailOn: sbom.High, On: true, FixableOnly: true, Allow: allow}
	g := rep.Judge(p, now)
	for _, n := range g.Accepted() {
		fmt.Fprintln(os.Stderr, "accepted:", n)
	}
	for _, n := range g.Notes() {
		fmt.Fprintln(os.Stderr, "note:", n)
	}
	if err := g.Err(p); err != nil {
		return err
	}
	fmt.Printf("passes: no fixable finding at or above high (%d accepted by %s)\n", g.Allowed, allowFile)
	return nil
}

// buildArgs is the recipe as it is built, read from standard input, and the docker arguments that
// build it as tag, its final stage meeting the cache as rc says (publish.RecipeCache.Apply).
func buildArgs(rc publish.RecipeCache, recipe []byte, tag string, now time.Time) ([]byte, []string, error) {
	file, cache, err := rc.Apply(recipe, now)
	if err != nil {
		return nil, nil, err
	}
	return file, append(append([]string{"buildx", "build", "--platform", sbom.Platform, "--load", "-t", tag}, cache...), "-"), nil
}

// docker runs the Docker CLI, stdin and stdout as given, its stderr passed through.
func docker(ctx context.Context, stdin *bytes.Reader, stdout *bytes.Buffer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	if stdout != nil {
		cmd.Stdout = stdout
	} else {
		cmd.Stdout = os.Stderr
	}
	cmd.Stderr = os.Stderr
	return cmd.Run()
}
