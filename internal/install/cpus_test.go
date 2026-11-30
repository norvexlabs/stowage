package install

import (
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
)

// A service given whole cores runs on them (cpuset), the count of its CPUs in its environment
// beside a memory share's variables; a host of too few cores fails the start, naming the services.
func TestServicesRunOnTheirWholeCores(t *testing.T) {
	t.Parallel()
	s := &spec.Spec{Services: map[string]spec.Service{"echo": {CPUs: spec.Cores{Count: 1}, IRQ: spec.IRQOn}, "api": {Memory: &spec.Share{Percent: 10}}}}
	sets, err := cpuSets(s, [][]int{{0, 2}, {1, 3}})
	if err != nil || sets["echo"] != "1,3" || len(sets) != 1 {
		t.Fatalf("sets %v %v", sets, err)
	}
	if reqs := coreRequests(s); len(reqs) != 1 || reqs[0] != (tune.CoreRequest{Service: "echo", Cores: spec.Cores{Count: 1}, IRQ: true}) {
		t.Errorf("requests %+v", reqs)
	}
	plan := hostPlan{CPUSets: sets}
	extra := map[string]any{"environment": map[string]string{MemLimitVar: "512"}}
	plan.giveCPUs(extra, "echo")
	env := extra["environment"].(map[string]string)
	if extra["cpuset"] != "1,3" || env[HostCoresVar] != "2" || env[MemLimitVar] != "512" {
		t.Errorf("extra %v", extra)
	}
	none := map[string]any{}
	plan.giveCPUs(none, "api")
	if len(none) != 0 {
		t.Errorf("a service without cores: %v", none)
	}
	if _, err := cpuSets(s, [][]int{{0, 1}}); err == nil || !strings.Contains(err.Error(), "echo ask 1 whole cores, and this host has 0 beside the one of CPU 0") {
		t.Errorf("one core: %v", err)
	}
}

// A share of the host's cores gives its service the cores it resolves to on the host the start
// reads, and their count in its environment: a host given more cores, more at the next start.
func TestAShareOfCoresFollowsTheHost(t *testing.T) {
	t.Parallel()
	s := &spec.Spec{Services: map[string]spec.Service{"api": {CPUs: spec.Cores{Percent: 50, Min: 1}}}}
	for _, c := range []struct {
		cores [][]int
		set   string
		count string
	}{
		{[][]int{{0}, {1}, {2}}, "2", "1"},
		{[][]int{{0, 5}, {1, 6}, {2, 7}, {3, 8}, {4, 9}}, "3,4,8,9", "4"},
	} {
		sets, err := cpuSets(s, c.cores)
		if err != nil || sets["api"] != c.set {
			t.Fatalf("%v: %v %v", c.cores, sets, err)
		}
		extra := map[string]any{}
		hostPlan{CPUSets: sets}.giveCPUs(extra, "api")
		if env := extra["environment"].(map[string]string); extra["cpuset"] != c.set || env[HostCoresVar] != c.count {
			t.Errorf("%v: %v", c.cores, extra)
		}
	}
}
