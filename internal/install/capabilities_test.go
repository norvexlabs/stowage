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
	for _, name := range []string{"ssh-allow", "vsphere-power"} {
		if !slices.Contains(capabilityNames, name) {
			t.Errorf("capabilityNames %q: %s is in every release since its feature came", capabilityNames, name)
		}
	}
	// vsphere-power names the verb, which is the installer's: its command is there.
	if c := vsphereCommand(func(string) string { return "" }); c.Name() != "vsphere" || len(c.Commands()) != 1 || c.Commands()[0].Name() != "power" {
		t.Errorf("vsphere-power names no vm vsphere power: %v", c.Commands())
	}
	c := capabilities()
	c[0] = "changed"
	if capabilityNames[0] == "changed" {
		t.Error("capabilities() shares capabilityNames' array")
	}
}
