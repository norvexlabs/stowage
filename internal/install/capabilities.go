package install

// capabilityNames are what this Stowage offers that a program would otherwise tell by comparing
// Stowage versions, sorted: describe --json and vm seed --json give them, so a reader tests a name
// and never orders versions. A name is added with the feature it names and never removed while
// MachineFormat stays.
//
//   - ssh-allow: a VM of this release keeps the SSH sources `ssh-allow set` gave over its seed's
//     at every boot (its OS has the record and the boot step that reads it).
//   - vsphere-power: this release's installer runs `vm vsphere power` (on the operator's
//     machine: the installer a seed's ctl_path names).
var capabilityNames = []string{"ssh-allow", "vsphere-power"}

// capabilities is a copy of capabilityNames, for an output a caller may change.
func capabilities() []string { return append([]string(nil), capabilityNames...) }
