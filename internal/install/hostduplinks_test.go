package install

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
)

// On a VM with uplinks the primary's IPv4 routes, its subnet's included, come after theirs, however the install or
// an override gives it; the IPv6 one, which no uplink has, stays as it is.
func TestThePrimarysDefaultRouteAfterTheUplinks(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		net  NetConfig
		want string
	}{
		{"dhcp", NetConfig{Mode: "dhcp"}, "[Network]\nDHCP=ipv4\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n\n[DHCPv4]\nRouteMetric=30000\n"},
		{"dhcp and DNS", NetConfig{Mode: "dhcp", DNS: []string{"192.0.2.53"}}, "\n[DHCPv4]\nUseDNS=no\nRouteMetric=30000\n\n[DHCPv6]\nUseDNS=no\n\n[IPv6AcceptRA]\nUseDNS=no\n"},
		{"static", NetConfig{Mode: "static", Address: "192.0.2.10/24", Gateway: "192.0.2.1"}, "[Network]\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n\n[Address]\nAddress=192.0.2.10/24\nRouteMetric=30000\n\n[Route]\nGateway=192.0.2.1\nMetric=30000\n"},
		{"static, its gateway on the link", NetConfig{Mode: "static", Address: "192.0.2.5/32", Gateway: "198.51.100.1"}, "\n[Address]\nAddress=192.0.2.5/32\nRouteMetric=30000\n\n[Route]\nGateway=198.51.100.1\nMetric=30000\nGatewayOnLink=yes\n"},
		{"static without a gateway", NetConfig{Mode: "static", Address: "192.0.2.10/24"}, "[Network]\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n\n[Address]\nAddress=192.0.2.10/24\nRouteMetric=30000\n"},
		{"IPv6's gateway", NetConfig{Mode: "static", Address: "192.0.2.10/24", Gateway: "192.0.2.1", IPv6: true, Address6: "2001:db8::2/64", Gateway6: "2001:db8::1"},
			"[Network]\nAddress=2001:db8::2/64\nGateway=2001:db8::1\n\n[Address]\nAddress=192.0.2.10/24\nRouteMetric=30000\n\n[Route]\nGateway=192.0.2.1\nMetric=30000\n"},
	} {
		if got := networkSectionsAt(c.net, kairos.LastResortMetric); !strings.HasSuffix("\n"+got, c.want) {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, got, c.want)
		}
	}
}

// The boot takes the place of the cloud-config's file, frozen when the machine was made, with one
// that puts its default route after the uplinks'; a release without uplinks removes it.
func TestTheBootPutsTheInstallsRouteAfterTheUplinks(t *testing.T) {
	t.Parallel()
	etc := t.TempDir()
	if err := os.WriteFile(filepath.Join(etc, staticUnit("notes")), []byte("[Match]\nName=lan\n\n[Network]\nAddress=192.0.2.10/24\nGateway=192.0.2.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := newNetFiles("notes", "notes-stow", t.TempDir(), etc, t.TempDir(), t.TempDir(), nil)
	f.install, f.rank.Metric = filepath.Join(t.TempDir(), "network.yaml"), kairos.LastResortMetric
	file := filepath.Join(f.run, kairos.LastResortUnit("notes"))
	if u := kairos.PrimaryUnits("notes"); filepath.Base(file) <= u[0] || filepath.Base(file) >= u[1] {
		t.Errorf("%s does not sort between %v", file, u)
	}
	// The first boot: the cloud-config has not written its record yet.
	if err := f.boot(io.Discard); err != nil || fileExists(file) {
		t.Fatalf("without a record: %v, rendered %t", err, fileExists(file))
	}
	if err := os.WriteFile(f.install, []byte("mode: static\naddress: 192.0.2.10/24\ngateway: 192.0.2.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.boot(io.Discard); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(file)
	if !strings.Contains(string(got), "[Match]\nName=lan\n") || !strings.HasSuffix(string(got), "[Route]\nGateway=192.0.2.1\nMetric=30000\n") {
		t.Errorf("rendered:\n%s", got)
	}
	// A record that does not read leaves the cloud-config's own file, the override rendered all the same.
	if err := f.write(netState{Config: &NetConfig{Mode: "dhcp"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.install, []byte("mode: carrier-pigeon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.boot(io.Discard); err != nil || fileExists(file) {
		t.Errorf("an unread record beside an override, which needs none: %v, its file left %t", err, fileExists(file))
	}
	if o, _ := os.ReadFile(f.overrideUnit()); !strings.Contains(string(o), "RouteMetric=30000") {
		t.Errorf("the override:\n%s", o)
	}
	if err := f.write(netState{}); err != nil {
		t.Fatal(err)
	}
	if err := f.boot(io.Discard); err == nil || fileExists(file) {
		t.Errorf("an unread record alone: %v, its file left %t", err, fileExists(file))
	}
	if err := f.keepInstall(); err == nil || fileExists(installCopy(f.dir)) {
		t.Errorf("an unread record kept for the next boot: %v", err)
	}
	// The next boot: /etc is new, the daemon's copy is there.
	if err := os.WriteFile(f.install, []byte("mode: static\naddress: 192.0.2.10/24\ngateway: 192.0.2.1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(f.keepInstall(), os.Remove(f.install)); err != nil {
		t.Fatal(err)
	}
	f.rank = kairos.PrimaryRank{Metric: kairos.LastResortMetric, Unreachable: true}
	if err := f.boot(io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(file); !strings.Contains(string(got), "Gateway=192.0.2.1\nMetric=30000\n") || !strings.Contains(string(got), "Type=unreachable") {
		t.Errorf("the next boot:\n%s", got)
	}
	f.rank.Metric = 0
	if err := f.boot(io.Discard); err != nil || fileExists(file) {
		t.Errorf("without uplinks: %v, its file left %t", err, fileExists(file))
	}
}

// The daemon renders what the first boot could not, once; `network set --role` refuses an uplink.
func TestTheDaemonPutsThePrimaryAfterTheUplinks(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	h := netDaemon(t, link)
	s := *h.R.Spec
	s.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{"lan": {Primary: true}, "wan": {}, "edge": {}}, Uplinks: &spec.Uplinks{Order: []string{"wan"}}}
	r := *h.R
	r.Spec, h.R = &s, &r
	h.InstallNet = filepath.Join(t.TempDir(), "network.yaml")
	if err := os.WriteFile(h.InstallNet, []byte("mode: dhcp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.NetResume()
	file, content, err := h.netFiles().lastResort()
	if got, _ := os.ReadFile(file); err != nil || content == "" || string(got) != content {
		t.Fatalf("%v: rendered %q, want %q", err, got, content)
	}
	n := len(link.calls())
	if n == 0 {
		t.Error("networkd did not reload")
	}
	h.NetResume()
	if len(link.calls()) != n {
		t.Errorf("rendered already, ran %v", link.calls()[n:])
	}
	if roles, primary := secondaryNICs(&s); !slices.Equal(roles, []string{"edge"}) || primary != "lan" {
		t.Errorf("networkd's secondary NICs: %v, the primary %s", roles, primary)
	}
	if _, err := h.roleFiles("wan"); err == nil || !strings.Contains(err.Error(), "wan is an uplink") {
		t.Errorf("the uplink's network: %v", err)
	}
	if f, err := h.roleFiles("edge"); err != nil || f.role != "edge" {
		t.Errorf("the secondary's: %+v, %v", f, err)
	}
}

// The stack's networks keep the primary's MTU on a VM with uplinks, whichever uplink is in use.
func TestTheStacksMTUIsThePrimarysBesideUplinks(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		owned   bool
		uplinks *spec.Uplinks
		want    string
	}{{true, &spec.Uplinks{Order: []string{"wan"}}, "lan"}, {true, nil, ""}, {false, &spec.Uplinks{Order: []string{"wan"}}, ""}} {
		e := newEnv(t)
		dockerInfo(e.docker, `27.3.1|Ubuntu 26.04 LTS|[]`)
		s := *e.r.Spec
		s.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{"lan": {Primary: true}, "wan": {}}, Uplinks: c.uplinks}
		r := *e.r
		r.Spec = &s
		ts := fakeTune(tuneRoot(t), 0)
		ts.Owned = c.owned
		sys, err := (&Installer{R: &r, O: Options{Dir: e.dir, Tune: ts, Docker: e.docker}}).tuneSystem(t.Context())
		if err != nil || sys.Link != c.want {
			t.Errorf("owned %t, uplinks %v: link %q, want %q (%v)", c.owned, c.uplinks, sys.Link, c.want, err)
		}
	}
}

// uplinkDaemon is a daemon whose primary, wan, is the first of two uplinks; its check answers what
// up holds, counted in checks. Its NIC is not named by the role, as on a VM whose seed names none.
func uplinkDaemon(t *testing.T, link *fakeLink) (h *Hostd, up *atomic.Bool, checks *atomic.Int32) {
	t.Helper()
	h, up, checks = netDaemon(t, link), &atomic.Bool{}, &atomic.Int32{}
	s, r := *h.R.Spec, *h.R
	s.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{"wan": {Primary: true}, "lte": {}}, Uplinks: &spec.Uplinks{Order: []string{"wan", "lte"}}}
	r.Spec, h.R = &s, &r
	if err := os.WriteFile(h.InstallNet, []byte("mode: dhcp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.CheckUplink = func(_ context.Context, iface, url string) error {
		checks.Add(1)
		if iface != "ens3" || url != spec.UplinkCheck {
			t.Errorf("checked %s through %s", url, iface)
		}
		if up.Load() {
			return nil
		}
		return errors.New("no answer")
	}
	h.NetResume()
	return h, up, checks
}

// reloads are the commands link ran that change the network.
func reloads(link *fakeLink) [][]string {
	return slices.DeleteFunc(link.calls(), func(c []string) bool { return c[0] != "networkctl" })
}

// rank is the metric the primary's rendered file gives its default route.
func rank(h *Hostd) string {
	file, _, _ := h.netFiles().lastResort()
	raw, _ := os.ReadFile(file)
	_, m, _ := strings.Cut(string(raw), "RouteMetric=")
	return strings.TrimSpace(m)
}

// The primary listed as an uplink goes after the others while it does not reach the check, and has
// its place again once it does; a reload that fails is tried again.
func TestThePrimaryUplinkIsRanked(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	h, up, checks := uplinkDaemon(t, link)
	if got := rank(h); got != "100" {
		t.Fatalf("at the start: %q", got)
	}
	n := len(reloads(link))
	link.mu.Lock()
	link.reloadFails = 1
	link.mu.Unlock()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.uplinkWatch(ctx) }()
	eventually(t, "the primary demoted", func() bool { return h.primaryDown.Load() && len(reloads(link)) == n+2 })
	// A daemon started now finds the rank the one before it gave.
	h2 := &Hostd{R: h.R, O: h.O, Host: link, Unit: h.Unit, Networkd: h.Networkd, RunNetworkd: h.RunNetworkd, Issue: h.Issue, InstallNet: h.InstallNet, ctx: h.ctx}
	if h2.NetResume(); !h2.primaryDown.Load() || rank(h2) != "20100" || len(reloads(link)) != n+2 {
		t.Errorf("the next daemon: down %t, %q, ran %v", h2.primaryDown.Load(), rank(h2), reloads(link)[n:])
	}
	up.Store(true)
	eventually(t, "the primary back", func() bool { return !h.primaryDown.Load() && len(reloads(link)) == n+3 })
	c := checks.Load()
	eventually(t, "more checks", func() bool { return checks.Load() > c+2 })
	stop()
	<-done
	if got := rank(h); got != "100" || len(reloads(link)) != n+3 {
		t.Errorf("in the end: %q, ran %v", got, reloads(link)[n:])
	}
}

// One check that contradicts the rank changes nothing; a primary that is no uplink is not checked.
func TestOneFailedCheckKeepsTheRank(t *testing.T) {
	t.Parallel()
	link := newLink(t)
	h, up, checks := uplinkDaemon(t, link)
	up.Store(true)
	n, check := len(reloads(link)), h.CheckUplink
	h.CheckUplink = func(ctx context.Context, iface, url string) error {
		if err := check(ctx, iface, url); err != nil || checks.Load()%2 == 0 {
			return errors.New("lost")
		}
		return nil
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.uplinkWatch(ctx) }()
	eventually(t, "checks", func() bool { return checks.Load() > 6 })
	stop()
	<-done
	if h.primaryDown.Load() || len(reloads(link)) != n {
		t.Errorf("down %t, ran %v", h.primaryDown.Load(), reloads(link)[n:])
	}
	h.R.Spec.Host.Uplinks.Order = []string{"lte"}
	h.CheckUplink = func(context.Context, string, string) error { t.Error("checked"); return nil }
	h.uplinkWatch(context.Background())
}

// An answer is judged as NetworkManager 1.54.3 judges it: its status header, whatever the status,
// or its body; a bare 204 is a portal's, as is a redirect, which is not followed.
func TestAnUplinksCheckIsJudgedAsNetworkManagerDoes(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		status       int
		header, body string
		online       bool
	}{
		"a bare 204": {204, "", "", false}, "a 204 with the header": {204, "online", "", true}, "a 200 with the header": {200, "online", "hi", true},
		"the body": {200, "", "NetworkManager is online\n", true}, "an empty 200": {200, "", "", false}, "a login page": {200, "", "login", false},
		"a redirect": {302, "", "", false}, "a 500 with the header": {500, "online", "", true}, "another status header": {200, "portal", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/followed" {
					w.Header().Set("X-NetworkManager-Status", "online")
					return
				}
				if c.header != "" {
					w.Header().Set("X-NetworkManager-Status", c.header)
				}
				if c.status == 302 {
					w.Header().Set("Location", "/followed")
				}
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			if err := checkOnline(context.Background(), srv.URL+"/", (&net.Dialer{}).DialContext); (err == nil) != c.online {
				t.Errorf("online %t: %v", err == nil, err)
			}
		})
	}
}

// The check's name is asked of the link's own DNS servers, through it; an address is taken as it is.
func TestTheChecksNameResolvesOnTheLink(t *testing.T) {
	t.Parallel()
	var ran []string
	h := &Hostd{Host: toolFunc(func(_ context.Context, c Cmd) ([]byte, error) {
		ran = c.Args
		return []byte("check.example.org: 2001:db8::1 -- link: wan\n                   192.0.2.7 -- link: wan\n"), nil
	})}
	if ip, err := h.resolveOn(context.Background(), "wan", "192.0.2.1"); err != nil || ip.String() != "192.0.2.1" || ran != nil {
		t.Errorf("an address: %v, %v, ran %v", ip, err, ran)
	}
	if ip, err := h.resolveOn(context.Background(), "wan", "check.example.org"); err != nil || ip.String() != "192.0.2.7" || !slices.Contains(ran, "--interface=wan") {
		t.Errorf("a name: %v, %v, ran %v", ip, err, ran)
	}
}
