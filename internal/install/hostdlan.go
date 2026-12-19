package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
)

// The VM's LANs: the bridges of host.interfaces, each with its address and, where it declares one, its
// DHCP server, networkd's. The operator changes them (`network set --role`, with the same window as
// any addressing change); the app reads them alone.
//
//	GET /v1/lan   {lans: [{role, addresses, dhcp_pool, ports, reservations, leases, clash}]}

// maxReservations is the most addresses a bridge keeps for given clients.
const maxReservations = 256

// LANs is GET /v1/lan's answer.
type LANs struct {
	LANs []LAN `json:"lans"`
}

// LAN is one bridge of the VM's.
type LAN struct {
	Role      string   `json:"role"`
	Addresses []string `json:"addresses"`
	// DHCPPool is what its DHCP server hands out, "FIRST-LAST"; empty: it has none.
	DHCPPool     string               `json:"dhcp_pool,omitempty"`
	Ports        []LANPort            `json:"ports"`
	Reservations []kairos.Reservation `json:"reservations"`
	Leases       []LANLease           `json:"leases"`
	// Clash names the other link of the VM on an address range of this one's, and the command that
	// moves this one; empty: none.
	Clash string `json:"clash,omitempty"`
	// Error is why its state is not known in full.
	Error string `json:"error,omitempty"`
}

// LANPort is a NIC of a bridge: up (something is plugged), down, or absent (no NIC is named so).
type LANPort struct {
	Role  string `json:"role"`
	State string `json:"state"`
}

// LANLease is an address a client holds.
type LANLease struct {
	Address string `json:"address"`
	MAC     string `json:"mac"`
	// Hostname is the name the client gave itself: any text it likes, its unprintable characters
	// left out.
	Hostname string    `json:"hostname,omitempty"`
	Expires  time.Time `json:"expires"`
}

// bridge is the release's bridge f's role names, if it is one.
func (f netFiles) bridge() (spec.HostInterface, bool) {
	if f.host == nil || f.role == "" {
		return spec.HostInterface{}, false
	}
	i := f.host.Interfaces[f.role]
	return i, i.Bridge()
}

// bridgeConfig is the bridge i under c (nil: as the release declares it). The release says whether
// it has a DHCP server at all, and its lease time. An override without a pool is one made when the
// release had no DHCP server: it takes the pool the release declares now, where it fits its address.
func bridgeConfig(i spec.HostInterface, c *NetConfig) (kairos.BridgeConfig, error) {
	b, err := kairos.BridgeDefault(i)
	if err != nil || c == nil {
		return b, err
	}
	b.Address = c.Address
	if b.Pool == "" {
		return b, nil
	}
	if c.DHCPPool != "" {
		b.Pool, b.Reservations = c.DHCPPool, c.Reservations
		return b, nil
	}
	address, err := spec.BridgeAddress(b.Address)
	if err != nil {
		return b, err
	}
	if _, err := spec.ParsePool(address, b.Pool); err != nil {
		b.Pool = ""
	}
	return b, nil
}

// validLAN checks c, a bridge's override, and returns it in canonical form: its address, its pool
// inside its subnet, and addresses kept for clients there, each one's own.
func validLAN(c NetConfig) (NetConfig, error) {
	if c.Mode != IfaceStatic {
		return NetConfig{}, fmt.Errorf("mode %q: a bridge has an address of its own (static)", c.Mode)
	}
	if c.Gateway != "" || c.IPv6 || c.Address6 != "" || c.Gateway6 != "" || len(c.DNS) > 0 {
		return NetConfig{}, errors.New("a gateway, IPv6 and DNS servers are the primary NIC's (without a role): a bridge carries none of them")
	}
	address, err := spec.BridgeAddress(c.Address)
	if err != nil {
		return NetConfig{}, fmt.Errorf("the address: %w", err)
	}
	out := NetConfig{Mode: c.Mode, Address: address.String()}
	if c.DHCPPool == "" {
		if len(c.Reservations) > 0 {
			return NetConfig{}, errors.New("addresses are kept for clients by a DHCP server: there is no pool")
		}
		return out, nil
	}
	if _, err := spec.ParsePool(address, c.DHCPPool); err != nil {
		return NetConfig{}, fmt.Errorf("the DHCP pool %w", err)
	}
	out.DHCPPool = strings.ReplaceAll(c.DHCPPool, " ", "")
	if len(c.Reservations) > maxReservations {
		return NetConfig{}, fmt.Errorf("%d addresses kept for clients: at most %d", len(c.Reservations), maxReservations)
	}
	macs, addresses := map[string]bool{}, map[netip.Addr]bool{}
	for _, r := range c.Reservations {
		mac := strings.ToLower(r.MAC)
		if !macAddr.MatchString(mac) || !unicastMAC(mac) {
			return NetConfig{}, fmt.Errorf("the address kept for %q: not a unicast MAC address (02:00:00:00:00:01)", r.MAC)
		}
		a, err := netip.ParseAddr(r.Address)
		if err != nil {
			return NetConfig{}, fmt.Errorf("the address kept for %s: %q is not an address", mac, r.Address)
		}
		if _, err := spec.ParsePool(address, a.String()+"-"+a.String()); err != nil {
			return NetConfig{}, fmt.Errorf("the address kept for %s: %w", mac, err)
		}
		if macs[mac] || addresses[a] {
			return NetConfig{}, fmt.Errorf("the address kept for %s: the client or %s is given twice", mac, a)
		}
		macs[mac], addresses[a] = true, true
		out.Reservations = append(out.Reservations, kairos.Reservation{MAC: mac, Address: a.String()})
	}
	return out, nil
}

// lanNext is the override a request for f's bridge makes of the one in force (cur; nil: the
// release's): what it does not give stays, and what stays must fit the address it gives.
func (f netFiles) lanNext(cur *NetConfig, req NetConfig) (NetConfig, error) {
	i, _ := f.bridge()
	now, err := bridgeConfig(i, cur)
	if err != nil {
		return NetConfig{}, err
	}
	if i.DHCP == nil && (req.DHCPPool != "" || len(req.Reservations) > 0) {
		return NetConfig{}, fmt.Errorf("%s has no DHCP server: the release declares none (host.interfaces.%s.dhcp)", f.role, f.role)
	}
	next := req
	if next.Address == "" {
		next.Address = now.Address
	}
	address, err := spec.BridgeAddress(next.Address)
	if err != nil {
		return NetConfig{}, fmt.Errorf("the address: %w", err)
	}
	if next.DHCPPool == "" && now.Pool != "" {
		next.DHCPPool = now.Pool
		if _, err := spec.ParsePool(address, now.Pool); err != nil {
			return NetConfig{}, fmt.Errorf("the DHCP pool in force does not fit %s (%w): give its own with --dhcp-pool FIRST-LAST", address, err)
		}
	}
	if next.Reservations == nil {
		next.Reservations = now.Reservations
		for _, r := range now.Reservations {
			if _, err := spec.ParsePool(address, r.Address+"-"+r.Address); err != nil {
				return NetConfig{}, fmt.Errorf("the address kept for %s does not fit %s (%w): give every one again with --dhcp-reserve MAC=ADDRESS, or drop them with --dhcp-reserve none", r.MAC, address, err)
			}
		}
	}
	return validLAN(next)
}

// lanMoves reports whether going from cur to next (nil: the release's) moves the bridge i: the
// pool and the addresses kept for clients do not, so they need no window.
func lanMoves(i spec.HostInterface, cur, next *NetConfig) bool {
	a, errA := bridgeConfig(i, cur)
	b, errB := bridgeConfig(i, next)
	return errA != nil || errB != nil || a.Address != b.Address
}

// operatorsLAN refuses a request of the app's that would change a bridge: the operator's alone.
func (h *Hostd) operatorsLAN(r *http.Request, f netFiles) error {
	if _, lan := f.bridge(); !lan || !fromApp(r) {
		return nil
	}
	return fail(http.StatusForbidden, "%s is the VM's LAN, which its operator changes alone: `%s network set --role %s`", f.role, h.R.Ctl(), f.role)
}

func (h *Hostd) hasLAN() bool { return !h.Docker && len(h.R.Spec.Host.Bridges()) > 0 }

func (h *Hostd) lan(w http.ResponseWriter, r *http.Request) {
	if !h.hasLAN() {
		replyErr(w, refuseAs(http.StatusConflict, "", "%s has no LAN: its release declares no bridge (host.interfaces, kind: bridge), which a VM alone runs", h.R.Spec.Name))
		return
	}
	reply(w, http.StatusOK, LANs{LANs: h.lans(r.Context())})
}

// lans are the VM's bridges as they are; what cannot be read is each one's Error.
func (h *Hostd) lans(ctx context.Context) []LAN {
	links, err := h.links(ctx)
	f := h.netFiles()
	out := []LAN{}
	for _, role := range h.R.Spec.Host.Bridges() {
		i := h.R.Spec.Host.Interfaces[role]
		l := LAN{Role: role, Addresses: []string{}, Ports: []LANPort{}, Reservations: []kairos.Reservation{}, Leases: []LANLease{}}
		errs := []error{err}
		st, rerr := f.forRole(role).read()
		if rerr != nil {
			st = netState{} // it sets nothing: the release's apply
		}
		c, cerr := bridgeConfig(i, st.Config)
		errs = append(errs, rerr, cerr)
		l.DHCPPool = c.Pool
		l.Reservations = append(l.Reservations, c.Reservations...)
		for _, k := range links {
			if k.Name == role {
				l.Addresses = append(l.Addresses, k.global()...)
			}
		}
		for _, m := range i.Members {
			p := LANPort{Role: m, State: uplinkAbsent}
			if n := slices.IndexFunc(links, func(k ipLink) bool { return k.Name == m }); n >= 0 {
				p.State = uplinkDown
				if links[n].OperState == "UP" {
					p.State = uplinkUp
				}
			}
			l.Ports = append(l.Ports, p)
		}
		if c.Pool != "" {
			leases, lerr := h.leases(ctx, role)
			l.Leases = append(l.Leases, leases...)
			errs = append(errs, lerr)
		}
		l.Clash = h.lanClash(role, links)
		if e := errors.Join(errs...); e != nil {
			l.Error = e.Error()
		}
		out = append(out, l)
	}
	return out
}

// lanClash tells the link of links, other than the bridge role, whose addresses overlap the
// bridge's: what is sent to them goes by one of the two, whichever the kernel takes. The bridge
// stays as it is: its clients hold addresses of it. Empty: none.
func (h *Hostd) lanClash(role string, links []ipLink) string {
	prefixes := func(l ipLink) []netip.Prefix {
		var out []netip.Prefix
		for _, a := range l.global() {
			if p, err := netip.ParsePrefix(a); err == nil && p.Addr().Is4() {
				out = append(out, p.Masked())
			}
		}
		return out
	}
	var own []netip.Prefix
	for _, l := range links {
		if l.Name == role {
			own = prefixes(l)
		}
	}
	for _, l := range links {
		if l.Name == role || l.Name == "lo" {
			continue
		}
		for _, p := range prefixes(l) {
			for _, o := range own {
				if o.Overlaps(p) {
					pool := ""
					if h.R.Spec.Host.Interfaces[role].DHCP != nil {
						pool = " --dhcp-pool FIRST-LAST"
					}
					return fmt.Sprintf("%s's network %s overlaps %s's, %s: what is sent there may go the wrong way. `%s network set --role %s --mode static --address ADDRESS/PREFIX%s` moves %s to another range",
						l.Name, p, role, o, h.R.Ctl(), role, pool, role)
				}
			}
		}
	}
	return ""
}

// leases are the addresses the clients of the bridge role hold now, as networkd tells them, in
// their order.
func (h *Hostd) leases(ctx context.Context, role string) ([]LANLease, error) {
	out, err := h.Host.Run(ctx, Cmd{Args: []string{"networkctl", "--json=short", "status", role}})
	if err != nil {
		return nil, fmt.Errorf("the leases of %s: networkctl status: %w", role, err)
	}
	var st struct {
		DHCPServer struct {
			Leases []struct {
				Address                []int
				HardwareAddress        []int
				HardwareAddressLength  int
				Hostname               string
				ExpirationRealtimeUSec int64
			}
		}
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return nil, fmt.Errorf("the leases of %s: networkctl status: %w", role, err)
	}
	type held struct {
		a netip.Addr
		l LANLease
	}
	var all []held
	now := time.Now()
	for _, l := range st.DHCPServer.Leases {
		var b [4]byte
		if len(l.Address) != len(b) {
			return nil, fmt.Errorf("the leases of %s: networkctl status: an address of %d bytes", role, len(l.Address))
		}
		for i, v := range l.Address {
			b[i] = byte(v)
		}
		expires := time.UnixMicro(l.ExpirationRealtimeUSec).UTC()
		if !expires.After(now) {
			continue
		}
		var mac []string
		for _, v := range l.HardwareAddress[:min(max(l.HardwareAddressLength, 0), len(l.HardwareAddress))] {
			mac = append(mac, fmt.Sprintf("%02x", byte(v)))
		}
		a := netip.AddrFrom4(b)
		all = append(all, held{a, LANLease{Address: a.String(), MAC: strings.Join(mac, ":"), Expires: expires.Truncate(time.Second),
			Hostname: strings.Map(func(r rune) rune {
				if !unicode.IsPrint(r) {
					return -1
				}
				return r
			}, l.Hostname)}})
	}
	slices.SortFunc(all, func(x, y held) int { return x.a.Compare(y.a) })
	ls := make([]LANLease, len(all))
	for i, l := range all {
		ls[i] = l.l
	}
	return ls, nil
}

// lanEvery is how often lanWatch looks, in h.unit.
const lanEvery = 30

// lanWatch logs a clash of a bridge's network with another link's (an uplink's lease, say) once
// while it stays, and its end.
func (h *Hostd) lanWatch(ctx context.Context) {
	if !h.hasLAN() {
		return
	}
	logged := map[string]string{}
	for {
		if links, err := h.links(ctx); err == nil {
			for _, role := range h.R.Spec.Host.Bridges() {
				switch clash := h.lanClash(role, links); {
				case clash == logged[role]:
				case clash == "":
					h.O.logf("%s's network is its own again", role)
					logged[role] = clash
				default:
					h.O.logf("warning: %s", clash)
					logged[role] = clash
				}
			}
		}
		t := time.NewTimer(lanEvery * h.unit())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}
