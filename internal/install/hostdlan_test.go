package install

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
)

// lanLink is fakeLink with a bridge whose state networkctl tells (status), and links of its own for
// `ip` when addrs is set.
type lanLink struct {
	*fakeLink
	mu            sync.Mutex
	status, addrs string
}

func (l *lanLink) set(addrs string) { l.mu.Lock(); l.addrs = addrs; l.mu.Unlock() }

func (l *lanLink) Run(ctx context.Context, c Cmd) ([]byte, error) {
	l.mu.Lock()
	status, addrs := l.status, l.addrs
	l.mu.Unlock()
	switch args := strings.Join(c.Args, " "); {
	case args == "networkctl --json=short status lan":
		return []byte(status), nil
	case args == "ip -j address show" && addrs != "":
		return []byte(addrs), nil
	}
	return l.fakeLink.Run(ctx, c)
}

const lanBase = "192.168.77.1/24"

func lanHost() *spec.Host {
	return &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}, "edge": {}, "port1": {}, "port2": {Optional: true},
		"lan": {Kind: spec.InterfaceBridge, Members: []string{"port1", "port2"}, Address: lanBase, DHCP: &spec.DHCP{Pool: "192.168.77.100-192.168.77.199", Lease: "1h"}, Forward: []string{"uplink"}}}}
}

func lanDaemon(t *testing.T) (*lanLink, *Hostd) {
	link := &lanLink{fakeLink: newLink(t), status: "{}"}
	link.run = t.TempDir()
	link.nics = map[string]string{"lan": lanBase}
	link.nicAddr = map[string]string{"lan": lanBase}
	h := netDaemon(t, link.fakeLink)
	h.Host = link
	h.R, _ = testInstallerWith(t, "1.0.0", func(s *spec.Spec) { s.Host = lanHost() })
	h.RunNetworkd, h.SysNet, h.UdevData = link.run, t.TempDir(), t.TempDir()
	return link, h
}

func lanUnit(t *testing.T, l *lanLink) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(l.run, "09-notes-lan-override.network"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The operator moves the LAN under the same window as any NIC, and its DHCP server moves with it;
// what is not given stays.
func TestTheLANsOverride(t *testing.T) {
	t.Parallel()
	link, h := lanDaemon(t)
	api := h.Handler()
	set := func(want int, c NetConfig) NetAnswer {
		t.Helper()
		var a NetAnswer
		c.Mode = cmp.Or(c.Mode, "static")
		if code := call(t, api, "POST", "/v1/network", NetRequest{Role: "lan", NetConfig: c, RevertSecs: intp(maxRevertSecs)}, &a); code != want {
			t.Fatalf("%+v: %d %+v", c, code, a)
		}
		return a
	}
	// A pool and reservations move nothing: no window.
	kept := []kairos.Reservation{{MAC: "02:00:00:00:00:09", Address: "192.168.77.9"}}
	if a := set(200, NetConfig{Reservations: kept}); a.Pending != nil {
		t.Errorf("an address kept for a client awaits confirmation: %+v", a.Pending)
	}
	if u := lanUnit(t, link); !strings.Contains(u, "Address="+lanBase+"\n") || !strings.Contains(u, "PoolOffset=100\nPoolSize=100\nDefaultLeaseTimeSec=3600\n") ||
		!strings.Contains(u, "MACAddress=02:00:00:00:00:09\nAddress=192.168.77.9\n") || !strings.Contains(u, "ConfigureWithoutCarrier=yes\n") {
		t.Errorf("rendered:\n%s", u)
	}
	if a := set(200, NetConfig{DHCPPool: "192.168.77.50 - 192.168.77.59"}); a.Pending != nil || !reflect.DeepEqual(a.Override.Reservations, kept) || a.Override.DHCPPool != "192.168.77.50-192.168.77.59" {
		t.Errorf("a pool alone: %+v", a)
	}
	// An address that leaves the pool, then the reservations, outside is refused, naming the flag.
	for _, c := range []struct {
		c    NetConfig
		want string
	}{
		{NetConfig{Address: "10.9.0.1/24"}, "--dhcp-pool"},
		{NetConfig{Address: "10.9.0.1/24", DHCPPool: "10.9.0.10-10.9.0.19"}, "--dhcp-reserve"},
		{NetConfig{Mode: "dhcp"}, "a bridge has an address of its own"},
		{NetConfig{Mode: "none"}, "a bridge has an address of its own"},
		{NetConfig{Address: "192.0.2.1/24"}, "not a private address"},
		{NetConfig{Gateway: "192.168.77.2"}, "primary NIC's"},
		{NetConfig{DHCPPool: "192.168.77.1-192.168.77.9"}, "the bridge's own address"},
		{NetConfig{Reservations: []kairos.Reservation{{MAC: "02:00:00:00:00:09", Address: "192.168.78.9"}}}, "outside the subnet"},
		{NetConfig{Reservations: []kairos.Reservation{{MAC: "02:00:00:00:00:09", Address: "192.168.77.1"}}}, "the bridge's own address"},
		{NetConfig{Reservations: []kairos.Reservation{{MAC: "03:00:00:00:00:09", Address: "192.168.77.9"}}}, "not a unicast MAC"},
		{NetConfig{Reservations: append(slices.Clone(kept), kairos.Reservation{MAC: "02:00:00:00:00:09", Address: "192.168.77.10"})}, "given twice"},
		{NetConfig{Reservations: append(slices.Clone(kept), kairos.Reservation{MAC: "02:00:00:00:00:0a", Address: "192.168.77.9"})}, "given twice"},
	} {
		var e errOf
		c.c.Mode = cmp.Or(c.c.Mode, "static")
		if code := call(t, api, "POST", "/v1/network", NetRequest{Role: "lan", NetConfig: c.c}, &e); code != http.StatusBadRequest || !strings.Contains(fmt.Sprint(e), c.want) {
			t.Errorf("%+v: %d %v, want %q", c.c, code, e, c.want)
		}
	}
	a := set(200, NetConfig{Address: "10.9.0.1/24", DHCPPool: "10.9.0.10-10.9.0.19", Reservations: []kairos.Reservation{}})
	if a.Pending == nil || a.Pending.Role != "lan" || len(a.Override.Reservations) != 0 || nicAddr(link.fakeLink, "lan") != "10.9.0.1/24" {
		t.Fatalf("moved: %+v, lan runs %s", a, nicAddr(link.fakeLink, "lan"))
	}
	if code := call(t, api, "POST", "/v1/network/revert", nil, fresh(&a)); code != 200 || a.Override.Address != lanBase || !strings.Contains(lanUnit(t, link), "Address=192.168.77.9\n") {
		t.Fatalf("the revert: %d %+v", code, a)
	}
	// Back to the release's, of the same address: nothing to confirm.
	if code := call(t, api, "POST", "/v1/network/reset", NetResetRequest{Role: "lan"}, fresh(&a)); code != 200 || a.Pending != nil || fileExists(filepath.Join(link.run, "09-notes-lan-override.network")) || !strings.Contains(a.Message, "the release's settings of lan") {
		t.Errorf("the reset: %d %+v", code, a)
	}
	// A port has no address to set.
	var e errOf
	if code := call(t, api, "POST", "/v1/network", NetRequest{Role: "port1", NetConfig: NetConfig{Mode: "dhcp"}}, &e); code != 400 || !strings.Contains(fmt.Sprint(e), "a port of the bridge lan") {
		t.Errorf("a port: %d %v", code, e)
	}
	// `network` tells the bridge as any NIC with settings of its own, and no port.
	var n Network
	if code := call(t, api, "GET", "/v1/network", nil, &n); code != 200 || len(n.Roles) != 2 || n.Roles[0].Role != "edge" || n.Roles[1].Role != "lan" {
		t.Errorf("the roles: %d %+v", code, n.Roles)
	}
	// A pool is no NIC's.
	for _, role := range []string{"", "edge"} {
		if code := call(t, api, "POST", "/v1/network", NetRequest{Role: role, NetConfig: NetConfig{Mode: "dhcp", DHCPPool: "10.0.0.2-10.0.0.3"}}, &e); code != 400 || !strings.Contains(fmt.Sprint(e), "are a bridge's") {
			t.Errorf("a pool of %q: %d %v", role, code, e)
		}
	}
}

// The LAN is the operator's: the app's socket reads it, and neither sets, resets, keeps nor undoes a
// change of it; the other NICs stay the app's too.
func TestTheAppOnlyReadsTheLAN(t *testing.T) {
	t.Parallel()
	link, h := lanDaemon(t)
	link.nics["edge"], link.nicAddr["edge"] = "", ""
	op, app := h.routes(false), asCaller(h, "")
	move := NetRequest{Role: "lan", NetConfig: NetConfig{Mode: "static", Address: "10.9.0.1/24", DHCPPool: "10.9.0.10-10.9.0.19"}, RevertSecs: intp(maxRevertSecs)}
	refused := func(path string, body any) {
		t.Helper()
		var e errOf
		if code := call(t, app, "POST", path, body, &e); code != http.StatusForbidden || !strings.Contains(fmt.Sprint(e), "its operator changes alone") {
			t.Errorf("%s: %d %v", path, code, e)
		}
	}
	refused("/v1/network", move)
	refused("/v1/network/reset", NetResetRequest{Role: "lan"})
	if got := nicAddr(link.fakeLink, "lan"); got != lanBase {
		t.Fatalf("the app moved the LAN to %s", got)
	}
	if code := call(t, op, "POST", "/v1/network", move, nil); code != 200 {
		t.Fatalf("the operator: %d", code)
	}
	refused("/v1/network/confirm", nil)
	refused("/v1/network/revert", nil)
	var l LANs
	if code := call(t, app, "GET", "/v1/lan", nil, &l); code != 200 || len(l.LANs) != 1 || l.LANs[0].Addresses[0] != "10.9.0.1/24" {
		t.Errorf("the app reads the LAN: %d %+v", code, l)
	}
	if code := call(t, op, "POST", "/v1/network/confirm", nil, nil); code != 200 {
		t.Errorf("the operator keeps it: %d", code)
	}
	if code := call(t, app, "POST", "/v1/network", NetRequest{Role: "edge", NetConfig: NetConfig{Mode: "dhcp"}, RevertSecs: intp(0)}, nil); code != 200 {
		t.Errorf("the app on another NIC: %d", code)
	}
}

// A boot renders the LAN's override again, its DHCP server with it; a release that declares no DHCP
// server any more has none, whatever was recorded.
func TestTheLANsOverrideAtBoot(t *testing.T) {
	t.Parallel()
	link, h := lanDaemon(t)
	if code := call(t, h.Handler(), "POST", "/v1/network", NetRequest{Role: "lan", NetConfig: NetConfig{Mode: "static", Address: "10.9.0.1/24", DHCPPool: "10.9.0.10-10.9.0.19"}, RevertSecs: intp(0)}, nil); code != 200 {
		t.Fatal(code)
	}
	want := lanUnit(t, link)
	f := h.netFiles().forRole("lan")
	if err := os.Remove(f.overrideUnit()); err != nil {
		t.Fatal(err)
	}
	if err := f.boot(h.O.Log); err != nil || lanUnit(t, link) != want {
		t.Errorf("%v:\n%s\nwant:\n%s", err, lanUnit(t, link), want)
	}
	lan := h.R.Spec.Host.Interfaces["lan"]
	lan.DHCP = nil
	h.R.Spec.Host.Interfaces["lan"] = lan
	if err := f.boot(h.O.Log); err != nil || strings.Contains(lanUnit(t, link), "DHCP") || !strings.Contains(lanUnit(t, link), "Address=10.9.0.1/24\n") {
		t.Errorf("%v:\n%s", err, lanUnit(t, link))
	}
	var e errOf
	if code := call(t, h.Handler(), "POST", "/v1/network", NetRequest{Role: "lan", NetConfig: NetConfig{Mode: "static", DHCPPool: "10.9.0.2-10.9.0.3"}}, &e); code != 400 || !strings.Contains(fmt.Sprint(e), "has no DHCP server") {
		t.Errorf("a pool without a server: %d %v", code, e)
	}
}

// The LAN as it is: its ports by their cable, the clients of networkd's table whose lease runs, a
// name of theirs kept to what prints, and another link on its range.
func TestTheLANsState(t *testing.T) {
	t.Parallel()
	link, h := lanDaemon(t)
	later, gone := time.Now().Add(time.Hour).Truncate(time.Second).UTC(), time.Now().Add(-time.Minute)
	lease := func(last int, name string, at time.Time) string {
		return fmt.Sprintf(`{"Address":[192,168,77,%d],"Hostname":"%s","HardwareAddressLength":6,"HardwareAddress":[2,0,0,0,0,%d,0,0],"ExpirationRealtimeUSec":%d}`, last, name, last, at.UnixMicro())
	}
	link.status = `{"DHCPServer":{"PoolOffset":100,"Leases":[` + lease(120, `b\u001b[31m`, later) + "," + lease(101, "pc1", later) + "," + lease(102, "gone", gone) + `]}}`
	const wan = `{"ifname":"uplink","operstate":"UP","addr_info":[{"family":"inet","local":"%s","prefixlen":24,"scope":"global"}]}`
	const rest = `,{"ifname":"lan","operstate":"UP","addr_info":[{"family":"inet","local":"192.168.77.1","prefixlen":24,"scope":"global"}]},{"ifname":"port1","operstate":"UP","addr_info":[]}`
	link.set("[" + fmt.Sprintf(wan, "192.0.2.9") + rest + "]")
	var l LANs
	if code := call(t, h.Handler(), "GET", "/v1/lan", nil, &l); code != 200 {
		t.Fatal(code)
	}
	want := LANs{LANs: []LAN{{Role: "lan", Addresses: []string{lanBase}, DHCPPool: "192.168.77.100-192.168.77.199", Ports: []LANPort{{"port1", "up"}, {"port2", "absent"}}, Reservations: []kairos.Reservation{},
		Leases: []LANLease{{"192.168.77.101", "02:00:00:00:00:65", "pc1", later}, {"192.168.77.120", "02:00:00:00:00:78", "b[31m", later}}}}}
	if !reflect.DeepEqual(l, want) {
		t.Errorf("%+v\nwant %+v", l, want)
	}
	link.set("[" + fmt.Sprintf(wan, "192.168.77.50") + rest + "]")
	if l := h.lans(context.Background()); !strings.Contains(l[0].Clash, "uplink's network 192.168.77.0/24 overlaps lan's") || !strings.Contains(l[0].Clash, "network set --role lan") || l[0].Error != "" {
		t.Errorf("a clash: %+v", l[0])
	}
	link.mu.Lock()
	link.status = "{"
	link.mu.Unlock()
	if l := h.lans(context.Background()); !strings.Contains(l[0].Error, "the leases of lan") || len(l[0].Addresses) != 1 {
		t.Errorf("leases that do not read: %+v", l[0])
	}
}

// A clash is logged once while it stays, and its end.
func TestALANsClashIsLogged(t *testing.T) {
	t.Parallel()
	link, h := lanDaemon(t)
	var log syncBuffer
	h.O.Log = &log
	links := func(wan string) string {
		return fmt.Sprintf(`[{"ifname":"uplink","addr_info":[{"family":"inet","local":%q,"prefixlen":24,"scope":"global"}]},{"ifname":"lan","addr_info":[{"family":"inet","local":"192.168.77.1","prefixlen":24,"scope":"global"}]}]`, wan)
	}
	link.set(links("192.168.77.50"))
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.lanWatch(ctx) }()
	eventually(t, "the clash logged", func() bool {
		return strings.Contains(log.String(), "warning: uplink's network 192.168.77.0/24 overlaps")
	})
	link.set(links("192.0.2.9"))
	eventually(t, "its end logged", func() bool { return strings.Contains(log.String(), "lan's network is its own again") })
	stop()
	<-done
	if n := strings.Count(log.String(), "warning: "); n != 1 {
		t.Errorf("logged %d times:\n%s", n, log.String())
	}
}

// The bridge's own frames, and its clients' traffic out, pass both of the VM's forward chains; a
// Docker host has no bridge, so no rule and no warning of one.
func TestTheLANsForwarding(t *testing.T) {
	t.Parallel()
	h := lanHost()
	own := func(role string) string { return role }
	if got := string(forwardNft(h, own)); got != "iifname \"lan\" oifname \"lan\" accept\niifname \"lan\" oifname \"uplink\" accept\n" {
		t.Errorf("nft:\n%s", got)
	}
	rules, unmapped := forwardRules(h, "X", own)
	if !strings.Contains(string(rules), "-A X -i lan -o lan -j ACCEPT\n") || !strings.Contains(string(rules), "-A X -i lan -o uplink -j ACCEPT\n") || len(unmapped) > 0 {
		t.Errorf("%v:\n%s", unmapped, rules)
	}
	docker := func(role string) string { return map[string]string{"uplink": "eth0"}[role] }
	if rules, unmapped := forwardRules(h, "X", docker); rules != nil || len(unmapped) > 0 {
		t.Errorf("on a Docker host without a bridge: %v:\n%s", unmapped, rules)
	}
}

func TestReservationsFlag(t *testing.T) {
	t.Parallel()
	if got, err := reservationsFlag(nil); got != nil || err != nil {
		t.Errorf("not given: %v %v", got, err)
	}
	if got, err := reservationsFlag([]string{"none"}); got == nil || len(got) != 0 || err != nil {
		t.Errorf("none: %v %v", got, err)
	}
	if got, err := reservationsFlag([]string{"02:00:00:00:00:01=10.0.0.9"}); err != nil || !reflect.DeepEqual(got, []kairos.Reservation{{MAC: "02:00:00:00:00:01", Address: "10.0.0.9"}}) {
		t.Errorf("one: %v %v", got, err)
	}
	if _, err := reservationsFlag([]string{"none", "x"}); err == nil {
		t.Error("none beside another is taken")
	}
}

// `lan`, `status` and the flags of `network set`, as typed: none of --dhcp-reserve reaches the daemon
// as an empty list, and nothing given as nothing at all.
func TestTheLANCommands(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	at := time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC)
	l := LANs{LANs: []LAN{{Role: "lan", Addresses: []string{lanBase}, DHCPPool: "192.168.77.100-192.168.77.199", Ports: []LANPort{{"port1", "up"}, {"port2", "absent"}},
		Reservations: []kairos.Reservation{{MAC: "02:00:00:00:00:09", Address: "192.168.77.9"}}, Leases: []LANLease{{"192.168.77.101", "02:00:00:00:00:65", "pc1", at}, {"192.168.77.120", "02:00:00:00:00:78", "", at}},
		Clash: "wan's network 192.168.77.0/24 overlaps lan's"}}}
	var bodies []string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/lan", func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, l) })
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, Status{Format: MachineFormat, Name: "notes", OS: Version{"1.0.0", 1}, Job: "idle", LANs: l.LANs})
	})
	mux.HandleFunc("/v1/network", func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(b)
		bodies = append(bodies, string(b))
		reply(w, 200, NetAnswer{Message: "applied"})
	})
	sock := servedHandler(t, mux)
	out, err := ctl(e, sock, "lan")
	if err != nil {
		t.Fatal(err, out)
	}
	st, err := ctl(e, sock, "status")
	if err != nil {
		t.Fatal(err, st)
	}
	plainGolden(t, "vm-lan", out+"--\n"+st)
	for _, c := range []struct {
		args []string
		has  string
		want bool
	}{
		{[]string{"--dhcp-reserve", "none"}, `"dhcp_reservations":[]`, true},
		{nil, "dhcp_reservations", false},
		{[]string{"--dhcp-pool", "10.9.0.2-10.9.0.9", "--dhcp-reserve", "02:00:00:00:00:01=10.9.0.50"}, `"dhcp_pool":"10.9.0.2-10.9.0.9","dhcp_reservations":[{"mac":"02:00:00:00:00:01","address":"10.9.0.50"}]`, true},
	} {
		bodies = nil
		if out, err := ctl(e, sock, append([]string{"network", "set", "--role", "lan", "--mode", "static"}, c.args...)...); err != nil || len(bodies) != 1 || strings.Contains(bodies[0], c.has) != c.want {
			t.Errorf("%v: %v %q\n%s", c.args, err, bodies, out)
		}
	}
}

// A bridge's port is made and attached as any NIC, with no address: the bridge has it.
func TestALANsPortHasNoAddress(t *testing.T) {
	attachDirs(t)
	r, _ := testInstallerWith(t, "1.0.0", func(s *spec.Spec) { s.Host = lanHost() })
	p := Platform{ISO: true}
	got, err := machineInterfaces(r.Spec, []string{"port1=none,attach=br7", "port2=mac=02:00:00:00:00:02,attach=br8"}, p)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range got {
		if i.Role == "lan" || strings.HasPrefix(i.Role, "port") && (i.Mode != IfaceNone || i.Address != "" || i.MAC == "") {
			t.Errorf("%+v", i)
		}
	}
	for _, g := range []string{"port1=dhcp", "port1=static,address=10.0.0.2/24", "port1=address=10.0.0.2/24"} {
		if _, err := machineInterfaces(r.Spec, []string{g}, p); err == nil || !strings.Contains(err.Error(), "port1 is a port of the bridge lan") {
			t.Errorf("%s: %v", g, err)
		}
	}
	if _, err := machineInterfaces(r.Spec, []string{"lan=none"}, p); err == nil || !strings.Contains(err.Error(), "not one of") {
		t.Errorf("the bridge given a NIC: %v", err)
	}
	// A port joins the LAN to its network: one of its own, asked for.
	for want, given := range map[string][]string{
		"attach=br0 is uplink's network too":           {"uplink=attach=br0", "port1=attach=br0"},
		"attach=br2 is edge's network too":             {"edge=none,attach=br2", "port1=attach=br2"},
		"attach=br7 is port2's network too: two ports": {"port1=attach=br7", "port2=attach=br7"},
	} {
		if _, err := machineInterfaces(r.Spec, given, p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", given, err, want)
		}
	}
	nics, err := machineInterfaces(r.Spec, []string{"uplink=attach=br0"}, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := portsAttached(r.Spec.Host, nics); err == nil || !strings.Contains(err.Error(), "--interface port1=attach=…: port1 is a port of the VM's LAN lan") {
		t.Errorf("a port on no network: %v", err)
	}
	if nics, err = machineInterfaces(r.Spec, []string{"port1=attach=LAN Ports"}, p); err != nil || portsAttached(r.Spec.Host, nics) != nil {
		t.Errorf("a port group with a space: %v", err)
	}
	for _, bad := range []string{" a", "a ", "a\x1b[31m", "", strings.Repeat("a", 256)} {
		if _, err := machineInterfaces(r.Spec, []string{"port1=attach=" + bad}, p); err == nil {
			t.Errorf("attach=%q taken", bad)
		}
	}
	if _, err := machineInterfaces(r.Spec, []string{"uplink=mac=02:00:00:00:00:0a", "edge=mac=02:00:00:00:00:0b", "port1=mac=02:00:00:00:00:0c"}, Platform{Install: true}); err != nil {
		t.Errorf("a server, whose NICs are cabled: %v", err)
	}
	a := NetAttach{Role: "port2", MAC: "02:00:00:00:00:02", Mode: IfaceDHCP}
	if err := AttachNIC(r, t.TempDir(), a, io.Discard); err == nil || !strings.Contains(err.Error(), "a port of the bridge lan") {
		t.Errorf("attached by DHCP: %v", err)
	}
	a.Mode = ""
	if err := AttachNIC(r, t.TempDir(), a, io.Discard); err != nil {
		t.Errorf("attached: %v", err)
	}
}

// An override made when the release had no DHCP server takes the one the release declares since,
// where its pool fits the override's address; where it does not, a pool can be given.
func TestAnOverrideOlderThanTheDHCPServer(t *testing.T) {
	t.Parallel()
	i := lanHost().Interfaces["lan"]
	for address, want := range map[string]string{"192.168.77.2/24": i.DHCP.Pool, "10.9.0.1/24": ""} {
		c := NetConfig{Mode: IfaceStatic, Address: address}
		if b, err := bridgeConfig(i, &c); err != nil || b.Pool != want || b.Address != address {
			t.Errorf("%s: %+v, %v", address, b, err)
		}
	}
	f := netFiles{role: "lan", host: lanHost()}
	cur := NetConfig{Mode: IfaceStatic, Address: "10.9.0.1/24"}
	if n, err := f.lanNext(&cur, NetConfig{Mode: IfaceStatic, DHCPPool: "10.9.0.10-10.9.0.19"}); err != nil || n.DHCPPool != "10.9.0.10-10.9.0.19" || n.Address != cur.Address {
		t.Errorf("a pool for the address in force: %+v, %v", n, err)
	}
}

// The command a clash names is one the LAN takes: without a DHCP server it has no pool to give.
func TestAClashNamesACommandTheLANTakes(t *testing.T) {
	t.Parallel()
	_, h := lanDaemon(t)
	link := func(name string) ipLink {
		var l ipLink
		if err := json.Unmarshal([]byte(`{"ifname":"`+name+`","addr_info":[{"family":"inet","local":"192.168.77.1","prefixlen":24,"scope":"global"}]}`), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	links := []ipLink{link("lan"), link("edge")}
	if c := h.lanClash("lan", links); !strings.Contains(c, "--dhcp-pool") {
		t.Errorf("with a DHCP server: %q", c)
	}
	lan := h.R.Spec.Host.Interfaces["lan"]
	lan.DHCP = nil
	h.R.Spec.Host.Interfaces["lan"] = lan
	if c := h.lanClash("lan", links); c == "" || strings.Contains(c, "--dhcp-pool") {
		t.Errorf("without one: %q", c)
	}
}

// What an L4 route answers on port 53, on the bridge or everywhere, the VM's own resolver does not;
// without a bridge no client is sent to it.
func TestAServiceOnPort53AnswersTheLAN(t *testing.T) {
	t.Parallel()
	in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), Firewall: filepath.Join(t.TempDir(), "nftables.d"), Host: &nftHost{}, Log: io.Discard}}
	in.R.Spec.Host = lanHost()
	in.R.Spec.L4.Routes = []spec.L4Route{{Name: "dns", Protocol: "udp", Port: 53, Upstream: "dns:53", Interfaces: []string{"lan"}},
		{Name: "tcp", Protocol: "tcp", Port: 53, Upstream: "dns:53"}, {Name: "mq", Protocol: "tcp", Port: 1883, Upstream: "mq:1883"}}
	env := NewEnvFile()
	env.Set(HTTPPortVar, "80")
	env.Set(HTTPSPortVar, "443")
	rules := func(off ...string) string {
		t.Helper()
		if err := in.openPorts(context.Background(), env, hostNet{off: off}); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(filepath.Join(in.O.Firewall, "dns", "notes-dns.nft"))
		return string(b)
	}
	if got := rules(); !strings.HasSuffix(got, "\niifname \"lan\" udp dport 53 return\ntcp dport 53 return\n") {
		t.Errorf("served:\n%s", got)
	}
	if got := rules("dns"); got != "" {
		t.Errorf("its service off:\n%s", got)
	}
	// The clients its allowlist leaves out ask the VM's resolver.
	in.R.Spec.L4.Routes[0].AllowInput, in.R.Spec.L4.Routes[1].AllowInput = "DNS_SOURCES", "NO_SOURCES"
	env.Set("DNS_SOURCES", "192.168.77.0/25")
	if got := rules(); !strings.HasSuffix(got, "writes.\niifname \"lan\" udp dport 53 ip saddr { 192.168.77.0/25 } return\n") {
		t.Errorf("with allowlists:\n%s", got)
	}
	delete(in.R.Spec.Host.Interfaces, "lan")
	if got := rules(); got != "" {
		t.Errorf("without a bridge:\n%s", got)
	}
}

// A release whose bridge has the name of a NIC of the VM's is refused before its OS is written: the
// NIC would keep the name.
func TestAnUpgradeToABridgeOfANICsName(t *testing.T) {
	t.Parallel()
	for _, f := range []string{"", "10-notes-lan.link", "10-notes-lan.network", "10-notes-port1.link", "attached lan", "attached port1"} {
		in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir(), NetworkdDir: t.TempDir(), Preloaded: true, Log: io.Discard}}
		in.R.Spec.Host = lanHost()
		file, content := filepath.Join(in.O.NetworkdDir, f), ""
		if role, ok := strings.CutPrefix(f, "attached "); ok { // no boot wrote its files yet
			file, content = filepath.Join(in.O.Dir, interfacesFile), "- {role: "+role+", mac: \"02:00:00:00:00:01\", mode: none}\n"
		}
		if f != "" {
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		refused := strings.Contains(f, "lan")
		_, err := in.upgradeFits(NewEnvFile(), "internal")
		for what, err := range map[string]error{"upgrade": err, "install": in.Install(context.Background())} {
			if is := err != nil && strings.Contains(err.Error(), "host.interfaces.lan is a bridge in this release"); is != refused {
				t.Errorf("%s, %q: %v", what, f, err)
			} else if _, ok := Refusal(err); is && !ok {
				t.Errorf("%s, %q: no refusal: %v", what, f, err)
			}
		}
	}
}

// Another host may have a bridge of its own in the LAN's place, named as a NIC is: what is held to
// the role, and its forwarding, then have a device. Without one the role asks nothing of it.
func TestADockerHostsOwnBridge(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in, _, _ := gateway(t, 0)
	in.R.Spec.Host.Interfaces["lan"] = lanHost().Interfaces["lan"]
	in.O.Tune = &tune.System{Root: t.TempDir()}
	in.O.Docker = hostFunc(func(Cmd) ([]byte, error) { return []byte("29.0|Ubuntu|[]"), nil })
	lan := func() tune.Interface {
		t.Helper()
		in.tuned = nil
		sys, err := in.tuneSystem(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return sys.Interfaces[slices.IndexFunc(sys.Interfaces, func(i tune.Interface) bool { return i.Role == "lan" })]
	}
	if i := lan(); len(i.Forward) > 0 {
		t.Errorf("no bridge here, and its forwarding is told: %+v", i)
	}
	env := NewEnvFile()
	in.O.Interfaces["lan"] = "br0"
	if err := in.interfaceVars(env); err != nil {
		t.Fatal(err)
	}
	if v, _ := env.Get(InterfaceVar("lan")); v != "br0" {
		t.Errorf("recorded %q", v)
	}
	if i := lan(); !slices.Equal(i.Forward, []string{"uplink"}) {
		t.Errorf("with a bridge: %+v", i)
	}
	if rules, _ := forwardRules(in.R.Spec.Host, "X", func(r string) string { return in.roleDevice(r, none) }); !strings.Contains(string(rules), "-i br0 -o eth0 -j ACCEPT") {
		t.Errorf("%s", rules)
	}
}

// The VM's own resolver holds port 53 on an address no route is reached at; the bridge's own, where
// a DNS service answers, is probed.
func TestTheVMsResolverIsNoHolderOfPort53(t *testing.T) {
	t.Parallel()
	for held, free := range map[string]bool{kairos.ResolverAddr: true, "192.168.77.1": false} {
		in := &Installer{R: testRelease(t, "1.0.0"), O: Options{Firewall: "/run/nftables.d",
			HostAddrs:   func() []string { return []string{"192.168.77.1", kairos.ResolverAddr} },
			PortFree:    func(h string, _ int) bool { return h != held },
			UDPPortFree: func(h string, _ int) bool { return h != held }}}
		for _, proto := range []string{"tcp", "udp"} {
			routes := []spec.L4Route{{Name: "dns", Protocol: proto, Port: 53, Upstream: "dns:53"}}
			in.R.Spec.L4.Routes = routes
			if err := in.l4Free(routes, none, nil); (err == nil) != free {
				t.Errorf("%s, 53 held on %s: %v", proto, held, err)
			}
		}
		// Docker publishes the front's port on every address, which the resolver's keeps it from.
		tls := []spec.L4Route{{Name: "dot", Protocol: "tcp", Port: 53, Upstream: "dns:53", TLS: &spec.L4TLS{}}}
		if err := in.l4Free(tls, none, nil); !tls[0].Terminated() || err == nil {
			t.Errorf("a route the front terminates, 53 held on %s: taken", held)
		}
	}
}

// vm create refuses a LAN's port on no network of its own; a seed names it as the LAN's, for what
// creates the VM to attach.
func TestALANsPortIsAttachedByWhoCreatesTheVM(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.r.Spec.Host = lanHost()
	err := v.create(VMCreate{Platform: "proxmox", SSHAllow: []string{"192.0.2.0/24"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "port1 is a port of the VM's LAN lan: give the network it serves") {
		t.Errorf("vm create: %v", err)
	}
	if err := v.create(VMCreate{Platform: "proxmox", SSHAllow: []string{"192.0.2.0/24"}, Interfaces: []string{"port1=attach=vmbr7"}}, nil); err != nil {
		t.Errorf("vm create, attached: %v", err)
	}
	in := v.installer(func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	})
	s, err := in.SeedVM(context.Background(), &VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops", SSHKey: v.key}, SeedOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range s.Interfaces {
		if want := map[string]string{"port1": "lan"}[i.Role]; i.Bridge != want || i.Attach != "" {
			t.Errorf("%+v, want a port of %q", i, want)
		}
	}
}
