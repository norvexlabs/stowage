package publish

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/spec"
)

// DockerBuilder builds with the local Docker engine (`docker buildx build --load`, so any builder
// driver hands its result to the engine) for graph.Platform, exports the result with `docker save`
// and rewrites it with OCI media types, which every OCI registry accepts. The export lands in
// WorkDir, on disk: an image can be gigabytes.
type DockerBuilder struct {
	Docker  string // the docker CLI; "docker" when empty
	WorkDir string
	Stdout  io.Writer
	Stderr  io.Writer
	// RecipeCache is how a recipe's final stage (RecipeStage) meets the build cache: RecipeFresh
	// ("") never takes it from there, RecipeDay takes it for the rest of the UTC day.
	RecipeCache RecipeCache
	// Now is the clock RecipeDay reads; time.Now when nil.
	Now func() time.Time
}

// RecipeCache is how a recipe's final stage meets the build cache (DockerBuilder.RecipeCache).
type RecipeCache string

const (
	// RecipeFresh builds the stage from the distribution's archive every time.
	RecipeFresh RecipeCache = ""
	// RecipeDay keys the stage on the UTC day (RecipeDayArg): builds of one day share it, and the
	// first build of the next day installs from the archive again.
	RecipeDay RecipeCache = "day"
)

// RecipeCacheEnv is the environment variable that sets the RecipeCache of every build of a recipe
// Stowage supplies (ship's, and make self-audit's): fresh (the default: never from the cache) or day
// (from it for the rest of the UTC day). For a hook ship, from the commit's environment.
const RecipeCacheEnv = "STOWAGE_RECIPE_CACHE"

// RecipeDayArg is the build argument RecipeDay declares at the top of the recipe's final stage,
// set to the UTC day (YYYY-MM-DD): a value BuildKit keys each later step of the stage on.
const RecipeDayArg = "STOWAGE_RECIPE_DAY"

// ParseRecipeCache reads a RecipeCache: empty or "fresh", or "day".
func ParseRecipeCache(v string) (RecipeCache, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "fresh":
		return RecipeFresh, nil
	case "day":
		return RecipeDay, nil
	}
	return "", fmt.Errorf("%q is no recipe cache: fresh (the default) or day", v)
}

// Apply is recipe as a build of it on now's UTC day writes it, and the buildx arguments that give
// its final stage (RecipeStage) the cache rc says: RecipeFresh keeps the recipe and never serves
// the stage from the cache (each build takes the packages the distribution's archive holds then);
// RecipeDay declares RecipeDayArg in the stage (withDayArg) and sets it to the day. Every build of
// a recipe Stowage supplies goes through it, so one setting rules them all.
func (rc RecipeCache) Apply(recipe []byte, now time.Time) ([]byte, []string, error) {
	rc, err := ParseRecipeCache(string(rc))
	if err != nil {
		return nil, nil, err
	}
	switch rc {
	case RecipeFresh:
		return recipe, []string{"--no-cache-filter", RecipeStage}, nil
	case RecipeDay:
		out, err := withDayArg(recipe)
		if err != nil {
			return nil, nil, err
		}
		return out, []string{"--build-arg", RecipeDayArg + "=" + now.UTC().Format(time.DateOnly)}, nil
	}
	return nil, nil, fmt.Errorf("recipe cache %q has no build", rc) // ParseRecipeCache returns none
}

// withDayArg is recipe with `ARG RecipeDayArg` declared right after its last FROM line, which must
// name its final stage on that line (`FROM … AS RecipeStage`), as every recipe's does.
func withDayArg(recipe []byte) ([]byte, error) {
	lines := strings.SplitAfter(string(recipe), "\n")
	at, continued := -1, false
	for i, l := range lines {
		// A line continuing an instruction (the one before ends in a backslash) starts none.
		if f := strings.Fields(l); !continued && len(f) > 0 && strings.EqualFold(f[0], "FROM") {
			at = i
		}
		continued = strings.HasSuffix(strings.TrimRight(l, " \t\r\n"), "\\")
	}
	if f := []string(nil); at >= 0 {
		f = strings.Fields(lines[at])
		if len(f) < 4 || !strings.EqualFold(f[len(f)-2], "AS") || f[len(f)-1] != RecipeStage {
			at = -1
		}
	}
	if at < 0 {
		return nil, fmt.Errorf("the recipe's last FROM line does not name its stage %s (FROM … AS %s)", RecipeStage, RecipeStage)
	}
	nl := "\n"
	if strings.HasSuffix(lines[at], "\r\n") {
		nl = "\r\n"
	} else if !strings.HasSuffix(lines[at], "\n") {
		lines[at] += nl
	}
	out := slices.Insert(lines, at+1, "ARG "+RecipeDayArg+nl)
	return []byte(strings.Join(out, "")), nil
}

func (b *DockerBuilder) run(ctx context.Context, args ...string) error {
	docker := b.Docker
	if docker == "" {
		docker = "docker"
	}
	cmd := exec.CommandContext(ctx, docker, args...)
	cmd.Stdout, cmd.Stderr = b.Stdout, b.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", strings.Join(args[:2], " "), err)
	}
	return nil
}

// Build implements Builder. A request with a Recipe builds it with its Context, or an empty one;
// any other builds the spec's image.
func (b *DockerBuilder) Build(ctx context.Context, p *project.Project, r BuildRequest) (v1.Image, func(), error) {
	// The recipe cache, refused before anything when unknown.
	rc, err := ParseRecipeCache(string(b.RecipeCache))
	if err != nil {
		return nil, nil, fmt.Errorf("image %s: %w", r.Image, err)
	}
	var img spec.Image
	var df, ctxDir string
	if r.Recipe == nil {
		var ok bool
		if img, ok = p.Spec.Images[r.Image]; !ok || !img.Built() {
			return nil, nil, fmt.Errorf("image %s is not built by stowage", r.Image)
		}
		var err error
		if _, ctxDir, err = spec.ContextDir(p.Root, img.Context); err != nil {
			return nil, nil, fmt.Errorf("image %s context: %w", r.Image, err)
		}
		if df, err = spec.ProjectPath(p.Root, img.Dockerfile); err != nil {
			return nil, nil, err
		}
	}
	if err := os.MkdirAll(b.WorkDir, 0o700); err != nil {
		return nil, nil, err
	}
	if r.Large {
		if err := kairos.OnDisk(b.WorkDir); err != nil {
			return nil, nil, err
		}
	}
	dir, err := os.MkdirTemp(b.WorkDir, "build-")
	if err != nil {
		return nil, nil, err
	}
	id := strings.TrimPrefix(r.Inputs, "sha256:")
	if len(id) > 16 {
		id = id[:16]
	}
	// The build directory's random suffix too: two builds of the same inputs at once (two ships on
	// one host) must not share the tag one of them removes.
	tmpTag := fmt.Sprintf("stowage-build/%s-%s:%s-%s", p.Spec.Name, r.Image, id, strings.TrimPrefix(filepath.Base(dir), "build-"))
	cleanup := func() {
		_ = os.RemoveAll(dir)
		_ = b.run(context.WithoutCancel(ctx), "image", "rm", "--no-prune", tmpTag)
	}
	var recipeArgs []string // the recipe's cache (RecipeCache.Apply)
	if r.Recipe != nil {
		df, ctxDir = filepath.Join(dir, "Dockerfile"), r.Context
		now := time.Now
		if b.Now != nil {
			now = b.Now
		}
		recipe, cacheArgs, err := rc.Apply(r.Recipe, now())
		if err != nil {
			_ = os.RemoveAll(dir)
			return nil, nil, fmt.Errorf("image %s: %w", r.Image, err)
		}
		recipeArgs = cacheArgs
		if err := os.WriteFile(df, recipe, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return nil, nil, err
		}
		if ctxDir == "" {
			ctxDir = filepath.Join(dir, "context")
			if err := os.Mkdir(ctxDir, 0o700); err != nil {
				_ = os.RemoveAll(dir)
				return nil, nil, err
			}
		}
	}
	args := []string{"buildx", "build", "--load", "--platform", graph.Platform, "--file", df, "--tag", tmpTag}
	if img.Target != "" {
		args = append(args, "--target", img.Target)
	}
	args = append(args, recipeArgs...)
	keys := make([]string, 0, len(img.Args))
	for k := range img.Args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--build-arg", k+"="+img.Args[k])
	}
	if r.Version != "" {
		args = append(args, "--build-arg", graph.VersionArg+"="+r.Version)
	}
	for _, h := range slices.Sorted(maps.Keys(img.AddHosts)) {
		for _, a := range img.AddHosts[h] {
			args = append(args, "--add-host", h+"="+a)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(img.Contexts)) {
		_, named, err := spec.ContextDir(p.Root, img.Contexts[name])
		if err != nil {
			return nil, cleanup, fmt.Errorf("image %s context %s: %w", r.Image, name, err)
		}
		args = append(args, "--build-context", name+"="+named)
	}
	if img.Network == "host" {
		args = append(args, "--allow", "network.host") // BuildKit's entitlement for it
	}
	if img.Network != "" && img.Network != "default" {
		args = append(args, "--network", img.Network)
	}
	args = append(args, ctxDir)
	if err := b.run(ctx, args...); err != nil {
		return nil, cleanup, err
	}
	archive := filepath.Join(dir, "image.tar")
	if err := b.run(ctx, "image", "save", "--output", archive, tmpTag); err != nil {
		return nil, cleanup, err
	}
	saved, err := tarball.ImageFromPath(archive, nil)
	if err != nil {
		return nil, cleanup, fmt.Errorf("read the saved image: %w", err)
	}
	out, err := toOCI(saved)
	return out, cleanup, err
}

// toOCI rewrites an image with OCI media types; layer bytes and the config are unchanged.
func toOCI(img v1.Image) (v1.Image, error) {
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	base := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	base = mutate.ConfigMediaType(base, types.OCIConfigJSON)
	adds := make([]mutate.Addendum, len(layers))
	for i, l := range layers {
		adds[i] = mutate.Addendum{Layer: ociLayer{l}, MediaType: types.OCILayer}
	}
	out, err := mutate.Append(base, adds...)
	if err != nil {
		return nil, err
	}
	return mutate.ConfigFile(out, cf)
}

// ociLayer is a gzip layer presented with the OCI media type (the bytes are the same).
type ociLayer struct{ v1.Layer }

func (ociLayer) MediaType() (types.MediaType, error) { return types.OCILayer, nil }
