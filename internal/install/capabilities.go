package install

// capability is a name of what this Stowage offers that a program would otherwise tell by
// comparing Stowage versions, and when it holds for an installer of r: describe --json and vm seed
// --json give the names that hold (capabilities), so a reader tests a name and never orders
// versions. A name is added with the feature it names and never removed while MachineFormat stays.
type capability struct {
	name  string
	holds func(r *Release) bool
}

// capabilityList is every capability, sorted by name.
var capabilityList = []capability{
	// A VM of this release keeps the SSH sources `ssh-allow set` gave over its seed's at every
	// boot (its OS has the record and the boot step that reads it). Given whatever shapes the
	// release declares: it says what a VM of it would do.
	{"ssh-allow", func(*Release) bool { return true }},
	// This installer runs `vm vsphere power`: the one whose command tree has the operator's VM
	// verbs (operatorVMVerbs; the one a seed's ctl_path names), never a VM's own.
	{"vsphere-power", operatorVMVerbs},
}

// capabilities is the names that hold for r's installer, sorted (a new slice, for an output a
// caller may change).
func capabilities(r *Release) []string {
	out := []string{}
	for _, c := range capabilityList {
		if c.holds(r) {
			out = append(out, c.name)
		}
	}
	return out
}

// operatorVMVerbs is whether r's installer has the operator's VM verbs (`vm create|seed|host-key|
// truenas|vsphere`): the operator's installer of a release with a kairos shape. A VM's own
// installer (r bundled into its OS) is vmCommand's tree, without them. newCommandOn registers them
// by this rule, and capabilities names vsphere-power by it.
func operatorVMVerbs(r *Release) bool { return !r.Manifest.Bundled() && r.Spec.Shapes.Kairos != nil }
