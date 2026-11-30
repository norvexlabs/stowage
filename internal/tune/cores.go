package tune

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/norvexlabs/stowage/internal/spec"
)

// Cores are host h's online CPUs by physical core, a core's SMT threads together, ordered by
// their first CPU: read from sysfs (core_id within physical_package_id); a CPU whose topology does
// not read is a core of its own.
func (s System) Cores(h Host) [][]int {
	type key struct{ pkg, core string }
	byKey := map[key][]int{}
	var order []key
	for _, cpu := range h.cpuIDs() {
		dir := "sys/devices/system/cpu/cpu" + strconv.Itoa(cpu) + "/topology/"
		pkg, ok1 := s.read(dir + "physical_package_id")
		core, ok2 := s.read(dir + "core_id")
		k := key{pkg, core}
		if !ok1 || !ok2 {
			k = key{"cpu", strconv.Itoa(cpu)}
		}
		if _, seen := byKey[k]; !seen {
			order = append(order, k)
		}
		byKey[k] = append(byKey[k], cpu)
	}
	out := make([][]int, 0, len(order))
	for _, k := range order {
		c := byKey[k]
		slices.Sort(c)
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b []int) int { return a[0] - b[0] })
	return out
}

// ErrCoresSpec marks a count of cores lint refuses, in a release whose spec it did not judge: no
// host fits it, the release's spec is to fix.
var ErrCoresSpec = errors.New("the release's spec states it, which lint refuses")

// CoreRequest is a service's whole cores (services.<name>.cpus): their count, and whether the
// NICs' interrupts and receive steering may go on them (IRQ: on).
type CoreRequest struct {
	Service string
	Cores   spec.Cores
	IRQ     bool
}

// Allocate gives each request its cores of cores (Cores'), a share resolved on the cores beside
// CPU 0's (spec.Cores.Resolve), a core's threads together: from the last core down, the requests in their services' order, never the core of CPU 0 (the host's:
// its timers, the interrupts by default, the stack's other services). The same host gives the
// same sets at every start and every boot. Fewer cores than asked, beside CPU 0's, is an error.
func Allocate(reqs []CoreRequest, cores [][]int) (map[string][]int, error) {
	reqs = slices.Clone(reqs)
	slices.SortFunc(reqs, func(a, b CoreRequest) int { return strings.Compare(a.Service, b.Service) })
	free := freeCores(cores)
	// What lint refuses (a payload it did not judge) is refused here, before any is resolved: no
	// host fits it.
	stated := map[string]spec.Cores{}
	for _, r := range reqs {
		if k, msg := r.Cores.Problem(); msg != "" {
			return nil, fmt.Errorf("services.%s.cpus%s: %s: %w", r.Service, k, msg, ErrCoresSpec)
		}
		stated[r.Service] = r.Cores
	}
	if msg := spec.SharesProblem(stated); msg != "" {
		return nil, fmt.Errorf("services: %s: %w", msg, ErrCoresSpec)
	}
	counts := make([]int, len(reqs))
	asked := 0
	for i, r := range reqs {
		counts[i] = r.Cores.Resolve(len(free))
		asked += counts[i]
	}
	if asked == 0 {
		return nil, nil
	}
	if asked > len(free) {
		var names []string
		for i, r := range reqs {
			name := r.Service
			if r.Cores.Share() {
				name += fmt.Sprintf(" (%d of cpus: %s)", counts[i], r.Cores)
			}
			names = append(names, name)
		}
		return nil, fmt.Errorf("services.*.cpus: %s ask %d whole cores, and this host has %d beside the one of CPU 0, which stays the host's", strings.Join(names, ", "), asked, len(free))
	}
	out := map[string][]int{}
	next := len(free)
	for i, r := range reqs {
		var ids []int
		for _, c := range free[next-counts[i] : next] {
			ids = append(ids, c...)
		}
		next -= counts[i]
		slices.Sort(ids)
		out[r.Service] = ids
	}
	return out, nil
}

// freeCores are the cores the services' cores are taken from: every core but CPU 0's, the host's.
func freeCores(cores [][]int) [][]int {
	return slices.DeleteFunc(slices.Clone(cores), func(c []int) bool { return slices.Contains(c, 0) })
}

// isolated are the CPUs the NICs' interrupts and receive steering stay off: the cores the
// services were given that keep them off (IRQ off, the default). None when the requests do not
// fit: the start refuses them, and the steering is as without them.
func (s System) isolated(h Host) []int {
	sets, err := Allocate(s.ServiceCores, s.Cores(h))
	if err != nil {
		return nil
	}
	var out []int
	for _, r := range s.ServiceCores {
		if !r.IRQ {
			out = append(out, sets[r.Service]...)
		}
	}
	slices.Sort(out)
	return out
}

// inspectCores reports each service's whole cores on this host as a start gives them: its set, a
// share resolved on the cores beside CPU 0's; or the start's refusal when they do not fit.
func (s System) inspectCores(h Host) []Item {
	if len(s.ServiceCores) == 0 {
		return nil
	}
	cores := s.Cores(h)
	sets, err := Allocate(s.ServiceCores, cores)
	if errors.Is(err, ErrCoresSpec) {
		return []Item{{NA, "cpu", "services' cores", err.Error() + ":", "a release whose spec lint accepts: no host fits this one"}}
	}
	if err != nil {
		// Advice, never drift: no apply gives a host cores.
		return []Item{{Advice, "cpu", "services' cores", err.Error() + ":", "the start refuses this host: a host of more cores, or fewer asked"}}
	}
	free := len(freeCores(cores))
	var items []Item
	for _, r := range s.ServiceCores {
		n := r.Cores.Resolve(free)
		what := fmt.Sprintf("%s (cpus: %s)", WholeCores(n), r.Cores)
		if r.Cores.Share() {
			what = fmt.Sprintf("%s of the %d beside CPU 0's (cpus: %s)", WholeCores(n), free, r.Cores)
		}
		items = append(items, Item{OK, "cpu", "service " + r.Service + " cores", "CPUs " + cpuRanges(sets[r.Service]), what + ", given by each start"})
	}
	return items
}

// WholeCores is n whole cores, in words: 1 whole core, 2 whole cores.
func WholeCores(n int) string {
	if n == 1 {
		return "1 whole core"
	}
	return fmt.Sprintf("%d whole cores", n)
}
