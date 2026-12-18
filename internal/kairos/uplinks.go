package kairos

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/norvexlabs/stowage/internal/spec"
)

// uplinkPackage is the package of the service that configures host.uplinks, which the bundle
// installs with the project's when it has some.
const uplinkPackage = "network-manager"

// The image's files of host.uplinks: NetworkManager's configuration, and a profile for each role.
const (
	uplinkConfDir     = "usr/lib/NetworkManager/conf.d"
	UplinkProfilesDir = "usr/lib/NetworkManager/system-connections"
)

// ResolverAddr is the VM's own resolver on a VM with uplinks, which its containers ask: Docker gives
// a container its DNS servers as it starts, and an uplink's own server goes with the uplink, while
// systemd-resolved has each link's, and the host daemon has it ask those of the link in use. An address of the loopback link, as Docker passes no
// 127.0.0.0/8 one on.
const ResolverAddr = "169.254.53.53"

// UplinkProfile is the NetworkManager profile of the uplink role, its id and its file's name.
func UplinkProfile(name, role string) string { return name + "-" + role }

// UplinkUnit is the networkd file leaving an uplink's NIC to NetworkManager. It sorts before every
// file that would address it: `network set --role`'s override, the cloud-config's (InterfaceUnits),
// which a machine made by an earlier release has, and Kairos's DHCP default.
func UplinkUnit(name, role string) string { return "08-" + name + "-" + role + "-uplink.network" }

// LastResortUnit is the networkd file of the primary's addressing on a VM with uplinks, its default
// route ranked among theirs (RankPrimary): it sorts after the override (which says the same) and
// before the cloud-config's, frozen when the machine was made, whose place it takes (PrimaryUnits).
func LastResortUnit(name string) string { return "04-" + name + "-last-resort.network" }

// LastResortMetric is the route metric of the IPv4 default route of a primary that is no uplink, on
// a VM with some: above any uplink's (uplinkMetric), one failing its check included.
const LastResortMetric = 30000

// uncheckedMetric is what NetworkManager adds to the metric of an uplink that does not reach the
// check: any that does comes before it.
const uncheckedMetric = 20000

// preferredMetric is the route metric of the uplink a mode prefers: before any other's.
const preferredMetric = 50

// UnreachableMetric is the route metric of the default route to nowhere a VM forced onto an uplink
// has: after that uplink's, one failing its check included, and before the primary's
// (LastResortMetric).
const UnreachableMetric = 25000

// The modes of a VM's uplinks: auto, host.uplinks.order by what reaches the check; prefer, one
// uplink before the others while it does; force, one alone, whether it does or not.
const (
	UplinksAuto   = "auto"
	UplinksPrefer = "prefer"
	UplinksForce  = "force"
)

// UplinkMode is the mode a VM's uplinks run in; Role is the uplink preferred or forced. The zero
// value is auto.
type UplinkMode struct {
	Mode string `json:"mode" yaml:"mode"`
	Role string `json:"role,omitempty" yaml:"role,omitempty"`
}

// String is m as `uplinks` takes it: "prefer lte".
func (m UplinkMode) String() string {
	if m.Role == "" {
		return UplinksAuto
	}
	return m.Mode + " " + m.Role
}

// Check refuses a mode the uplinks of h do not have.
func (m UplinkMode) Check(h *spec.Host) error {
	if h == nil || h.Uplinks == nil {
		return errors.New("the release declares no host.uplinks")
	}
	switch m.Mode {
	case UplinksAuto:
		if m.Role != "" {
			return fmt.Errorf("auto takes no role (got %q): it follows host.uplinks.order", m.Role)
		}
		return nil
	case UplinksPrefer, UplinksForce:
		if !slices.Contains(h.Uplinks.Order, m.Role) {
			return fmt.Errorf("%s: %q is none of the uplinks (host.uplinks.order): %s", m.Mode, m.Role, strings.Join(h.Uplinks.Order, ", "))
		}
		return nil
	}
	return fmt.Errorf("the uplinks' mode is auto, prefer or force, not %q", m.Mode)
}

// Off reports whether m keeps the uplink role out of use: another is forced.
func (m UplinkMode) Off(role string) bool { return m.Mode == UplinksForce && m.Role != role }

// metric is the route metric of the uplink role of order under m.
func (m UplinkMode) metric(order []string, role string) int {
	if m.Mode == UplinksPrefer && m.Role == role {
		return preferredMetric
	}
	return uplinkMetric(slices.Index(order, role))
}

// uplinkMetric is the route metric of the uplink at position i of the order.
func uplinkMetric(i int) int { return 100 * (i + 1) }

// PrimaryRank is how the primary's IPv4 default route ranks on a VM with uplinks: Metric is the
// route's (0: networkd's own, a VM without uplinks); Unreachable, a default route to nowhere comes
// before it, so nothing takes it in place of the uplink forced.
type PrimaryRank struct {
	Metric      int
	Unreachable bool
}

// RankPrimary is the primary's rank on a VM of host h whose uplinks run in mode m: its own among
// them (down: it does not reach the check, as NetworkManager ranks the others), the last resort
// when it is none of them or another is forced.
func RankPrimary(h *spec.Host, m UplinkMode, down bool) PrimaryRank {
	if h == nil || h.Uplinks == nil {
		return PrimaryRank{}
	}
	role := h.PrimaryUplink()
	if m.Off(role) {
		return PrimaryRank{Metric: LastResortMetric, Unreachable: true}
	}
	if role == "" {
		return PrimaryRank{Metric: LastResortMetric}
	}
	r := PrimaryRank{Metric: m.metric(h.Uplinks.Order, role)}
	if down {
		r.Metric += uncheckedMetric
	}
	return r
}

// managedUplinks are the uplinks of h NetworkManager configures, in order: every one but the
// primary.
func managedUplinks(h *spec.Host) []string {
	if h == nil || h.Uplinks == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(h.Uplinks.Order), func(role string) bool { return h.Interfaces[role].Primary })
}

// ModeProfiles are the NetworkManager profiles of the project name's uplinks that mode m changes,
// by role: each takes the place of the image's, whose UUID it has. Auto changes none.
func ModeProfiles(name string, h *spec.Host, m UplinkMode) map[string][]byte {
	out := map[string][]byte{}
	for _, role := range managedUplinks(h) {
		order := h.Uplinks.Order
		p := uplinkProfile(name, role, m.metric(order, role), m.Off(role))
		if !bytes.Equal(p, uplinkProfile(name, role, uplinkMetric(slices.Index(order, role)), false)) {
			out[role] = p
		}
	}
	return out
}

// uplinkProfile is the NetworkManager profile of the uplink role; off, it is never brought up by
// itself. It is retried without end (a provider's outage outlasts NetworkManager's four tries), and
// the host's name is the primary's, as a secondary NIC's DHCP has it.
func uplinkProfile(name, role string, metric int, off bool) []byte {
	id, auto := UplinkProfile(name, role), ""
	if off {
		auto = "autoconnect=false\n"
	}
	return fmt.Appendf(nil, `# %s's uplink %s (host.uplinks).
[connection]
id=%s
uuid=%s
type=ethernet
interface-name=%s
%sautoconnect-retries=0

[ipv4]
method=auto
route-metric=%d
dhcp-send-hostname=false

[ipv6]
method=disabled
`, name, role, id, profileUUID(id), role, auto, metric)
}

// ManagedUplinks are the uplinks NetworkManager configures (managedUplinks).
func (p Params) ManagedUplinks() []string { return managedUplinks(p.host()) }

// host is the part of the project's host the uplinks are read from.
func (p Params) host() *spec.Host { return &spec.Host{Interfaces: p.Interfaces, Uplinks: p.Uplinks} }

// Resolver is the address the containers ask names at, with uplinks; empty without: the servers of
// the host's resolv.conf.
func (p Params) Resolver() string {
	if p.Uplinks == nil {
		return ""
	}
	return ResolverAddr
}

// Installed are the packages the build installs after the init stage: host.packages, and the one
// host.uplinks needs.
func (p Params) Installed() map[string]spec.HostPackage {
	if p.Uplinks == nil {
		return p.Packages
	}
	out := map[string]spec.HostPackage{uplinkPackage: {Reason: "host.uplinks"}}
	maps.Copy(out, p.Packages)
	return out
}

// uplinkFiles are the image's files of host.uplinks, by path under the image's root; none without.
// NetworkManager manages the uplinks' NICs alone (Ubuntu's own file leaves it every Wi-Fi and
// modem), makes no profile of its own, and writes its rules with nftables, the VM's firewall.
func uplinkFiles(p Params) map[string][]byte {
	out := map[string][]byte{}
	if p.Uplinks == nil {
		return out
	}
	managed := "*"
	for _, role := range p.ManagedUplinks() {
		managed += ",except:interface-name:" + role
		out[networkDir+"/"+UplinkUnit(p.Name, role)] = fmt.Appendf(nil,
			"# %s's uplink %s (host.uplinks) is NetworkManager's.\n[Match]\nName=%s\n\n[Link]\nUnmanaged=yes\n", p.Name, role, role)
		out[UplinkProfilesDir+"/"+UplinkProfile(p.Name, role)+".nmconnection"] =
			uplinkProfile(p.Name, role, uplinkMetric(slices.Index(p.Uplinks.Order, role)), false)
	}
	out[networkDir+"/07-"+p.Name+"-resolver.network"] = fmt.Appendf(nil,
		"# The address the containers of %s ask names at (host.uplinks).\n[Match]\nName=lo\n\n[Network]\nAddress=%s/32\n", p.Name, ResolverAddr)
	out["usr/lib/systemd/resolved.conf.d/50-"+p.Name+"-uplinks.conf"] = fmt.Appendf(nil,
		"# The containers of %s ask names here, whichever uplink is in use (host.uplinks).\n[Resolve]\nDNSStubListenerExtra=%s\nReadEtcHosts=no\n", p.Name, ResolverAddr)
	out["usr/lib/systemd/system/systemd-resolved.service.d/50-"+p.Name+"-uplinks.conf"] = fmt.Appendf(nil, `# The host's own name is the network's DNS servers' to answer, as without uplinks: /etc/hosts (ReadEtcHosts)
# gives it the loopback, which is the asking container itself.
[Service]
Environment=SYSTEMD_RESOLVED_SYNTHESIZE_HOSTNAME=0
`)
	out["usr/lib/systemd/system/systemd-networkd-wait-online.service.d/50-"+p.Name+"-uplinks.conf"] = onlineWait(p)
	// 90- is read after the packages' own files (10-), whose values it replaces.
	out[uplinkConfDir+"/90-"+p.Name+"-uplinks.conf"] = fmt.Appendf(nil, `# %s's uplinks (host.uplinks).
[main]
dns=systemd-resolved
rc-manager=unmanaged
firewall-backend=nftables
no-auto-default=*

[keyfile]
unmanaged-devices=%s

[connectivity]
enabled=true
uri=%s
interval=30
`, p.Name, managed, p.Uplinks.CheckURL())
	return out
}

// primaryWait is how long a boot waits for the primary's network, in seconds, before any uplink will
// do: a DHCP lease on a link just up comes well within it.
const primaryWait = 15

// onlineWait is the drop-in by which the network is online, at boot, with any uplink. systemd's own
// wait counts the links networkd configures alone, so an unplugged primary would hold the boot for
// all its timeout (120 s) beside an uplink that works; a link it is given by name counts whoever
// configures it. The primary comes first, as the stack's networks take its MTU and a service may
// take its address. The wait as it is without uplinks goes on beside the one by name: on a machine
// made by an earlier release the primary may have another name than its role. The unit's own timeout
// ends both, at systemd's 120 s.
func onlineWait(p Params) []byte {
	links := ""
	for _, role := range slices.Sorted(maps.Keys(p.Interfaces)) {
		if p.Interfaces[role].Primary {
			links += " -i " + role + ":routable"
		}
	}
	for _, role := range p.ManagedUplinks() {
		links += " -i " + role + ":routable"
	}
	const wait = "/usr/lib/systemd/systemd-networkd-wait-online"
	return fmt.Appendf(nil, `# %s's network is online with the primary's, or after %d s with any uplink (host.uplinks).
[Service]
ExecStart=
ExecStart=/bin/sh -c '%[3]s --timeout=%[2]d || until %[3]s --any --timeout=2%[4]s || %[3]s --timeout=2; do :; done'
TimeoutStartSec=120
`, p.Name, primaryWait, wait, links)
}

// profileUUID is the UUID NetworkManager knows the profile id by, the same in every build: RFC
// 9562's version 8, of id's digest.
func profileUUID(id string) string {
	h := sha256.Sum256([]byte("stowage uplink " + id))
	h[6], h[8] = h[6]&0x0f|0x80, h[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}
