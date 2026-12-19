package spec

import (
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// DHCP is the DHCP server of a bridge role: the addresses it hands out, and for how long.
type DHCP struct {
	// Pool is the first and the last address handed out, "192.168.77.100-192.168.77.199", both
	// inside the bridge's subnet.
	Pool string `yaml:"pool"`
	// Lease is how long a client has its address for (a Go duration, "12h"); empty, DHCPLease.
	Lease string `yaml:"lease"`
}

// DHCPLease is the lease time of a bridge that declares none, and MinDHCPLease and MaxDHCPLease
// bound one it declares.
const (
	DHCPLease    = 12 * time.Hour
	MinDHCPLease = 2 * time.Minute
	MaxDHCPLease = 7 * 24 * time.Hour
)

// LeaseTime is d's lease time.
func (d DHCP) LeaseTime() (time.Duration, error) {
	if d.Lease == "" {
		return DHCPLease, nil
	}
	t, err := time.ParseDuration(d.Lease)
	if err != nil || t != t.Truncate(time.Second) || t < MinDHCPLease || t > MaxDHCPLease {
		return 0, fmt.Errorf("%q: whole seconds from %s to %s, like 12h", d.Lease, "2m", "168h")
	}
	return t, nil
}

// Bridge reports whether i is a bridge of the host's own over NIC roles (kind bridge).
func (i HostInterface) Bridge() bool { return i.Kind == InterfaceBridge }

// Bridges are the bridge roles of host.interfaces, sorted.
func (h *Host) Bridges() []string {
	if h == nil {
		return nil
	}
	var out []string
	for _, role := range slices.Sorted(maps.Keys(h.Interfaces)) {
		if h.Interfaces[role].Bridge() {
			out = append(out, role)
		}
	}
	return out
}

// BridgeOf is the bridge role NIC role is a member of; "" when it is none's.
func (h *Host) BridgeOf(role string) string {
	for _, b := range h.Bridges() {
		if slices.Contains(h.Interfaces[b].Members, role) {
			return b
		}
	}
	return ""
}

// BridgeAddress reads a bridge's address with its prefix, "192.168.77.1/24": a private IPv4
// address (RFC 1918, or the shared range of RFC 6598), as what is behind it goes out under an
// uplink's, of a subnet of at most /29 whole inside that range, neither its network nor its
// broadcast address.
func BridgeAddress(v string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(v)
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, fmt.Errorf("%q is not an IPv4 address with its prefix (192.168.77.1/24)", v)
	}
	in := slices.IndexFunc(privateRanges, func(r netip.Prefix) bool { return r.Contains(p.Addr()) })
	if in < 0 {
		return netip.Prefix{}, fmt.Errorf("%s is not a private address (10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 or 100.64.0.0/10)", p.Addr())
	}
	// A wider subnet would hold public addresses, which nothing behind the bridge would reach.
	if r := privateRanges[in]; p.Bits() < r.Bits() || p.Bits() > 29 {
		return netip.Prefix{}, fmt.Errorf("%s: a prefix of %d to 29, inside %s", v, r.Bits(), r)
	}
	if first, last := subnetEnds(p); p.Addr() == first || p.Addr() == last {
		return netip.Prefix{}, fmt.Errorf("%s is the network or the broadcast address of %s", p.Addr(), p.Masked())
	}
	return p, nil
}

// privateRanges are the IPv4 ranges no public address is in: RFC 1918's and RFC 6598's.
var privateRanges = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("100.64.0.0/10")}

// subnetEnds are the first and the last address of the IPv4 p: its network and broadcast ones.
func subnetEnds(p netip.Prefix) (first, last netip.Addr) {
	first = p.Masked().Addr()
	return first, offset(first, 1<<(32-p.Bits())-1)
}

// offset is the IPv4 address n after a.
func offset(a netip.Addr, n uint32) netip.Addr {
	b := a.As4()
	binary.BigEndian.PutUint32(b[:], binary.BigEndian.Uint32(b[:])+n)
	return netip.AddrFrom4(b)
}

// distance is how far the IPv4 address b is after a.
func distance(a, b netip.Addr) uint32 {
	x, y := a.As4(), b.As4()
	return binary.BigEndian.Uint32(y[:]) - binary.BigEndian.Uint32(x[:])
}

// Pool is a DHCP pool as a subnet counts it: its first address's offset from the network address,
// and how many it has.
type Pool struct{ Offset, Size uint32 }

// ErrPoolOutside is ParsePool's error for a pool that is well formed and not inside the subnet.
var ErrPoolOutside = errors.New("outside the subnet")

// ParsePool reads the pool v, "FIRST-LAST", of the bridge at address: both inside its subnet, the
// network and broadcast addresses and the bridge's own left out.
func ParsePool(address netip.Prefix, v string) (Pool, error) {
	lo, hi, ok := strings.Cut(v, "-")
	a, errA := netip.ParseAddr(strings.TrimSpace(lo))
	b, errB := netip.ParseAddr(strings.TrimSpace(hi))
	if !ok || errA != nil || errB != nil || !a.Is4() || !b.Is4() || b.Less(a) {
		return Pool{}, fmt.Errorf("%q: the first and the last address, like 192.168.77.100-192.168.77.199", v)
	}
	first, last := subnetEnds(address)
	if a.Compare(first) <= 0 || b.Compare(last) >= 0 {
		return Pool{}, fmt.Errorf("%s-%s: %w %s (its network and broadcast addresses are not handed out)", a, b, ErrPoolOutside, address.Masked())
	}
	if own := address.Addr(); own.Compare(a) >= 0 && own.Compare(b) <= 0 {
		return Pool{}, fmt.Errorf("%s-%s holds the bridge's own address, %s", a, b, own)
	}
	return Pool{Offset: distance(first, a), Size: distance(a, b) + 1}, nil
}
