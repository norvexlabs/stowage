package install

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/norvexlabs/stowage/internal/spec"
)

// peerAddress is the loopback address the install publishes the nth (from 1) peer of the
// services on the host's network on — a service one depends on, which it reaches by name there from the host's network:
// 127.0.4.n, one address each, so two peers listening on one port never clash.
func peerAddress(n int) string { return fmt.Sprintf("127.0.4.%d", n) }

// maxPeers bounds the peers, one address of peerNet each.
const maxPeers = 254

// peerNet holds the peers' addresses, which the front's loopback address never takes.
var peerNet = netip.MustParsePrefix("127.0.4.0/24")

// hostNet is how the install runs the stack's services on the host's network (targets): those
// asking for it (services.<name>.host_network), and on the VM the L4 routes' services, with no
// Docker networking between their clients and them. A target reaches each service it depends on by
// name at that peer's own address (peerAddress), where its ports are published, and another target
// at the loopback; every other service reaches a target by name at the host's gateway. Docker
// publishes the other L4 routes' ports from the stack's network.
type hostNet struct {
	targets map[string]bool
	// peers are the ports each peer is published on at its address (addrs); reach, the peers each
	// target maps by name; open, the targets' ports the stack's services reach from its bridges.
	peers map[string][]peerPort
	addrs map[string]string
	reach map[string][]string
	open  []peerPort
	// domains are the front's routes' domains, which a target reaches the front by at the
	// loopback, where the front publishes its ports, or at Docker's host-gateway address, another
	// of the host's, as its services.<name>.front_hosts says (frontHosts): the alias the stack's
	// network gives them is not on the host's.
	domains    []string
	frontHosts map[string]string
	// records are the VM's host records (vmHosts), NAME:IP, which every service of a network of
	// its own or the host's gets.
	records []string
	// off are the services whose profiles are all off this start (profilesOff): an L4 route to one
	// is served by no one (l4Served).
	off []string
	// bridges are the names the stack's own bridge networks give their bridges
	// (com.docker.network.bridge.name), which the VM's forward chain leaves to Docker's chains as
	// it does docker0 and br-* (stackBridges).
	bridges []string
}

// bridgeNameOpt is the bridge driver's option naming a network's bridge.
const bridgeNameOpt = "com.docker.network.bridge.name"

// stackBridges are the bridge names m's own bridge networks give (bridgeNameOpt), sorted, each
// once, but those the forward chain matches already (docker0, br-*) and one no device could be
// named (ifName: Docker refuses it too); an external network's are externalBridges'.
func stackBridges(m *composeModel) []string {
	var out []string
	for _, name := range sortedKeys(m.Networks) {
		n := m.Networks[name]
		if n.External || (n.Driver != "" && n.Driver != "bridge") {
			continue
		}
		if b := n.DriverOpts[bridgeNameOpt]; namedBridge(b) {
			out = append(out, b)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// namedBridge reports whether b is a bridge's name the forward chain does not match already
// (docker0, br-*) and a device could have (ifName).
func namedBridge(b string) bool {
	return b != "" && b != "docker0" && !strings.HasPrefix(b, "br-") && ifName.MatchString(b)
}

// forwardBridges are the named bridges the VM's forward chain leaves to Docker's chains: the
// stack's own networks' (stackBridges) and its external ones' (externalBridges), sorted, each
// once; none off the VM, whose forward chain alone reads them. A name that is one of the host's
// own devices (a host.interfaces role's, the loopback) is refused: its accept would forward
// through that interface whatever the roles declare.
func (in *Installer) forwardBridges(ctx context.Context, m *composeModel) ([]string, error) {
	if in.O.Firewall == "" {
		return nil, nil
	}
	ext, err := in.externalBridges(ctx, m)
	if err != nil {
		return nil, err
	}
	out := append(stackBridges(m), ext...)
	slices.Sort(out)
	out = slices.Compact(out)
	own := map[string]string{"lo": "the loopback"}
	if h := in.R.Spec.Host; h != nil {
		for role, i := range h.Interfaces {
			own[role] = "host.interfaces." + role
			own[i.DeviceName(role)] = "host.interfaces." + role
		}
	}
	for _, b := range out {
		if what, ok := own[b]; ok {
			return nil, fmt.Errorf("a network of the stack names its bridge %s (%s), which is %s's device on this host: name it otherwise", b, bridgeNameOpt, what)
		}
	}
	return out, nil
}

// externalBridges are the bridge names of the external networks m joins, as the engine holds
// them (a bridge network's bridgeNameOpt; namedBridge), sorted, each once: one inspection of them
// all.
func (in *Installer) externalBridges(ctx context.Context, m *composeModel) ([]string, error) {
	var names []string
	for _, key := range sortedKeys(m.Networks) {
		if n := m.Networks[key]; n.External {
			names = append(names, cmp.Or(n.Name, key))
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	raw, err := in.O.Docker.Run(ctx, Cmd{Args: append([]string{"network", "inspect", "--format", "{{.Driver}} {{index .Options \"" + bridgeNameOpt + "\"}}"}, names...)})
	if err != nil {
		return nil, fmt.Errorf("the external networks %s: %w", strings.Join(names, ", "), err)
	}
	var out []string
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "bridge" && namedBridge(f[1]) {
			out = append(out, f[1])
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// bridged is the targets' ports the firewall accepts from the stack's bridges, sorted, each once.
func (hn hostNet) bridged() []peerPort {
	return sortPorts(hn.open)
}

// sortPorts sorts ports by port then protocol, each once.
func sortPorts(ports []peerPort) []peerPort {
	var out []peerPort
	for _, p := range ports {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b peerPort) int {
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		return strings.Compare(a.Protocol, b.Protocol)
	})
	return out
}

// peerPort is a port a service listens on, over its protocol.
type peerPort struct {
	Port     int
	Protocol string
}

// give adds to extra, the service name's settings, what hn gives it: the host's network and the
// names it maps for a target (its peers, the other targets, the routes' domains), the ports at its address for a peer, and every target's name for a
// service of a network of its own (another's namespace or none maps nothing).
func (hn hostNet) give(extra map[string]any, name, mode string) {
	var hosts []string
	// Another's namespace, or none, takes no host of its own.
	if !strings.HasPrefix(mode, "service:") && !strings.HasPrefix(mode, "container:") && mode != "none" {
		hosts = append(hosts, hn.records...)
	}
	if hn.targets[name] {
		extra["network_mode"] = "host"
		for _, p := range hn.reach[name] {
			hosts = append(hosts, p+":"+hn.addrs[p])
		}
		for _, t := range sortedKeys(hn.targets) {
			if t != name {
				hosts = append(hosts, t+":127.0.0.1")
			}
		}
		at := "127.0.0.1"
		switch hn.frontHosts[name] {
		case spec.FrontHostsGateway:
			at = "host-gateway"
		case spec.FrontHostsNone:
			at = ""
		}
		for _, d := range hn.domains {
			if at != "" {
				hosts = append(hosts, d+":"+at)
			}
		}
	} else if len(hn.targets) > 0 && (mode == "" || mode == "bridge") {
		for _, t := range sortedKeys(hn.targets) {
			hosts = append(hosts, t+":host-gateway")
		}
	}
	if len(hosts) > 0 {
		extra["extra_hosts"] = hosts
	}
	if ports := hn.peers[name]; len(ports) > 0 && !hn.targets[name] {
		var pub []map[string]any
		for _, p := range ports {
			pub = append(pub, map[string]any{"host_ip": hn.addrs[name], "target": p.Port, "published": strconv.Itoa(p.Port), "protocol": p.Protocol})
		}
		extra["ports"] = pub
	}
}

// targetHosts are the extra hosts a service Stowage runs on demand on the stack's network (the
// provision hook, a command provider) reaches the services on the host's network by: each at the
// host's gateway (one a profile turned off too: its name then reaches nothing).
func (in *Installer) targetHosts() []string {
	hosts := in.vmHosts()
	for _, name := range in.hostServices() {
		hosts = append(hosts, name+":host-gateway")
	}
	return hosts
}

// hostServices are the services the spec runs on the host's network, sorted, each once: those of
// services.<name>.host_network, and on the VM the L4 routes'.
func (in *Installer) hostServices() []string {
	var names []string
	for _, name := range sortedKeys(in.R.Spec.Services) {
		if in.R.Spec.Services[name].HostNetwork {
			names = append(names, name)
		}
	}
	if in.O.Firewall != "" {
		for _, r := range in.R.Spec.L4.Routes {
			name, _, _ := strings.Cut(r.Upstream, ":")
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// vmHosts are the VM's host records (Options.HostsFile) as extra hosts, NAME:IP: none without the
// file. A line that does not read as parseHosts writes it is left out, warned: it reaches every
// container's /etc/hosts.
func (in *Installer) vmHosts() []string {
	if in.O.HostsFile == "" {
		return nil
	}
	// Read once a run: a start asks for them more than once, and warns of a bad line once.
	if in.hostsRead {
		return in.hosts
	}
	in.hostsRead = true
	in.hosts = in.readVMHosts()
	return in.hosts
}

// readVMHosts reads vmHosts' file.
func (in *Installer) readVMHosts() []string {
	raw, err := os.ReadFile(in.O.HostsFile)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			in.O.logf("warning: the VM's host records: %v: the containers get none", err)
		}
		return nil
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		ip, name, _ := strings.Cut(l, " ")
		if l == "" {
			continue
		}
		if h, err := parseHosts([]string{name + "=" + ip}, true); err != nil || len(h) != 1 || h[0] != l {
			in.O.logf("warning: %s: %q is not a host record (IP NAME): the containers do not get it", in.O.HostsFile, l)
			continue
		}
		out = append(out, name+":"+ip)
	}
	return out
}

// hostNetwork is the hostNet for the stack m: the services on the host's network (hostServices)
// that m runs (a profile that is off leaves one out), and each one's peers, the services
// of m it depends on with a network namespace of their own, with the ports each exposes (its
// `expose:`, then its image's EXPOSE) but those taken, which the stack or the host holds on every
// address (a peer's can then not be published on its own). A peer exposing none, and one in
// another's namespace, are logged (the target cannot reach it by name), but one sharing a volume
// or a host path with the target and one without a network (none), which it reaches over a file.
func (in *Installer) hostNetwork(ctx context.Context, m *composeModel, taken map[peerPort]bool) (hostNet, error) {
	hn := hostNet{targets: map[string]bool{}, peers: map[string][]peerPort{}, addrs: map[string]string{}, reach: map[string][]string{}, records: in.vmHosts()}
	for _, name := range in.hostServices() {
		if _, ok := m.Services[name]; ok {
			hn.targets[name] = true
			if f := in.R.Spec.Services[name].FrontHosts; f != "" {
				if hn.frontHosts == nil {
					hn.frontHosts = map[string]string{}
				}
				hn.frontHosts[name] = f
			}
		}
	}
	// An L4 route's port, or on a route the front terminates TLS on its upstream's port, which the
	// front forwards the plaintext to (the route's port is the front's).
	for _, r := range in.R.Spec.L4.Routes {
		name, port, _ := strings.Cut(r.Upstream, ":")
		if !hn.targets[name] {
			continue
		}
		if !r.Terminated() {
			hn.open = append(hn.open, peerPort{r.Port, r.Protocol})
		} else if n, err := strconv.Atoi(port); err == nil {
			hn.open = append(hn.open, peerPort{n, "tcp"})
		}
	}
	// What the front dials on a target (a route's upstream or authentication service), and the
	// ports a target exposes, are reached from the stack.
	for _, d := range in.R.Spec.Front.Dials() {
		name, port, _ := strings.Cut(d, ":")
		if n, err := strconv.Atoi(port); err == nil && hn.targets[name] {
			hn.open = append(hn.open, peerPort{n, "tcp"})
		}
	}
	for _, t := range sortedKeys(hn.targets) {
		ports, err := in.exposed(ctx, m, t)
		if err != nil {
			return hostNet{}, err
		}
		hn.open = append(hn.open, ports...)
	}
	// A port a target listens on, on every address of the host, is no peer's to be published on.
	held := maps.Clone(taken)
	if held == nil {
		held = map[peerPort]bool{}
	}
	for _, q := range hn.open {
		held[q] = true
	}
	var peers []string
	for _, t := range sortedKeys(hn.targets) {
		for _, p := range sortedKeys(m.Services[t].DependsOn) {
			svc, ok := m.Services[p]
			if !ok || hn.targets[p] {
				continue
			}
			if mode := svc.NetworkMode; mode != "" && mode != "bridge" {
				if mode != "none" { // none has no address to reach: a dependency over a file
					in.O.logf("%s (on the host's network) depends on %s, whose network is %s: it cannot reach %s by name", t, p, mode, p)
				}
				continue
			}
			if _, done := hn.peers[p]; !done {
				ports, err := in.exposed(ctx, m, p)
				if err != nil {
					return hostNet{}, err
				}
				var free []peerPort
				for _, q := range ports {
					if held[q] {
						in.O.logf("%s's %s/%d is not published for %s: the host holds it on every address", p, q.Protocol, q.Port, t)
						continue
					}
					free = append(free, q)
				}
				hn.peers[p] = free
				if len(free) > 0 {
					peers = append(peers, p)
				}
			}
			if len(hn.peers[p]) == 0 {
				if sharesVolume(m, t, p) {
					continue // reached over a file of the volume they share (a Unix socket)
				}
				in.O.logf("%s (on the host's network) depends on %s, which exposes no port it can be published on: it cannot reach %s by name (give %s's ports in its expose:)", t, p, p, p)
				continue
			}
			hn.reach[t] = append(hn.reach[t], p)
		}
	}
	if len(peers) > maxPeers {
		return hostNet{}, fmt.Errorf("the services on the host's network depend on more than %d services, each given an address of 127.0.4.0/24", maxPeers)
	}
	// Each peer's address follows from its name and the install's project, the next free one on
	// a clash: a peer added or removed moves another only when their names clash, and two installs
	// on one host seldom give a peer of one name the same address.
	used := map[int]bool{}
	for _, p := range sortedKeys(hn.peers) {
		if !slices.Contains(peers, p) {
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(m.Name + "/" + p))
		n := int(h.Sum32()%maxPeers) + 1
		for used[n] {
			n = n%maxPeers + 1
		}
		used[n] = true
		hn.addrs[p] = peerAddress(n)
	}
	if len(hn.targets) == 0 {
		return hostNet{}, nil
	}
	return hn, nil
}

// sharesVolume tells whether services a and b of m mount a volume or a host path in common.
func sharesVolume(m *composeModel, a, b string) bool {
	for _, x := range m.Services[a].Volumes {
		for _, y := range m.Services[b].Volumes {
			if x.Source != "" && x.Type == y.Type && x.Source == y.Source && (x.Type == "volume" || x.Type == "bind") {
				return true
			}
		}
	}
	return false
}

// exposed is the ports service exposes: its `expose:` entries (a port or a range, over tcp unless
// it names udp; another fails), then its image's EXPOSE (one this cannot take, or an image that
// cannot be read, logged and left out), sorted, each once.
func (in *Installer) exposed(ctx context.Context, m *composeModel, service string) ([]peerPort, error) {
	svc := m.Services[service]
	var ports []peerPort
	for _, s := range svc.Expose {
		p, err := exposedPorts(s)
		if err != nil {
			return nil, fmt.Errorf("services.%s.expose: %w", service, err)
		}
		ports = append(ports, p...)
	}
	if svc.Image != "" {
		// An image gone from the engine is pulled again by the start (up), which this must not
		// fail before.
		var exp map[string]any
		out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format", "{{json .Config.ExposedPorts}}", svc.Image}})
		if err == nil {
			err = json.Unmarshal([]byte(strings.TrimSpace(string(out))), &exp)
		}
		if err != nil {
			in.O.logf("the ports %s's image exposes are not read (%v): this start leaves them out", service, err)
		}
		for _, s := range sortedKeys(exp) {
			p, err := exposedPorts(s)
			if err != nil {
				in.O.logf("%s's image exposes %v: left out", service, err)
				continue
			}
			ports = append(ports, p...)
		}
	}
	return sortPorts(ports), nil
}

// maxExposedRange bounds the ports one `expose:` range publishes.
const maxExposedRange = 64

// exposedPorts reads one `expose:` entry or EXPOSE key: `5432`, `5432/udp` or `8000-8010/tcp`.
func exposedPorts(s string) ([]peerPort, error) {
	rng, proto, _ := strings.Cut(s, "/")
	proto = strings.ToLower(proto)
	if proto == "" {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		return nil, fmt.Errorf("%q: tcp or udp", s)
	}
	lo, hi, isRange := strings.Cut(rng, "-")
	a, err := strconv.Atoi(lo)
	b := a
	if err == nil && isRange {
		b, err = strconv.Atoi(hi)
	}
	if err != nil || a < 1 || b > 65535 || b < a {
		return nil, fmt.Errorf("%q is not a port or a range of ports", s)
	}
	if b-a >= maxExposedRange {
		return nil, fmt.Errorf("%q: at most %d ports in a range", s, maxExposedRange)
	}
	var out []peerPort
	for p := a; p <= b; p++ {
		out = append(out, peerPort{p, proto})
	}
	return out, nil
}
