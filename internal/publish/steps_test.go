package publish

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// A ship tells Step each of its steps as it starts, in order, and a ship again of the same inputs
// the steps it takes; a promotion reads its source first. Step never writes to the log.
func TestShipTellsItsSteps(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	shipSteps := func(o ShipOptions, promote bool) []string {
		t.Helper()
		var steps []string
		p, v := e.publisher()
		p.Step = func(s string) { steps = append(steps, s) }
		o.Version = v
		var err error
		if promote {
			_, err = p.Promote(context.Background(), v, "beta", "stable", 1)
		} else {
			_, err = p.Ship(context.Background(), o)
		}
		if err != nil {
			t.Fatalf("%v\n%s", err, e.log)
		}
		return steps
	}
	got := shipSteps(ShipOptions{Channel: "beta", Revision: 1, Disks: true}, false)
	images := []string{}
	for _, s := range got {
		if strings.HasPrefix(s, "image ") {
			images = append(images, s)
		}
	}
	if len(images) == 0 {
		t.Fatalf("no image step: %v", got)
	}
	want := append(append([]string{"plan"}, images...), "os bundle", "disks", "chart", "installer", "audit", "tags", "release", "verify", "channel", "cleanup")
	if !slices.Equal(got, want) {
		t.Errorf("first ship's steps:\n%v\nwant\n%v", got, want)
	}
	again := shipSteps(ShipOptions{Channel: "beta", Revision: 1}, false)
	if want := append(append([]string{"plan"}, images...), "os bundle", "installer", "audit", "tags", "verify", "channel", "cleanup"); !slices.Equal(again, want) {
		t.Errorf("a ship again's steps:\n%v\nwant\n%v", again, want)
	}
	if got := shipSteps(ShipOptions{}, true); len(got) < 2 || got[0] != "source" || got[1] != "plan" {
		t.Errorf("a promotion's steps: %v", got)
	}
	if strings.Contains(e.log.String(), "plan\n") {
		t.Errorf("a step was logged:\n%s", e.log)
	}
}
