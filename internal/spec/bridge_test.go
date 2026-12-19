package spec

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestBridgeAddress(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]string{
		"192.168.77.1/24": "", "10.0.0.1/8": "", "172.16.0.1/12": "", "100.64.0.1/10": "", "192.168.77.6/29": "", "192.168.77.1/29": "",
		"192.168.77.1":     "is not an IPv4 address with its prefix",
		"fd00::1/64":       "is not an IPv4 address with its prefix",
		"192.0.2.1/24":     "is not a private address",
		"172.32.0.1/16":    "is not a private address",
		"100.128.0.1/10":   "is not a private address",
		"10.0.0.1/7":       "a prefix of 8 to 29",
		"172.16.0.1/11":    "a prefix of 12 to 29",
		"192.168.0.1/16":   "",
		"192.168.0.1/15":   "a prefix of 16 to 29",
		"192.168.0.1/8":    "a prefix of 16 to 29",
		"100.64.0.1/9":     "a prefix of 10 to 29",
		"192.168.77.1/30":  "a prefix of 16 to 29",
		"192.168.77.0/24":  "is the network or the broadcast address",
		"192.168.77.7/29":  "is the network or the broadcast address",
		"10.255.255.255/8": "is the network or the broadcast address",
	} {
		_, err := BridgeAddress(v)
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", v, err, want)
		}
	}
}

func TestParsePool(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		address, pool string
		want          Pool
		err           string
		outside       bool
	}{
		{"192.168.77.1/24", "192.168.77.100-192.168.77.199", Pool{100, 100}, "", false},
		{"192.168.77.1/24", "192.168.77.2 - 192.168.77.254", Pool{2, 253}, "", false},
		{"192.168.77.254/24", "192.168.77.1-192.168.77.1", Pool{1, 1}, "", false},
		{"10.0.0.1/8", "10.1.0.0-10.1.255.255", Pool{1 << 16, 1 << 16}, "", false},
		{"192.168.77.1/24", "192.168.77.1-192.168.77.9", Pool{}, "holds the bridge's own address", false},
		{"192.168.77.9/24", "192.168.77.2-192.168.77.9", Pool{}, "holds the bridge's own address", false},
		{"192.168.77.1/24", "192.168.77.0-192.168.77.9", Pool{}, "outside the subnet", true},
		{"192.168.77.1/24", "192.168.77.9-192.168.77.255", Pool{}, "outside the subnet", true},
		{"192.168.77.1/24", "192.168.78.9-192.168.78.10", Pool{}, "outside the subnet", true},
		{"192.168.77.1/24", "192.168.77.9-192.168.77.8", Pool{}, "the first and the last address", false},
		{"192.168.77.1/24", "192.168.77.9", Pool{}, "the first and the last address", false},
		{"192.168.77.1/24", "fd00::2-fd00::9", Pool{}, "the first and the last address", false},
	} {
		a, err := BridgeAddress(c.address)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ParsePool(a, c.pool)
		if got != c.want || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) || errors.Is(err, ErrPoolOutside) != c.outside {
			t.Errorf("%s %s: %+v, %v; want %+v, %q", c.address, c.pool, got, err, c.want, c.err)
		}
	}
}

func TestLeaseTime(t *testing.T) {
	t.Parallel()
	for v, want := range map[string]time.Duration{"": DHCPLease, "2m": 2 * time.Minute, "168h": MaxDHCPLease, "1m59s": 0, "168h0m1s": 0, "150500ms": 0, "12": 0, "-12h": 0} {
		got, err := DHCP{Lease: v}.LeaseTime()
		if got != want || (err == nil) != (want != 0) {
			t.Errorf("%q: %s, %v; want %s", v, got, err, want)
		}
	}
}

func TestBridgeRoles(t *testing.T) {
	t.Parallel()
	h := &Host{Interfaces: map[string]HostInterface{"wan": {Primary: true}, "port1": {}, "lan": {Kind: InterfaceBridge, Members: []string{"port1"}}}}
	if got := h.Bridges(); len(got) != 1 || got[0] != "lan" || h.BridgeOf("port1") != "lan" || h.BridgeOf("wan") != "" || (*Host)(nil).Bridges() != nil {
		t.Errorf("%v, port1 in %q, wan in %q", got, h.BridgeOf("port1"), h.BridgeOf("wan"))
	}
}
