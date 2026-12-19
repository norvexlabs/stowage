package kairos

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/spec"
)

func uplinkParams() Params {
	p := params
	p.Interfaces = map[string]spec.HostInterface{"lan": {Primary: true, Reason: "r"}, "wan": {Reason: "r"}, "alt": {Kind: spec.InterfaceNIC, Reason: "r"}, "vpn0": {Kind: spec.InterfaceTUN, Reason: "r"}}
	p.Uplinks = &spec.Uplinks{Order: []string{"wan", "alt"}}
	return p
}

// Each uplink's NIC is taken from networkd by a file sorting before every other that matches it,
// and given to NetworkManager, which manages the uplinks alone, the preferred at the lower metric.
func TestUplinksAreNetworkManagers(t *testing.T) {
	t.Parallel()
	p := uplinkParams()
	got, err := ownFiles(p)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"usr/lib/NetworkManager/conf.d/90-notes-uplinks.conf",
		"usr/lib/NetworkManager/system-connections/notes-alt.nmconnection",
		"usr/lib/NetworkManager/system-connections/notes-wan.nmconnection",
		"usr/lib/systemd/network/07-notes-resolver.network",
		"usr/lib/systemd/network/08-notes-alt-uplink.network",
		"usr/lib/systemd/network/08-notes-wan-uplink.network",
		"usr/lib/systemd/network/10-notes-vpn0.network",
		"usr/lib/systemd/resolved.conf.d/50-notes-resolver.conf",
		"usr/lib/systemd/system/systemd-networkd-wait-online.service.d/zz-notes-uplinks.conf",
		"usr/lib/systemd/system/systemd-resolved.service.d/50-notes-resolver.conf",
	}
	if files := slices.Sorted(maps.Keys(got)); !slices.Equal(files, want) {
		t.Fatalf("files: %v", files)
	}
	for f, lines := range map[string][]string{
		want[0]: {"unmanaged-devices=*,except:interface-name:wan,except:interface-name:alt", "uri=" + spec.UplinkCheck, "firewall-backend=nftables", "no-auto-default=*"},
		want[1]: {"id=notes-alt", "interface-name=alt", "route-metric=200", "autoconnect-retries=0"},
		want[2]: {"id=notes-wan", "interface-name=wan", "route-metric=100", "autoconnect-retries=0"},
		want[4]: {"Name=alt", "Unmanaged=yes"},
		want[5]: {"Name=wan", "Unmanaged=yes"},
		want[8]: {"ExecStart=", "ExecStart=/bin/sh -c '/usr/lib/systemd/systemd-networkd-wait-online --timeout=15 || until /usr/lib/systemd/systemd-networkd-wait-online --any --timeout=2 -i lan:routable -i wan:routable -i alt:routable || /usr/lib/systemd/systemd-networkd-wait-online --timeout=2; do :; done'", "TimeoutStartSec=120"},
		want[3]: {"Name=lo", "Address=" + ResolverAddr + "/32"},
	} {
		have := strings.Split(string(got[f]), "\n")
		for _, l := range lines {
			if !slices.Contains(have, l) {
				t.Errorf("%s lacks %q:\n%s", f, l, got[f])
			}
		}
	}
	for _, role := range p.Uplinks.Order {
		for _, u := range append(InterfaceUnits(p.Name, role), UnnamedUnit(p.Name), "20-dhcp.network") {
			if UplinkUnit(p.Name, role) >= u {
				t.Errorf("%s sorts after %s, which networkd would take", UplinkUnit(p.Name, role), u)
			}
		}
	}
	// Kairos's own drop-in of the wait, as kairos-init writes it, is read before ours, which then holds.
	if p.OnlineWait() <= "override-yip.conf" {
		t.Errorf("%s is read before Kairos's override", p.OnlineWait())
	}
	if a, b := profileUUID("notes-wan"), profileUUID("notes-alt"); a == b || len(a) != 36 || a[14] != '8' || !strings.ContainsRune("89ab", rune(a[19])) {
		t.Errorf("uuids %s, %s", a, b)
	}
	dir := t.TempDir()
	if err := WriteContext(dir, p); err != nil {
		t.Fatal(err)
	}
	nft, err := os.ReadFile(filepath.Join(dir, "files/etc/nftables.conf"))
	if err != nil || !strings.Contains(string(nft), "\t\tmeta nfproto ipv4 oifname { \"wan\", \"alt\" } masquerade\n\t}\n}\n") {
		t.Errorf("the firewall does not masquerade out of the uplinks (%v):\n%s", err, nft)
	}
	bare := t.TempDir()
	if err := WriteContext(bare, params); err != nil {
		t.Fatal(err)
	}
	if nft, err = os.ReadFile(filepath.Join(bare, "files/etc/nftables.conf")); err != nil || strings.Contains(string(nft), "plink") {
		t.Errorf("without uplinks, the firewall has their chain (%v):\n%s", err, nft)
	}
	if _, err := os.Stat(filepath.Join(dir, "files", want[2])); err != nil {
		t.Error(err)
	}
}

// The build installs NetworkManager for the uplinks alone, and keeps their profiles to root: it
// ignores one others can read.
func TestTheBuildSetsUpTheUplinks(t *testing.T) {
	t.Parallel()
	p := uplinkParams()
	df, err := Dockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	install := strings.Index(string(df), " network-manager | grep -vxF")
	setup := strings.Index(string(df), "chmod 0600 /usr/lib/NetworkManager/system-connections/*")
	if install < 0 || setup < install {
		t.Errorf("the package's install at %d, the profiles' mode at %d", install, setup)
	}
	for _, s := range []string{"'except:interface-name:wan' 'except:interface-name:alt' 'uri=" + spec.UplinkCheck + "'", "systemctl disable NetworkManager.service"} {
		if !strings.Contains(string(df), s) {
			t.Errorf("the Dockerfile lacks %q", s)
		}
	}
	p.Uplinks = nil
	if df, err = Dockerfile(p); err != nil || strings.Contains(string(df), "NetworkManager") || strings.Contains(string(df), uplinkPackage) {
		t.Errorf("without uplinks, the bundle has NetworkManager (%v)", err)
	}
	if f := uplinkFiles(p); len(f) != 0 {
		t.Errorf("without uplinks: %v", f)
	}
}

func TestUplinksLintRefusesAreRefused(t *testing.T) {
	t.Parallel()
	for name, u := range map[string]spec.Uplinks{
		"the primary alone": {Order: []string{"lan"}}, "a tun device": {Order: []string{"vpn0"}}, "undeclared": {Order: []string{"x\ny"}},
		"a check of two lines": {Order: []string{"wan"}, Check: "http://example.org/\n[main]"},
	} {
		p := uplinkParams()
		p.Uplinks = &u
		if _, err := Dockerfile(p); err == nil || !strings.Contains(err.Error(), "host.uplinks") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The primary listed as an uplink stays networkd's, at its position's rank: NetworkManager is given
// the others alone, whose ranks are theirs in the whole order.
func TestThePrimaryAmongTheUplinks(t *testing.T) {
	t.Parallel()
	p := uplinkParams()
	p.Uplinks = &spec.Uplinks{Order: []string{"lan", "alt"}}
	got := uplinkFiles(p)
	if files := slices.Sorted(maps.Keys(got)); len(files) != 4 || slices.ContainsFunc(files, func(f string) bool { return strings.Contains(f, "-lan") }) {
		t.Fatalf("files: %v", files)
	}
	if f := string(got[UplinkProfilesDir+"/notes-alt.nmconnection"]); !strings.Contains(f, "\nroute-metric=200\n") {
		t.Errorf("the second uplink:\n%s", f)
	}
	if f := string(got["usr/lib/systemd/system/systemd-networkd-wait-online.service.d/zz-notes-uplinks.conf"]); !strings.Contains(f, " --any --timeout=2 -i lan:routable -i alt:routable || ") {
		t.Errorf("the boot's wait for the network:\n%s", f)
	}
	if f := string(got[uplinkConfDir+"/90-notes-uplinks.conf"]); !strings.Contains(f, "unmanaged-devices=*,except:interface-name:alt\n") {
		t.Errorf("NetworkManager's configuration:\n%s", f)
	}
	df, err := Dockerfile(p)
	if err != nil || !strings.Contains(string(df), "'except:interface-name:alt'") || strings.Contains(string(df), "interface-name:lan") {
		t.Errorf("the build checks another list of NICs (%v)", err)
	}
	for _, c := range []struct {
		order []string
		down  bool
		want  int
	}{
		{nil, false, 0}, {nil, true, 0},
		{[]string{"lan", "alt"}, false, 100}, {[]string{"lan", "alt"}, true, 20100}, {[]string{"wan", "lan"}, false, 200}, {[]string{"wan", "lan"}, true, 20200},
		{[]string{"wan", "alt"}, false, LastResortMetric}, {[]string{"wan", "alt"}, true, LastResortMetric},
	} {
		h := &spec.Host{Interfaces: p.Interfaces}
		if c.order != nil {
			h.Uplinks = &spec.Uplinks{Order: c.order}
		}
		if got := RankPrimary(h, UplinkMode{Mode: UplinksAuto}, c.down); got != (PrimaryRank{Metric: c.want}) {
			t.Errorf("order %v, down %t: %+v, want %d", c.order, c.down, got, c.want)
		}
	}
}

// Every bundle's networkd leaves a service's own rules alone, uplinks or not; its own routes from before
// a restart stay its to replace.
func TestNetworkdLeavesForeignRoutingAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := WriteContext(dir, params); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/networkd.conf.d/50-notes.conf"))
	if err != nil || !strings.HasSuffix(string(got), "\n[Network]\nManageForeignRoutingPolicyRules=no\n") {
		t.Errorf("%v:\n%s", err, got)
	}
}

// Each mode ranks the primary and changes NetworkManager's profiles; auto changes none.
func TestUplinkModes(t *testing.T) {
	t.Parallel()
	h := func(order ...string) *spec.Host {
		return &spec.Host{Interfaces: map[string]spec.HostInterface{"lan": {Primary: true}, "wan": {}, "lte": {}}, Uplinks: &spec.Uplinks{Order: order}}
	}
	for _, c := range []struct {
		h        *spec.Host
		mode     UplinkMode
		down     bool
		rank     PrimaryRank
		profiles string // role:metric, or role:off
	}{
		{h("lan", "wan", "lte"), UplinkMode{Mode: "auto"}, false, PrimaryRank{Metric: 100}, ""},
		{h("lan", "wan", "lte"), UplinkMode{}, true, PrimaryRank{Metric: 20100}, ""},
		{h("wan", "lan", "lte"), UplinkMode{"prefer", "lan"}, false, PrimaryRank{Metric: 50}, ""},
		{h("wan", "lan", "lte"), UplinkMode{"prefer", "lan"}, true, PrimaryRank{Metric: 20050}, ""},
		{h("wan", "lan", "lte"), UplinkMode{"prefer", "lte"}, true, PrimaryRank{Metric: 20200}, "lte:50"},
		{h("wan", "lan", "lte"), UplinkMode{"force", "lan"}, true, PrimaryRank{Metric: 20200}, "lte:off wan:off"},
		{h("wan", "lan", "lte"), UplinkMode{"force", "lte"}, true, PrimaryRank{30000, true}, "wan:off"},
		{h("wan", "lte"), UplinkMode{"prefer", "lte"}, false, PrimaryRank{Metric: 30000}, "lte:50"},
		{h("wan", "lte"), UplinkMode{"force", "wan"}, false, PrimaryRank{30000, true}, "lte:off"},
	} {
		if got := RankPrimary(c.h, c.mode, c.down); got != c.rank {
			t.Errorf("%v %s, down %t: %+v, want %+v", c.h.Uplinks.Order, c.mode, c.down, got, c.rank)
		}
		ps := ModeProfiles("notes", c.h, c.mode)
		var got []string
		for _, role := range slices.Sorted(maps.Keys(ps)) {
			text := string(ps[role])
			if strings.Contains(text, "\ninterface-name="+role+"\nautoconnect=false\n") {
				got = append(got, role+":off")
				continue
			}
			_, m, _ := strings.Cut(text, "\nroute-metric=")
			m, _, _ = strings.Cut(m, "\n")
			got = append(got, role+":"+m)
		}
		if s := strings.Join(got, " "); s != c.profiles {
			t.Errorf("%v %s: %q, want %q", c.h.Uplinks.Order, c.mode, s, c.profiles)
		}
	}
	if UnreachableMetric <= uncheckedMetric+uplinkMetric(40) || UnreachableMetric >= LastResortMetric {
		t.Error("the route to nowhere is not between the uplinks' and the primary's")
	}
}

// With uplinks the containers ask the VM's own resolver, which the firewall opens to no NIC and no
// tunnel; without, Docker gives them the host's servers.
func TestTheContainersResolver(t *testing.T) {
	t.Parallel()
	for _, up := range []*spec.Uplinks{nil, {Order: []string{"wan"}}} {
		p := uplinkParams()
		p.Interfaces["ts"] = spec.HostInterface{Kind: spec.InterfaceTUN, Device: "tailscale0"}
		p.Uplinks = up
		dir := t.TempDir()
		if err := WriteContext(dir, p); err != nil {
			t.Fatal(err)
		}
		df, err := Dockerfile(p)
		if err != nil {
			t.Fatal(err)
		}
		nft, _ := os.ReadFile(filepath.Join(dir, "files/etc/nftables.conf"))
		stub, _ := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/resolved.conf.d/50-notes-resolver.conf"))
		name, _ := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/systemd-resolved.service.d/50-notes-resolver.conf"))
		lo, _ := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/network/07-notes-resolver.network"))
		link, _ := os.ReadFile(filepath.Join(dir, "files/etc/tmpfiles.d/systemd-resolve.conf"))
		list := "\nL+ /etc/resolv.conf - - - - ../run/systemd/resolve/resolv.conf\n"
		if strings.Contains(string(link), list) != (up == nil) || strings.Contains(string(df), strings.TrimSpace(list)+"'") != (up == nil) {
			t.Errorf("uplinks %v: the host's resolver file:\n%s", up, link)
		}
		for what, has := range map[string]bool{
			"the host's stub":    strings.Contains(string(link), "\nL+ /etc/resolv.conf - - - - ../run/systemd/resolve/stub-resolv.conf\n") && strings.Contains(string(df), "../run/systemd/resolve/stub-resolv.conf'"),
			"Docker's servers":   strings.Contains(string(df), `"dns": ["169.254.53.53"]\n}`),
			"the firewall":       strings.Contains(string(nft), "ip daddr 169.254.53.53 meta l4proto { tcp, udp } th dport 53 accept\n"),
			"the NICs kept out":  strings.Contains(string(nft), `ip daddr 169.254.53.53 iifname { "en*", "eth*"`) && strings.Contains(string(nft), `"tailscale0"`),
			"resolved's address": strings.Contains(string(stub), "DNSStubListenerExtra=169.254.53.53\nReadEtcHosts=no\n"),
			"the host's name":    strings.Contains(string(name), "\n[Service]\nEnvironment=SYSTEMD_RESOLVED_SYNTHESIZE_HOSTNAME=0\n"),
			"lo's address":       strings.Contains(string(lo), "Name=lo\n\n[Network]\nAddress=169.254.53.53/32\n"),
		} {
			if has != (up != nil) {
				t.Errorf("uplinks %v: %s: %t", up, what, has)
			}
		}
	}
}

// What the bundle renders from the roles and the uplinks is in its recipe: a change to it builds the
// bundle again.
func TestTheRolesFilesAreInTheRecipe(t *testing.T) {
	t.Parallel()
	got := strings.Join(rendered(), "\n")
	for _, want := range []string{"interval=30", "autoconnect-retries=0", "Unmanaged=yes", "DNSStubListenerExtra=" + ResolverAddr, "KeepConfiguration=yes", "[RoutingPolicyRule]"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q", want)
		}
	}
}

func radioParams() Params {
	p := uplinkParams()
	p.Interfaces["air"] = spec.HostInterface{Kind: spec.InterfaceWiFi, Reason: "r"}
	p.Interfaces["cell"] = spec.HostInterface{Kind: spec.InterfaceWWAN, Reason: "r"}
	p.Uplinks = &spec.Uplinks{Order: []string{"wan", "air", "cell"}, App: &spec.UplinksApp{Service: "radio", UID: 10001}}
	return p
}

// A radio is named after its role by its type, is NetworkManager's with no profile of Stowage's,
// ranked by its configuration, and driven by one user of the host's.
func TestRadiosAreTheApps(t *testing.T) {
	t.Parallel()
	p := radioParams()
	got := uplinkFiles(p)
	for f, want := range map[string]string{
		"usr/lib/systemd/network/10-notes-air.link":           "\n[Match]\nType=wlan\n\n[Link]\nName=air\n",
		"usr/lib/systemd/network/10-notes-cell.link":          "\n[Match]\nType=wwan\n\n[Link]\nName=cell\n",
		"usr/lib/NetworkManager/conf.d/90-notes-uplinks.conf": "\nunmanaged-devices=*,except:interface-name:wan,except:interface-name:air,except:type:gsm,except:type:modem\n",
		"usr/lib/NetworkManager/conf.d/91-notes-radios.conf": "\n[connection-notes-air]\nmatch-device=interface-name:air\nipv4.route-metric=200\n" +
			"\n[connection-notes-cell]\nmatch-device=type:gsm,type:modem\nipv4.route-metric=300\n",
		"usr/share/polkit-1/rules.d/30-notes-radios.rules":     `subject.user != "stowage-radio"`,
		"usr/lib/systemd/network/08-notes-cell-uplink.network": "Unmanaged=yes",
		"usr/lib/systemd/system/systemd-networkd-wait-online.service.d/zz-notes-uplinks.conf": " -i air:routable -i cell:routable || /usr/lib/systemd/systemd-networkd-wait-online --timeout=2" +
			" || ! grep -qs 1 /sys/class/net/en*/carrier /sys/class/net/eth*/carrier /sys/class/net/alt/carrier /sys/class/net/lan/carrier /sys/class/net/wan/carrier; do :; done'\n",
	} {
		if !strings.Contains(string(got[f]), want) {
			t.Errorf("%s lacks %q:\n%s", f, want, got[f])
		}
	}
	for _, role := range []string{"air", "cell"} {
		if f, ok := got[UplinkProfilesDir+"/notes-"+role+".nmconnection"]; ok {
			t.Errorf("a profile of the radio %s:\n%s", role, f)
		}
	}
	df, err := Dockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		" modemmanager network-manager polkitd ", " wireless-regdb wpasupplicant ", "useradd --uid 10001 ", " stowage-radio; ",
		"ln -sf ModemManager.service /usr/lib/systemd/system/dbus-org.freedesktop.ModemManager1.service", "system-connections/*; chmod 0600",
	} {
		if !strings.Contains(string(df), s) {
			t.Errorf("the Dockerfile lacks %q", s)
		}
	}
	dir := t.TempDir()
	if err := WriteContext(dir, p); err != nil {
		t.Fatal(err)
	}
	ssh, err := os.ReadFile(filepath.Join(dir, "files/etc/nftables.d/ssh.nft"))
	if err != nil || !strings.HasSuffix(string(ssh), "\niifname != { \"air\", \"cell\", \"ccmni*\", \"mbimmux*\", \"mhi_*\", \"ppp*\", \"qmapmux*\", \"qmimux*\", \"rmnet*\", \"ww*\" } tcp dport 22 accept\n") {
		t.Errorf("SSH (%v):\n%s", err, ssh)
	}
	nft, err := os.ReadFile(filepath.Join(dir, "files/etc/nftables.conf"))
	if err != nil || !strings.Contains(string(nft), "ip daddr "+ResolverAddr+" iifname { \"air\", \"cell\", \"ccmni*\", ") {
		t.Errorf("the resolver (%v):\n%s", err, nft)
	}
	// Wi-Fi alone: nothing of a modem's, nor of a wired uplink's.
	delete(p.Interfaces, "cell")
	p.Uplinks.Order = []string{"air"}
	if df, err = Dockerfile(p); err != nil || strings.Contains(strings.ToLower(string(df)), "modemmanager") || strings.Contains(string(df), "system-connections") {
		t.Errorf("Wi-Fi alone (%v) has a modem's service or profiles", err)
	}
	// Wired uplinks alone: nothing of a radio's.
	if df, err = Dockerfile(uplinkParams()); err != nil || strings.Contains(string(df), "polkit") || strings.Contains(string(df), "useradd --uid") {
		t.Errorf("wired uplinks (%v) have a radio's", err)
	}
	for name, a := range map[string]*spec.UplinksApp{"none": nil, "root": {Service: "radio"}, "too high": {Service: "radio", UID: 60000}} {
		p.Uplinks.App = a
		if _, err := Dockerfile(p); err == nil || !strings.Contains(err.Error(), "host.uplinks.app") {
			t.Errorf("app %s: %v", name, err)
		}
	}
}

// A radio keeps its place while it may be used, and goes behind the route to nowhere while another
// is forced, reaching the check or not.
func TestRadioMetrics(t *testing.T) {
	t.Parallel()
	h := radioParams().host()
	for _, c := range []struct {
		m    UplinkMode
		role string
		want int
	}{
		{UplinkMode{Mode: UplinksAuto}, "air", 200}, {UplinkMode{UplinksPrefer, "cell"}, "cell", 50}, {UplinkMode{UplinksPrefer, "cell"}, "air", 200},
		{UplinkMode{UplinksForce, "cell"}, "cell", 300}, {UplinkMode{UplinksForce, "cell"}, "air", 26200}, {UplinkMode{UplinksForce, "wan"}, "cell", 26300},
	} {
		got := c.m.RadioMetric(h, c.role)
		if got != c.want || c.m.Off(c.role) != (got > UnreachableMetric) {
			t.Errorf("%s, %s: %d, want %d", c.m, c.role, got, c.want)
		}
		if !Ranks(got, c.want) || !Ranks(got+uncheckedMetric, c.want) || Ranks(got+1, c.want) || Ranks(7, c.want) {
			t.Errorf("%d: its ranks", got)
		}
	}
}
