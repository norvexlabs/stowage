package kairos

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
)

// leaseDir is where the VM keeps networkd's state, its DHCP server's leases: on the persistent
// partition, as networkd's own place for it (networkdState) is one Kairos empties at each boot.
const (
	leaseDir      = "/usr/local/networkd"
	networkdState = "/var/lib/systemd/network"
)

// MemberUnit is the networkd file joining a NIC to its bridge. It sorts before every file that
// would address it, as UplinkUnit does.
func MemberUnit(name, role string) string { return "08-" + name + "-" + role + "-member.network" }

// BridgeDevice is the networkd file creating the bridge role.
func BridgeDevice(name, role string) string { return "10-" + name + "-" + role + ".netdev" }

// Reservation is an address a bridge's DHCP server keeps for one client, by its MAC.
type Reservation struct {
	MAC     string `json:"mac" yaml:"mac"`
	Address string `json:"address" yaml:"address"`
}

// BridgeConfig is a bridge's address and what its DHCP server hands out: the release's
// (BridgeDefault), or an operator's.
type BridgeConfig struct {
	Address      string
	Pool         string // "FIRST-LAST"; empty: no DHCP server
	Lease        time.Duration
	Reservations []Reservation
}

// BridgeDefault is the bridge role i as the release declares it.
func BridgeDefault(i spec.HostInterface) (BridgeConfig, error) {
	c := BridgeConfig{Address: i.Address}
	if i.DHCP == nil {
		return c, nil
	}
	var err error
	c.Pool = i.DHCP.Pool
	c.Lease, err = i.DHCP.LeaseTime()
	return c, err
}

// BridgeSections are the sections of a bridge's .network file, [Match] included: its address, held
// with no member plugged, and its DHCP server, which gives itself as the router and the DNS server
// (the firewall hands the questions to ResolverAddr).
func BridgeSections(role string, c BridgeConfig) (string, error) {
	address, err := spec.BridgeAddress(c.Address)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Match]\nName=%s\n\n[Network]\nAddress=%s\nConfigureWithoutCarrier=yes\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n", role, address)
	if c.Pool != "" {
		b.WriteString("DHCPServer=yes\n")
	}
	b.WriteString("\n[Link]\nRequiredForOnline=no\n")
	if c.Pool == "" {
		return b.String(), nil
	}
	pool, err := spec.ParsePool(address, c.Pool)
	if err != nil {
		return "", err
	}
	secs := int(c.Lease / time.Second)
	fmt.Fprintf(&b, "\n[DHCPServer]\nPoolOffset=%d\nPoolSize=%d\nDefaultLeaseTimeSec=%d\nMaxLeaseTimeSec=%d\nDNS=_server_address\nEmitNTP=no\nEmitTimezone=no\n",
		pool.Offset, pool.Size, secs, secs)
	for _, r := range c.Reservations {
		a, err := netip.ParseAddr(r.Address)
		if err != nil {
			return "", fmt.Errorf("the reservation of %s: %w", r.MAC, err)
		}
		fmt.Fprintf(&b, "\n[DHCPServerStaticLease]\nMACAddress=%s\nAddress=%s\n", r.MAC, a)
	}
	return b.String(), nil
}

// Bridges are the bridge roles, sorted.
func (p Params) Bridges() []string { return p.host().Bridges() }

// BridgeOuts are the roles whose NIC or radio the bridges' clients are forwarded out of under its
// address, sorted: their networks know no route to the clients'. Not the uplinks, which give theirs
// to all that leaves by them, nor a tunnel or another bridge, whose other side answers the clients.
func (p Params) BridgeOuts() []string {
	var out []string
	for _, b := range p.Bridges() {
		for _, r := range p.Interfaces[b].Forward {
			if i, ok := p.Interfaces[r]; ok && (i.NIC() || i.Radio()) && !p.host().IsUplink(r) && (p.Uplinks == nil || !slices.Contains(p.Uplinks.Order, r)) {
				out = append(out, r)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// bridgeFiles are the image's files of the bridges of host.interfaces, by path under the image's
// root; none without.
func bridgeFiles(p Params) (map[string][]byte, error) {
	out := map[string][]byte{}
	var errs []error
	serves := false
	for _, role := range p.Bridges() {
		i := p.Interfaces[role]
		c, err := BridgeDefault(i)
		sections := ""
		if err == nil {
			sections, err = BridgeSections(role, c)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("host.interfaces.%s: %w (`stowage lint`)", role, err))
			continue
		}
		serves = serves || c.Pool != ""
		head := fmt.Sprintf("# %s's bridge %s (host.interfaces): %s\n", p.Name, role, i.Reason)
		out[networkDir+"/"+BridgeDevice(p.Name, role)] = []byte(head + "[NetDev]\nName=" + role + "\nKind=bridge\n")
		out[networkDir+"/"+InterfaceUnit(p.Name, role)] = []byte(head + sections)
		for _, m := range slices.Sorted(slices.Values(i.Members)) {
			out[networkDir+"/"+MemberUnit(p.Name, m)] = fmt.Appendf(nil,
				"# %s's NIC %s is a port of the bridge %s (host.interfaces).\n[Match]\nName=%s\n\n[Network]\nBridge=%s\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n\n[Link]\nRequiredForOnline=no\n", p.Name, m, role, m, role)
		}
	}
	if serves {
		const units = "usr/lib/systemd/system/"
		out[units+"var-lib-systemd-network.mount"] = fmt.Appendf(nil, `[Unit]
Description=%s: the leases of the bridges' DHCP server, kept over a reboot

[Mount]
What=%s
Where=%s
Type=none
Options=bind
`, p.Name, leaseDir, networkdState)
		// Wanted, not required: without it the server still serves, its leases lost at a reboot.
		out[units+"systemd-networkd-persistent-storage.service.d/50-"+p.Name+"-leases.conf"] = fmt.Appendf(nil, `# networkd is given its state's directory once it is %s's persistent one: its DHCP server waits for it.
[Unit]
Wants=var-lib-systemd-network.mount
After=var-lib-systemd-network.mount
`, p.Name)
	}
	return out, errors.Join(errs...)
}
