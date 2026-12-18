package install

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/spec"
)

// cellRoute is a default route preferred (listed first, of a lower metric) to the wired one, on a
// link networkd does not configure.
const cellRoute = `{"dst":"default","gateway":"100.64.0.1","dev":"wwan0","metric":50}`

// The primary link is the one the seed named by the primary's role, whatever link holds the
// default route, or none does; where the seed named none, the default route's that plays no other
// role, a wired NIC's first; else the first wired NIC that plays none, but a bond's port.
func TestThePrimaryLink(t *testing.T) {
	t.Parallel()
	via := func(devs ...string) []ipRoute {
		var rs []ipRoute
		for _, d := range devs {
			rs = append(rs, ipRoute{Dst: "default", ipHop: ipHop{Gateway: "192.0.2.1", Dev: d}})
		}
		return rs
	}
	multipath := []ipRoute{{Dst: "default", Nexthops: []ipHop{{Gateway: "192.0.2.1", Dev: "edge"}, {Gateway: "10.0.0.1", Dev: "eth1"}}}}
	for _, c := range []struct {
		name  string
		seed  string // the seed's [Match] setting; empty: no file, so every NIC
		rs    []ipRoute
		links []string
		want  string
	}{
		{"named, its own default", "Name=uplink", via("uplink"), []string{"lo", "eth0", "uplink"}, "uplink"},
		{"named, another link preferred", "Name=uplink", via("wwan0", "uplink"), []string{"lo", "eth0", "uplink", "wwan0"}, "uplink"},
		{"named, another link's default alone", "Name=uplink", via("wwan0"), []string{"lo", "eth0", "uplink", "wwan0"}, "uplink"},
		{"named, no default", "Name=uplink", nil, []string{"lo", "eth0", "uplink"}, "uplink"},
		{"its rename missed", "Name=uplink", via("eth0"), []string{"lo", "eth0"}, "eth0"},
		{"its rename missed, no default", "Name=uplink", nil, []string{"lo", "edge", "eth0"}, "eth0"},
		{"not named", "", via("ens3"), []string{"lo", "ens2", "ens3"}, "ens3"},
		{"not named, no default", "", nil, []string{"lo", "ens3"}, "ens3"},
		{"not named, a secondary preferred", "", via("edge", "ens3"), []string{"lo", "edge", "ens3"}, "ens3"},
		{"not named, a tun device preferred", "", via("wg9", "ens3"), []string{"lo", "ens3", "wg9"}, "ens3"},
		{"not named, a secondary's default alone", "", via("edge"), []string{"lo", "edge", "ens3"}, "ens3"},
		{"not named, a secondary of a kernel's name", "", nil, []string{"lo", "eth9", "ens3"}, "ens3"},
		{"not named, a multipath default", "", multipath, []string{"lo", "edge", "eth1"}, "eth1"},
		{"not named, a cellular link preferred", "", via("wwan0", "ens3"), []string{"lo", "ens2", "ens3", "wwan0"}, "ens3"},
		{"not named, a cellular link's default alone", "", via("wwan0"), []string{"lo", "ens3", "wwan0"}, "ens3"},
		{"its rename missed, a cellular link's default alone", "Name=uplink", via("wwan0"), []string{"lo", "eth0", "wwan0"}, "eth0"},
		{"the seed unread, its role named", "", via("uplink"), []string{"lo", "ens2", "uplink"}, "uplink"},
		{"the seed unread, its role named, no default", "", nil, []string{"lo", "ens2", "uplink"}, "uplink"},
		{"the seed's role, not the release's", "Name=wan", nil, []string{"lo", "uplink", "wan"}, "wan"},
		{"not named, a bond's default beside a free NIC", "", via("wwan0", "bond0"), []string{"lo", "ens3@bond0", "ens4", "bond0", "wwan0"}, "bond0"},
		{"not named, a bond, no default", "", nil, []string{"lo", "ens3@bond0", "bond0"}, "bond0"},
		{"not named, a bond's default", "", via("bond0"), []string{"lo", "ens3@bond0", "bond0"}, "bond0"},
		{"not named, a secondary preferred to a bond", "", via("edge", "bond0"), []string{"lo", "edge", "ens3@bond0", "bond0"}, "bond0"},
		{"no wired NIC", "", via("wlan0"), []string{"lo", "wlan0"}, "wlan0"},
		{"no NIC", "", nil, []string{"lo", "docker0"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			h := netDaemon(t, newLink(t))
			h.R.Spec.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{
				"uplink": {Primary: true}, "edge": {}, "eth9": {}, "vpn": {Kind: spec.InterfaceTUN, Device: "wg9"}}}
			if c.seed != "" {
				if err := os.WriteFile(filepath.Join(h.Networkd, staticUnit("notes")), []byte("[Match]\n"+c.seed+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var ls []ipLink
			for _, n := range c.links {
				name, master, _ := strings.Cut(n, "@") // a port, of the master after @
				ls = append(ls, ipLink{Name: name, Master: master})
			}
			if got := h.primaryLink(c.rs, ls); got != c.want {
				t.Errorf("%q, want %q", got, c.want)
			}
		})
	}
}

// namedUplink has link's one NIC named by the primary's role, as a seed naming NICs by role does.
func namedUplink(t *testing.T, link *fakeLink) *Hostd {
	t.Helper()
	link.nic = "uplink"
	h := netDaemon(t, link)
	if err := os.WriteFile(filepath.Join(link.dir, staticUnit("notes")), []byte("[Match]\nName=uplink\n\n[Network]\nDHCP=ipv4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return h
}

// While another link holds the preferred default route, `network` shows the primary link with its
// own gateway, and a static change of it is applied, not undone.
func TestANetworkChangeWhileAnotherLinkIsPreferred(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	link.preferred = cellRoute
	h := namedUplink(t, link)
	api := h.Handler()
	var n Network
	if code := call(t, api, http.MethodGet, "/v1/network", nil, &n); code != http.StatusOK || n.Live.Interface != "uplink" || n.Live.Gateway != leaseGW {
		t.Fatalf("%d %+v", code, n.Live)
	}
	set := NetRequest{NetConfig: NetConfig{Mode: "static", Address: "10.0.0.60/24", Gateway: "10.0.0.254"}, RevertSecs: intp(0)}
	var e errOf
	if code := call(t, api, http.MethodPost, "/v1/network", set, &e); code != http.StatusOK {
		t.Fatalf("%d %s", code, e.Error)
	}
	if !slices.ContainsFunc(link.calls(), func(c []string) bool { return strings.Join(c, " ") == "networkctl reconfigure uplink" }) {
		t.Errorf("uplink was not reconfigured: %v", link.calls())
	}
	// Its own gateway that never comes is still an error, though another default route is there.
	link.mu.Lock()
	link.stuck = true
	link.mu.Unlock()
	set.Gateway = "10.0.0.253"
	if code := call(t, api, http.MethodPost, "/v1/network", set, &e); code != http.StatusInternalServerError || !strings.Contains(e.Error, "the default route via 10.0.0.253 did not reach") {
		t.Errorf("%d %s", code, e.Error)
	}
}

// On a VM naming no NIC by role, a static address without a gateway leaves the link no default
// route: the change is read on the link it was applied on, whatever link holds one.
func TestAStaticAddressWithoutAGatewayBesideAnotherDefaultRoute(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	h := netDaemon(t, link)
	link.onReload = func() { link.preferred = cellRoute }
	var e errOf
	if code := call(t, h.Handler(), http.MethodPost, "/v1/network", NetRequest{NetConfig: NetConfig{Mode: "static", Address: "10.0.0.60/24"}, RevertSecs: intp(0)}, &e); code != http.StatusOK {
		t.Fatalf("%d %s", code, e.Error)
	}
}

// Without any default route, `network` answers the primary link and no gateway, and says none.
func TestNetworkWithoutADefaultRouteSaysNone(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	link.gw = ""
	h := namedUplink(t, link)
	var n Network
	if code := call(t, h.Handler(), http.MethodGet, "/v1/network", nil, &n); code != http.StatusOK || n.Live.Interface != "uplink" || n.Live.Gateway != "" || len(n.Live.Gateways6) > 0 {
		t.Fatalf("%d %+v", code, n.Live)
	}
	for _, c := range []struct {
		live NetLive
		want string
	}{
		{n.Live, "interface  uplink 52:54:00:12:34:56\naddress    10.0.0.50/24\ngateway    none\ndns        10.0.0.1\n"},
		{NetLive{Interface: "uplink", MAC: "52:54:00:12:34:56", Addresses: []string{"10.0.0.50/24"}, Gateway: "10.0.0.1", Gateways6: []string{"fe80::1"}, DNS: []string{"10.0.0.1"}},
			"interface  uplink 52:54:00:12:34:56\naddress    10.0.0.50/24\ngateway    10.0.0.1, fe80::1\ndns        10.0.0.1\n"},
		{NetLive{}, "interface  none\naddress    \ngateway    none\ndns        \n"},
	} {
		var b strings.Builder
		printNetwork(&b, "notes-stow", Network{Source: "dhcp", Live: c.live})
		if !strings.HasPrefix(b.String(), c.want) {
			t.Errorf("got:\n%swant:\n%s", b.String(), c.want)
		}
	}
}

// The IPv6 default route watched, and the routers solicited, are the primary link's: while another
// link holds the preferred IPv4 default route, and while none is there.
func TestRoute6ReadsThePrimaryLinkWhateverTheDefaultRoute(t *testing.T) {
	t.Parallel()
	for _, v4 := range []string{"[" + cellRoute + "]", "[" + cellRoute + `,{"dst":"default","gateway":"10.0.0.1","dev":"ens3"}]`, "[]"} {
		for _, has := range []bool{true, false} {
			link := &routeLink{v4: v4, has: has}
			h := route6Hostd(t, link, true)
			if err := os.WriteFile(filepath.Join(h.Networkd, staticUnit("notes")), []byte("[Match]\nName=ens3\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if iface, ok, err := h.route6(context.Background()); iface != "ens3" || ok != has || err != nil {
				t.Errorf("%s: %q %v %v", v4, iface, ok, err)
			}
		}
	}
}
