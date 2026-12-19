package kairos

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
)

func bridgeParams() Params {
	p := params
	p.Interfaces = map[string]spec.HostInterface{"wan": {Primary: true, Reason: "r"}, "port1": {Reason: "r"}, "port2": {Reason: "r", Optional: true},
		"lan": {Kind: spec.InterfaceBridge, Members: []string{"port2", "port1"}, Address: "192.168.77.1/24", DHCP: &spec.DHCP{Pool: "192.168.77.100-192.168.77.199", Lease: "1h"}, Forward: []string{"wan"}, Reason: "the LAN"}}
	return p
}

// A bridge is networkd's from the image alone: its device, its address held with no member plugged,
// its DHCP server, and each member's file before any that would address it.
func TestABridgesFiles(t *testing.T) {
	t.Parallel()
	p := bridgeParams()
	got, err := ownFiles(p)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"usr/lib/systemd/network/07-notes-resolver.network":     {"Address=" + ResolverAddr + "/32"},
		"usr/lib/systemd/network/08-notes-port1-member.network": {"Name=port1", "Bridge=lan", "LinkLocalAddressing=no", "RequiredForOnline=no"},
		"usr/lib/systemd/network/08-notes-port2-member.network": {"Name=port2", "Bridge=lan"},
		"usr/lib/systemd/network/10-notes-lan.netdev":           {"Name=lan", "Kind=bridge"},
		"usr/lib/systemd/network/10-notes-lan.network": {"Name=lan", "Address=192.168.77.1/24", "ConfigureWithoutCarrier=yes", "RequiredForOnline=no", "DHCPServer=yes",
			"PoolOffset=100", "PoolSize=100", "DefaultLeaseTimeSec=3600", "MaxLeaseTimeSec=3600", "DNS=_server_address"},
		"usr/lib/systemd/resolved.conf.d/50-notes-resolver.conf":                                    {"DNSStubListenerExtra=" + ResolverAddr},
		"usr/lib/systemd/system/systemd-resolved.service.d/50-notes-resolver.conf":                  {"[Service]"},
		"usr/lib/systemd/system/var-lib-systemd-network.mount":                                      {"What=/usr/local/networkd", "Where=/var/lib/systemd/network", "Options=bind"},
		"usr/lib/systemd/system/systemd-networkd-persistent-storage.service.d/50-notes-leases.conf": {"Wants=var-lib-systemd-network.mount", "After=var-lib-systemd-network.mount"},
	}
	if a, b := slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)); !slices.Equal(a, b) {
		t.Fatalf("files:\n%s\nwant:\n%s", strings.Join(a, "\n"), strings.Join(b, "\n"))
	}
	for f, lines := range want {
		have := strings.Split(string(got[f]), "\n")
		for _, l := range lines {
			if !slices.Contains(have, l) {
				t.Errorf("%s lacks %q:\n%s", f, l, got[f])
			}
		}
	}
	for _, u := range append(InterfaceUnits(p.Name, "port1"), UnnamedUnit(p.Name), "20-dhcp.network") {
		if MemberUnit(p.Name, "port1") >= u {
			t.Errorf("%s sorts after %s, which networkd would take", MemberUnit(p.Name, "port1"), u)
		}
	}
}

// Without a DHCP server nothing is leased, so nothing is kept; without a bridge the image has none of it.
func TestABridgeWithoutDHCP(t *testing.T) {
	t.Parallel()
	p := bridgeParams()
	lan := p.Interfaces["lan"]
	lan.DHCP = nil
	p.Interfaces["lan"] = lan
	got, err := ownFiles(p)
	if f := string(got["usr/lib/systemd/network/10-notes-lan.network"]); err != nil || strings.Contains(f, "DHCP") || !strings.Contains(f, "Address=192.168.77.1/24\n") {
		t.Errorf("%v:\n%s", err, f)
	}
	for f := range got {
		if strings.Contains(f, "persistent-storage") || strings.HasSuffix(f, ".mount") {
			t.Errorf("%s without a lease to keep", f)
		}
	}
	delete(p.Interfaces, "lan")
	if got, err := ownFiles(p); err != nil || len(got) != 0 {
		t.Errorf("without a bridge: %v, %v", err, slices.Sorted(maps.Keys(got)))
	}
}

func TestABridgeThatDoesNotRead(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*spec.HostInterface){
		"address": func(i *spec.HostInterface) { i.Address = "192.0.2.1/24" },
		"pool":    func(i *spec.HostInterface) { i.DHCP = &spec.DHCP{Pool: "10.0.0.1-10.0.0.2"} },
		"lease":   func(i *spec.HostInterface) { i.DHCP.Lease = "1s" },
	} {
		p := bridgeParams()
		i := p.Interfaces["lan"]
		d := *i.DHCP
		i.DHCP = &d
		edit(&i)
		p.Interfaces["lan"] = i
		if err := WriteContext(t.TempDir(), p); err == nil || !strings.Contains(err.Error(), "host.interfaces.lan") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestBridgeReservations(t *testing.T) {
	t.Parallel()
	got, err := BridgeSections("lan", BridgeConfig{Address: "10.0.0.1/24", Pool: "10.0.0.10-10.0.0.19", Lease: time.Hour,
		Reservations: []Reservation{{MAC: "02:00:00:00:00:09", Address: "10.0.0.9"}}})
	if err != nil || !strings.HasSuffix(got, "\n[DHCPServerStaticLease]\nMACAddress=02:00:00:00:00:09\nAddress=10.0.0.9\n") {
		t.Errorf("%v:\n%s", err, got)
	}
}

// The firewall opens DHCP and the VM's resolver to the bridge alone, the latter before the rule that
// keeps the resolver from every NIC; a VM without a bridge opens neither.
func TestTheFirewallOfABridge(t *testing.T) {
	t.Parallel()
	for _, with := range []bool{true, false} {
		p := bridgeParams()
		// Out of every NIC its forward names, not the tunnel's.
		p.Interfaces["port9"], p.Interfaces["vpn0"] = spec.HostInterface{Reason: "r"}, spec.HostInterface{Kind: spec.InterfaceTUN, Reason: "r"}
		lan := p.Interfaces["lan"]
		lan.Forward = []string{"wan", "vpn0", "port9"}
		p.Interfaces["lan"] = lan
		if !with {
			delete(p.Interfaces, "lan")
		}
		dir := t.TempDir()
		if err := WriteContext(dir, p); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "files/etc/nftables.conf"))
		if err != nil {
			t.Fatal(err)
		}
		nft := string(raw)
		for _, rule := range []string{
			`iifname { "lan" } udp dport 67 accept`,
			`iifname { "lan" } ip daddr 169.254.53.53 ct status dnat meta l4proto { tcp, udp } th dport 53 accept`,
			`iifname { "lan" } fib daddr type local meta nfproto ipv4 meta l4proto { tcp, udp } th dport 53 dnat ip to 169.254.53.53`,
			`meta nfproto ipv4 iifname { "lan" } oifname { "port9", "wan" } masquerade`,
			`include "/run/nftables.d/dns/*.nft"`,
		} {
			if strings.Contains(nft, "\t\t"+rule+"\n") != with {
				t.Errorf("a bridge %t: %s:\n%s", with, rule, nft)
			}
		}
		if a, b := strings.Index(nft, "ct status dnat"), strings.Index(nft, `ip daddr 169.254.53.53 iifname { "en*"`); with && (a < 0 || b < a) {
			t.Errorf("the NICs are kept out before the bridge is let in (%d, %d)", a, b)
		}
	}
}

// What is plugged into a bridge's port is no way out: a boot does not wait for it.
func TestTheWaitForTheNetworkLeavesAPortOut(t *testing.T) {
	t.Parallel()
	p := bridgeParams()
	p.Interfaces["air"] = spec.HostInterface{Kind: spec.InterfaceWiFi, Reason: "r"}
	p.Uplinks = &spec.Uplinks{Order: []string{"air"}, App: &spec.UplinksApp{Service: "web", UID: 10001}}
	got := string(onlineWait(p))
	if !strings.Contains(got, "/sys/class/net/wan/carrier") || strings.Contains(got, "port1") || strings.Contains(got, "lan") {
		t.Errorf("%s", got)
	}
}
