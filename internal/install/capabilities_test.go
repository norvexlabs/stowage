package install

import (
	"slices"
	"testing"
)

// A reader tests a name: the list is sorted, each name once, and an output's copy is its own.
func TestCapabilitiesAreSortedAndOwned(t *testing.T) {
	t.Parallel()
	if !slices.IsSorted(capabilityNames) || len(slices.Compact(slices.Clone(capabilityNames))) != len(capabilityNames) {
		t.Errorf("capabilityNames %q: sorted, each name once", capabilityNames)
	}
	if !slices.Contains(capabilityNames, "ssh-allow") {
		t.Errorf("capabilityNames %q: ssh-allow is in every release since the VM's OS keeps its sources", capabilityNames)
	}
	c := capabilities()
	c[0] = "changed"
	if capabilityNames[0] == "changed" {
		t.Error("capabilities() shares capabilityNames' array")
	}
}
