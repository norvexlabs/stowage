package identity

import "testing"

func TestRevision(t *testing.T) {
	t.Parallel()
	i := Identity{Tag: "app/v{v}+x"}
	for _, c := range []struct {
		v, tag string
		want   int
	}{
		{"1.4.0", "app/v1.4.0+x", 1},
		{"1.4.0", "app/v1.4.0-r2+x", 2},
		{"1.4.0-r2", "app/v1.4.0-r2+x", 1}, // a version is opaque
		{"1.4.0", "app/v1.4.0-r1+x", 0},
		{"1.4.0", "app/v1.4.0-r02+x", 0},
		{"1.4.0", "app/v1.4.1+x", 0},
		{"1.4.0", "app/v1.4.0-r2", 0},
		{"1.4.0", "v1.4.0", 0},
	} {
		if got, ok := i.Revision(c.v, c.tag); got != c.want || ok != (c.want > 0) {
			t.Errorf("%s from %s: %d %v, want %d", c.v, c.tag, got, ok, c.want)
		}
	}
}
