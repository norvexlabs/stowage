package install

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
)

// inputExemptRule is a route's match in the input script, every exemption before its port.
func inputExemptRule(proto, port string) string {
	return `fib daddr type { local, broadcast, multicast } iifname != "lo" iifname != "docker0" iifname != "br-*" ` + proto + " dport " + port
}

// The input script holds each route to its interfaces' devices and to its list's sources, IPv4's
// and IPv6's apart, dropping alone; it fails closed: a list with no prefix of a family drops that
// family, an empty one both, a role no device plays adds none (a route with none drops every
// connection), and a list that does not read is an error with every source of it dropped.
func TestTheInputScriptHoldsSourcesAndInterfaces(t *testing.T) {
	t.Parallel()
	dev := func(role string) string { return map[string]string{"uplink": "eth0", "edge": "eth1"}[role] }
	values := map[string]string{"BOTH": "10.0.0.0/8, 192.0.2.1 fd00::/8", "V4": "10.1.0.0/16", "V6": "2001:db8::/32", "EMPTY": "", "BAD": "10.0.0.0/8 accept"}
	get := func(k string) string { return values[k] }
	if s, err := inputScript("stowage-in-x", nil, get, dev, inputBridges{}); s != "" || err != nil {
		t.Fatalf("no routes: %q %v", s, err)
	}
	head := "# The input holds of the L4 routes on the host's network, loaded whole by each start.\ntable inet stowage-in-x\ndelete table inet stowage-in-x\ntable inet stowage-in-x {\n\tchain input {\n\t\ttype filter hook input priority filter - 1; policy accept;\n\t\tct direction reply accept\n"
	const tail = "\t}\n}\n"
	for _, c := range []struct {
		name  string
		route spec.L4Route
		rules []string
		err   string
	}{
		{"both families", spec.L4Route{Name: "a", Protocol: "udp", Port: 51820, AllowInput: "BOTH"},
			[]string{inputExemptRule("udp", "51820") + " ip saddr != { 10.0.0.0/8, 192.0.2.1/32 } drop", inputExemptRule("udp", "51820") + " ip6 saddr != { fd00::/8 } drop"}, ""},
		{"IPv4 alone", spec.L4Route{Name: "a", Protocol: "tcp", Port: 53, AllowInput: "V4"},
			[]string{inputExemptRule("tcp", "53") + " ip saddr != { 10.1.0.0/16 } drop", inputExemptRule("tcp", "53") + " meta nfproto ipv6 drop"}, ""},
		{"IPv6 alone", spec.L4Route{Name: "a", Protocol: "tcp", Port: 53, AllowInput: "V6"},
			[]string{inputExemptRule("tcp", "53") + " meta nfproto ipv4 drop", inputExemptRule("tcp", "53") + " ip6 saddr != { 2001:db8::/32 } drop"}, ""},
		{"an empty list", spec.L4Route{Name: "a", Protocol: "tcp", Port: 53, AllowInput: "EMPTY"},
			[]string{inputExemptRule("tcp", "53") + " meta nfproto ipv4 drop", inputExemptRule("tcp", "53") + " meta nfproto ipv6 drop"}, ""},
		{"a list that does not read", spec.L4Route{Name: "a", Protocol: "tcp", Port: 53, AllowInput: "BAD"},
			[]string{inputExemptRule("tcp", "53") + " meta nfproto ipv4 drop", inputExemptRule("tcp", "53") + " meta nfproto ipv6 drop"}, `l4 route a: BAD: "accept" is not an IP address or a CIDR`},
		{"interfaces", spec.L4Route{Name: "a", Protocol: "udp", Port: 53, Interfaces: []string{"uplink", "edge", "uplink"}},
			[]string{inputExemptRule("udp", "53") + ` iifname != { "eth0", "eth1" } drop`}, ""},
		{"a role without its device", spec.L4Route{Name: "a", Protocol: "udp", Port: 53, Interfaces: []string{"uplink", "vpn0"}},
			[]string{inputExemptRule("udp", "53") + ` iifname != { "eth0" } drop`}, ""},
		{"no role with a device", spec.L4Route{Name: "a", Protocol: "udp", Port: 53, Interfaces: []string{"vpn0"}},
			[]string{inputExemptRule("udp", "53") + " drop"}, ""},
		{"interfaces and sources", spec.L4Route{Name: "a", Protocol: "udp", Port: 53, Interfaces: []string{"edge"}, AllowInput: "V4"},
			[]string{inputExemptRule("udp", "53") + ` iifname != { "eth1" } drop`, inputExemptRule("udp", "53") + " ip saddr != { 10.1.0.0/16 } drop", inputExemptRule("udp", "53") + " meta nfproto ipv6 drop"}, ""},
	} {
		got, err := inputScript("stowage-in-x", []spec.L4Route{c.route}, get, dev, inputBridges{})
		want := head + "\t\t" + strings.Join(c.rules, "\n\t\t") + "\n" + tail
		if got != want || (err == nil) != (c.err == "") || err != nil && err.Error() != c.err {
			t.Errorf("%s: %v\n got %q\nwant %q", c.name, err, got, want)
		}
		// Drops alone, but the replies' accept, which ends this chain alone: nothing lets a packet past the host's own chains.
		if strings.Count(got, "accept\n") != 1 || !strings.Contains(got, "\n\t\tct direction reply accept\n") || strings.Contains(got, " return") || strings.Contains(got, " jump") {
			t.Errorf("%s: a rule that is no drop: %q", c.name, got)
		}
	}
	// Two routes, one table: each its own rules, in the release's order.
	got, _ := inputScript("stowage-in-x", []spec.L4Route{{Name: "a", Protocol: "tcp", Port: 1, AllowInput: "V4"}, {Name: "b", Protocol: "udp", Port: 2, Interfaces: []string{"edge"}}}, get, dev, inputBridges{})
	if strings.Index(got, "tcp dport 1 ") > strings.Index(got, "udp dport 2 ") || strings.Count(got, " drop\n") != 3 {
		t.Errorf("two routes: %q", got)
	}
	// The stack's named bridges are left alone beside docker0 and br-*; this host's own links named
	// br-* (no bridge of Docker's) are judged by rules of their own, each rule once on them.
	got, _ = inputScript("stowage-in-x", []spec.L4Route{{Name: "a", Protocol: "udp", Port: 53, AllowInput: "V4", Interfaces: []string{"edge"}}}, get, dev,
		inputBridges{named: []string{"stack0", "lan1"}, foreign: []string{"br-ext", "br-lan"}})
	for _, body := range []string{`udp dport 53 iifname != { "eth1" } drop`, "udp dport 53 ip saddr != { 10.1.0.0/16 } drop", "udp dport 53 meta nfproto ipv6 drop"} {
		exempt := strings.TrimSuffix(inputExemptRule("udp", "53"), " udp dport 53") + ` iifname != { "stack0", "lan1" } ` + body
		foreign := `fib daddr type { local, broadcast, multicast } iifname { "br-ext", "br-lan" } ` + body
		if strings.Count(got, "\t\t"+exempt+"\n") != 1 || strings.Count(got, "\t\t"+foreign+"\n") != 1 {
			t.Errorf("bridges, %s: %q", body, got)
		}
	}
	if strings.Count(got, " drop\n") != 6 {
		t.Errorf("bridges: %q", got)
	}
}

var updateInput = flag.Bool("update-input", false, "rewrite testdata/input.nft")

// testdata/input.nft is the script test/nft-input.sh loads into a network namespace of its own
// with nft and probes (listed, unlisted, IPv6, loopback, a reply, another interface, a route with an
// empty list, a broadcast, a named bridge of the stack's, a host link named br-*): the generator's
// output as it is, so the probes prove what a start loads.
func TestTheInputScriptTheNetnsProbeLoads(t *testing.T) {
	t.Parallel()
	values := map[string]string{"DNS_SOURCES": "10.9.0.2 fd09::2 10.9.1.2", "NONE": ""}
	got, err := inputScript("stowage-in-0123abcd", []spec.L4Route{
		{Name: "dns", Protocol: "tcp", Port: 5300, AllowInput: "DNS_SOURCES", Interfaces: []string{"uplink"}},
		{Name: "closed", Protocol: "tcp", Port: 5301, AllowInput: "NONE"},
		{Name: "beacon", Protocol: "udp", Port: 5302, AllowInput: "DNS_SOURCES"},
	}, func(k string) string { return values[k] }, func(role string) string { return map[string]string{"uplink": "veth0"}[role] },
		inputBridges{named: []string{"stack0"}, foreign: []string{"br-lan"}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join("testdata", "input.nft")
	if *updateInput {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if want, err := os.ReadFile(path); err != nil || string(want) != got {
		t.Errorf("the input script (testdata/input.nft; -update-input rewrites it):\n%s\nwant:\n%s (%v)", got, want, err)
	}
}

// inputInstall is a Docker install whose service dns runs on the host's network, its L4 route
// held to the uplink role's NIC (eth0) and to the sources DNS_SOURCES holds.
func inputInstall(t *testing.T, euid int) (*Installer, *gwHost, *[]string, map[string]string) {
	t.Helper()
	in, host, log := gateway(t, euid)
	in.R.Nftables = nil
	in.R.Spec.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}, "edge": {}}}
	in.R.Spec.Services = map[string]spec.Service{"dns": {HostNetwork: true}, "api": {}}
	in.R.Spec.L4.Routes = []spec.L4Route{
		{Name: "dns", Protocol: "udp", Port: 53, Upstream: "dns:53", AllowInput: "DNS_SOURCES", Interfaces: []string{"uplink"}},
		{Name: "feed", Protocol: "udp", Port: 17007, Upstream: "dns:17007"}, // neither list nor interfaces: not held
		{Name: "api", Protocol: "tcp", Port: 8443, Upstream: "api:8443", AllowInput: "DNS_SOURCES"},
	}
	values := map[string]string{"DNS_SOURCES": "10.0.0.0/8 fd00::/8"}
	return in, host, log, values
}

// The routes the input table holds are those to a service on a Docker host's network with a list
// or interfaces, but one the front terminates TLS on; none on the VM, nor on a published port
// (DOCKER-USER's).
func TestTheInputRoutesAreTheHostNetworksHeldOnes(t *testing.T) {
	t.Parallel()
	in, _, _, _ := inputInstall(t, 0)
	if got := in.inputNames(); !slices.Equal(got, []string{"dns"}) {
		t.Errorf("Docker: %v", got)
	}
	if got := in.allowRoutes(); !slices.Equal(got, []string{"api"}) || slices.Contains(in.heldNames(), "dns") {
		t.Errorf("the allow chain's: %v %v", got, in.heldNames())
	}
	in.R.Spec.L4.Routes[0].TLS = &spec.L4TLS{DomainInput: "DNS_DOMAIN"}
	if got := in.inputNames(); got != nil {
		t.Errorf("terminated by the front: %v", got)
	}
	in.R.Spec.L4.Routes[0].TLS = nil
	in.R.Spec.L4.Routes[0].Interfaces = nil // the list alone holds it still
	if got := in.inputNames(); !slices.Equal(got, []string{"dns"}) {
		t.Errorf("a list alone: %v", got)
	}
	in.R.Spec.L4.Routes[0].AllowInput, in.R.Spec.L4.Routes[0].Interfaces = "", []string{"uplink"}
	if got := in.inputNames(); !slices.Equal(got, []string{"dns"}) {
		t.Errorf("interfaces alone: %v", got)
	}
	in.R.Spec.L4.Routes = in.R.Spec.L4.Routes[:2] // the input hold alone declares
	in.R.Spec.Host = nil
	if !in.gatewayDeclared() || !strings.Contains(in.gatewayWhat(), "the input holds of the L4 routes dns (on the host's network)") {
		t.Errorf("declared %v: %q", in.gatewayDeclared(), in.gatewayWhat())
	}
	in.R.Spec.L4.Routes = in.R.Spec.L4.Routes[1:2]
	in.R.Spec.Host = nil
	if in.gatewayDeclared() {
		t.Error("a route with neither declares a hold")
	}
	in.O.Firewall = t.TempDir()
	in.R.Spec.L4.Routes[0].AllowInput = "DNS_SOURCES"
	if got := in.inputRoutes(); got != nil {
		t.Errorf("the VM: %v", got)
	}
}

// A consented start as root loads the input table in one nft transaction, marks it applied, and
// says so on the route's line and status's; a table the ruleset's flush dropped, values no start
// applied, a list that does not read (loaded closed, unmarked), and a release without the routes
// (the table deleted) are each said; a revert deletes the table. Nothing of it is DOCKER-USER's.
func TestAConsentedDockerHostHoldsAHostNetworkRouteInItsInputTable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in, host, log, values := inputInstall(t, 0)
	in.R.Spec.L4.Routes = in.R.Spec.L4.Routes[:2]
	get := func(k string) string { return values[k] }
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil || len(host.ran) != 0 || !strings.Contains(strings.Join(*log, ""), "the input holds of the L4 routes dns (on the host's network) are not in force on this host") {
		t.Fatalf("not consented: %v, ran %v, log %q", err, host.ran, *log)
	}
	route := in.R.Spec.L4.Routes[0]
	if e := in.l4Exposure(route, get, nil, in.l4FactsOf(ctx, get)); e != "on the addresses dns binds on the host's network, behind this host's own firewall alone: the input holds of DNS_SOURCES's list and the interfaces uplink are in force once `"+in.R.Ctl()+" tune --apply` consents" {
		t.Errorf("not consented: %q", e)
	}
	if st := in.gatewayStatus(ctx, get, nil); !strings.Contains(st, "not in force") || !strings.Contains(st, "input holds of the L4 routes dns") {
		t.Errorf("status not consented: %q", st)
	}
	if err := in.writeGateway(gatewayRecord{Digest: dirDigest(in.gatewayDir()), Dir: in.gatewayDir()}); err != nil {
		t.Fatal(err)
	}
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil {
		t.Fatal(err)
	}
	table := "stowage-in-" + dirDigest(in.O.Dir)
	want, err := inputScript(table, in.R.Spec.L4.Routes[:1], get, func(r string) string { return map[string]string{"uplink": "eth0"}[r] }, inputBridges{})
	if err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(in.O.GatewayRun, "notes-gateway-"+dirDigest(in.O.Dir)+"-input.nft")
	if raw, _ := os.ReadFile(record); string(raw) != want || !host.did("nft -f "+record) || !host.tables[table] {
		t.Fatalf("loaded %q, ran %v", raw, host.ran)
	}
	if mark, _ := os.ReadFile(appliedMark(record)); string(mark) != want {
		t.Errorf("mark %q", mark)
	}
	if len(host.stdin) != 0 || host.did("iptables") || host.did("ip6tables") {
		t.Errorf("DOCKER-USER touched: %v", host.ran)
	}
	held := "on the addresses dns binds on the host's network, from the IPv4 and IPv6 sources DNS_SOURCES holds, on the interfaces uplink alone (the install's nftables table in the input hook, applied by each start as root)"
	if e := in.l4Exposure(route, get, nil, in.l4FactsOf(ctx, get)); e != held {
		t.Errorf("held: %q", e)
	}
	if e := in.l4Exposure(in.R.Spec.L4.Routes[1], get, nil, in.l4FactsOf(ctx, get)); e != "on the addresses dns binds on the host's network, behind this host's own firewall" {
		t.Errorf("a route without a hold: %q", e)
	}
	if st := in.gatewayStatus(ctx, get, nil); st != "applied at each start (tune --apply): input holds of dns" {
		t.Errorf("status %q", st)
	}
	// One read of the kernel for status's gateway line and every L4 line.
	lists := func() (n int) {
		for _, r := range host.ran {
			if strings.Join(r, " ") == "nft list table inet "+table {
				n++
			}
		}
		return n
	}
	facts, n := in.l4FactsOf(ctx, get), lists()
	_ = in.gatewayStatus(ctx, get, &facts)
	_, _ = in.l4Exposure(route, get, nil, facts), in.l4Exposure(route, get, nil, facts)
	if lists() != n+1 {
		t.Errorf("%d reads for three lines", lists()-n)
	}
	// A role no NIC plays: its route answers no client through it, said.
	in.O.Interfaces = nil
	if st := in.gatewayStatus(ctx, get, nil); !strings.Contains(st, "no client through uplink to the ports held to it (no NIC named: --interface)") {
		t.Errorf("no NIC: %q", st)
	}
	in.O.Interfaces = map[string]string{"uplink": "eth0"}
	// The ruleset flushed (nft flush ruleset): the marks stay, the table holds no more.
	delete(host.tables, table)
	if st := in.gatewayStatus(ctx, get, nil); !strings.Contains(st, "input holds of dns not loaded (the table inet "+table+" is gone: the host's ruleset was flushed; the next start as root loads it again)") {
		t.Errorf("flushed: %q", st)
	}
	if e := in.l4Exposure(route, get, nil, in.l4FactsOf(ctx, get)); !strings.Contains(e, "are not in force yet: a start as root applies them") {
		t.Errorf("flushed: %q", e)
	}
	// Not as root, nft does not read: the mark is taken.
	in.O.Euid = func() int { return 1000 }
	if st := in.gatewayStatus(ctx, get, nil); st != "applied at each start (tune --apply): input holds of dns" {
		t.Errorf("not as root: %q", st)
	}
	in.O.Euid = func() int { return 0 }
	// Values no start as root applied: not held.
	if changed := func(k string) string { return map[string]string{"DNS_SOURCES": "192.0.2.0/24"}[k] }; !strings.Contains(in.gatewayStatus(ctx, changed, nil), "input holds of dns not held (no start as root applied them") {
		t.Errorf("other values: %q", in.gatewayStatus(ctx, changed, nil))
	}
	// Loaded again by the next start.
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil || !host.tables[table] {
		t.Fatalf("again: %v", err)
	}
	// A list that does not read: loaded closed, the start failed, unmarked.
	values["DNS_SOURCES"] = "10.0.0.0/8 accept"
	if err := in.gatewayStart(ctx, get, &composeModel{}); err == nil || !strings.Contains(err.Error(), "l4 route dns: DNS_SOURCES") || fileExists(appliedMark(record)) {
		t.Errorf("a list that does not read: %v", err)
	}
	if raw, _ := os.ReadFile(record); strings.Contains(string(raw), "saddr") || !strings.Contains(string(raw), "meta nfproto ipv4 drop") || !strings.Contains(string(raw), "meta nfproto ipv6 drop") {
		t.Errorf("not closed: %q", raw)
	}
	// nft refusing the script keeps the record, unmarked: a later release without the route still
	// deletes the table.
	values["DNS_SOURCES"] = "10.0.0.0/8"
	failing := &refusingNft{gwHost: host}
	in.O.Host = failing
	if err := in.gatewayStart(ctx, get, &composeModel{}); err == nil || !strings.Contains(err.Error(), "nft refuses the table inet "+table) || !fileExists(record) || fileExists(appliedMark(record)) {
		t.Errorf("nft refused: %v", err)
	}
	in.O.Host = host
	// A release without the route: the table deleted, its record gone, said left until then.
	routes := in.R.Spec.L4.Routes
	in.R.Spec.L4.Routes = routes[1:]
	if st := in.gatewayStatus(ctx, get, nil); !strings.Contains(st, "input holds left (the next start as root removes them)") {
		t.Errorf("left: %q", st)
	}
	host.tables[table] = true
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil || host.tables[table] || fileExists(record) {
		t.Errorf("a release without the route: %v, ran %v", err, host.ran)
	}
	// Nothing recorded: nft is left alone.
	host.ran = nil
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil || host.did("nft") {
		t.Errorf("nothing recorded: %v, ran %v", err, host.ran)
	}
	in.R.Spec.L4.Routes = routes
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil || !host.tables[table] {
		t.Fatal(err)
	}
	// A revert deletes it.
	if err := in.dropForward(ctx); err != nil || host.tables[table] || fileExists(record) || fileExists(appliedMark(record)) {
		t.Errorf("revert: %v", err)
	}
}

// A start leaves alone Docker's own bridges (br-*, docker0) and the stack's named ones (recorded
// for the boot), and judges this host's links named br-* that are no bridge of the engine's (a host
// bridge, a NIC --interface names); the boot, before Docker, judges every such link and leaves the
// recorded named bridges alone; a network removed between the engine's listing and its inspection
// is left out; links or an engine that do not read fail the start, loading nothing.
func TestTheInputTableJudgesTheHostsOwnBridges(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in, host, _, values := inputInstall(t, 0)
	get := func(k string) string { return values[k] }
	for _, l := range []string{"br-lan", "br-0123456789ab", "docker0", "eth0", "stack0"} {
		if err := os.WriteFile(filepath.Join(in.O.SysNet, l), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var dockerErr error
	in.O.Docker = hostFunc(func(c Cmd) ([]byte, error) {
		a := strings.Join(c.Args, " ")
		switch {
		case dockerErr != nil:
			return nil, dockerErr
		case strings.HasPrefix(a, "network ls"):
			return []byte("0123456789abcdef0123456789abcdef\nfeedfacefeedfacefeedfacefeedface\nabcabcabcabcabcabcabcabcabcabcab\n0badbeef0badbeef0badbeef0badbeef\n"), nil
		case !strings.HasPrefix(a, "network inspect"):
		case strings.HasSuffix(a, " 0123456789abcdef0123456789abcdef"):
			return []byte("<no value>\n"), nil
		case strings.HasSuffix(a, " feedfacefeedfacefeedfacefeedface"):
			return []byte("docker0\n"), nil
		case strings.HasSuffix(a, " abcabcabcabcabcabcabcabcabcabcab"):
			return []byte("stack0\n"), nil
		case strings.HasSuffix(a, " 0badbeef0badbeef0badbeef0badbeef"): // removed since the listing
			return nil, errors.New("docker network: exit status 1: Error: No such network: 0badbeef0badbeef0badbeef0badbeef")
		}
		return nil, errors.New("unexpected " + a)
	})
	if err := in.writeGateway(gatewayRecord{Digest: dirDigest(in.gatewayDir()), Dir: in.gatewayDir()}); err != nil {
		t.Fatal(err)
	}
	m := &composeModel{Networks: map[string]composeNetwork{"lan": {DriverOpts: map[string]string{bridgeNameOpt: "stack0"}}, "default": {}}}
	if err := in.inputHolds(ctx, get, m); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(in.inputRecord())
	if !strings.Contains(string(raw), `iifname != "br-*" iifname != { "stack0" } udp dport 53`) || !strings.Contains(string(raw), `multicast } iifname { "br-lan" } udp dport 53 ip saddr != { 10.0.0.0/8 } drop`) ||
		strings.Contains(string(raw), `"br-0123456789ab"`) || strings.Contains(string(raw), `{ "docker0"`) {
		t.Errorf("start: %s", raw)
	}
	if rec, _ := os.ReadFile(in.path(InputBridgesFile)); string(rec) != "stack0\n" {
		t.Errorf("the named bridges' record: %q", rec)
	}
	// The mark is the script without the host's links: status reads none.
	if marked, holds := in.inputState(ctx, get); !marked || !holds {
		t.Errorf("status: marked %v, holds %v", marked, holds)
	}
	// At boot, before Docker: every link named as Docker names its bridges is judged, the recorded
	// named bridges are left alone (a line no bridge name is left out).
	env := testRecord()
	env.Set("DNS_SOURCES", values["DNS_SOURCES"])
	if err := env.WriteFile(in.path(envName)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(in.path(InputBridgesFile), []byte("stack0\nbad\"name\nbr-x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.bootInput(ctx); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(in.inputRecord())
	if !strings.Contains(string(raw), `iifname { "br-0123456789ab", "br-lan", "docker0" } udp dport 53`) || !strings.Contains(string(raw), `iifname != { "stack0" } udp dport 53`) ||
		strings.Contains(string(raw), `"bad`) || strings.Contains(string(raw), `"br-x"`) {
		t.Errorf("boot: %s", raw)
	}
	// A role's device the table would leave alone is refused, naming the role and its fix.
	for dev, what := range map[string]string{"stack0": "a bridge a network of the stack's names", "lo": "the loopback interface", "br-0123456789ab": "a bridge of the Docker engine's", "docker0": "a bridge of the Docker engine's"} {
		in.O.Interfaces = map[string]string{"uplink": dev}
		host.ran = nil
		err := in.inputHolds(ctx, get, m)
		if !isRefused(err) || !strings.Contains(err.Error(), "l4 route dns: host.interfaces.uplink's device "+dev+" is "+what) ||
			!strings.Contains(refusedFix(err), "`--interface uplink=<NIC>` on a re-run") || host.did("nft -f") ||
			strings.Contains(refusedFix(err), "another name") != (dev == "stack0") { // a rename only for the stack's bridge
			t.Errorf("device %s: %v (%s)", dev, err, refusedFix(err))
		}
	}
	// The host's own br-lan as the role's device is judged, never refused.
	in.O.Interfaces = map[string]string{"uplink": "br-lan"}
	if err := in.inputHolds(ctx, get, m); err != nil {
		t.Errorf("br-lan: %v", err)
	}
	// A role's device named as Docker names its bridges, no bridge of the engine's and not up now
	// (a hypervisor brings it up later): judged by name, a route's role or another one alike.
	in.O.Interfaces = map[string]string{"uplink": "br-later", "edge": "br-edge"}
	if err := in.inputHolds(ctx, get, m); err != nil {
		t.Fatalf("br-later: %v", err)
	}
	raw, _ = os.ReadFile(in.inputRecord())
	if !strings.Contains(string(raw), `iifname { "br-edge", "br-lan", "br-later" } udp dport 53`) {
		t.Errorf("roles' devices not up: %s", raw)
	}
	// At boot too, as the record names them.
	env.Set(InterfaceVar("uplink"), "br-later")
	if err := env.WriteFile(in.path(envName)); err != nil {
		t.Fatal(err)
	}
	in.O.Interfaces = nil
	if err := in.bootInput(ctx); err != nil {
		t.Fatal(err)
	}
	if raw, _ = os.ReadFile(in.inputRecord()); !strings.Contains(string(raw), `iifname { "br-0123456789ab", "br-lan", "br-later", "docker0" } udp dport 53`) {
		t.Errorf("boot, roles' devices not up: %s", raw)
	}
	in.O.Interfaces = map[string]string{"uplink": "eth0"}
	// No named bridge: the record goes.
	if err := in.inputHolds(ctx, get, &composeModel{}); err != nil || fileExists(in.path(InputBridgesFile)) {
		t.Errorf("no named bridge: %v", err)
	}
	// An engine that does not answer fails the start before anything is loaded.
	dockerErr, host.ran = errors.New("Cannot connect to the Docker daemon"), nil
	if err := in.inputHolds(ctx, get, m); err == nil || !strings.Contains(err.Error(), "the engine's bridge networks") || host.did("nft -f") || fileExists(appliedMark(in.inputRecord())) {
		t.Errorf("no engine: %v, ran %v", err, host.ran)
	}
	// Links that do not read too.
	dockerErr, in.O.SysNet = nil, filepath.Join(in.O.SysNet, "gone")
	if err := in.inputHolds(ctx, get, m); err == nil || !strings.Contains(err.Error(), "this host's links") || host.did("nft -f") {
		t.Errorf("no links: %v", err)
	}
}

// dropInput takes nft's "No such file or directory" alone for a table absent: any other failure
// keeps the record (and fails), so the next try deletes the table.
func TestDropInputKeepsTheRecordUnlessTheTableIsGone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in, host, _, _ := inputInstall(t, 0)
	record := in.inputRecord()
	write := func() {
		if err := os.WriteFile(record, []byte("table inet x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write()
	host.tables[in.inputTable()] = true
	host.deleteErr = errors.New("nft delete: exit status 1: Error: Could not process rule: Device or resource busy")
	if err := in.dropInput(ctx); err == nil || !fileExists(record) || !host.tables[in.inputTable()] {
		t.Errorf("a transient failure: %v, record %v", err, fileExists(record))
	}
	host.deleteErr = nil
	if err := in.dropInput(ctx); err != nil || fileExists(record) || host.tables[in.inputTable()] {
		t.Errorf("deleted: %v", err)
	}
	write() // the kernel holds none (a reboot): answered absent, the record goes
	if err := in.dropInput(ctx); err != nil || fileExists(record) {
		t.Errorf("absent: %v", err)
	}
	// A bridges' record that does not go never keeps the table: deleted, its record gone, the
	// error said.
	write()
	host.tables[in.inputTable()] = true
	if err := os.MkdirAll(filepath.Join(in.path(InputBridgesFile), "stuck"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := in.dropInput(ctx); err == nil || fileExists(record) || host.tables[in.inputTable()] {
		t.Errorf("bridges' record stuck: %v, record %v", err, fileExists(record))
	}
	if err := os.RemoveAll(in.path(InputBridgesFile)); err != nil {
		t.Fatal(err)
	}
	// A release without input routes and no table: the bridges' record goes all the same.
	in.R.Spec.L4.Routes = nil
	if err := os.WriteFile(in.path(InputBridgesFile), []byte("stack0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := in.inputHolds(ctx, none, &composeModel{}); err != nil || fileExists(in.path(InputBridgesFile)) {
		t.Errorf("no routes: %v, bridges' record %v", err, fileExists(in.path(InputBridgesFile)))
	}
	// No record: nothing was loaded, nft is not run (a host without it has none).
	host.ran = nil
	host.deleteErr = errors.New("exec: \"nft\": executable file not found in $PATH")
	if err := in.dropInput(ctx); err != nil || host.did("nft") {
		t.Errorf("no record: %v, ran %v", err, host.ran)
	}
}

// A rollback to a release whose Stowage predates the input table deletes it before that
// release's installer runs (it would leave it loaded with its last list); to one that knows it,
// the table stays for that installer; not as root, it is said with the command that deletes it.
func TestARollbackToAnInstallerWithoutTheInputTableDeletesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		stowage string
		euid    int
		deleted bool
		log     string
	}{
		{"0.54.0", 0, true, "deleted the input table inet "},
		{"", 0, true, "installer (Stowage of no recorded version) does not know"}, // a version that does not read
		{inputHeldSince, 0, false, ""},
		{"0.56.0", 0, false, ""},
		{"0.54.0", 1000, false, "which stays loaded with the list it last held: `sudo nft delete table inet "}, {"0.54.0", 1000, false, "-input.nft.applied "}, {"0.54.0", 1000, false, "/.stowage-input-bridges` deletes it"},
	} {
		in, host, log, _ := inputInstall(t, c.euid)
		host.tables[in.inputTable()] = true
		if err := os.WriteFile(in.inputRecord(), []byte("table inet x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		in.inputBeforeHandover(ctx, &release.Manifest{Name: "notes", ProjectVersion: "1.0.0", StowageVersion: c.stowage})
		if gone := !host.tables[in.inputTable()]; gone != c.deleted || gone == fileExists(in.inputRecord()) || c.log != "" && !strings.Contains(strings.Join(*log, ""), c.log) || c.log == "" && len(*log) != 0 {
			t.Errorf("Stowage %q, euid %d: deleted %v, log %q", c.stowage, c.euid, gone, *log)
		}
	}
	// No record: nothing loaded, nft not run, nothing said (a host without nft).
	for _, euid := range []int{0, 1000} {
		in, host, log, _ := inputInstall(t, euid)
		in.inputBeforeHandover(ctx, &release.Manifest{StowageVersion: "0.54.0"})
		if len(host.ran) != 0 || len(*log) != 0 {
			t.Errorf("euid %d, no record: ran %v, log %q", euid, host.ran, *log)
		}
	}
	// The VM's firewall is the bundle's: nothing.
	in, host, _, _ := inputInstall(t, 0)
	in.O.Firewall = t.TempDir()
	in.inputBeforeHandover(ctx, &release.Manifest{StowageVersion: "0.54.0"})
	if len(host.ran) != 0 {
		t.Errorf("the VM: %v", host.ran)
	}
}

// A route to a service a compose network_mode: host puts on the host's network (its own, or one it
// extends in the same file) is held by nothing on a Docker host: Docker translates no port to it,
// so neither the allow chain nor the input table takes it, status says none applied, and its line
// says nothing holds it.
func TestAComposeHostNetworkRouteIsHeldByNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in, host, _, values := inputInstall(t, 0)
	get := func(k string) string { return values[k] }
	in.R.Spec.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}}}
	in.R.Spec.Services = map[string]spec.Service{"dns": {HostNetwork: true}}
	in.R.Compose = []byte("services:\n  relay:\n    image: x\n    network_mode: host\n  child:\n    extends: relay\n  grand:\n    extends: { service: child }\n  other:\n    extends: { service: relay, file: other.yaml }\n  api:\n    image: y\n  dns:\n    network_mode: host\n")
	if got := in.composeHostNet(); !slices.Equal(got, []string{"child", "grand", "relay"}) {
		t.Fatalf("composeHostNet: %v", got)
	}
	in.R.Spec.L4.Routes = []spec.L4Route{
		{Name: "relay", Protocol: "udp", Port: 5000, Upstream: "relay:5000", AllowInput: "DNS_SOURCES", Interfaces: []string{"uplink"}},
		{Name: "child", Protocol: "tcp", Port: 5001, Upstream: "child:5001"},
		{Name: "api", Protocol: "tcp", Port: 5002, Upstream: "api:5002", AllowInput: "DNS_SOURCES"},
	}
	if got := in.allowRoutes(); !slices.Equal(got, []string{"api"}) || len(in.interfaced()) != 0 || len(in.inputRoutes()) != 0 {
		t.Errorf("allow %v, interfaced %v, input %v", got, in.interfaced(), in.inputNames())
	}
	if err := in.writeGateway(gatewayRecord{Digest: dirDigest(in.gatewayDir()), Dir: in.gatewayDir()}); err != nil {
		t.Fatal(err)
	}
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil {
		t.Fatal(err)
	}
	if err := in.markAllowHeld(); err != nil {
		t.Fatal(err)
	}
	if len(host.stdin) != 1 || strings.Contains(host.stdin[0], "5000") || !strings.Contains(host.stdin[0], "--ctorigdstport 5002") || host.did("nft -f") {
		t.Errorf("rules %q, ran %v", host.stdin, host.ran)
	}
	if st := in.gatewayStatus(ctx, get, nil); st != "applied at each start (tune --apply): source allowlists of api" {
		t.Errorf("status %q", st)
	}
	facts := in.l4FactsOf(ctx, get)
	want := "on the addresses relay binds on the host's network (its compose network_mode), behind this host's own firewall alone: nothing holds the route's list or interfaces there (services.relay.host_network: true holds them once `" + in.R.Ctl() + " tune --apply` consents)"
	if e := in.l4Exposure(in.R.Spec.L4.Routes[0], get, nil, facts); e != want {
		t.Errorf("relay: %q", e)
	}
	if e := in.l4Exposure(in.R.Spec.L4.Routes[1], get, nil, facts); e != "on the addresses child binds on the host's network (its compose network_mode), behind this host's own firewall" {
		t.Errorf("child: %q", e)
	}
	in.R.Compose = []byte("services: [")
	if got := in.composeHostNet(); got != nil {
		t.Errorf("a compose file that does not read: %v", got)
	}
}

// refusingNft is a gwHost whose nft refuses every script.
type refusingNft struct{ *gwHost }

func (r *refusingNft) Run(ctx context.Context, c Cmd) ([]byte, error) {
	if c.Args[0] == "nft" && c.Args[1] == "-f" {
		return nil, errors.New("Error: syntax error")
	}
	return r.gwHost.Run(ctx, c)
}

// A start not as root loads nothing, and says that what an earlier start loaded stays; the
// tables' unit loads the table at boot, before Docker and the services on the host's network,
// from the recorded values, closed when they do not read; a revert notes the routes are open.
func TestTheInputTableAtBootAndNotAsRoot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in, host, log, values := inputInstall(t, 1000)
	get := func(k string) string { return values[k] }
	if err := in.writeGateway(gatewayRecord{Digest: dirDigest(in.gatewayDir()), Dir: in.gatewayDir()}); err != nil {
		t.Fatal(err)
	}
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil || len(host.ran) != 0 || !strings.Contains(strings.Join(*log, ""), "are applied by a start as root alone") {
		t.Fatalf("not as root: %v, ran %v", err, host.ran)
	}
	// Left by an earlier release: said, never removed not as root.
	in.R.Spec.L4.Routes, in.R.Spec.Host = nil, nil
	record := in.inputRecord()
	if err := os.WriteFile(record, []byte("table inet x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	*log = nil
	if err := in.gatewayStart(ctx, get, &composeModel{}); err != nil || !fileExists(record) || !strings.Contains(strings.Join(*log, ""), "what an earlier release applied of the stack's network declarations is removed by a start as root alone") {
		t.Errorf("left, not as root: %v, log %q", err, *log)
	}
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	// At boot, as root.
	in, host, log, values = inputInstall(t, 0)
	env := testRecord()
	env.Set("DNS_SOURCES", values["DNS_SOURCES"])
	env.Set(InterfaceVar("uplink"), "eth0")
	if err := env.WriteFile(in.path(envName)); err != nil {
		t.Fatal(err)
	}
	in.O.Interfaces = nil // the boot names no NIC: the record does
	if err := in.bootDocker(ctx); err != nil || len(host.ran) != 0 {
		t.Fatalf("not consented: %v, ran %v", err, host.ran)
	}
	if err := in.writeGateway(gatewayRecord{Digest: dirDigest(in.gatewayDir()), Dir: in.gatewayDir()}); err != nil {
		t.Fatal(err)
	}
	// The Docker installer's tables-boot: nothing when its preparation fails, then the table.
	boot := dockerTablesBootCommand(in, func() error { return errors.New("no release") })
	boot.SetContext(ctx)
	if err := boot.RunE(boot, nil); err == nil || err.Error() != "no release" || len(host.ran) != 0 {
		t.Fatalf("unprepared: %v, ran %v", err, host.ran)
	}
	boot = dockerTablesBootCommand(in, func() error { return nil })
	boot.SetContext(ctx)
	if err := boot.RunE(boot, nil); err != nil || !host.tables[in.inputTable()] || !strings.Contains(strings.Join(*log, ""), "loaded the input holds of the L4 routes dns, before their services start") {
		t.Fatalf("boot: %v, log %q", err, *log)
	}
	// The published route's allowlist too (bootTables'), in the same boot.
	if len(host.stdin) != 1 || !strings.Contains(host.stdin[0], "--ctorigdstport 8443 -s 10.0.0.0/8 -j RETURN") {
		t.Errorf("the allow chain at boot: %q", host.stdin)
	}
	if raw, _ := os.ReadFile(in.inputRecord()); !strings.Contains(string(raw), `iifname != { "eth0" } drop`) || !strings.Contains(string(raw), "ip saddr != { 10.0.0.0/8 } drop") {
		t.Errorf("boot script %q", raw)
	}
	if _, unit := in.gatewayTablesUnit(); !strings.Contains(unit, "source allowlists and input holds, before Docker") {
		t.Errorf("unit %s", unit)
	}
	// A record that does not read: every source and interface dropped, said.
	if err := os.Remove(in.path(envName)); err != nil {
		t.Fatal(err)
	}
	if err := in.bootDocker(ctx); err == nil || !strings.Contains(err.Error(), "the input holds of the L4 routes on the host's network at boot") {
		t.Errorf("unread: %v", err)
	}
	if raw, _ := os.ReadFile(in.inputRecord()); strings.Contains(string(raw), "eth0") || strings.Contains(string(raw), "saddr") || fileExists(appliedMark(in.inputRecord())) {
		t.Errorf("unread, not closed: %q", raw)
	}
	// A revert notes the routes open, and deletes the table.
	if err := testRecord().WriteFile(in.path(envName)); err != nil {
		t.Fatal(err)
	}
	*log = nil
	if err := in.lockedRevert(ctx); err != nil || host.tables[in.inputTable()] || !strings.Contains(strings.Join(*log, ""), "note: the L4 routes dns (on the host's network) are open to every source and on every interface now") {
		t.Errorf("revert: %v, log %q", err, *log)
	}
}

// Two installs' input holds never share a port and protocol: the consent and each start refuse
// it, a boot leaves it to the start.
func TestTwoInstallsInputHoldsShareNoPort(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	in, _, _, values := inputInstall(t, 0)
	get := func(k string) string { return values[k] }
	other := filepath.Join(in.O.gatewayRun(), "atlas-gateway-0badcafe-input.nft")
	script, _ := inputScript("stowage-in-0badcafe", []spec.L4Route{{Name: "x", Protocol: "udp", Port: 53, AllowInput: "DNS_SOURCES"}}, get, none, inputBridges{})
	if err := os.WriteFile(other, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := testRecord().WriteFile(in.path(envName)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		proto  string
		port   int
		shared bool
	}{{"udp", 53, true}, {"tcp", 53, false}, {"udp", 54, false}} {
		in.R.Spec.L4.Routes[0].Protocol, in.R.Spec.L4.Routes[0].Port = c.proto, c.port
		err := in.sharedInputPorts(in.inputRecord())
		if c.shared != (isRefused(err) && strings.Contains(err.Error(), "l4 route dns: port 53/udp is also held by the install whose input holds "+other+" records")) || !c.shared && err != nil {
			t.Errorf("%s/%d: %v", c.proto, c.port, err)
		}
	}
	in.R.Spec.L4.Routes[0].Protocol, in.R.Spec.L4.Routes[0].Port = "udp", 53
	// The fix names the other install's unit, and what removes its table once its directory is gone.
	if err := in.sharedInputPorts(in.inputRecord()); refusedFix(err) != "give one of the two routes another port, or `tune --revert` in the other install's directory (`systemctl cat atlas-gateway-0badcafe.service` names it); that directory gone (its bridges' record with it), `sudo nft delete table inet stowage-in-0badcafe; sudo rm -f "+other+" "+other+".applied` removes its table" {
		t.Errorf("fix %q", refusedFix(err))
	}
	if err := in.consent(ctx); !isRefused(err) || in.gatewayRecorded() {
		t.Errorf("consent: %v", err)
	}
	if err := in.writeGateway(gatewayRecord{Digest: dirDigest(in.gatewayDir()), Dir: in.gatewayDir()}); err != nil {
		t.Fatal(err)
	}
	if err := in.inputHolds(ctx, get, &composeModel{}); !isRefused(err) {
		t.Errorf("a start: %v", err)
	}
	if err := in.inputHolds(ctx, get, nil); err != nil {
		t.Errorf("a boot: %v", err)
	}
	// Its own record is never another's.
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := in.inputHolds(ctx, get, &composeModel{}); err != nil {
		t.Errorf("its own record: %v", err)
	}
}
