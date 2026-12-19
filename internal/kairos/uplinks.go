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

// radioPackages are those a radio of each kind needs beside it, and polkitPackage what judges the
// requests of the service that drives them (host.uplinks.app).
var radioPackages = map[string][]string{
	spec.InterfaceWiFi: {"wireless-regdb", "wpasupplicant"},
	spec.InterfaceWWAN: {"modemmanager"},
}

const polkitPackage = "polkitd"

// RadioUser is the host's user of the uid host.uplinks.app runs as.
const RadioUser = "stowage-radio"

// radioForceMetric is added to the metric of a radio while another uplink is forced: it stays
// connected, its profile being the app's, behind the default route to nowhere (UnreachableMetric).
const radioForceMetric = UnreachableMetric + 1000

// The image's files of host.uplinks: NetworkManager's configuration, and a profile for each role.
const (
	uplinkConfDir     = "usr/lib/NetworkManager/conf.d"
	UplinkProfilesDir = "usr/lib/NetworkManager/system-connections"
)

// ResolverAddr is the VM's own resolver on a VM with uplinks or a bridge, which its containers ask,
// and the bridge's clients through the firewall: Docker gives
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

// RadioMetric is the route metric of the radio role of h under m: its place in the order, behind the
// default route to nowhere while another uplink is forced.
func (m UplinkMode) RadioMetric(h *spec.Host, role string) int {
	n := m.metric(h.Uplinks.Order, role)
	if m.Off(role) {
		n += radioForceMetric
	}
	return n
}

// Ranks reports whether metric, a default route's, is want as NetworkManager ranks it: as it is, or
// behind every uplink that reaches the check.
func Ranks(metric, want int) bool { return metric == want || metric == want+uncheckedMetric }

// RadioRankConf is the name of NetworkManager's configuration file of the radios' ranks: in its
// directory under /run, it takes the place of the image's.
func RadioRankConf(name string) string { return "91-" + name + "-radios.conf" }

// RadioRanks is NetworkManager's configuration ranking the radios of h under m, as the profiles that
// connect them are the app's and say nothing of it; nil without a radio. NetworkManager reads it as
// it connects one.
func RadioRanks(name string, h *spec.Host, m UplinkMode) []byte {
	var b []byte
	for _, role := range h.Radios() {
		if !h.IsUplink(role) {
			continue
		}
		if b == nil {
			b = fmt.Appendf(b, "# The ranks of %s's radios (host.uplinks), whose profiles are its app's.\n", name)
		}
		b = fmt.Appendf(b, "\n[connection-%s-%s]\nmatch-device=%s\nipv4.route-metric=%d\n", name, role, strings.Join(radioMatch(role, h.Interfaces[role]), ","), m.RadioMetric(h, role))
	}
	return b
}

// radioMatch is how NetworkManager's configuration names the device of the radio role i: a modem's
// by its type, as NetworkManager names it by its control port. It takes one that has no mode before
// 4G for no gsm.
func radioMatch(role string, i spec.HostInterface) []string {
	if i.Kind == spec.InterfaceWWAN {
		return []string{"type:gsm", "type:modem"}
	}
	return []string{"interface-name:" + role}
}

// managedUplinks are the uplinks of h NetworkManager configures, in order: every one but the
// primary.
func managedUplinks(h *spec.Host) []string {
	if h == nil || h.Uplinks == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(h.Uplinks.Order), func(role string) bool { return h.Interfaces[role].Primary })
}

// wiredUplinks are the managed ones whose profile is Stowage's: a radio's is the app's.
func wiredUplinks(h *spec.Host) []string {
	return slices.DeleteFunc(managedUplinks(h), func(role string) bool { return h.Interfaces[role].Radio() })
}

// ModeProfiles are the NetworkManager profiles of the project name's uplinks that mode m changes,
// by role: each takes the place of the image's, whose UUID it has. Auto changes none.
func ModeProfiles(name string, h *spec.Host, m UplinkMode) map[string][]byte {
	out := map[string][]byte{}
	for _, role := range wiredUplinks(h) {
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

// WiredUplinks are those whose profile is Stowage's (wiredUplinks).
func (p Params) WiredUplinks() []string { return wiredUplinks(p.host()) }

// Radios are the radio roles, and RadioLinks their devices, as nft matches them.
func (p Params) Radios() []string     { return p.host().Radios() }
func (p Params) RadioLinks() []string { return p.host().RadioLinks() }

// Manages are what NetworkManager's configuration excepts from the links it leaves alone: the
// managed uplinks' devices.
func (p Params) Manages() []string {
	var out []string
	for _, role := range p.ManagedUplinks() {
		for _, m := range radioMatch(role, p.Interfaces[role]) {
			out = append(out, "except:"+m)
		}
	}
	return out
}

// RadioUser renders RadioUser in the recipe.
func (Params) RadioUser() string { return RadioUser }

// RadioUnits are the services of the radios' packages, which the recipe enables from /usr.
func (p Params) RadioUnits() map[string]string {
	out := map[string]string{}
	for _, role := range p.Radios() {
		switch p.Interfaces[role].Kind {
		case spec.InterfaceWiFi:
			out["wpa_supplicant.service"] = "dbus-fi.w1.wpa_supplicant1.service"
		case spec.InterfaceWWAN:
			out["ModemManager.service"] = "dbus-org.freedesktop.ModemManager1.service"
		}
	}
	return out
}

// host is the part of the project's host the uplinks are read from.
func (p Params) host() *spec.Host { return &spec.Host{Interfaces: p.Interfaces, Uplinks: p.Uplinks} }

// Resolver is the address the containers ask names at, with uplinks or a bridge; empty without: the
// servers of the host's resolv.conf.
func (p Params) Resolver() string {
	if p.Uplinks == nil && len(p.Bridges()) == 0 {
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
	for _, role := range p.Radios() {
		for _, n := range append([]string{polkitPackage}, radioPackages[p.Interfaces[role].Kind]...) {
			out[n] = spec.HostPackage{Reason: "host.interfaces." + role}
		}
	}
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
	managed := strings.Join(append([]string{"*"}, p.Manages()...), ",")
	for _, role := range p.ManagedUplinks() {
		out[networkDir+"/"+UplinkUnit(p.Name, role)] = fmt.Appendf(nil,
			"# %s's uplink %s (host.uplinks) is NetworkManager's.\n[Match]\nName=%s\n\n[Link]\nUnmanaged=yes\n", p.Name, role, role)
		if i := p.Interfaces[role]; i.Radio() {
			out[networkDir+"/"+InterfaceLink(p.Name, role)] = radioLink(p.Name, role, i)
			continue
		}
		out[UplinkProfilesDir+"/"+UplinkProfile(p.Name, role)+".nmconnection"] =
			uplinkProfile(p.Name, role, uplinkMetric(slices.Index(p.Uplinks.Order, role)), false)
	}
	out["usr/lib/systemd/system/systemd-networkd-wait-online.service.d/"+p.OnlineWait()] = onlineWait(p)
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
	if ranks := RadioRanks(p.Name, p.host(), UplinkMode{Mode: UplinksAuto}); ranks != nil {
		out[uplinkConfDir+"/"+RadioRankConf(p.Name)] = ranks
		out["usr/share/polkit-1/rules.d/30-"+p.Name+"-radios.rules"] = radioRule(p.Name)
	}
	return out
}

// resolverFiles are the image's files of the VM's own resolver (Resolver); none without.
func resolverFiles(p Params) map[string][]byte {
	if p.Resolver() == "" {
		return nil
	}
	return map[string][]byte{
		networkDir + "/07-" + p.Name + "-resolver.network": fmt.Appendf(nil,
			"# The address the containers of %s, and a bridge's clients, ask names at (host.uplinks, host.interfaces).\n[Match]\nName=lo\n\n[Network]\nAddress=%s/32\n", p.Name, ResolverAddr),
		"usr/lib/systemd/resolved.conf.d/50-" + p.Name + "-resolver.conf": fmt.Appendf(nil,
			"# The containers of %s, and a bridge's clients, ask names here, whichever way out is in use.\n[Resolve]\nDNSStubListenerExtra=%s\nReadEtcHosts=no\n", p.Name, ResolverAddr),
		"usr/lib/systemd/system/systemd-resolved.service.d/50-" + p.Name + "-resolver.conf": []byte(`# The host's own name is the network's DNS servers' to answer, as without this resolver: /etc/hosts (ReadEtcHosts)
# gives it the loopback, which is the asking container itself.
[Service]
Environment=SYSTEMD_RESOLVED_SYNTHESIZE_HOSTNAME=0
`),
	}
}

// radioLink is the udev file naming the machine's radio of i's kind after its role: the one it has.
// Of two, the first found takes the name, and the other keeps the kernel's.
func radioLink(name, role string, i spec.HostInterface) []byte {
	devtype := "wlan"
	if i.Kind == spec.InterfaceWWAN {
		devtype = "wwan"
	}
	return fmt.Appendf(nil, "# %s's radio %s (host.interfaces): %s\n[Match]\nType=%s\n\n[Link]\nName=%s\n", name, role, i.Reason, devtype, role)
}

// radioRule is polkit's rule of what RadioUser may ask NetworkManager: the connections, and the
// radios on or off. Every other action of NetworkManager's is refused it: its configuration, the
// host's name, all networking off. Which links it reaches is NetworkManager's configuration's
// (unmanaged-devices), which no request changes.
func radioRule(name string) []byte {
	return fmt.Appendf(nil, `// What the service driving %s's radios (host.uplinks.app) may ask NetworkManager.
polkit.addRule(function(action, subject) {
	var nm = "org.freedesktop.NetworkManager.";
	if (subject.user != "%s" || action.id.indexOf(nm) != 0) {
		return polkit.Result.NOT_HANDLED;
	}
	switch (action.id.substring(nm.length)) {
	case "network-control":
	case "settings.modify.system":
	case "enable-disable-wifi":
	case "enable-disable-wwan":
	case "wifi.scan":
		return polkit.Result.YES;
	}
	return polkit.Result.NO;
});
`, name, RadioUser)
}

// primaryWait is how long a boot waits for the primary's network, in seconds, before any uplink will
// do: a DHCP lease on a link just up comes well within it.
const primaryWait = 15

// OnlineWait is the name of the drop-in onlineWait writes. systemd reads a unit's drop-ins by name,
// whatever their directory, and Kairos's own for this unit, override-yip.conf in /etc, counts the links networkd
// configures alone: this one comes after it, as the last ExecStart holds. The build fails otherwise.
func (p Params) OnlineWait() string { return "zz-" + p.Name + "-uplinks.conf" }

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
	// A radio is connected by a service of the stack, which starts after the wait: it waits for no radio
	// alone, so only while a wired link has its cable (an unplugged one's carrier is 0, or does not read); a
	// bridge's port is no way out, and does not count.
	cabled := ""
	if len(p.Radios()) > 0 {
		cabled = " || ! grep -qs 1 /sys/class/net/en*/carrier /sys/class/net/eth*/carrier"
		for _, role := range slices.Sorted(maps.Keys(p.Interfaces)) {
			if p.Interfaces[role].NIC() && p.host().BridgeOf(role) == "" {
				cabled += " /sys/class/net/" + role + "/carrier"
			}
		}
	}
	const wait = "/usr/lib/systemd/systemd-networkd-wait-online"
	return fmt.Appendf(nil, `# %s's network is online with the primary's, or after %d s with any uplink (host.uplinks).
[Service]
ExecStart=
ExecStart=/bin/sh -c '%[3]s --timeout=%[2]d || until %[3]s --any --timeout=2%[4]s || %[3]s --timeout=2%[5]s; do :; done'
TimeoutStartSec=120
`, p.Name, primaryWait, wait, links, cabled)
}

// profileUUID is the UUID NetworkManager knows the profile id by, the same in every build: RFC
// 9562's version 8, of id's digest.
func profileUUID(id string) string {
	h := sha256.Sum256([]byte("stowage uplink " + id))
	h[6], h[8] = h[6]&0x0f|0x80, h[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[:4], h[4:6], h[6:8], h[8:10], h[10:16])
}
