package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/sbom"
)

// Every recipe self-audit builds meets the cache as a ship's does: fresh never serves the final
// stage from it, day keys it on the UTC day, read on both sides of its turn.
func TestBuildArgsFollowTheRecipeCache(t *testing.T) {
	t.Parallel()
	est := time.FixedZone("", -5*3600)
	base := []string{"buildx", "build", "--platform", sbom.Platform, "--load", "-t", "t"}
	for _, r := range recipes {
		file, args, err := buildArgs(publish.RecipeFresh, r.file, "t", time.Now())
		if want := append(slices.Clone(base), "--no-cache-filter", publish.RecipeStage, "-"); err != nil || !bytes.Equal(file, r.file) || !slices.Equal(args, want) {
			t.Errorf("%s fresh: %q %v, want %q", r.key, args, err, want)
		}
		for local, day := range map[time.Time]string{
			time.Date(2026, 12, 8, 18, 59, 0, 0, est): "2026-12-08",
			time.Date(2026, 12, 8, 19, 0, 0, 0, est):  "2026-12-09",
		} {
			file, args, err = buildArgs(publish.RecipeDay, r.file, "t", local)
			want := append(slices.Clone(base), "--build-arg", publish.RecipeDayArg+"="+day, "-")
			if err != nil || !strings.Contains(string(file), "\nARG "+publish.RecipeDayArg+"\n") || !slices.Equal(args, want) {
				t.Errorf("%s day at %s: %q %v, want %q", r.key, local, args, err, want)
			}
		}
	}
	if _, _, err := buildArgs("always", recipes[0].file, "t", time.Now()); err == nil {
		t.Error("an unknown recipe cache builds")
	}
}
