package install

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
)

// The VM's network override: the address, gateway and DNS servers an operator sets on a running VM
// (`<short>-stow network`), which outrank the cloud-config's. Its state file, on the persistent
// partition, is the one record of it: the boot renders it into networkd's directory before networkd
// starts (NetBoot), and the host daemon renders it again on each change. An addressing change is
// kept only once confirmed: until then a timer, the daemon's start and the boot each restore the
// settings it replaced.
//
// A secondary NIC of the release (host.interfaces) has an override of its own, in a state file of
// its own, rendered under /run (a release that does not render it has none); one change awaits
// confirmation at a time, across the primary and the secondaries.
//
//	GET  /v1/network          {live, source, override, roles, pending}
//	POST /v1/network          {role, mode, address, gateway, address6, gateway6, dns, revert_secs}: set the override
//	POST /v1/network/confirm  keep the change awaiting confirmation
//	POST /v1/network/revert   undo it now
//	POST /v1/network/reset    {role, revert_secs}: drop the override, back to the cloud-config's settings

// The auto-revert's window, in seconds: 0 is none.
const (
	defaultRevertSecs = 90
	minRevertSecs     = 30
	maxRevertSecs     = 3600
	// A revert that fails is tried again every revertRetrySecs, revertAttempts times in all: the
	// VM may be unreachable until it succeeds.
	revertRetrySecs = 15
	revertAttempts  = 5
	// How long a static address and its default route have to reach the link after networkd
	// reloads.
	netVerifySecs = 10
	maxDNS        = 4
)

// NetConfig is a VM's network as `<short>-stow network set` gives it.
type NetConfig struct {
	Mode    string `json:"mode" yaml:"mode"`                           // dhcp or static; a secondary's also none
	Address string `json:"address,omitempty" yaml:"address,omitempty"` // static: the IPv4 address with its prefix
	Gateway string `json:"gateway,omitempty" yaml:"gateway,omitempty"` // static
	// IPv6 turns IPv6 on: off, the link has none (no link-local address, router advertisement
	// or DHCPv6). On, router advertisements (and DHCPv6 in the dhcp mode) address it.
	IPv6 bool `json:"ipv6,omitempty" yaml:"ipv6,omitempty"`
	// Address6 is a static IPv6 address with its prefix, in either mode, beside the advertised
	// ones; it needs IPv6. Gateway6 needs it.
	Address6 string   `json:"address6,omitempty" yaml:"address6,omitempty"`
	Gateway6 string   `json:"gateway6,omitempty" yaml:"gateway6,omitempty"`
	DNS      []string `json:"dns,omitempty" yaml:"dns,omitempty"` // in place of DHCP's, with dhcp
	// DHCPPool and Reservations are a bridge's: what its DHCP server hands out ("FIRST-LAST"), and
	// the addresses it keeps for given clients. In a request, one left out stays as it is, and an
	// empty list of Reservations drops them.
	DHCPPool     string               `json:"dhcp_pool,omitempty" yaml:"dhcp_pool,omitempty"`
	Reservations []kairos.Reservation `json:"dhcp_reservations,omitzero" yaml:"dhcp_reservations,omitempty"`
}

// NetRequest is POST /v1/network's body.
type NetRequest struct {
	// Role is a secondary NIC's role, whose override this sets: mode and address alone. Empty is
	// the primary's.
	Role string `json:"role,omitempty"`
	NetConfig
	// RevertSecs is the window an addressing change must be confirmed in: default 90, 0 for none,
	// else 30 to 3600.
	RevertSecs *int `json:"revert_secs,omitempty"`
}

// NetResetRequest is POST /v1/network/reset's body.
type NetResetRequest struct {
	Role       string `json:"role,omitempty"` // a secondary NIC's role; empty is the primary's
	RevertSecs *int   `json:"revert_secs,omitempty"`
}

// Network is what GET /v1/network answers.
type Network struct {
	Live NetLive `json:"live"`
	// Source is what sets the addressing: override (`network set`), install (the network
	// `vm create` gave, DHCP or static) or dhcp (none of them: the OS's default).
	Source   string     `json:"source"`
	Override *NetConfig `json:"override"`
	// Install is the network `vm create` gave, which `network reset` returns to while its
	// networkd file applies it (Source install); absent when the cloud-config does not record it
	// or the record does not read (logged).
	Install *NetConfig `json:"install,omitempty"`
	// Roles are the release's secondary NICs, in role order.
	Roles []RoleNetwork `json:"roles,omitempty"`
	// Unnamed are the NICs no role names, which the cloud-config leaves unaddressed (kairos.UnnamedUnit),
	// by their kernel's name: none when the VM does not name its NICs by role.
	Unnamed []UnnamedNIC `json:"unnamed,omitempty"`
	Pending *NetPending  `json:"pending,omitempty"`
	// Hosts are the VM's host records (`vm create --add-host`), NAME:IP.
	Hosts []string `json:"hosts,omitempty"`
}

// RoleNetwork is a secondary NIC's network.
type RoleNetwork struct {
	Role      string     `json:"role"`
	MAC       string     `json:"mac,omitempty"` // empty: no NIC is named so on the VM
	Addresses []string   `json:"addresses"`
	Override  *NetConfig `json:"override"` // nil: the cloud-config's or `network attach`'s settings
	// Error is why its record does not read, which then sets nothing.
	Error string `json:"error,omitempty"`
}

// UnnamedNIC is a NIC no role names, unaddressed: `network attach --role <role> --mac <MAC>` names it.
type UnnamedNIC struct {
	Name string `json:"name"`
	MAC  string `json:"mac"`
	// Addresses are its global addresses: none while the file leaves it unaddressed (one an
	// earlier file or lease gave it shows here).
	Addresses []string `json:"addresses"`
}

// NetLive is the network the VM runs, as the kernel and the resolver report it.
type NetLive struct {
	Interface string   `json:"interface,omitempty"`
	MAC       string   `json:"mac,omitempty"`
	Addresses []string `json:"addresses"` // the interface's global IPv4 and IPv6 addresses, with their prefix
	Gateway   string   `json:"gateway,omitempty"`
	Gateways6 []string `json:"gateways6,omitempty"` // the IPv6 default routes', static or advertised (a router each)
	DNS       []string `json:"dns"`
}

// NetPending is a change awaiting confirmation: past Deadline, Previous comes back (nil: the
// cloud-config's settings).
type NetPending struct {
	Role     string     `json:"role,omitempty"` // a secondary NIC's change; empty is the primary's
	Previous *NetConfig `json:"previous"`
	Deadline time.Time  `json:"deadline"`
	SecsLeft int        `json:"secs_left"`
}

// netState is the override's state file.
type netState struct {
	// Version is the record's format: absent (0) is IPv6 on, implicit, which an older release
	// (refusing the version and the ipv6 key) also reads; netStateVersion carries the choice.
	// write uses the format without a version whenever it says the same.
	Version int         `yaml:"version,omitempty"`
	Config  *NetConfig  `yaml:"config,omitempty"` // nil: no override
	Pending *netPending `yaml:"pending,omitempty"`
}

// netStateVersion is the format NetConfig.IPv6 is the choice in, which write records when the
// format without a version (IPv6 on, implicit) cannot say the same. 1 is no format.
const netStateVersion = 2

// ipv6KeyRe finds an ipv6 key in a record: one without a version may not hold it.
var ipv6KeyRe = regexp.MustCompile(`(?m)(^|[\s{,])ipv6\s*:`)

type netPending struct {
	ID       string     `yaml:"id"`
	Deadline time.Time  `yaml:"deadline"`
	Previous *NetConfig `yaml:"previous,omitempty"`
	// Interface is the one the change was applied on, as it was armed: its revert applies there,
	// wherever the default route moved since (the change itself may have moved it).
	Interface string `yaml:"interface,omitempty"`
}

// NetworkFile is the override's state file in the install directory dir.
func NetworkFile(dir string) string { return filepath.Join(dir, "network.yaml") }

// RoleNetworkFile is a secondary NIC's override's state file in the install directory dir.
func RoleNetworkFile(dir, role string) string { return filepath.Join(dir, "network-"+role+".yaml") }

// netFiles are where one NIC's override is recorded and rendered: its state file, networkd's
// directory and the console banner's.
type netFiles struct {
	// name is the project's, which names the files; ctl its installer's, which they name to the
	// operator; dir the install's directory.
	name, ctl, dir string
	// etc is the primary's networkd directory, run the secondaries' (lost at every boot, which
	// renders them again); issue the banner's.
	etc, run, issue string
	// roles are the release's secondary NICs; role the one these files are of (empty: the
	// primary).
	roles []string
	role  string
	// host is the release's, which says the roles that are bridges.
	host *spec.Host
	// state and networkd are role's state file and networkd directory.
	state, networkd string
	// match is the [Match] section's setting the override's file takes (the role's, or
	// primaryMatch: seedMatch, read once); matchErr is seedMatch's error, which refuses rendering
	// the primary's file.
	match, primaryMatch string
	matchErr            error
	// install is the file the cloud-config records the install's network in.
	install string
	// rank is the primary's IPv4 default route's among the uplinks' (host.uplinks,
	// kairos.RankPrimary); networkd's own without any.
	rank kairos.PrimaryRank
}

// lastResort is the path and the content of the file that takes the cloud-config's place on a VM
// with uplinks (kairos.LastResortUnit); no content when it has none, or when which NIC is the
// primary or what the install set is not known (the first boot's, before the cloud-config's stage
// wrote its record): the cloud-config's own file then applies.
//
// The cloud-config writes its record after the boot's step, into an /etc no boot keeps: the boot
// reads the copy the daemon kept (keepInstall).
func (f netFiles) lastResort() (file, content string, err error) {
	file = filepath.Join(f.run, kairos.LastResortUnit(f.name))
	if f.rank.Metric == 0 || f.matchErr != nil {
		return file, "", nil
	}
	c, err := f.readInstall()
	if c == nil {
		kept, kerr := readNetRecord(installCopy(f.dir))
		if c = kept; c == nil {
			return file, "", errors.Join(err, kerr)
		}
	}
	return file, fmt.Sprintf("# %s's primary NIC as its cloud-config set it (%s), its default route ranked among the uplinks' (host.uplinks); rendered at every boot.\n", f.name, f.install) +
		"[Match]\n" + f.match + "\n\n" + networkSectionsAt(*c, f.rank.Metric) + f.unreachable(), nil
}

// unreachable is the networkd section of the default route to nowhere a VM forced onto another
// uplink has before the primary's.
func (f netFiles) unreachable() string {
	if !f.rank.Unreachable {
		return ""
	}
	return fmt.Sprintf("\n[Route]\nType=unreachable\nDestination=0.0.0.0/0\nMetric=%d\n", kairos.UnreachableMetric)
}

// renderLastResort writes lastResort's file, or removes it when it has no content.
func (f netFiles) renderLastResort() error {
	file, content, err := f.lastResort()
	if content == "" {
		if rerr := os.Remove(file); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			err = errors.Join(err, rerr)
		}
		return err
	}
	if err := os.MkdirAll(f.run, 0o755); err != nil {
		return err
	}
	return writeAtomic(file, strings.NewReader(content), 0o644, nil)
}

// forRole are the files of role's override (empty: the primary's).
func (f netFiles) forRole(role string) netFiles {
	f.role = role
	if role == "" {
		f.state, f.networkd, f.match = NetworkFile(f.dir), f.etc, f.primaryMatch
		return f
	}
	f.state, f.networkd, f.match = RoleNetworkFile(f.dir, role), f.run, "Name="+role
	return f
}

// all are the files of every override: the primary's, then the secondaries' in role order.
func (f netFiles) all() []netFiles {
	out := []netFiles{f.forRole("")}
	for _, r := range f.roles {
		out = append(out, f.forRole(r))
	}
	return out
}

// inForce says what each override sets now, as its state file records it (one that does not read
// says so): a confirmation refused answers it with its error.
func (f netFiles) inForce() string {
	var parts []string
	for _, g := range f.all() {
		st, err := g.read()
		switch {
		case err != nil:
			parts = append(parts, fmt.Sprintf("%s: not read (%v)", g.what(), err))
		case g.role != "":
			parts = append(parts, g.role+": "+describeRole(st.Config))
		default:
			parts = append(parts, "network: "+describeNet(st.Config))
		}
	}
	return "in force: " + strings.Join(parts, "; ")
}

// what names the override in a message.
func (f netFiles) what() string {
	if f.role == "" {
		return "the network override"
	}
	return "the network override of " + f.role
}

// valid checks a config of f's override: validRoleNet for a secondary's, validNet for the
// primary's.
func (f netFiles) valid(c NetConfig) (NetConfig, error) {
	if _, lan := f.bridge(); lan {
		return validLAN(c)
	}
	if c.DHCPPool != "" || len(c.Reservations) > 0 {
		return NetConfig{}, errors.New("a DHCP pool and the addresses kept for clients are a bridge's (--role, host.interfaces of kind bridge)")
	}
	if f.role != "" {
		return validRoleNet(c)
	}
	return validNet(c)
}

// base names the settings f's NIC has without an override.
func (f netFiles) base() string {
	if f.role == "" {
		return "the cloud-config's settings"
	}
	if _, lan := f.bridge(); lan {
		return "the release's settings of " + f.role
	}
	return "the settings the cloud-config or `network attach` gave " + f.role
}

// roleFlag is the flag naming the role in a command: empty for the primary.
func (f netFiles) roleFlag() string {
	if f.role == "" {
		return ""
	}
	return " --role " + f.role
}

// overrideUnit is the override's networkd file: it sorts before the cloud-config's (staticUnit,
// a secondary's InterfaceUnit) and Kairos's DHCP default, and networkd takes the first file that
// matches.
func (f netFiles) overrideUnit() string {
	if f.role != "" {
		return filepath.Join(f.networkd, kairos.InterfaceUnits(f.name, f.role)[0])
	}
	return filepath.Join(f.networkd, kairos.PrimaryUnits(f.name)[0])
}

// unit is the override's networkd file for a valid c.
func (f netFiles) unit(c NetConfig) (string, error) {
	if f.role == "" {
		return renderNetwork(f.name, f.ctl, f.match, c, f.rank.Metric) + f.unreachable(), nil
	}
	head := fmt.Sprintf("# %s's network override of %s, rendered from %s at every boot: `%s network set --role %s` changes it.\n", f.name, f.role, RoleNetworkFile(VMDir(f.name), f.role), f.ctl, f.role)
	if i, lan := f.bridge(); lan {
		b, err := bridgeConfig(i, &c)
		if err != nil {
			return "", err
		}
		sections, err := kairos.BridgeSections(f.role, b)
		return head + sections, err
	}
	return head + "[Match]\n" + f.match + "\n\n" + secondarySections(MachineInterface{Role: f.role, Mode: c.Mode, Address: c.Address}), nil
}

func (f netFiles) banner() string { return filepath.Join(f.issue, "06-"+f.name+"-network.issue") }

// staticUnit is the networkd file the cloud-config writes for the network `vm create` gave, DHCP
// included. Its name stays: the seeds of the VMs already made write it.
func staticUnit(name string) string { return kairos.PrimaryUnits(name)[1] }

// netFiles are the primary's override's files; forRole a secondary's.
func (h *Hostd) netFiles() netFiles {
	roles, _ := secondaryNICs(h.R.Spec)
	f := newNetFiles(h.R.Spec.Name, h.R.Ctl(), h.O.Dir, h.Networkd, h.RunNetworkd, h.Issue, roles)
	f.rank, f.host = h.primaryRank(), h.R.Spec.Host
	f.install = cmp.Or(h.InstallNet, f.install)
	return f
}

// newNetFiles are the primary's override's files of the install in dir, of a release whose
// secondary NICs are roles; an empty networkd is /etc/systemd/network, an empty run
// /run/systemd/network, an empty issue /etc/issue.d.
func newNetFiles(name, ctl, dir, networkd, run, issue string, roles []string) netFiles {
	f := netFiles{
		name:    name,
		ctl:     ctl,
		dir:     dir,
		etc:     cmp.Or(networkd, networkdDir),
		run:     cmp.Or(run, "/run/systemd/network"),
		issue:   cmp.Or(issue, "/etc/issue.d"),
		roles:   roles,
		install: InstallNetworkFile(name),
	}
	f.primaryMatch, f.matchErr = seedMatch(f.etc, name)
	return f.forRole("")
}

// readInstall strictly decodes the network the cloud-config records — one NetConfig document,
// its mode one this release knows; nil when it records none. It is a network already applied,
// not a change, so `network set`'s checks (which a later release may tighten) are not made. The
// cloud-config is frozen at `vm create` and every later release reads its record, so NetConfig's
// YAML fields may only be added, never renamed or dropped. A record that does not read is an
// error the caller reports beside an answer without it — never a network the install did not
// set.
func (f netFiles) readInstall() (*NetConfig, error) { return readNetRecord(f.install) }

// installCopy is the copy, in the install dir dir, of the network the cloud-config records at each
// boot, on a VM with uplinks.
func installCopy(dir string) string { return filepath.Join(dir, "install-network.yaml") }

// keepInstall copies the cloud-config's record for the next boot (lastResort); one that does not
// read leaves the copy before it. It runs once the cloud-config's stage has.
func (f netFiles) keepInstall() error {
	if c, err := f.readInstall(); err != nil {
		return err
	} else if c == nil {
		return fmt.Errorf("%s is absent, as the cloud-config of an early release leaves it: `%s network set` gives the primary NIC a network whose route is ranked", f.install, f.ctl)
	}
	raw, err := os.ReadFile(f.install)
	if err != nil {
		return err
	}
	if old, _ := os.ReadFile(installCopy(f.dir)); bytes.Equal(old, raw) {
		return nil
	}
	return writePrivate(installCopy(f.dir), raw)
}

// readNetRecord reads a record of the network `vm create` gave; nil when there is none.
func readNetRecord(file string) (*NetConfig, error) {
	raw, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var c NetConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: more than one network", file)
	}
	if c.Mode != "dhcp" && c.Mode != "static" {
		return nil, fmt.Errorf("%s: mode %q is neither dhcp nor static", file, c.Mode)
	}
	return &c, nil
}

// read strictly decodes the state file; none is no override.
func (f netFiles) read() (netState, error) {
	var st netState
	raw, err := os.ReadFile(f.state)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, unreadable{f, err}
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&st); err != nil && !errors.Is(err, io.EOF) {
		return st, unreadable{f, fmt.Errorf("%s: %w", f.state, err)}
	}
	switch {
	case st.Version > netStateVersion:
		return st, unreadable{f, fmt.Errorf("%s: version %d, from a later release", f.state, st.Version)}
	case st.Version != 0 && st.Version != netStateVersion:
		return st, unreadable{f, fmt.Errorf("%s: version %d: 2, or none", f.state, st.Version)}
	case st.Version == 0 && ipv6KeyRe.Match(raw):
		// Without a version, IPv6 is implicit: a record saying otherwise is not one write makes.
		return st, unreadable{f, fmt.Errorf("%s: ipv6 is set, so the record needs version: %d", f.state, netStateVersion)}
	}
	for _, c := range []*NetConfig{st.Config, previousOf(st.Pending)} {
		if c == nil {
			continue
		}
		if st.Version == 0 {
			if c.Address6 != "" || c.Gateway6 != "" {
				return st, unreadable{f, fmt.Errorf("%s: address6 and gateway6 need version: %d", f.state, netStateVersion)}
			}
			c.IPv6 = true // a record without a version: IPv6 on
		}
		if _, err := f.valid(*c); err != nil {
			return st, unreadable{f, fmt.Errorf("%s: %w", f.state, err)}
		}
	}
	return st, nil
}

// unreadable is a state file that does not read: its error names the verb that drops it.
type unreadable struct {
	f   netFiles
	err error
}

func (e unreadable) Error() string {
	return fmt.Sprintf("%v (`%s network reset%s` drops it)", e.err, e.f.ctl, e.f.roleFlag())
}

func (e unreadable) Unwrap() error { return e.err }

func previousOf(p *netPending) *NetConfig {
	if p == nil {
		return nil
	}
	return p.Previous
}

// write records st, root's alone; an empty state removes the file.
func (f netFiles) write(st netState) error {
	if st.Config == nil && st.Pending == nil {
		if err := os.Remove(f.state); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	// A record an older release reads the same — every config, the pending change's previous one
	// included, with IPv6 on and no static IPv6 address (which read refuses without a version) —
	// is written without the version or the ipv6 key its strict decoding refuses: a rollback then
	// keeps the override.
	st.Version = 0
	legacy := true
	for _, c := range []*NetConfig{st.Config, previousOf(st.Pending)} {
		legacy = legacy && (c == nil || c.IPv6 && c.Address6 == "" && c.Gateway6 == "")
	}
	if legacy {
		st = legacyState(st)
	} else {
		st.Version = netStateVersion
	}
	raw, err := yaml.Marshal(st)
	if err != nil {
		return err
	}
	head := fmt.Sprintf("# %s's network override, which `%s network` changes: the boot renders it.\n", f.name, f.ctl)
	if f.role != "" {
		head = fmt.Sprintf("# %s's network override of %s, which `%s network set --role %s` changes: the boot renders it.\n", f.name, f.role, f.ctl, f.role)
	}
	return writePrivate(f.state, append([]byte(head), raw...))
}

// legacyState is st with IPv6 left implicit in each config, as a record without a version reads.
func legacyState(st netState) netState {
	strip := func(c *NetConfig) *NetConfig {
		if c == nil {
			return nil
		}
		cp := *c
		cp.IPv6 = false
		return &cp
	}
	st.Config = strip(st.Config)
	if st.Pending != nil {
		p := *st.Pending
		p.Previous = strip(p.Previous)
		st.Pending = &p
	}
	return st
}

// render writes the networkd file of c, or removes it when c is nil (the cloud-config's settings),
// and the console banner of the state files.
func (f netFiles) render(c *NetConfig) error {
	if f.role == "" {
		// Its failure leaves the cloud-config's own file, which brings the VM up all the same: the
		// rest is rendered first. With an override, which comes first, it is not needed.
		last := f.renderLastResort()
		if c != nil {
			last = nil
		}
		return errors.Join(f.renderOverride(c), last)
	}
	return f.renderOverride(c)
}

// renderOverride is render without the file of the cloud-config's settings (renderLastResort).
func (f netFiles) renderOverride(c *NetConfig) error {
	if c == nil {
		if err := os.Remove(f.overrideUnit()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else {
		if f.role == "" && f.matchErr != nil {
			return f.matchErr
		}
		if err := os.MkdirAll(f.networkd, 0o755); err != nil {
			return err
		}
		unit, err := f.unit(*c)
		if err != nil {
			return err
		}
		if err := writeAtomic(f.overrideUnit(), strings.NewReader(unit), 0o644, nil); err != nil {
			return err
		}
	}
	return f.writeBanner()
}

// writeBanner tells, on the console's login screen, what sets the network, each secondary NIC's
// override and whether a change awaits confirmation, as the state files record them (a file that
// does not read sets nothing); the line before it gives the address (\4).
func (f netFiles) writeBanner() error {
	ctl := f.ctl
	var b strings.Builder
	var pending *netPending
	for _, g := range f.all() {
		st, err := g.read()
		if err != nil {
			st = netState{}
		}
		if st.Pending != nil {
			pending = st.Pending
		}
		switch {
		case g.role != "" && st.Config != nil:
			fmt.Fprintf(&b, "%s: %s; set with `%s network set --role %s`\n", g.role, describeRole(st.Config), ctl, g.role)
		case g.role != "":
		case st.Config != nil && g.matchErr != nil && !fileExists(g.overrideUnit()):
			fmt.Fprintf(&b, "network: %s recorded, not in force; set with `%s network set`; which NIC it matches does not read (%v): its file is removed, the cloud-config's settings apply\n", describeNet(st.Config), ctl, g.matchErr)
		case st.Config != nil && g.matchErr != nil:
			fmt.Fprintf(&b, "network: %s; set with `%s network set`; which NIC it matches does not read (%v): its file is left as an earlier boot rendered it\n", describeNet(st.Config), ctl, g.matchErr)
		case st.Config != nil:
			fmt.Fprintf(&b, "network: %s; set with `%s network set`\n", describeNet(st.Config), ctl)
		default:
			// At boot the cloud-config's static file is not written yet: the banner cannot tell.
			b.WriteString("network: the VM's cloud-config (DHCP, or its static address)\n")
		}
	}
	if pending != nil {
		fmt.Fprintf(&b, "         not confirmed: it goes back at %s unless `%s network confirm` keeps it\n", pending.Deadline.UTC().Format("15:04:05 UTC"), ctl)
	}
	if err := os.MkdirAll(f.issue, 0o755); err != nil {
		return err
	}
	return writeAtomic(f.banner(), strings.NewReader(b.String()), 0o644, nil)
}

// renderNetwork is the networkd file of a valid c: on the VM's one wired interface, whatever its
// name; metric is its IPv4 routes' (networkSectionsAt).
func renderNetwork(name, ctl, match string, c NetConfig, metric int) string {
	return fmt.Sprintf("# %s's network override, rendered from %s at every boot: `%s network` changes it.\n", name, NetworkFile(VMDir(name)), ctl) +
		"[Match]\n" + match + "\n\n" + networkSectionsAt(c, metric)
}

// everyNIC is the [Match] setting of a VM whose release named no NIC: whatever it has.
const everyNIC = "Name=en* eth*"

// kernelNICName reports whether a link's name is one everyNIC matches (en*, eth*): a NIC's
// kernel name, never a role's (lint refuses those prefixes).
func kernelNICName(n string) bool { return strings.HasPrefix(n, "en") || strings.HasPrefix(n, "eth") }

// logUnnamed logs why the NICs no role names are not listed, once per error until they are listed
// again: `network` is polled. Polls overlapping as the error comes and goes may log it twice.
func (h *Hostd) logUnnamed(err error) {
	if h.unnamedLogged.Swap(err.Error()) != any(err.Error()) {
		h.O.logf("the NICs no role names are not listed: %v", err)
	}
}

// unnamedNICs are the links the unnamed NICs' file leaves unaddressed: a physical NIC (deviceNICs:
// the file's Kind=!*, a NIC enslaved to another link left out, its master's), a kernel's name, and
// a MAC no role claims — the seed's .link files and `network attach`'s record name a NIC
// whose rename failed or awaits its reboot, which `network attach` would refuse or repeat (the
// role's line tells it). A claim that does not read lists none, logged.
func (h *Hostd) unnamedNICs(f netFiles, links []ipLink) []UnnamedNIC {
	claimed := map[string]bool{}
	seeded, err := seedLinks(f.etc, f.name)
	attached, aerr := readAttached(h.O.Dir)
	nics, nerr := deviceNICs(cmp.Or(h.SysNet, sysNetDir))
	if err = errors.Join(err, aerr, nerr); err != nil {
		h.logUnnamed(err)
		return nil
	}
	h.unnamedLogged.Store("") // listed: the next error is logged, even one logged before
	for _, l := range seeded {
		claimed[strings.ToLower(l.MAC)] = true
	}
	for _, a := range attached {
		claimed[strings.ToLower(a.MAC)] = true
	}
	physical := map[string]bool{}
	for _, n := range nics {
		physical[n.Name] = true
	}
	var out []UnnamedNIC
	for _, l := range links {
		if physical[l.Name] && kernelNICName(l.Name) && !claimed[strings.ToLower(l.MAC)] {
			out = append(out, UnnamedNIC{Name: l.Name, MAC: l.MAC, Addresses: append([]string{}, l.global()...)})
		}
	}
	return out
}

// seedMatch is the [Match] setting of the primary interface's networkd files: the one the VM's
// cloud-config wrote for its network (staticUnit), which names the NIC as the seed named it — the
// primary's role, or every NIC's for a VM whose release named none when it was made — whatever the
// release running now declares. Without that file, the role the seed named its only NIC (one
// .link), else every NIC: of several, which one the seed made primary is not known. A file that
// does not read (but for its absence) is an error, never every NIC.
func seedMatch(networkd, name string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(networkd, staticUnit(name)))
	if errors.Is(err, os.ErrNotExist) {
		links, err := seedLinks(networkd, name)
		if err != nil {
			return "", fmt.Errorf("the VM's cloud-config's NIC names: %w", err)
		}
		if len(links) == 1 {
			for role := range links {
				return "Name=" + role, nil
			}
		}
		return everyNIC, nil
	}
	if err != nil {
		return "", fmt.Errorf("the VM's cloud-config's network: %w", err)
	}
	inMatch := false
	for _, line := range strings.Split(string(raw), "\n") {
		switch line = strings.TrimSpace(line); {
		case strings.HasPrefix(line, "["):
			inMatch = line == "[Match]"
		case inMatch && strings.HasPrefix(line, "Name="):
			return line, nil
		}
	}
	return everyNIC, nil
}

// networkdDir holds the VM's networkd files, the seed's .link ones among them; tests move it.
var networkdDir = "/etc/systemd/network"

// roleNamed reports whether a NIC of the VM is named role now, as the seed's .link files or
// `network attach`'s name them.
func roleNamed(role string) bool {
	_, err := os.Stat(filepath.Join(sysNetDir, role))
	return err == nil
}

// networkSections is a .network file's sections after [Match]: c's addressing and DNS servers.
// A gateway outside its address's prefix (an IPv4 /31 or /32, an IPv6 /127 or /128) is reached
// on the link: a route of its own says so. An IPv6 link-local gateway is on the link already.
func networkSections(c NetConfig) string { return networkSectionsAt(c, 0) }

// networkSectionsAt is networkSections with the IPv4 routes, static or DHCP's, at metric (0:
// networkd's own): the default one and the address's subnet, which would else win over another
// uplink's on the same network. The IPv6 ones keep their own: an uplink carries IPv4 alone.
func networkSectionsAt(c NetConfig, metric int) string {
	var b strings.Builder
	b.WriteString("[Network]\n")
	var onLink []string
	ranked := ""
	gateway := func(addr, gw string) {
		if gw == "" {
			return
		}
		p, _ := netip.ParsePrefix(addr)
		g, _ := netip.ParseAddr(gw)
		if metric != 0 && g.Is4() {
			ranked = fmt.Sprintf("\n[Route]\nGateway=%s\nMetric=%d\n", gw, metric)
			if netOnLink(p, g) && !g.IsLinkLocalUnicast() {
				ranked += "GatewayOnLink=yes\n"
			}
			return
		}
		if netOnLink(p, g) && !g.IsLinkLocalUnicast() {
			onLink = append(onLink, gw)
			return
		}
		fmt.Fprintf(&b, "Gateway=%s\n", gw)
	}
	switch {
	case c.Mode == "static":
		if metric == 0 {
			fmt.Fprintf(&b, "Address=%s\n", c.Address)
		}
		gateway(c.Address, c.Gateway)
		if metric != 0 {
			ranked = fmt.Sprintf("\n[Address]\nAddress=%s\nRouteMetric=%d\n", c.Address, metric) + ranked
		}
	case c.IPv6:
		b.WriteString("DHCP=yes\n")
	default:
		b.WriteString("DHCP=ipv4\n")
	}
	if !c.IPv6 {
		b.WriteString("LinkLocalAddressing=no\nIPv6AcceptRA=no\n")
	}
	if c.Address6 != "" {
		fmt.Fprintf(&b, "Address=%s\n", c.Address6)
		gateway(c.Address6, c.Gateway6)
	}
	for _, d := range c.DNS {
		fmt.Fprintf(&b, "DNS=%s\n", d)
	}
	// The servers given replace those of DHCP (v4 and v6) and of router advertisements: networkd
	// would add them.
	if ranks := metric != 0 && c.Mode != "static"; len(c.DNS) > 0 || ranks {
		b.WriteString("\n[DHCPv4]\n")
		if len(c.DNS) > 0 {
			b.WriteString("UseDNS=no\n")
		}
		if ranks {
			fmt.Fprintf(&b, "RouteMetric=%d\n", metric)
		}
	}
	// With DHCP and IPv6, the DHCPv6 client starts at once, not only once a router advertisement
	// sets its managed flag: the clouds (AWS, Azure, Google Cloud) give the address by DHCPv6.
	dhcp6 := c.IPv6 && c.Mode != "static"
	if len(c.DNS) > 0 || dhcp6 {
		b.WriteString("\n[DHCPv6]\n")
		if dhcp6 {
			b.WriteString("WithoutRA=solicit\n")
		}
		if len(c.DNS) > 0 {
			b.WriteString("UseDNS=no\n")
		}
	}
	if len(c.DNS) > 0 {
		b.WriteString("\n[IPv6AcceptRA]\nUseDNS=no\n")
	}
	b.WriteString(ranked)
	for _, g := range onLink {
		fmt.Fprintf(&b, "\n[Route]\nGateway=%s\nGatewayOnLink=yes\n", g)
	}
	return b.String()
}

// netOnLink reports whether the gateway g is outside the address's prefix p: reached on the link,
// which validNet takes for a /31 or /32 only.
func netOnLink(p netip.Prefix, g netip.Addr) bool { return !p.Masked().Contains(g) }

// hostAddr parses an address a VM may use as its own, its gateway or a DNS server: no zone, and
// unicast (not loopback, link-local, multicast, unspecified or 240.0.0.0/4).
func hostAddr(field, v string, v6 bool) (netip.Addr, error) {
	a, err := netip.ParseAddr(v)
	switch {
	case err != nil:
		return a, fmt.Errorf("%s %q is not an IP address", field, v)
	case a.Zone() != "":
		return a, fmt.Errorf("%s %q carries an interface zone", field, v)
	case !a.Is4() && !v6:
		return a, fmt.Errorf("%s %q is not an IPv4 address", field, v)
	case a.IsLoopback(), a.IsMulticast(), a.IsUnspecified(), a.IsLinkLocalUnicast(),
		a.Is4() && netip.MustParsePrefix("240.0.0.0/4").Contains(a):
		return a, fmt.Errorf("%s %s is not an address a host uses", field, v)
	}
	return a, nil
}

// validNet checks c and returns it in canonical form. The static mode's address is IPv4; an IPv6
// address beside it, in either mode, is checked by validNet6; DNS servers may be either. Every
// IPv6 setting needs IPv6 on. A static
// address up to /30 is neither its subnet's network nor broadcast address, and its gateway is in
// its subnet; /31 and /32 reach their gateway on the link.
func validNet(c NetConfig) (NetConfig, error) {
	out := NetConfig{Mode: c.Mode}
	switch c.Mode {
	case "dhcp":
		if c.Address != "" || c.Gateway != "" {
			return out, errors.New("an address and a gateway are for the static mode")
		}
	case "static":
		p, err := netip.ParsePrefix(c.Address)
		if err != nil {
			return out, fmt.Errorf("address %q is not an address with its prefix (192.0.2.10/24)", c.Address)
		}
		a, err := hostAddr("address", p.Addr().String(), false)
		if err != nil {
			return out, err
		}
		if p.Bits() < 1 {
			return out, fmt.Errorf("address %s: the prefix is from 1 to 32", c.Address)
		}
		subnet := p.Masked()
		if p.Bits() <= 30 {
			bcast := subnet.Addr().As4()
			for i := p.Bits(); i < 32; i++ {
				bcast[i/8] |= 1 << (7 - i%8)
			}
			if a == subnet.Addr() {
				return out, fmt.Errorf("address %s is the network address of %s", c.Address, subnet)
			}
			if a == netip.AddrFrom4(bcast) {
				return out, fmt.Errorf("address %s is the broadcast address of %s", c.Address, subnet)
			}
		}
		out.Address = p.String()
		if c.Gateway != "" {
			g, err := hostAddr("gateway", c.Gateway, false)
			if err != nil {
				return out, err
			}
			if g == a {
				return out, fmt.Errorf("gateway %s is the VM's own address", g)
			}
			if p.Bits() <= 30 && netOnLink(p, g) {
				return out, fmt.Errorf("gateway %s is outside %s: nothing would route past the link", g, subnet)
			}
			out.Gateway = g.String()
		}
	default:
		return out, fmt.Errorf("mode %q: dhcp or static", c.Mode)
	}
	out.IPv6 = c.IPv6
	if !c.IPv6 && (c.Address6 != "" || c.Gateway6 != "") {
		return out, errors.New("address6 and gateway6 are for IPv6, which is off: turn it on (ipv6)")
	}
	var err error
	if out.Address6, out.Gateway6, err = validNet6(c.Address6, c.Gateway6); err != nil {
		return out, err
	}
	for _, d := range c.DNS {
		a, err := hostAddr("DNS server", strings.TrimSpace(d), true)
		if err != nil {
			return out, err
		}
		if a.Is6() && !c.IPv6 {
			return out, fmt.Errorf("DNS server %s is IPv6, which is off: turn it on (ipv6)", a)
		}
		if !slices.Contains(out.DNS, a.String()) {
			out.DNS = append(out.DNS, a.String())
		}
	}
	if len(out.DNS) > maxDNS {
		return out, fmt.Errorf("%d DNS servers: at most %d", len(out.DNS), maxDNS)
	}
	return out, nil
}

// validNet6 checks a static IPv6 address and its gateway, both optional, and returns them in
// canonical form. The address is a global or unique local unicast address with a prefix of 1 to
// 128 and, up to /126, not its subnet's anycast address (all zeros after the prefix). The gateway
// is link-local (on the link whatever the prefix) or in the address's subnet; /127 and /128 reach
// any gateway on the link. A gateway alone is refused: router advertisements give one with the
// address they give.
func validNet6(address, gateway string) (string, string, error) {
	if address == "" {
		if gateway != "" {
			return "", "", errors.New("gateway6 is for a static IPv6 address (address6): without one, the router advertisements give the gateway")
		}
		return "", "", nil
	}
	p, err := netip.ParsePrefix(address)
	if err != nil || !p.Addr().Is6() || p.Addr().Is4In6() {
		return "", "", fmt.Errorf("address6 %q is not an IPv6 address with its prefix (2001:db8::10/64)", address)
	}
	a, err := hostAddr("address6", p.Addr().String(), true)
	if err != nil {
		return "", "", err
	}
	if p.Bits() < 1 {
		return "", "", fmt.Errorf("address6 %s: the prefix is from 1 to 128", address)
	}
	subnet := p.Masked()
	if p.Bits() <= 126 && a == subnet.Addr() {
		return "", "", fmt.Errorf("address6 %s is the subnet-router anycast address of %s", address, subnet)
	}
	if gateway == "" {
		return p.String(), "", nil
	}
	g, err := netip.ParseAddr(gateway)
	switch {
	case err != nil:
		return "", "", fmt.Errorf("gateway6 %q is not an IP address", gateway)
	case g.Zone() != "":
		return "", "", fmt.Errorf("gateway6 %q carries an interface zone", gateway)
	case !g.Is6() || g.Is4In6():
		return "", "", fmt.Errorf("gateway6 %q is not an IPv6 address", gateway)
	case !g.IsLinkLocalUnicast():
		if _, err := hostAddr("gateway6", gateway, true); err != nil {
			return "", "", err
		}
		if p.Bits() <= 126 && netOnLink(p, g) {
			return "", "", fmt.Errorf("gateway6 %s is outside %s: nothing would route past the link (a link-local gateway, fe80::…, is on any link)", g, subnet)
		}
	}
	if g == a {
		return "", "", fmt.Errorf("gateway6 %s is the VM's own address", g)
	}
	return p.String(), g.String(), nil
}

// validRoleNet checks a secondary NIC's c and returns it in canonical form: dhcp, static with an
// IPv4 address (checked as the primary's), or none (the link up, no address) — never a gateway,
// IPv6 or DNS servers, which are the primary's.
func validRoleNet(c NetConfig) (NetConfig, error) {
	if c.Gateway != "" || c.IPv6 || c.Address6 != "" || c.Gateway6 != "" || len(c.DNS) > 0 {
		return NetConfig{}, errors.New("a gateway, IPv6 and DNS servers are the primary NIC's (without a role): a secondary NIC carries none of them")
	}
	switch c.Mode {
	case IfaceDHCP, IfaceNone:
		if c.Address != "" {
			return NetConfig{}, errors.New("an address is for the static mode")
		}
		return NetConfig{Mode: c.Mode}, nil
	case IfaceStatic:
		if c.Address == "" {
			return NetConfig{}, errors.New("the static mode needs an address")
		}
		return validNet(NetConfig{Mode: c.Mode, Address: c.Address})
	}
	return NetConfig{}, fmt.Errorf("mode %q: dhcp, static or none", c.Mode)
}

// hasUplinks reports whether the release has uplinks (host.uplinks).
func hasUplinks(s *spec.Spec) bool { return s.Host != nil && s.Host.Uplinks != nil }

// secondaryNICs are the release's secondary NIC roles (host.interfaces), in order, and its primary:
// those networkd addresses, its bridges among them, so no uplink (host.uplinks), which is
// NetworkManager's, and no port of a bridge, which has no address.
func secondaryNICs(s *spec.Spec) ([]string, string) {
	var roles []string
	primary := ""
	if s.Host == nil {
		return nil, ""
	}
	for _, k := range slices.Sorted(maps.Keys(s.Host.Interfaces)) {
		switch i := s.Host.Interfaces[k]; {
		case i.Bridge():
			roles = append(roles, k)
		case !i.NIC() || s.Host.BridgeOf(k) != "":
		case i.Primary:
			primary = k
		case s.Host.IsUplink(k):
		default:
			roles = append(roles, k)
		}
	}
	return roles, primary
}

// revertSecs checks the window asked for: nil is the default.
func revertSecs(v *int) (int, error) {
	if v == nil {
		return defaultRevertSecs, nil
	}
	if s := *v; s != 0 && (s < minRevertSecs || s > maxRevertSecs) {
		return 0, fmt.Errorf("revert_secs %d: 0 (no revert) or %d to %d", s, minRevertSecs, maxRevertSecs)
	}
	return *v, nil
}

// addressing reports whether going from cur to next may move the VM: a DNS change alone cannot.
// From no override, any change may (the lease or the cloud-config's address may differ).
func addressing(cur *NetConfig, next NetConfig) bool {
	return cur == nil || cur.Mode != next.Mode || cur.Address != next.Address || cur.Gateway != next.Gateway ||
		cur.IPv6 != next.IPv6 || cur.Address6 != next.Address6 || cur.Gateway6 != next.Gateway6
}

// NetBoot renders the overrides of the install in dir, of a release whose secondary NICs are
// roles, for the boot, before networkd starts: a change still awaiting confirmation is undone
// first, as a reboot inside its window means it was never confirmed. The primary's comes last, so
// the banner it writes tells the secondaries' as recorded. host's uplinks run in the mode recorded
// (UplinksFile), before NetworkManager starts too.
func NetBoot(name, ctl, dir string, roles []string, host *spec.Host, log io.Writer) error {
	f := newNetFiles(name, ctl, dir, "", "", "", roles)
	mode, err := readUplinkMode(dir, host)
	f.rank, f.host = kairos.RankPrimary(host, mode, false), host
	_, radios := renderRadioRanks(nmRunConfDir, name, host, mode)
	errs := []error{err, renderUplinkProfiles(nmRunDir, name, host, mode), radios}
	for _, r := range roles {
		errs = append(errs, f.forRole(r).boot(log))
	}
	return errors.Join(append(errs, f.boot(log))...)
}

func (f netFiles) boot(log io.Writer) error {
	st, err := f.read()
	if err != nil {
		// Unreadable, it sets nothing: the cloud-config's settings bring the VM up.
		return errors.Join(fmt.Errorf("%s: %w (the cloud-config's settings apply)", f.what(), err), f.render(nil))
	}
	reverted := st.Pending != nil
	if reverted {
		// The daemon's start journals it.
		if e, ok := revertedEvent(f.role, rebootedUnconfirmed); ok {
			if err := markSettled(f.dir, settlementOf(f.role, st.Pending.ID, e)); err != nil {
				fmt.Fprintf(log, "how the change ends is not recorded: %v\n", err)
			}
		}
		fmt.Fprintf(log, "the network change awaiting confirmation was not confirmed before the reboot: the settings before it come back\n")
		st = netState{Config: st.Pending.Previous}
		if err := f.write(st); err != nil {
			return errors.Join(err, f.render(nil))
		}
	}
	if f.role == "" && f.matchErr != nil && st.Config != nil && reverted {
		// The settings before the change cannot be rendered (which NIC is not known), and the
		// file left is the change's, never confirmed: it goes, and the cloud-config's settings
		// apply; the banner says so.
		fmt.Fprintf(log, "%s: %v: the change never confirmed is undone, its file removed: the cloud-config's settings apply\n", f.what(), f.matchErr)
		return f.render(nil)
	}
	if f.role == "" && f.matchErr != nil && st.Config != nil {
		// Which NIC the override matches is not known: the file the last boot rendered is left as
		// it is, neither dropped nor matching every NIC, and the banner says so.
		fmt.Fprintf(log, "%s: %v: its file is left as an earlier boot rendered it\n", f.what(), f.matchErr)
		return f.writeBanner()
	}
	return f.render(st.Config)
}

// primaryLink is the primary link, of the VM's IPv4 default routes rs (by metric, as `ip` lists
// them) and its links ls; "" when there is none. It is the link named by the primary's role, the
// seed's, else the release's (a seed that does not tell its own), whatever link holds the default
// route, or none does. Where no link is named so, it is a wired one — a NIC, or the bond or bridge
// of one: the first default route's on one, else the first that is no port of another — and only
// without one the first default route's link; never one that plays another role of the release.
func (h *Hostd) primaryLink(rs []ipRoute, ls []ipLink) string {
	_, release := secondaryNICs(h.R.Spec)
	seed, _ := strings.CutPrefix(h.netFiles().primaryMatch, "Name=")
	for _, role := range []string{seed, release} {
		if role != "" && slices.ContainsFunc(ls, func(l ipLink) bool { return l.Name == role }) {
			return role
		}
	}
	other := map[string]bool{"": true}
	if h.R.Spec.Host != nil {
		for role, i := range h.R.Spec.Host.Interfaces {
			if !i.Primary {
				other[i.DeviceName(role)] = true
			}
		}
	}
	modem := h.hasModem()
	for _, r := range rs {
		for _, n := range r.hops() {
			if _, is := spec.ModemLink(n.Dev); is && modem {
				other[n.Dev] = true // a modem's, whose traffic may go by a link not named after its role
			}
		}
	}
	wired := func(n string) bool {
		return !other[n] && (kernelNICName(n) || slices.ContainsFunc(ls, func(l ipLink) bool { return l.Master == n && kernelNICName(l.Name) }))
	}
	first := "" // the first default route's link, wired or not
	for _, r := range rs {
		for _, n := range r.hops() {
			if wired(n.Dev) {
				return n.Dev
			}
			if first == "" && !other[n.Dev] {
				first = n.Dev
			}
		}
	}
	for _, l := range ls {
		if wired(l.Name) && l.Master == "" {
			return l.Name
		}
	}
	return first
}

// defaultRoutes are the main table's default routes of family ("-4" or "-6"), by metric: none is
// an answer, not an error.
func (h *Hostd) defaultRoutes(ctx context.Context, family string) ([]ipRoute, error) {
	args, what := []string{"ip", "-j", "route", "show", "default"}, "ip route"
	if family == "-6" {
		args, what = []string{"ip", "-6", "-j", "route", "show", "default"}, "ip -6 route"
	}
	out, err := h.Host.Run(ctx, Cmd{Args: args})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	var rs []ipRoute
	if err := json.Unmarshal(out, &rs); err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	return rs, nil
}

// routesAndLinks are what primaryLink reads: the IPv4 default routes and the links (none when `ip`
// prints links in a form that does not decode: the routes alone then tell the primary).
func (h *Hostd) routesAndLinks(ctx context.Context) ([]ipRoute, []ipLink, error) {
	rs, err := h.defaultRoutes(ctx, "-4")
	if err != nil {
		return nil, nil, err
	}
	out, err := h.Host.Run(ctx, Cmd{Args: []string{"ip", "-j", "address", "show"}})
	if err != nil {
		return nil, nil, fmt.Errorf("ip address: %w", err)
	}
	var ls []ipLink
	_ = json.Unmarshal(out, &ls)
	return rs, ls, nil
}

// gatewaysOn are the gateways of rs on the link dev, in order, each once.
func gatewaysOn(rs []ipRoute, dev string) []string {
	var out []string
	for _, r := range rs {
		for _, n := range r.hops() {
			if n.Gateway != "" && n.Dev == dev && !slices.Contains(out, n.Gateway) {
				out = append(out, n.Gateway)
			}
		}
	}
	return out
}

// netLive reads the network the VM runs: the primary link (primaryLink), its addresses, the
// gateway of its own default route (none without one, whatever another link's), the DNS servers.
func (h *Hostd) netLive(ctx context.Context) (NetLive, error) { return h.netLiveOn(ctx, "") }

// netLiveOn is netLive on the interface iface (empty: the primary link), whose Interface is
// empty when no link is named so.
func (h *Hostd) netLiveOn(ctx context.Context, iface string) (NetLive, error) {
	live := NetLive{Addresses: []string{}, DNS: []string{}}
	rs, ls, err := h.routesAndLinks(ctx)
	if err != nil {
		return live, err
	}
	if iface == "" {
		live.Interface = h.primaryLink(rs, ls)
	} else if slices.ContainsFunc(ls, func(l ipLink) bool { return l.Name == iface }) {
		live.Interface = iface
	}
	if gws := gatewaysOn(rs, live.Interface); len(gws) > 0 {
		live.Gateway = gws[0]
	}
	// The IPv6 default routes on that interface, static or advertised: none where IPv6 is off.
	if rs6, err := h.defaultRoutes(ctx, "-6"); err == nil {
		live.Gateways6 = gatewaysOn(rs6, live.Interface)
	}
	for _, l := range ls {
		if l.Name != live.Interface {
			continue
		}
		live.MAC = l.MAC
		live.Addresses = append(live.Addresses, l.global()...)
	}
	if out, err := h.Host.Run(ctx, Cmd{Args: []string{"resolvectl", "dns"}}); err == nil {
		live.DNS = parseResolvectl(string(out), live.Interface)
	}
	return live, nil
}

// links are the VM's links as `ip -j address show` prints them.
func (h *Hostd) links(ctx context.Context) ([]ipLink, error) {
	out, err := h.Host.Run(ctx, Cmd{Args: []string{"ip", "-j", "address", "show"}})
	if err != nil {
		return nil, fmt.Errorf("ip address: %w", err)
	}
	var ls []ipLink
	if err := json.Unmarshal(out, &ls); err != nil {
		return nil, fmt.Errorf("ip address: %w", err)
	}
	return ls, nil
}

// ipRoute and ipLink are what `ip -j` prints of a route and of a link.
type ipRoute struct {
	Dst string `json:"dst"`
	// Type is empty for a route to somewhere; "unreachable" is one to nowhere.
	Type   string `json:"type"`
	Metric int    `json:"metric"`
	ipHop
	// Nexthops are a multipath route's, which has no gateway of its own: the kernel merges IPv6
	// default routes of one metric (a static one and an advertised one) into one.
	Nexthops []ipHop `json:"nexthops"`
}

// hops are r's next hops: its own, or a multipath route's.
func (r ipRoute) hops() []ipHop { return append([]ipHop{r.ipHop}, r.Nexthops...) }

// ipHop is a route's next hop.
type ipHop struct {
	Gateway string `json:"gateway"`
	Dev     string `json:"dev"`
}

type ipLink struct {
	Name string `json:"ifname"`
	MAC  string `json:"address"`
	// Master is the bond or bridge the link is a port of; empty: none.
	Master string `json:"master"`
	// OperState is UP for a link that carries traffic: a NIC whose cable is in.
	OperState string `json:"operstate"`
	Addrs     []struct {
		Family string `json:"family"`
		Local  string `json:"local"`
		Prefix int    `json:"prefixlen"`
		Scope  string `json:"scope"`
		// An IPv6 address is tentative until duplicate address detection passes; dadfailed when
		// another host has it.
		Tentative bool `json:"tentative"`
		DADFailed bool `json:"dadfailed"`
	} `json:"addr_info"`
}

// global is the link's global IPv4 and IPv6 addresses, with their prefix: an IPv6 address
// another host has, or not yet checked for one, is not the link's.
func (l ipLink) global() []string {
	var out []string
	for _, a := range l.Addrs {
		if (a.Family == "inet" || a.Family == "inet6") && a.Scope == "global" && a.Local != "" && !a.Tentative && !a.DADFailed {
			out = append(out, fmt.Sprintf("%s/%d", a.Local, a.Prefix))
		}
	}
	return out
}

// parseResolvectl reads `resolvectl dns`: the interface's servers, else the global ones.
func parseResolvectl(out, iface string) []string {
	links, global := resolvectlLinks(out)
	if link := links[iface]; len(link) > 0 {
		return link
	}
	return append([]string{}, global...)
}

// resolvectlLinks reads `resolvectl dns` or `resolvectl domain`: each link's values by its name, and
// the global ones. A list past its line's width goes on on the next, without a head.
func resolvectlLinks(out string) (links map[string][]string, global []string) {
	links = map[string][]string{}
	name, in := "", false // the list read: a link's, or the global one
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "Global:"); ok {
			name, in, line = "", true, rest
		} else if strings.HasPrefix(line, "Link ") {
			head, rest, ok := strings.Cut(line, "):")
			if _, name, in = strings.Cut(head, "("); !ok || !in {
				in = false
				continue
			}
			links[name], line = []string{}, rest
		}
		switch {
		case !in:
		case name == "":
			global = append(global, strings.Fields(line)...)
		default:
			links[name] = append(links[name], strings.Fields(line)...)
		}
	}
	return links, global
}

// netApply renders f's c (nil: the cloud-config's settings) and the banner, has networkd reload
// and reconfigure iface, then, for static addresses (IPv4, IPv6 or both), waits for them and their
// default routes to reach iface: a change networkd took but did not apply is an error, as is an
// IPv6 address another host has. They are read on iface (a secondary's on its own link), whatever
// link holds the VM's preferred default route.
func (h *Hostd) netApply(ctx context.Context, f netFiles, c *NetConfig, iface string) error {
	f.rank = h.primaryRank() // f may be a window's, armed before the rank changed
	if f.role == "" && c == nil && f.rank.Unreachable {
		// Refused before the file that keeps the traffic off the primary goes.
		if _, content, err := f.lastResort(); content == "" {
			return errors.Join(fmt.Errorf("nothing would keep the traffic off the primary NIC while the uplinks run in %s: `%s uplinks auto` first", h.mode(), f.ctl), err)
		}
	}
	if err := f.renderOverride(c); err != nil {
		return err
	}
	if f.role == "" {
		// The network changes all the same: the cloud-config's own file then applies, unranked.
		if err := f.renderLastResort(); err != nil {
			if c == nil && f.rank.Unreachable {
				return err
			}
			h.O.logf("the primary NIC's default route is not ranked among the uplinks': %v", err)
		}
	}
	if _, err := h.Host.Run(ctx, Cmd{Args: []string{"networkctl", "reload"}}); err != nil {
		return fmt.Errorf("networkctl reload: %w", err)
	}
	if iface != "" {
		if _, err := h.Host.Run(ctx, Cmd{Args: []string{"networkctl", "reconfigure", iface}}); err != nil {
			h.O.logf("networkctl reconfigure %s: %v", iface, err)
		}
	}
	h.reloadBanner(ctx)
	if c == nil || c.Mode != "static" && c.Address6 == "" {
		return nil
	}
	var want []string // the static addresses, IPv4 then IPv6
	if c.Mode == "static" {
		want = append(want, c.Address)
	}
	if c.Address6 != "" {
		want = append(want, c.Address6)
	}
	deadline := time.Now().Add(netVerifySecs * h.unit())
	for {
		live, err := h.netLiveOn(ctx, cmp.Or(f.role, iface))
		if err == nil {
			// missing is the first static setting the link does not run: an address (an IPv6
			// one only once duplicate address detection passed), then a default route.
			missing := ""
			for _, a := range want {
				w, _ := netip.ParsePrefix(a)
				if !slices.ContainsFunc(live.Addresses, func(s string) bool {
					p, err := netip.ParsePrefix(s)
					return err == nil && p == w
				}) {
					missing = "the address " + a
					break
				}
			}
			switch {
			case missing != "":
			case c.Gateway != "" && live.Gateway != c.Gateway:
				missing = "the default route via " + c.Gateway
			case c.Gateway6 != "" && !slices.Contains(live.Gateways6, c.Gateway6):
				missing = "the IPv6 default route via " + c.Gateway6
			}
			if missing == "" {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%s did not reach the interface within %d s: networkd did not apply the change", missing, netVerifySecs)
			}
		} else if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(h.unit() / 2):
		}
	}
}

// reloadBanner has the console's login screen show the banner again.
func (h *Hostd) reloadBanner(ctx context.Context) error {
	_, err := h.Host.Run(ctx, Cmd{Args: []string{"agetty", "--reload"}})
	if err != nil {
		h.O.logf("agetty --reload: %v", err)
	}
	return err
}

// stopper is an armed timer: Stop disarms it.
type stopper interface{ Stop() bool }

// netRevert is one owner's armed revert (a NIC's, by role, or SSH's sources', sshOwner): its timer, and whether it fired (its function may still
// wait for netMu).
type netRevert struct {
	timer stopper
	fired atomic.Bool
	// why is what the undo is for (notConfirmed: a window's end): a confirmation refused names it;
	// undo is the undo itself, which a later change may run first (setSSHAllow).
	why  string
	undo func(context.Context) error
}

// endedBy is how a confirmation refused names what ended the change: its armed undo's why.
func (a *netRevert) endedBy() string {
	switch {
	case a == nil || a.why == notConfirmed:
		return "the change's window ended"
	case a.why == revertAsked, strings.HasPrefix(a.why, revertAskedApp):
		return "a revert was asked"
	case a.why == notApplied:
		return "the change could not be applied"
	case a.why == restartedUnconfirmed:
		return "the host daemon restarted inside the window"
	}
	return "the change is being undone (" + a.why + ")"
}

// notConfirmed is the why of a window's end; restartedUnconfirmed that of a change the daemon's
// start finds still awaiting confirmation.
const (
	notConfirmed         = "not confirmed in time"
	restartedUnconfirmed = "the host daemon restarted before it was confirmed"
	revertAsked          = "asked" // `… revert`
	rebootedUnconfirmed  = "the VM restarted before it was confirmed"
	revertAskedApp       = "asked through the app socket by " // and the service
	notApplied           = "it could not be applied"          // a change's restore
)

// armTimer runs f after d: afterFunc's, else time.AfterFunc.
func (h *Hostd) armTimer(d time.Duration, f func()) stopper {
	if h.afterFunc != nil {
		return h.afterFunc(d, f)
	}
	return time.AfterFunc(d, f)
}

func (h *Hostd) unit() time.Duration {
	if h.Unit == 0 {
		return time.Second
	}
	return h.Unit
}

// armRevert runs undo of owner's change (a NIC's role, empty the primary's; or sshOwner) at deadline, as attempt (1 for a window's end); when undo fails, it is tried
// again every revertRetrySecs, revertAttempts times in all: the VM may be unreachable until it
// succeeds. A later change of the same owner disarms it (netDisarm); another owner's revert stays
// armed. netMu is held.
func (h *Hostd) armRevert(owner string, deadline time.Time, attempt int, why string, undo func(context.Context) error) {
	h.netDisarm(owner)
	a := &netRevert{}
	// A retry is armed past the window's end: a confirmation from now on comes too late.
	a.fired.Store(attempt > 1)
	a.why, a.undo = why, undo
	if h.netReverts == nil {
		h.netReverts = map[string]*netRevert{}
	}
	h.netReverts[owner] = a
	// The timer's function waits for netMu, which the caller holds until a.timer is set.
	a.timer = h.armTimer(time.Until(deadline), func() {
		a.fired.Store(true) // a confirmation from now on comes too late
		h.netMu.Lock()
		defer h.netMu.Unlock()
		if h.netReverts[owner] != a {
			return // disarmed while this waited for the lock
		}
		delete(h.netReverts, owner)
		_ = h.undo(owner, attempt, why, undo)
	})
}

// undo runs undo now, as attempt; when it fails, armRevert tries it again. netMu is held.
func (h *Hostd) undo(owner string, attempt int, why string, undo func(context.Context) error) error {
	change := "network change"
	if owner == sshOwner {
		change = "change of SSH's sources"
	}
	ends, journaled := revertedEvent(owner, why)
	if id, err := h.pendingID(owner); journaled && err == nil && id != "" {
		h.settling(owner, id, ends)
	}
	err := undo(h.ctx)
	switch {
	case errors.Is(err, errNothingToUndo):
		h.O.logf("%s (%s): %v", change, why, err)
		return nil
	case err == nil:
		h.O.logf("%s undone: %s", change, why)
		h.settled(owner)
	case h.ctx.Err() != nil:
		h.O.logf("undoing the %s (%s): %v; the daemon stops: its start undoes it", change, why, err)
	case attempt < revertAttempts:
		h.O.logf("undoing the %s (%s, attempt %d of %d): %v; trying again in %d s", change, why, attempt, revertAttempts, err, revertRetrySecs)
		h.armRevert(owner, time.Now().Add(revertRetrySecs*h.unit()), attempt+1, why, undo)
	default:
		h.O.logf("undoing the %s (%s): %v; given up after %d attempts", change, why, err, revertAttempts)
		// The window ended: a confirmation still comes too late, and tries the undo again.
		gaveUp := &netRevert{timer: stoppedTimer{}, why: why, undo: undo}
		gaveUp.fired.Store(true)
		if h.netReverts == nil {
			h.netReverts = map[string]*netRevert{}
		}
		h.netReverts[owner] = gaveUp
	}
	return err
}

// stoppedTimer is the timer of a revert that gave up: nothing left to stop.
type stoppedTimer struct{}

func (stoppedTimer) Stop() bool { return false }

// netDisarm stops owner role's armed revert (a NIC's, or sshOwner), one whose timer already fired included. netMu is held.
func (h *Hostd) netDisarm(role string) {
	if a := h.netReverts[role]; a != nil {
		a.timer.Stop()
		delete(h.netReverts, role)
	}
}

// revertWindow undoes the change awaiting confirmation in the window id: the settings before it are
// recorded, then rendered and applied. Once recorded, a later attempt renders and applies the state
// again; with no change awaiting confirmation (id "" included), it applies the record as it reads.
// Every attempt applies on iface, the interface the change was applied on as it was armed (its
// record's, which the first attempt clears); empty is the live one's (netIface). netMu is held.
func (h *Hostd) revertWindow(f netFiles, id, iface string) func(context.Context) error {
	return func(ctx context.Context) error {
		st, err := f.read()
		if err != nil {
			return err
		}
		if st.Pending != nil {
			if st.Pending.ID != id {
				return nil // another window, which its own timer ends
			}
			st = netState{Config: st.Pending.Previous}
			if err := f.write(st); err != nil {
				return err
			}
		}
		if f.role == "" && f.matchErr != nil && st.Config != nil {
			// Which NIC the settings before the change match is not known: the change's file
			// goes, and the cloud-config's settings apply, as at boot; the banner says so.
			h.O.logf("%s: %v: the change is undone, its file removed: the cloud-config's settings apply", f.what(), f.matchErr)
			return h.netApply(ctx, f, nil, cmp.Or(iface, h.netIface(ctx, f)))
		}
		return h.netApply(ctx, f, st.Config, cmp.Or(iface, h.netIface(ctx, f)))
	}
}

// netIface is the interface f's override applies on: a secondary's role, or the primary link.
func (h *Hostd) netIface(ctx context.Context, f netFiles) string {
	if f.role != "" {
		return f.role
	}
	live, _ := h.netLive(ctx)
	return live.Interface
}

// restore records c (nil: the cloud-config's settings) as the override, with no window, and
// applies it on iface. netMu is held.
func (h *Hostd) restore(f netFiles, c *NetConfig, iface string) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := f.write(netState{Config: c}); err != nil {
			return err
		}
		return h.netApply(ctx, f, c, iface)
	}
}

// NetResume undoes, as the daemon starts, a change still awaiting confirmation: a restart inside
// its window means it was not confirmed.
func (h *Hostd) NetResume() {
	h.netMu.Lock()
	defer h.netMu.Unlock()
	h.netResume()
}

// netResume is NetResume with netMu held.
func (h *Hostd) netResume() {
	h.uplinksResume() // the rank the primary's files are judged by
	for _, f := range h.netFiles().all() {
		st, err := f.read()
		if err != nil {
			h.O.logf("%s: %v", f.what(), err)
			continue
		}
		if st.Pending != nil {
			_ = h.undo(f.role, 1, restartedUnconfirmed, h.revertWindow(f, st.Pending.ID, st.Pending.Interface))
			continue
		}
		// A daemon stopped between recording a change and applying it left networkd on another: the
		// record is applied again, and tried again while it fails (networkd not ready yet), on this
		// NIC's own revert timer.
		if f.role == "" && f.matchErr != nil {
			continue // its file is left as the boot left it (boot), which no record renders
		}
		want := ""
		if st.Config != nil {
			if want, err = f.unit(*st.Config); err != nil {
				h.O.logf("%s: %v", f.what(), err)
				continue
			}
		}
		differs := func(file, want string) bool {
			got, _ := os.ReadFile(file)
			return string(got) != want
		}
		stale := differs(f.overrideUnit(), want)
		if f.role == "" {
			// The first boot renders none: the cloud-config writes its record after the boot's step.
			file, content, err := f.lastResort()
			if err != nil {
				h.O.logf("the primary NIC's default route is not ranked among the uplinks': %v", err)
			}
			stale = stale || err == nil && differs(file, content)
		}
		if stale {
			_ = h.undo(f.role, 1, f.what()+"'s networkd file differed from its record, which is applied again", h.revertWindow(f, "", ""))
		}
	}
}

func (h *Hostd) network(w http.ResponseWriter, r *http.Request) {
	h.netMu.Lock()
	defer h.netMu.Unlock()
	f := h.netFiles()
	st, err := f.read()
	if err != nil {
		replyErr(w, err)
		return
	}
	live, err := h.netLive(r.Context())
	if err != nil {
		replyErr(w, err)
		return
	}
	// The live network and the override answer whatever the record holds: they are what an
	// operator recovers with.
	install, err := f.readInstall()
	if err != nil && h.installNetLogged.Swap(err.Error()) != any(err.Error()) {
		h.O.logf("the install's network is not answered: %v", err)
	}
	n := Network{Live: live, Override: st.Config, Install: install, Source: "dhcp", Hosts: (&Installer{R: h.R, O: h.O}).vmHosts()}
	switch {
	// An override whose file is removed, as which NIC it matches does not read (boot), sets
	// nothing: the cloud-config's settings do.
	case st.Config != nil && (f.matchErr == nil || fileExists(f.overrideUnit())):
		n.Source = "override"
	// The unit sets the network, the record only describes it: without the unit networkd runs
	// the OS's DHCP default, whatever the record says.
	case fileExists(filepath.Join(f.networkd, staticUnit(f.name))):
		n.Source = "install"
	}
	n.Pending = h.pending(f, st)
	var links []ipLink
	_, err = os.Stat(filepath.Join(f.etc, kairos.UnnamedUnit(f.name)))
	unnamed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		h.logUnnamed(err) // it may leave NICs unaddressed: say why none is listed
	}
	if len(f.roles) > 0 || unnamed {
		if links, err = h.links(r.Context()); err != nil && len(f.roles) > 0 {
			replyErr(w, err)
			return
		} else if err != nil {
			// The unnamed NICs alone need them: the rest of the network answers.
			h.logUnnamed(err)
			unnamed = false
		}
	}
	for _, role := range f.roles {
		g := f.forRole(role)
		rst, err := g.read()
		rn := RoleNetwork{Role: role, Addresses: []string{}, Override: rst.Config}
		if err != nil {
			// The rest of the network answers: it is what an operator recovers with.
			rn.Override, rn.Error = nil, err.Error()
		}
		for _, l := range links {
			if l.Name == role {
				rn.MAC, rn.Addresses = l.MAC, append(rn.Addresses, l.global()...)
			}
		}
		n.Roles = append(n.Roles, rn)
		if p := h.pending(g, rst); err == nil && p != nil {
			n.Pending = p
		}
	}
	if unnamed {
		n.Unnamed = h.unnamedNICs(f, links)
	}
	reply(w, http.StatusOK, n)
}

// netChange checks a change of f's override may start (netIdle, and f's record reads and holds no
// change awaiting confirmation). It returns f's state. netMu is held.
func (h *Hostd) netChange(f netFiles) (netState, error) {
	if err := h.netIdle(f); err != nil {
		return netState{}, err
	}
	st, err := f.read()
	if err != nil {
		return st, err
	}
	return st, h.noPending(f, st)
}

// netIdle checks no other NIC holds the network: no reboot scheduled, every NIC's record read
// (one that does not may hold a change awaiting confirmation: its error names the `network
// reset` that drops it, which never waits), and no other NIC's change awaiting confirmation, which
// its own record says (f's own is netChange's to judge). netMu is held.
func (h *Hostd) netIdle(f netFiles) error {
	if err := h.noReboot(); err != nil {
		return err
	}
	// Every record read before any is judged: the one that does not read (f's own included) is the
	// fix to name first.
	var others []netState
	for _, g := range f.all() {
		st, err := g.read()
		if err != nil {
			return err
		}
		others = append(others, st)
	}
	for i, g := range f.all() {
		if g.role == f.role {
			continue
		}
		if err := h.noPending(g, others[i]); err != nil {
			return err
		}
	}
	return nil
}

// nicName names a NIC by its role in a message: empty is the primary.
func nicName(role string) string {
	if role == "" {
		return "the primary NIC"
	}
	return role
}

// noReboot refuses a change once a reboot is scheduled.
func (h *Hostd) noReboot() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rebooting {
		return notNowErr{fail(http.StatusConflict, "a reboot is scheduled"), "wait for the reboot, then run again"}
	}
	return nil
}

// noPending refuses a change while f's NIC's awaits confirmation.
func (h *Hostd) noPending(f netFiles, st netState) error {
	if st.Pending != nil {
		return fail(http.StatusConflict, "%s's network change awaits confirmation: `%s network confirm` keeps it, `%s network revert` undoes it", nicName(f.role), h.R.Ctl(), h.R.Ctl())
	}
	return nil
}

// netSet makes next (nil: the cloud-config's settings) f's override. When it may move the VM and
// secs is not 0, it is recorded as awaiting confirmation, and its window armed, before networkd
// sees it. A change that fails is undone at once. netMu is held.
func (h *Hostd) netSet(f netFiles, cur, next *NetConfig, secs int, arm bool) (netState, error) {
	// A revert of this NIC's still being tried belongs to the change this one replaces: journaled
	// before it.
	h.netDisarm(f.role)
	h.settled(f.role)
	iface := h.netIface(h.ctx, f)
	st := netState{Config: next}
	if arm && secs > 0 {
		st.Pending = &netPending{ID: rand.Text(), Deadline: time.Now().Add(time.Duration(secs) * h.unit()), Previous: cur, Interface: iface}
	}
	if err := f.write(st); err != nil {
		return st, err
	}
	if st.Pending != nil {
		h.armRevert(f.role, st.Pending.Deadline, 1, notConfirmed, h.revertWindow(f, st.Pending.ID, st.Pending.Interface))
	}
	// The daemon's context, not the request's: a client that goes away (its SSH session cut by
	// the change itself) does not make a change that worked fail.
	if err := h.netApply(h.ctx, f, next, iface); err != nil {
		h.netDisarm(f.role)
		if uerr := h.undo(f.role, 1, notApplied, h.restore(f, cur, iface)); uerr != nil {
			return st, fmt.Errorf("%w; restoring the settings before it failed too, and is tried again every %d s: %v", err, revertRetrySecs, uerr)
		}
		return st, fmt.Errorf("%w: the settings before it are back", err)
	}
	return st, nil
}

// dropUnreadable removes f's state file that did not read and applies the cloud-config's
// settings. netMu is held.
func (h *Hostd) dropUnreadable(f netFiles, why error) error {
	h.netDisarm(f.role) // a revert of f's record, which goes
	h.settled(f.role)
	// Applied first, then removed: a drop that fails leaves the record that does not read, so a
	// re-run drops it again.
	if err := h.netApply(h.ctx, f, nil, h.netIface(h.ctx, f)); err != nil {
		return err
	}
	if err := os.Remove(f.state); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	h.O.logf("%s did not read (%v): dropped", f.what(), why)
	return nil
}

// NetAnswer is what the network changes answer.
type NetAnswer struct {
	Message  string      `json:"message"`
	Override *NetConfig  `json:"override"`
	Pending  *NetPending `json:"pending,omitempty"`
}

// networkChanged journals the change action r made of f's override, st being the record it left.
func (h *Hostd) networkChanged(r *http.Request, f netFiles, action string, st netState) {
	e := originOf(r).change(Event{Kind: evNetworkChanged, Target: f.role, Action: action, Reason: netText(st.Config)})
	if st.Pending != nil {
		e.Deadline = &st.Pending.Deadline
	}
	h.change(e, st.Pending == nil, nil)
}

func (h *Hostd) answer(f netFiles, st netState, msg string) NetAnswer {
	return NetAnswer{Message: msg, Override: st.Config, Pending: h.pending(f, st)}
}

// pending is f's state st's change awaiting confirmation, as the API tells it.
func (h *Hostd) pending(f netFiles, st netState) *NetPending {
	p := st.Pending
	if p == nil {
		return nil
	}
	return &NetPending{Role: f.role, Previous: p.Previous, Deadline: p.Deadline, SecsLeft: max(int(time.Until(p.Deadline)/h.unit()), 0)}
}

func (h *Hostd) setNetwork(w http.ResponseWriter, r *http.Request) {
	var req NetRequest
	if err := decodeBody(r, &req); err != nil {
		replyErr(w, err)
		return
	}
	f, err := h.roleFiles(req.Role)
	if err != nil {
		replyErr(w, err)
		return
	}
	if f.role == "" && f.matchErr != nil {
		// Which NIC the override matches is not known: refused before anything changes, naming
		// the file that does not read.
		replyErr(w, refuseAs(http.StatusConflict, fmt.Sprintf("restore the file that does not read (%v), or the VM's cloud-config that writes it, then set the network", f.matchErr),
			"the network override's NIC: %v", f.matchErr))
		return
	}
	if err := h.operatorsLAN(r, f); err != nil {
		replyErr(w, err)
		return
	}
	bridge, lan := f.bridge()
	next := req.NetConfig
	if !lan {
		if next, err = f.valid(next); err != nil {
			replyErr(w, refuseRequest(err))
			return
		}
	}
	secs, err := revertSecs(req.RevertSecs)
	if err != nil {
		replyErr(w, refuseRequest(err))
		return
	}
	h.netMu.Lock()
	defer h.netMu.Unlock()
	cur, err := h.netChange(f)
	if err != nil {
		replyErr(w, err)
		return
	}
	if f.role != "" {
		// The override matches the NIC by the name its role gives it.
		links, err := h.links(r.Context())
		if err != nil {
			replyErr(w, err)
			return
		}
		if !slices.ContainsFunc(links, func(l ipLink) bool { return l.Name == f.role }) {
			replyErr(w, h.unnamedRole(f))
			return
		}
	}
	arm := !lan && addressing(cur.Config, next)
	if lan {
		if next, err = f.lanNext(cur.Config, next); err != nil {
			replyErr(w, refuseRequest(err))
			return
		}
		arm = lanMoves(bridge, cur.Config, &next)
	}
	st, err := h.netSet(f, cur.Config, &next, secs, arm)
	if err != nil {
		replyErr(w, err)
		return
	}
	if !reflect.DeepEqual(cur.Config, st.Config) {
		h.networkChanged(r, f, changeSet, st)
	}
	msg := "applied"
	switch {
	case st.Pending != nil:
		msg = fmt.Sprintf("applied: `%s network confirm` keeps it within %d s, else the settings before it come back", h.R.Ctl(), secs)
	case arm:
		msg = "applied, without a revert window"
	}
	reply(w, http.StatusOK, h.answer(f, st, msg))
}

// unnamedRole is the refusal of an override of f's role, a secondary NIC no NIC of the VM is
// named as, its fix what names one (unnamedRoleHint): from f's networkd directory, the NICs read
// as the install's warning reads them (nicsThere). Every answer is a refusal, with its fix: a hint
// refused (a record that does not decode) is answered as the role's, that refusal's fix kept.
func (h *Hostd) unnamedRole(f netFiles) error {
	hint, err := unnamedRoleHint(f.etc, h.R.Spec.Name, h.R.Ctl(), h.O.Dir, f.role, nicsThere(cmp.Or(h.SysNet, sysNetDir), cmp.Or(h.UdevData, udevDataDir)))
	if r, refused := Refusal(err); refused {
		// A record the hint reads that does not decode: its refusal, with its fix, nothing changed.
		return refuseAs(http.StatusConflict, r.Fix, "role %s: no NIC is named so on this VM: %s", f.role, r.Reason)
	}
	if err != nil {
		// A file the hint reads (a .link file, the attached NICs' record, the kernel's or udev's
		// NIC records) that does not read: the refusal, as the install's warning words it.
		return refuseAs(http.StatusConflict, fmt.Sprintf("restore what does not read (%v), then set its network", err),
			"role %s: no NIC is named so on this VM: what names one is not known (%v)", f.role, err)
	}
	return refuseAs(http.StatusConflict, hint.Fix+", then set its network", "role %s: no NIC is named so on this VM: %s", f.role, hint.Why)
}

// roleHint is why no NIC of the VM is named a role, and the fix that names one.
type roleHint struct{ Why, Fix string }

func (h roleHint) String() string { return h.Why + ": " + h.Fix }

// unnamedRoleHint says why no NIC of the VM is named role, a secondary NIC of project name, and
// what names one, from networkd's directory and the install in dir, there telling whether a NIC
// of a MAC is on the VM: the seed names the role by a MAC no NIC is named by (none of the VM's
// NICs has it, several have, or the one that has it is kept from the name by the device holding
// it: nameFreeHint); the boot's pin
// names it by the MAC and driver it pinned (its .link file's Driver=), its NIC gone or of
// another driver (one NIC no other role names, left alone, is pinned in its place at the next
// boot); the seed names it by its original name, never pinned (its NIC is not the VM's only one
// but those `network attach` recorded at a boot); the seed's .link file names no NIC (restore
// it); `network attach` recorded it, its NIC there and matched by its link (a reboot names it, or a
// boot since the attach did not, the name held or another .link file naming the NIC),
// there and not matched (its driver recorded is not the NIC's: `network attach` again, with the
// NIC there, records it) or not yet (added on the platform); else nothing names it, and `network
// attach` does. The host daemon's refusal and the install's warning both tell it.
func unnamedRoleHint(networkd, name, ctl, dir, role string, there vmNICs) (roleHint, error) {
	links, err := seedLinks(networkd, name)
	if err != nil {
		return roleHint{}, err
	}
	// `network attach` refuses a role the seed names: the NIC its .link file matches names it.
	if link, seeded := links[role]; seeded {
		return seedRoleHint(link, filepath.Join(networkd, kairos.InterfaceLink(name, role)), role, ctl, dir, there)
	}
	nics, err := readAttached(dir)
	if err != nil {
		return roleHint{}, err
	}
	i := slices.IndexFunc(nics, func(n attachedNIC) bool { return n.Role == role })
	if i < 0 {
		return roleHint{"none is recorded for it", fmt.Sprintf("`sudo %s network attach --role %s --mac <its MAC>` records one, named from the next boot: add that NIC on the VM's platform and restart the VM", ctl, role)}, nil
	}
	n := nics[i]
	drivers, err := there.drivers(n.MAC)
	if err != nil {
		return roleHint{}, err
	}
	if len(drivers) == 0 {
		return roleHint{fmt.Sprintf("its NIC (%s) is recorded, and not on this VM yet", n.MAC), "add it on the VM's platform with that MAC and restart the VM"}, nil
	}
	// The NIC there is named from the next boot only when its link, as written, matches it.
	value := driverValue(n.Driver)
	if slices.ContainsFunc(drivers, func(d string) bool { return driverMatches(value, d) }) {
		// The boots alone write its .link file in networkd's directory: there as recorded, one ran
		// since the attach, and its NIC was named by it, or something else keeps it from the name.
		path := filepath.Join(networkd, attachedLink(name, role))
		if link, err := readLink(path); err == nil && link.MAC == n.MAC && link.Driver == value {
			why := fmt.Sprintf("its NIC (%s) is recorded and there, and a boot since the attach did not name it so", n.MAC)
			if _, held, err := there.holder(role); err != nil || held {
				return nameFreeHint(why, role, ctl, there)
			}
			return roleHint{why + fmt.Sprintf(" (its link: %s)", path),
				fmt.Sprintf("`udevadm test-builtin net_setup_link /sys/class/net/<its name now>` tells the .link file that names it instead: remove that file, then `sudo %s reboot`", ctl)}, nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return roleHint{}, err
		}
		return roleHint{fmt.Sprintf("its NIC (%s) is recorded and there, and is named so from the next boot", n.MAC), fmt.Sprintf("`sudo %s reboot`", ctl)}, nil
	}
	cmd := fmt.Sprintf("sudo %s network attach --role %s --mac %s --mode %s", ctl, role, n.MAC, cmp.Or(n.Mode, IfaceNone))
	if n.Address != "" {
		cmd += " --address " + n.Address
	}
	return roleHint{fmt.Sprintf("its NIC (%s) is recorded and there, but its link matches Driver=%s (the driver recorded: %s), not the NIC's (%s)", n.MAC, value, cmp.Or(n.Driver, "none"), nicDrivers(drivers)),
		fmt.Sprintf("`%s`, run with the NIC there, records its driver, then `sudo %s reboot` names it", cmd, ctl)}, nil
}

// nicDrivers lists the drivers of NICs as nicsThere answers them, one udev records none of said.
func nicDrivers(drivers []string) string {
	each := make([]string, len(drivers))
	for k, d := range drivers {
		each[k] = cmp.Or(d, "none udev records")
	}
	return strings.Join(each, ", ")
}

// seedRoleHint is unnamedRoleHint of a role the seed's .link file (at path) names as link says.
func seedRoleHint(link seedLink, path, role, ctl, dir string, there vmNICs) (roleHint, error) {
	if link.MAC != "" && !link.pinned() {
		why := fmt.Sprintf("the VM's cloud-config names it by its MAC (%s)", link.MAC)
		drivers, err := there.drivers(link.MAC)
		if err != nil {
			return roleHint{}, err
		}
		switch len(drivers) {
		case 0:
			return roleHint{why, "add the NIC of that MAC on the VM's platform (or fix the MAC of the one there) and restart the VM"}, nil
		case 1:
			return nameFreeHint(why+", and its NIC is here", role, ctl, there)
		}
		return roleHint{fmt.Sprintf("%s, and %d NICs of this VM have that MAC, so the boot names none of them", why, len(drivers)),
			"remove the other NICs with that MAC on the VM's platform (or give each a MAC of its own) and restart the VM"}, nil
	}
	if link.MAC == "" && !link.Original {
		return roleHint{fmt.Sprintf("its .link file %s names no NIC (neither a MACAddress= nor an OriginalName=)", path),
			fmt.Sprintf("restore %s as the VM's cloud-config writes it: `sudo %s reboot` writes it again", path, ctl)}, nil
	}
	// The boot's pin and the seed's original name name the only NIC no `network attach` record
	// names: the others recorded are kept, every other one removed.
	nics, err := readAttached(dir)
	if err != nil {
		return roleHint{}, err
	}
	others := "the others on its platform"
	if len(nics) > 0 {
		each := make([]string, len(nics))
		for k, n := range nics {
			each[k] = n.Role + "'s " + n.MAC
		}
		others += " but the NICs `network attach` recorded, which keep their roles: " + strings.Join(each, ", ")
	}
	if link.Original {
		return roleHint{"the VM's cloud-config names it by its original name, as the VM's only NIC",
			"leave its NIC alone on the VM (remove " + others + ") and restart the VM, which names it (and, for a VM seeded by Stowage 0.40.0 or later, pins it to that NIC's MAC, so NICs added after it keep their names)"}, nil
	}
	why := fmt.Sprintf("the VM's boot pinned it to its NIC's MAC (%s, Driver=%s)", link.MAC, link.Driver)
	drivers, err := there.drivers(link.MAC)
	if err != nil {
		return roleHint{}, err
	}
	switch {
	case len(drivers) == 0:
		why += ", and no NIC of that MAC is on this VM"
	case !slices.ContainsFunc(drivers, func(d string) bool { return driverMatches(link.Driver, d) }):
		why += fmt.Sprintf(", and the NIC of that MAC here has the driver %s, which the pin does not match", nicDrivers(drivers))
	default:
		return nameFreeHint(why+", and its NIC is here", role, ctl, there)
	}
	return roleHint{why, "leave one NIC on the VM that no other role names (remove " + others + ") and restart the VM, which pins the role to that NIC"}, nil
}

// nameFreeHint is the hint of a role whose NIC is here and matched by its .link file (why): a
// reboot names it, unless another device holds the role's name, which the hint names with what
// frees it.
func nameFreeHint(why, role, ctl string, there vmNICs) (roleHint, error) {
	mac, held, err := there.holder(role)
	if err != nil {
		return roleHint{}, err
	}
	if held {
		of := "no MAC"
		if mac != "" {
			of = "MAC " + mac
		}
		return roleHint{fmt.Sprintf("%s, but another device holds the name %s (%s)", why, role, of),
			fmt.Sprintf("remove or rename that device (or remove the record that names it so: its .link or .netdev file), then `sudo %s reboot` names it", ctl)}, nil
	}
	return roleHint{why, fmt.Sprintf("`sudo %s reboot` names it", ctl)}, nil
}

// roleFiles are the files of the override a request names: a role is one of the release's
// secondary NICs, empty the primary.
func (h *Hostd) roleFiles(role string) (netFiles, error) {
	f := h.netFiles()
	if role == "" {
		return f, nil
	}
	_, primary := secondaryNICs(h.R.Spec)
	switch {
	case role == primary:
		return f, fail(http.StatusBadRequest, "role %s is the primary NIC: `%s network set` and `network reset` without --role address it", role, h.R.Ctl())
	case h.R.Spec.Host.IsUplink(role):
		return f, fail(http.StatusBadRequest, "role %s is an uplink (host.uplinks), which NetworkManager addresses by DHCP: `%s network set` changes the primary NIC and the secondary ones alone", role, h.R.Ctl())
	case h.R.Spec.Host.BridgeOf(role) != "":
		b := h.R.Spec.Host.BridgeOf(role)
		return f, fail(http.StatusBadRequest, "role %s is a port of the bridge %s, which has the address: `%s network set --role %s`", role, b, h.R.Ctl(), b)
	case len(f.roles) == 0:
		return f, fail(http.StatusBadRequest, "role %s: %s declares no secondary NIC (host.interfaces)", role, h.R.Spec.Name)
	case !slices.Contains(f.roles, role):
		return f, fail(http.StatusBadRequest, "role %s: not one of %s's secondary NICs (%s)", role, h.R.Spec.Name, strings.Join(f.roles, ", "))
	}
	return f.forRole(role), nil
}

func (h *Hostd) confirmNetwork(w http.ResponseWriter, r *http.Request) {
	h.netMu.Lock()
	defer h.netMu.Unlock()
	// The app keeps no change of the LAN's, as it makes none; what does not read is confirm's to say.
	if f, st, err := h.pendingFiles(); err == nil && st.Pending != nil {
		if err := h.operatorsLAN(r, f); err != nil {
			replyErr(w, err)
			return
		}
	}
	a, err := h.confirm(originOf(r))
	if err != nil {
		replyErr(w, err)
		return
	}
	reply(w, http.StatusOK, a)
}

// confirm keeps the change awaiting confirmation, as by asked. One whose window ended — its timer fired, and waits for
// netMu — is undone instead. netMu is held.
func (h *Hostd) confirm(by origin) (NetAnswer, error) {
	f, st, err := h.pendingFiles()
	if err != nil {
		return NetAnswer{}, err
	}
	if st.Pending == nil {
		return NetAnswer{}, fail(http.StatusConflict, "nothing awaits confirmation: a change not confirmed in its window, or before a restart or a reboot, is undone; %s (`%s network` shows the network)", f.inForce(), h.R.Ctl())
	}
	// Ended: its timer fired, or none is armed past the deadline (an undo the daemon's stop cut, which
	// its start does).
	if a, p := h.netReverts[f.role], st.Pending; a != nil && a.fired.Load() || a == nil && time.Now().After(p.Deadline) {
		ended, why := a.endedBy(), notConfirmed
		if a != nil {
			why = a.why // a retry keeps what it undoes for
		}
		h.netDisarm(f.role)
		if err := h.undo(f.role, 1, why, h.revertWindow(f, p.ID, p.Interface)); err != nil {
			return NetAnswer{}, fail(http.StatusConflict, "%s: undoing it failed, and is tried again every %d s: %v; %s", ended, revertRetrySecs, err, f.inForce())
		}
		return NetAnswer{}, fail(http.StatusConflict, "%s: the settings before it are back; %s", ended, f.inForce())
	}
	// Recorded first: a confirmation that is not recorded leaves the window armed.
	h.settling(f.role, st.Pending.ID, by.change(Event{Kind: evNetworkChanged, Target: f.role, Action: changeConfirmed}))
	st.Pending = nil
	if err := f.write(st); err != nil {
		delete(h.endings, f.role) // it did not end
		return NetAnswer{}, err
	}
	h.netDisarm(f.role)
	h.settled(f.role)
	if err := f.writeBanner(); err != nil {
		h.O.logf("the console banner: %v", err)
	}
	h.reloadBanner(h.ctx)
	return h.answer(f, st, "confirmed"), nil
}

// pendingFiles are the files of the override whose change awaits confirmation, and its state (no
// pending change: the primary's). A record that does not read is an error, naming the `network
// reset` that drops it (which never waits): it may hold that change. netMu is held.
func (h *Hostd) pendingFiles() (netFiles, netState, error) {
	all := h.netFiles().all()
	var found netState
	at := all[0]
	for _, f := range all {
		st, err := f.read()
		if err != nil {
			return f, st, err
		}
		if st.Pending != nil {
			found, at = st, f
		}
	}
	return at, found, nil
}

func (h *Hostd) revertNetwork(w http.ResponseWriter, r *http.Request) {
	h.netMu.Lock()
	defer h.netMu.Unlock()
	f, st, err := h.pendingFiles()
	if err != nil {
		replyErr(w, err)
		return
	}
	if st.Pending == nil {
		replyErr(w, fail(http.StatusConflict, "no network change awaits confirmation: `%s network set` or `%s network reset` changes it", h.R.Ctl(), h.R.Ctl()))
		return
	}
	if err := h.operatorsLAN(r, f); err != nil {
		replyErr(w, err)
		return
	}
	h.netDisarm(f.role)
	if err := h.undo(f.role, 1, revertBy(r), h.revertWindow(f, st.Pending.ID, st.Pending.Interface)); err != nil {
		replyErr(w, fmt.Errorf("%w (tried again every %d s)", err, revertRetrySecs))
		return
	}
	st, _ = f.read()
	reply(w, http.StatusOK, h.answer(f, st, "reverted"))
}

func (h *Hostd) resetNetwork(w http.ResponseWriter, r *http.Request) {
	var req NetResetRequest
	if err := decodeBody(r, &req); err != nil {
		replyErr(w, err)
		return
	}
	f, err := h.roleFiles(req.Role)
	if err != nil {
		replyErr(w, err)
		return
	}
	if err := h.operatorsLAN(r, f); err != nil {
		replyErr(w, err)
		return
	}
	secs, err := revertSecs(req.RevertSecs)
	if err != nil {
		replyErr(w, refuseRequest(err))
		return
	}
	h.netMu.Lock()
	defer h.netMu.Unlock()
	if err := h.noReboot(); err != nil {
		replyErr(w, err)
		return
	}
	_, err = f.read()
	if bad := (unreadable{}); errors.As(err, &bad) {
		// A record that does not read sets nothing at boot already: reset drops it, with no
		// window, as there is nothing to go back to — whatever another NIC does, as every other
		// verb names this one to recover.
		if err := h.dropUnreadable(f, bad.err); err != nil {
			replyErr(w, err)
			return
		}
		h.networkChanged(r, f, changeReset, netState{})
		reply(w, http.StatusOK, h.answer(f, netState{}, fmt.Sprintf("the override did not read (%v): dropped, %s apply", bad.err, f.base())))
		return
	}
	cur, err := h.netChange(f)
	if err != nil {
		replyErr(w, err)
		return
	}
	if cur.Config == nil {
		reply(w, http.StatusOK, h.answer(f, cur, "no override: "+f.base()+" apply"))
		return
	}
	arm := true
	if bridge, lan := f.bridge(); lan {
		arm = lanMoves(bridge, cur.Config, nil)
	}
	st, err := h.netSet(f, cur.Config, nil, secs, arm)
	if err != nil {
		replyErr(w, err)
		return
	}
	h.networkChanged(r, f, changeReset, st)
	msg := "back to " + f.base()
	if st.Pending != nil {
		msg += fmt.Sprintf(": `%s network confirm` keeps them within %d s, else the override comes back", h.R.Ctl(), secs)
	}
	reply(w, http.StatusOK, h.answer(f, st, msg))
}
