package spec

import (
	"slices"
	"testing"
)

// The images an install runs beside its services: each provider's image, the image whose label
// the sql schema check reads on a rollback, and each handoff step's, once each.
func TestHookImagesNameEveryImageAHookReads(t *testing.T) {
	t.Parallel()
	s := &Spec{
		Hooks:    Hooks{Provision: &Provider{Name: "container", Config: map[string]any{"image": "tools"}}},
		Backup:   &Provider{Name: "command", Config: map[string]any{"image": "backup"}},
		Health:   Provider{Name: "command", Config: map[string]any{"image": "tools"}},
		Database: &Database{SchemaCompat: Provider{Name: "sql", Config: map[string]any{"reads_newer_image": "api"}}},
		Handoffs: []Handoff{{Run: HandoffStep{Image: "kit"}, Check: &HandoffStep{Image: "kitcheck"}}},
		Secrets:  []Secret{{Key: "A"}, {Key: "B", FinishCheck: &HandoffStep{Image: "rotated"}}},
	}
	if got, want := s.HookImages(), []string{"api", "backup", "kit", "kitcheck", "rotated", "tools"}; !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}
