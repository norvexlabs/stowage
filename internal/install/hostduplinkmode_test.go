package install

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
)

// fakeNM is NetworkManager beside the host's other commands: a NIC of up is connected, one of nics
// is there. `device disconnect` and `connection up` move it, and `device reapply` fails on one that
// is not connected, as NetworkManager 1.54.3's do.
type fakeNM struct {
	Tool
	mu      sync.Mutex
	nics    []string
	up      map[string]bool
	metered string            // the NIC that is
	routes  string            // `ip -j route show default`'s answer; empty: Tool's
	fail    string            // the command, joined, that fails
	domains map[string]string // each link's, as systemd-resolved has them
	stuck   bool              // a disconnect leaves the NIC connected
	ran     []string
}

func (f *fakeNM) Run(ctx context.Context, c Cmd) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := strings.Join(c.Args, " ")
	if line == "ip -j route show default" && f.routes != "" {
		return []byte(f.routes), nil
	}
	if len(c.Args) > 1 && c.Args[0] == "resolvectl" && c.Args[1] == "domain" {
		if len(c.Args) > 2 {
			f.ran = append(f.ran, line)
			f.domains[c.Args[2]] = strings.TrimSpace(strings.Join(c.Args[3:], " "))
		}
		var b strings.Builder
		b.WriteString("Global:\n")
		for i, l := range slices.Sorted(maps.Keys(f.domains)) {
			fmt.Fprintf(&b, "Link %d (%s): %s\n", i+2, l, f.domains[l])
		}
		return []byte(b.String()), nil
	}
	if c.Args[0] == "nmcli" || c.Args[0] == "networkctl" || c.Args[0] == "systemctl" && c.Args[1] == "start" {
		if !strings.HasPrefix(line, "nmcli -t") {
			f.ran = append(f.ran, line)
		}
		if line == f.fail {
			return nil, errors.New("failed")
		}
	}
	if c.Args[0] != "nmcli" {
		return f.Tool.Run(ctx, c)
	}
	role := c.Args[len(c.Args)-1]
	switch {
	case strings.HasPrefix(line, "nmcli device disconnect "):
		if !f.up[role] {
			return nil, errors.New("This device is not active")
		}
		f.up[role] = f.stuck
	case strings.HasPrefix(line, "nmcli device reapply ") && !f.up[role]:
		return nil, errors.New("Device is not activated")
	case strings.HasPrefix(line, "nmcli --wait 0 connection up id notes-"):
		role = strings.TrimPrefix(role, "notes-")
		if !slices.Contains(f.nics, role) {
			return nil, errors.New("No suitable device found")
		}
		f.up[role] = true
	case strings.HasPrefix(line, "nmcli -t "):
		var b strings.Builder
		for _, n := range f.nics {
			state, addr := "30 (disconnected)", ""
			if f.up[n] {
				state, addr = "100 (connected)", "IP4.ADDRESS[1]:192.0.2.9/24\n"
			}
			fmt.Fprintf(&b, "GENERAL.DEVICE:%s\nGENERAL.STATE:%s\nGENERAL.METERED:%s\nGENERAL.IP4-CONNECTIVITY:4 (full)\n%s\n", n, state, map[bool]string{true: "yes (guessed)", false: "no (guessed)"}[n == f.metered], addr)
		}
		return []byte(b.String()), nil
	}
	return nil, nil
}

func (f *fakeNM) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ran)
}

// withUplinks gives h the uplinks order beside the primary lan, their NICs connected; metered is one
// that is.
func withUplinks(t *testing.T, h *Hostd, order []string, metered string) *fakeNM {
	t.Helper()
	nm := &fakeNM{Tool: h.Host, up: map[string]bool{}, metered: metered}
	nics := map[string]spec.HostInterface{"lan": {Primary: true}}
	for _, r := range order {
		if r != "lan" {
			nics[r], nm.up[r] = spec.HostInterface{}, true
			nm.nics = append(nm.nics, r)
		}
	}
	s, r := *h.R.Spec, *h.R
	s.Host = &spec.Host{Interfaces: nics, Uplinks: &spec.Uplinks{Order: order}}
	r.Spec, h.R = &s, &r
	h.Host, h.RunNM = nm, filepath.Join(t.TempDir(), "nm")
	return nm
}

// modeDaemon is a daemon of the uplinks order, its network the fake link's lease.
func modeDaemon(t *testing.T, order ...string) (*Hostd, *fakeNM) {
	t.Helper()
	link := newLink(t)
	link.nic = "lan"
	h := netDaemon(t, link)
	nm := withUplinks(t, h, order, "")
	if err := os.WriteFile(h.InstallNet, []byte("mode: dhcp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.NetResume()
	return h, nm
}

// profile is the profile of role the mode rendered; empty: the image's applies.
func profile(h *Hostd, role string) string {
	raw, _ := os.ReadFile(uplinkProfileFile(h.RunNM, "notes", role))
	return string(raw)
}

// primaryFile is the primary's networkd file.
func primaryFile(h *Hostd) string {
	file, _, _ := h.netFiles().lastResort()
	raw, _ := os.ReadFile(file)
	return string(raw)
}

const nowhere = "\n[Route]\nType=unreachable\nDestination=0.0.0.0/0\nMetric=25000\n"

// force keeps every other uplink out of use and lets no traffic take the primary; auto brings them
// back, at once; each is recorded once applied.
func TestForcingAnUplink(t *testing.T) {
	t.Parallel()
	h, nm := modeDaemon(t, "wan", "lte", "gone")
	nm.mu.Lock()
	nm.nics = []string{"wan", "lte"}
	nm.mu.Unlock()
	var u Uplinks
	if code := call(t, h.routes(true), "POST", "/v1/uplinks", kairos.UplinkMode{Mode: "force", Role: "lte"}, &u); code != 200 || u.Mode != "force" || u.Role != "lte" || !strings.Contains(u.Message, "lte alone is used") {
		t.Fatalf("%d: %+v", code, u)
	}
	if u.Uplinks[0].State != uplinkOff || u.Uplinks[1].State != uplinkOnline || u.Uplinks[3].State != uplinkOff || !u.Uplinks[3].LastResort {
		t.Errorf("told: %+v", u.Uplinks)
	}
	for _, role := range []string{"wan", "gone"} {
		if p := profile(h, role); !strings.Contains(p, "\nautoconnect=false\n") {
			t.Errorf("%s:\n%s", role, p)
		}
	}
	if p := profile(h, "lte"); p != "" || nm.up["wan"] || !nm.up["lte"] {
		t.Errorf("lte's %q; up: %v", p, nm.up)
	}
	if p := primaryFile(h); !strings.Contains(p, "RouteMetric=30000\n") || !strings.HasSuffix(p, nowhere) {
		t.Errorf("the primary:\n%s", p)
	}
	if i, err := os.Stat(uplinkProfileFile(h.RunNM, "notes", "wan")); err != nil || i.Mode().Perm() != 0o600 {
		t.Errorf("the profile's mode: %v, %v", i, err)
	}
	if m, err := readUplinkMode(h.O.Dir, h.R.Spec.Host); err != nil || m != (kairos.UplinkMode{Mode: "force", Role: "lte"}) {
		t.Errorf("recorded %v, %v", m, err)
	}
	// A daemon started again changes nothing.
	n := len(nm.calls())
	h.NetResume()
	if c := nm.calls(); len(c) != n || h.mode().Mode != "force" {
		t.Errorf("started again in %s, ran %v", h.mode(), c[n:])
	}
	if code := call(t, h.Handler(), "POST", "/v1/uplinks", kairos.UplinkMode{Mode: "auto"}, &u); code != 200 {
		t.Fatalf("auto: %d", code)
	}
	if !nm.up["wan"] || profile(h, "wan") != "" || profile(h, "gone") != "" || strings.Contains(primaryFile(h), "unreachable") || fileExists(UplinksFile(h.O.Dir)) {
		t.Errorf("auto: up %v, wan %q, the primary:\n%s", nm.up, profile(h, "wan"), primaryFile(h))
	}
}

// prefer moves metrics alone, in place, whether the uplink is NetworkManager's or the primary.
func TestPreferringAnUplink(t *testing.T) {
	t.Parallel()
	h, nm := modeDaemon(t, "lan", "wan", "lte")
	n := len(nm.calls())
	if err := h.setUplinkMode(kairos.UplinkMode{Mode: "prefer", Role: "lte"}); err != nil {
		t.Fatal(err)
	}
	if p := profile(h, "lte"); !strings.Contains(p, "\nroute-metric=50\n") || strings.Contains(p, "autoconnect=") || profile(h, "wan") != "" {
		t.Errorf("lte:\n%s", p)
	}
	if c := nm.calls()[n:]; !slices.Equal(c, []string{"networkctl reload", "nmcli connection reload", "nmcli device reapply lte"}) {
		t.Errorf("ran %v", c)
	}
	if err := h.setUplinkMode(kairos.UplinkMode{Mode: "prefer", Role: "lan"}); err != nil {
		t.Fatal(err)
	}
	if p := primaryFile(h); !strings.Contains(p, "RouteMetric=50\n") || profile(h, "lte") != "" {
		t.Errorf("the primary:\n%s", p)
	}
}

// A mode that cannot be applied, or not recorded, leaves the one before it; one refused changes
// nothing.
func TestAModeNotAppliedGoesBack(t *testing.T) {
	t.Parallel()
	for name, breaks := range map[string]func(h *Hostd, nm *fakeNM){
		"NetworkManager does not answer": func(_ *Hostd, nm *fakeNM) { nm.fail = "nmcli connection reload" },
		"networkd does not reload":       func(_ *Hostd, nm *fakeNM) { nm.fail = "networkctl reload" },
		"an uplink stays connected":      func(_ *Hostd, nm *fakeNM) { nm.stuck = true },
		"the record is not written": func(h *Hostd, _ *fakeNM) {
			if err := os.MkdirAll(filepath.Join(UplinksFile(h.O.Dir), "x"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		h, nm := modeDaemon(t, "wan", "lte")
		breaks(h, nm)
		var e errOf
		if code := call(t, h.Handler(), "POST", "/v1/uplinks", kairos.UplinkMode{Mode: "force", Role: "lte"}, &e); code != 500 || e.Error == "" {
			t.Errorf("%s: %d %q", name, code, e.Error)
		}
		if h.mode().Mode != "auto" || profile(h, "wan") != "" || strings.Contains(primaryFile(h), "unreachable") || !nm.up["wan"] {
			t.Errorf("%s: left in %s, wan up %t, %q", name, h.mode(), nm.up["wan"], profile(h, "wan"))
		}
	}
	h, nm := modeDaemon(t, "wan", "lte")
	n := len(nm.calls())
	for _, m := range []kairos.UplinkMode{{Mode: "force"}, {Mode: "prefer", Role: "lan"}, {Mode: "auto", Role: "wan"}, {Mode: "fastest"}, {}} {
		var e errOf
		if code := call(t, h.Handler(), "POST", "/v1/uplinks", m, &e); code != 400 || len(nm.calls()) != n {
			t.Errorf("%+v: %d %s", m, code, e.Error)
		}
	}
	h.R.Spec.Host = nil
	for _, method := range []string{"GET", "POST"} {
		var e errOf
		if code := call(t, h.Handler(), method, "/v1/uplinks", kairos.UplinkMode{Mode: "auto"}, &e); code != 409 || !strings.Contains(e.Error, "has no uplinks") {
			t.Errorf("%s without uplinks: %d %s", method, code, e.Error)
		}
	}
}

// A daemon stopped between rendering a mode and recording it renders the one recorded again; a
// record that does not read, or names no uplink of the release, is auto.
func TestTheRecordedModeIsTheOneRendered(t *testing.T) {
	t.Parallel()
	h, nm := modeDaemon(t, "wan", "lte")
	if err := h.applyUplinkMode(kairos.UplinkMode{Mode: "force", Role: "lte"}); err != nil {
		t.Fatal(err)
	}
	h.NetResume()
	if h.mode().Mode != "auto" || profile(h, "wan") != "" || strings.Contains(primaryFile(h), "unreachable") || !nm.up["wan"] {
		t.Errorf("left in %s, wan up %t", h.mode(), nm.up["wan"])
	}
	for _, rec := range []string{"mode: force\nrole: old\n", "mode: force\nrole: lte\nextra: 1\n", ""} {
		if err := os.WriteFile(UplinksFile(h.O.Dir), []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
		if m, err := readUplinkMode(h.O.Dir, h.R.Spec.Host); err == nil || m != (kairos.UplinkMode{Mode: "auto"}) {
			t.Errorf("%q: %v, %v", rec, m, err)
		}
	}
	// The boot renders what the daemon would.
	m, dir := kairos.UplinkMode{Mode: "force", Role: "lte"}, t.TempDir()
	if err := renderUplinkProfiles(dir, "notes", h.R.Spec.Host, m); err != nil || len(uplinksChanged(dir, "notes", h.R.Spec.Host, m)) != 0 {
		t.Errorf("the boot's profiles: %v", err)
	}
}

// A revert armed before the primary's rank changed puts the settings back with the rank it has now.
func TestANetworkRevertKeepsTheRank(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	h, _, _ := uplinkDaemon(t, link)
	h.netMu.Lock()
	undo := h.restore(h.netFiles(), nil, "wan")
	h.netMu.Unlock()
	if err := h.rankPrimary(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if err := undo(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rank(h); got != "20100" {
		t.Errorf("after the revert: %q", got)
	}
}

// A record of the install's network that does not read stops no change of it; the daemon keeps one
// that does for the next boot.
func TestAnUnreadRecordStopsNoNetworkChange(t *testing.T) {
	t.Parallel()
	h, _ := modeDaemon(t, "wan")
	if got, _ := os.ReadFile(installCopy(h.O.Dir)); string(got) != "mode: dhcp\n" {
		t.Errorf("kept for the next boot: %q", got)
	}
	if err := os.WriteFile(h.InstallNet, []byte("mode: dhcp\nlater: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := h.netFiles().keepInstall(); err == nil || !strings.Contains(primaryFile(h), "RouteMetric=30000") {
		t.Errorf("beside the copy: %v, the primary:\n%s", err, primaryFile(h))
	}
	if err := os.Remove(installCopy(h.O.Dir)); err != nil {
		t.Fatal(err)
	}
	var a NetAnswer
	if code := call(t, h.Handler(), "POST", "/v1/network", NetRequest{NetConfig: NetConfig{Mode: "static", Address: "192.0.2.10/24", Gateway: "192.0.2.1"}, RevertSecs: ptr(maxRevertSecs)}, &a); code != 200 {
		t.Errorf("set: %d", code)
	}
	if code := call(t, h.Handler(), "POST", "/v1/network/revert", nil, &a); code != 200 {
		t.Errorf("revert: %d", code)
	}
	// Forced onto another uplink, nothing would keep the traffic off the primary: the change fails.
	h.uplinkMode.Store(&kairos.UplinkMode{Mode: "force", Role: "wan"})
	if err := h.netApply(context.Background(), h.netFiles(), nil, ""); err == nil || !strings.Contains(err.Error(), "nothing would keep the traffic off the primary NIC") {
		t.Errorf("forced: %v", err)
	}
}

// A cloud-config that left no record leaves the primary unranked: a mode is refused until `network
// set` gives it a network, whose reset is refused while another uplink is forced; auto always applies.
func TestAPrimaryWithoutARecord(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	link.nic = "lan"
	h := netDaemon(t, link)
	withUplinks(t, h, []string{"wan", "lte"}, "")
	h.NetResume()
	force, auto := kairos.UplinkMode{Mode: "force", Role: "lte"}, kairos.UplinkMode{Mode: "auto"}
	err := h.setUplinkMode(force)
	if err == nil || !strings.Contains(err.Error(), "notes-stow network set` gives it one") || strings.Contains(err.Error(), "failed too") || h.mode() != auto {
		t.Errorf("%v, in %s", err, h.mode())
	}
	// Its check's result is told though it has no rank.
	h.CheckUplink = func(context.Context, string, string) error { return errors.New("no answer") }
	h.R.Spec.Host.Uplinks.Order = []string{"lan", "wan", "lte"}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.uplinkWatch(ctx) }()
	eventually(t, "the primary found down", h.primaryDown.Load)
	stop()
	<-done
	if u := h.uplinksNow(context.Background()).Uplinks[0]; u.State != uplinkNoInternet {
		t.Errorf("the primary is told %s", u.State)
	}
	over := &NetConfig{Mode: "dhcp"}
	pending := netState{Config: over, Pending: &netPending{ID: "x", Deadline: time.Now().Add(time.Hour)}}
	if err := h.netFiles().write(pending); err != nil {
		t.Fatal(err)
	}
	if err := h.setUplinkMode(force); err == nil || !strings.Contains(err.Error(), "awaits confirmation") {
		t.Errorf("while a change awaits confirmation: %v", err)
	}
	if err := h.netFiles().write(netState{Config: over}); err != nil {
		t.Fatal(err)
	}
	if err := h.setUplinkMode(force); err != nil {
		t.Errorf("with an override: %v", err)
	}
	if err := h.netApply(context.Background(), h.netFiles(), nil, ""); err == nil || !strings.Contains(err.Error(), "notes-stow uplinks auto` first") || !fileExists(h.netFiles().overrideUnit()) {
		t.Errorf("its reset while forced: %v; the override's file kept: %t", err, fileExists(h.netFiles().overrideUnit()))
	}
	if err := h.netFiles().write(netState{}); err != nil {
		t.Fatal(err)
	}
	if err := h.setUplinkMode(auto); err != nil || h.mode() != auto {
		t.Errorf("auto: %v, in %s", err, h.mode())
	}
}

// A list resolvectl wraps is read whole, a link's and the global one's.
func TestResolvectlsWrappedLists(t *testing.T) {
	t.Parallel()
	links, global := resolvectlLinks("Global: 192.0.2.1\n        2001:db8::1\nLink 2 (wan): a.test\n               b.test ~.\nLink 3 (lte):\nLink 4 (x\n        stray\n")
	if !slices.Equal(global, []string{"192.0.2.1", "2001:db8::1"}) || !slices.Equal(links["wan"], []string{"a.test", "b.test", "~."}) || len(links["lte"]) != 0 || len(links) != 2 {
		t.Errorf("%v, %v", links, global)
	}
}

// The DNS servers asked are those of the uplink in use, each link keeping its own domains; a VPN's
// link asking for every name has them all.
func TestTheResolverFollowsTheUplinkInUse(t *testing.T) {
	t.Parallel()
	h, nm := modeDaemon(t, "lan", "wan", "lte")
	nm.mu.Lock()
	nm.domains = map[string]string{"lan": "home.test", "wan": "", "lte": "~.", "tailscale0": "ts.test", "docker0": ""}
	nm.mu.Unlock()
	step := func(what, routes string, want map[string]string) {
		t.Helper()
		nm.routes = "[" + routes + "]"
		for range 2 { // the second changes nothing
			nm.ran = nil
			link, dev, err := h.resolverLink(context.Background())
			if err == nil {
				err = h.steerResolver(context.Background(), link, dev)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
		if !maps.Equal(nm.domains, want) || len(nm.ran) != 0 {
			t.Errorf("%s: %v, want %v; ran again %v", what, nm.domains, want, nm.ran)
		}
	}
	const lan, lte = `{"dst":"default","gateway":"10.0.0.1","dev":"lan"}`, `{"dst":"default","gateway":"192.0.2.1","dev":"lte"}`
	all := func(lan, lte, ts string) map[string]string {
		return map[string]string{"lan": lan, "wan": "", "lte": lte, "tailscale0": ts, "docker0": ""}
	}
	step("the primary", lan+","+lte, all("home.test ~.", "", "ts.test"))
	step("another", lte+","+lan, all("home.test", "~.", "ts.test"))
	h.uplinkMode.Store(&kairos.UplinkMode{Mode: "force", Role: "lan"})
	step("one forced, without its route", lte, all("home.test ~.", "", "ts.test"))
	h.uplinkMode.Store(&kairos.UplinkMode{Mode: "auto"})
	step("none", "", all("home.test", "", "ts.test"))
	nm.domains["tailscale0"], nm.domains["lte"] = "ts.test ~.", "~."
	step("a VPN's", lte, all("home.test", "", "ts.test ~."))
	nm.domains["tailscale0"] = "ts.test"
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.resolverWatch(ctx) }()
	at := func(l string) func() bool {
		return func() bool { nm.mu.Lock(); defer nm.mu.Unlock(); return nm.domains[l] == "~." }
	}
	eventually(t, "the watch steering", at("lte"))
	nm.mu.Lock()
	nm.domains["lte"] = "" // written anew by NetworkManager
	nm.mu.Unlock()
	eventually(t, "the watch steering again", at("lte"))
	stop()
	<-done
}

// The state of each uplink, and the one in use, as NetworkManager, the routes and the daemon's own
// check have them.
func TestUplinksAreTold(t *testing.T) {
	t.Parallel()
	const viaWan, viaLte, viaLan = `{"dst":"default","gateway":"192.0.2.1","dev":"wan"}`, `{"dst":"default","gateway":"192.0.2.1","dev":"lte"}`, `{"dst":"default","gateway":"10.0.0.1","dev":"lan"}`
	for name, c := range map[string]struct {
		order       []string
		routes      string
		down        bool
		metered     string
		gone        string
		active      string
		meteredNow  bool
		states      string
		waits, last bool
	}{
		"the first":           {order: []string{"wan", "lte"}, routes: viaWan + "," + viaLte + "," + viaLan, active: "wan", states: "online online up", last: true},
		"a metered one":       {order: []string{"wan", "lte"}, routes: viaLte, metered: "lte", gone: "wan", active: "lte", meteredNow: true, states: "absent online down", last: true},
		"another is metered":  {order: []string{"wan", "lte"}, routes: viaWan + "," + viaLte, metered: "lte", active: "wan", states: "online online down", last: true},
		"a service's own":     {order: []string{"wan", "lte"}, routes: `{"dst":"default","dev":"tailscale0"},` + viaLte, active: "lte", states: "online online down", last: true},
		"nowhere":             {order: []string{"wan", "lte"}, routes: `{"type":"unreachable","dst":"default","metric":25000},` + viaLan, states: "online online up", last: true},
		"the primary":         {order: []string{"lan", "lte"}, routes: viaLan + "," + viaLte, active: "lan", states: "online online"},
		"the primary is down": {order: []string{"lan", "lte"}, routes: viaLte + "," + viaLan, down: true, active: "lte", states: "no-internet online"},
	} {
		h, nm := modeDaemon(t, c.order...)
		nm.routes, nm.metered = "["+c.routes+"]", c.metered
		nm.nics = slices.DeleteFunc(nm.nics, func(n string) bool { return n == c.gone })
		h.primaryDown.Store(c.down)
		u := h.uplinksNow(context.Background())
		var states []string
		for _, l := range u.Uplinks {
			states = append(states, l.State)
		}
		if u.Error != "" || u.Active != c.active || u.Metered != c.meteredNow || strings.Join(states, " ") != c.states || u.Uplinks[len(u.Uplinks)-1].LastResort != c.last {
			t.Errorf("%s: %+v", name, u)
		}
	}
	h, nm := modeDaemon(t, "wan")
	nm.fail = "nmcli -t -f GENERAL.DEVICE,GENERAL.STATE,GENERAL.METERED,GENERAL.IP4-CONNECTIVITY,IP4.ADDRESS device show"
	if u := h.uplinksNow(context.Background()); !strings.Contains(u.Error, "nmcli device show") || u.Mode != "auto" {
		t.Errorf("unread: %+v", u)
	}
	for num, want := range map[int]string{10: uplinkDown, 20: uplinkDown, 30: uplinkDown, 40: uplinkConnecting, 90: uplinkConnecting, 100: uplinkNoInternet, 110: uplinkDown, 120: uplinkDown} {
		if got := (nmLink{num: num, reach: 2}).state(); got != want {
			t.Errorf("state %d: %s, want %s", num, got, want)
		}
	}
}

// While the uplink in use is metered, an upgrade is refused before anything is downloaded, and so
// is a backup to a destination; the timer's waits, and runs once another uplink is in use.
func TestAMeteredUplinkWaits(t *testing.T) {
	t.Parallel()
	_, h, _, key := backupVM(t)
	nm := withUplinks(t, h, []string{"wan", "lte"}, "lte")
	route := func(dev string) {
		nm.mu.Lock()
		defer nm.mu.Unlock()
		nm.routes = fmt.Sprintf(`[{"dst":"default","gateway":"192.0.2.1","dev":%q}]`, dev)
	}
	route("lte")
	configure(t, h, validConfig(key))
	marker := backupWaitsFile(h.O.Dir)
	refused := func(path string, body any) string {
		t.Helper()
		var e struct {
			Error, Fix string
			Refused    bool
		}
		if code := call(t, h.Handler(), "POST", path, body, &e); code != 409 || !e.Refused {
			t.Errorf("%s: %d %+v", path, code, e)
		}
		return e.Error + " | " + e.Fix
	}
	if e := refused("/v1/upgrade", UpgradeRequest{}); !strings.Contains(e, "the uplink in use, lte, is metered: the upgrade waits") || !strings.Contains(e, "notes-stow upgrade --metered`") {
		t.Errorf("the upgrade: %s", e)
	}
	if e := refused("/v1/backup", BackupRequest{}); !strings.Contains(e, "the backup waits") || !strings.Contains(e, "notes-stow backup run --metered`") || fileExists(marker) {
		t.Errorf("the backup: %s", e)
	}
	for path, body := range map[string]any{"/v1/upgrade": UpgradeRequest{Metered: true}, "/v1/backup": BackupRequest{Metered: true}} {
		var e errOf
		if code := call(t, h.routes(true), "POST", path, body, &e); code != 403 || !strings.Contains(e.Error, "the operator's") {
			t.Errorf("the app's %s: %d %s", path, code, e.Error)
		}
	}
	var skipped struct{ Skipped string }
	if code := call(t, h.Handler(), "POST", "/v1/backup", BackupRequest{IfConfigured: true}, &skipped); code != 200 || !strings.Contains(skipped.Skipped, "lte, is metered") || !fileExists(marker) {
		t.Fatalf("the timer's: %d %q, marked %t", code, skipped.Skipped, fileExists(marker))
	}
	var st Status
	if call(t, h.Handler(), "GET", "/v1/status", nil, &st); st.Uplinks == nil || !st.Uplinks.BackupWaits || !st.Uplinks.Metered {
		t.Errorf("status: %+v", st.Uplinks)
	}
	const start = "systemctl start --no-block notes-backup.service"
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	h.Unit = time.Millisecond / 10
	go func() { defer close(done); h.backupWaitWatch(ctx) }()
	time.Sleep(20 * time.Millisecond)
	if !fileExists(marker) || slices.Contains(nm.calls(), start) {
		t.Error("run while metered")
	}
	route("wan")
	eventually(t, "the backup that waited", func() bool { return slices.Contains(nm.calls(), start) && !fileExists(marker) })
	stop()
	<-done
	route("lte")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var started JobStarted
	if code := call(t, h.Handler(), "POST", "/v1/backup", BackupRequest{Metered: true}, &started); code != 202 || fileExists(marker) {
		t.Errorf("--metered: %d, still waiting %t", code, fileExists(marker))
	}
	h.backups.Wait()
	// Backups kept on the host use no uplink.
	if code := call(t, h.Handler(), "DELETE", "/v1/backup/config", nil, nil); code != 200 {
		t.Fatalf("the settings removed: %d", code)
	}
	configure(t, h, BackupConfigRequest{KeepLocal: ptr(2), Recipients: []string{key.Recipient().String()}})
	if code := call(t, h.Handler(), "POST", "/v1/backup", BackupRequest{IfConfigured: true}, &started); code != 202 || fileExists(marker) {
		t.Errorf("kept on the host: %d", code)
	}
	h.backups.Wait()
}

// `uplinks` and its modes, and `status`, on a terminal's plain form; the flags reach the daemon.
func TestUplinksCommand(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	u := Uplinks{UplinkMode: kairos.UplinkMode{Mode: "prefer", Role: "lte"}, Active: "lte", Metered: true, BackupWaits: true, Uplinks: []Uplink{
		{Role: "wan", State: uplinkNoInternet, Addresses: []string{"192.0.2.10/24"}}, {Role: "lte", State: uplinkOnline, Metered: true, Addresses: []string{"198.51.100.7/24"}},
		{Role: "lan", State: uplinkUp, Addresses: []string{}, LastResort: true}}}
	var got []string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/uplinks", func(w http.ResponseWriter, r *http.Request) {
		var m kairos.UplinkMode
		_ = json.NewDecoder(r.Body).Decode(&m)
		got = append(got, cmp.Or(strings.TrimSpace(r.Method+" "+m.Mode+" "+m.Role)))
		reply(w, 200, u)
	})
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, Status{Format: MachineFormat, Name: "notes", OS: Version{"1.0.0", 1}, Job: "idle", Uplinks: &u})
	})
	sock := servedHandler(t, mux)
	out, err := ctl(e, sock, "uplinks")
	if err != nil {
		t.Fatal(err, out)
	}
	st, err := ctl(e, sock, "status")
	if err != nil {
		t.Fatal(err, st)
	}
	plainGolden(t, "vm-uplinks", out+"--\n"+st)
	for _, args := range [][]string{{"uplinks", "auto"}, {"uplinks", "prefer", "lte"}, {"uplinks", "force", "wan"}} {
		if out, err := ctl(e, sock, args...); err != nil {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	if want := []string{"GET", "POST auto", "POST prefer lte", "POST force wan"}; !slices.Equal(got, want) {
		t.Errorf("asked %q, want %q", got, want)
	}
	if _, err := ctl(e, sock, "uplinks", "force"); err == nil {
		t.Error("force without a role")
	}
	if out, err := ctl(e, sock, "uplinks", "--json"); err != nil || !strings.Contains(out, `"active": "lte"`) {
		t.Errorf("--json: %v\n%s", err, out)
	}
}
