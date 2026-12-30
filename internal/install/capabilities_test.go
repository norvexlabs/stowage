package install

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"testing"

	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// A reader tests a name: the list is sorted, each name once.
func TestCapabilitiesAreSorted(t *testing.T) {
	t.Parallel()
	var names []string
	for _, c := range capabilityList {
		names = append(names, c.name)
	}
	if !slices.IsSorted(names) || len(slices.Compact(slices.Clone(names))) != len(names) {
		t.Errorf("capabilityList %q: sorted, each name once", names)
	}
}

// What describe --json names is what the installer printing it does: vsphere-power exactly where
// its command tree has `vm vsphere power` — the operator's installer of a release with a kairos
// shape, not one without it, never a VM's own — and ssh-allow on each.
func TestCapabilitiesAreWhatTheInstallerRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		example string
		bundled bool
		power   bool
	}{
		{"minimal", false, true},
		{"stateless", false, false},
		{"minimal", true, false},
	} {
		p, err := project.Open(testutil.CopyExample(t, tc.example), "")
		if err != nil {
			t.Fatal(err)
		}
		view := p.Spec.RuntimeView()
		m := &release.Manifest{Name: view.Name, ProjectVersion: "1.0.0", Revision: 1, Channel: "stable", Tag: "stable-1.0.0"}
		if tc.bundled {
			m.Channel, m.Tag = "", ""
		}
		r := &Release{Spec: &view, Manifest: m}
		var out bytes.Buffer
		root := newCommand(r, "x-stow", &out, io.Discard, K8sOptions{}, nil)
		cmd, _, err := root.Find([]string{"vm", "vsphere", "power"})
		has := err == nil && cmd.Name() == "power"
		root.SetArgs([]string{"describe", "--json"})
		if err := root.Execute(); err != nil {
			t.Fatalf("%+v: describe: %v", tc, err)
		}
		var d Description
		if err := json.Unmarshal(out.Bytes(), &d); err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		// stack-ipv6 is the operator's vm create and vm seed's, given by the same installers.
		if has != tc.power || slices.Contains(d.Capabilities, "vsphere-power") != has || slices.Contains(d.Capabilities, "stack-ipv6") != has || !slices.Contains(d.Capabilities, "ssh-allow") || !slices.Contains(d.Capabilities, "backup-open") || !slices.Contains(d.Capabilities, "backup-remove") || !slices.Contains(d.Capabilities, "upgrade-metered") {
			t.Errorf("%+v: vm vsphere power %v, capabilities %q", tc, has, d.Capabilities)
		}
	}
}
