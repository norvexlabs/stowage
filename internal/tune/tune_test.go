package tune

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/spec"
)

func host(memMiB uint64, cpus int) Host {
	return Host{MemBytes: memMiB * mib, CPUs: cpus, PageSize: 4096, Profile: Default}
}

func netHost(memMiB uint64, cpus int) Host {
	h := host(memMiB, cpus)
	h.Profile = Network
	return h
}

func TestRulesScaleWithRAM(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mem                        uint64
		cpus                       int
		backlog, conn, free, flows uint64
	}{
		{mem: 1024, cpus: 1, backlog: 5242, conn: 67108, free: 5242, flows: 8192},
		{mem: 1792, cpus: 2, backlog: 4587, conn: 117440, free: 9175, flows: 8192},
		{mem: 2048, cpus: 2, backlog: 5242, conn: 134217, free: 10485, flows: 16384},
		{mem: 16384, cpus: 4, backlog: 20971, conn: 1073741, free: 83886, flows: 65536},
		{mem: 32768, cpus: 4, backlog: 32768, conn: 2147483, free: 131072, flows: 65536},
		// The floors: a backlog of 1000, 4096 flows; the kernel's min_free_kbytes (√(16 × KiB))
		// above 0.5 % of a small host.
		{mem: 256, cpus: 64, backlog: 1000, conn: 16777, free: 2048, flows: 4096},
		{mem: 64, cpus: 1, backlog: 1000, conn: 4194, free: 1024, flows: 4096},
	} {
		h := host(c.mem, c.cpus)
		got := []uint64{h.Backlog(), h.ConntrackMax(), h.MinFreeKB(), h.FlowEntries()}
		want := []uint64{c.backlog, c.conn, c.free, c.flows}
		if !slices.Equal(got, want) {
			t.Errorf("%d MiB, %d CPUs: backlog, conntrack, min_free, flows = %v, want %v", c.mem, c.cpus, got, want)
		}
	}
}

func TestSocketBufferMovesOnlyWhenRAMDoubles(t *testing.T) {
	t.Parallel()
	for memMiB, want := range map[uint64]uint64{64: 16, 2048: 16, 4095: 16, 4096: 32, 8191: 32, 8192: 64, 16384: 128, 1 << 20: 128} {
		if got := netHost(memMiB, 1).SocketBuffer(); got != want*mib {
			t.Errorf("%d MiB: %d MiB, want %d", memMiB, got/mib, want)
		}
	}
}

// The default profile is what Docker's path goes through, and nothing else.
func TestTheDefaultProfileIsDockersPath(t *testing.T) {
	t.Parallel()
	if k := sysctlKeys(host(4096, 2)); !slices.Equal(k, []string{"net.core.netdev_max_backlog", "net.netfilter.nf_conntrack_max", "net.netfilter.nf_conntrack_buckets"}) {
		t.Errorf("the default profile's settings: %v", k)
	}
	if m := host(4096, 2).Modules(); !slices.Equal(m, []string{"tun", "nf_conntrack"}) {
		t.Errorf("the default profile's modules: %v", m)
	}
	if m := netHost(4096, 2).Modules(); !slices.Contains(m, "tcp_bbr") || !slices.Contains(m, "nf_conntrack") {
		t.Errorf("the network profile's modules: %v", m)
	}
	// The network profile holds every default key, in its place, at its own value.
	d, n := sysctlKeys(host(4096, 2)), sysctlKeys(netHost(4096, 2))
	for i, k := range d {
		if n[i] != k {
			t.Errorf("network key %d is %s, want the default's %s", i, n[i], k)
		}
	}
	if len(slices.Compact(slices.Sorted(slices.Values(n)))) != len(n) {
		t.Errorf("a key twice in the network profile: %v", n)
	}
	if s := netHost(4096, 2).Sysctls(); s[0].Key != "net.core.netdev_max_backlog" || s[0].Want != "65536" {
		t.Errorf("the network profile's backlog in the default's place: %+v", s[0])
	}
	for _, k := range []string{"net.ipv4.tcp_tw_reuse", "net.ipv4.ip_local_port_range", "net.ipv6.neigh.default.gc_thresh3", "net.core.rmem_max"} {
		if !slices.Contains(n, k) {
			t.Errorf("the network profile lacks %s", k)
		}
	}
	if slices.Contains(n, "net.ipv4.ip_local_reserved_ports") {
		t.Error("ports reserved for a stack with none")
	}
	for _, p := range []string{"default", "network"} {
		if got, err := ParseProfile(p); err != nil || string(got) != p {
			t.Errorf("%s = %q, %v", p, got, err)
		}
	}
	for _, bad := range []string{"", "shared", "fast"} {
		if _, err := ParseProfile(bad); err == nil {
			t.Errorf("%q read as a profile", bad)
		}
	}
	if Higher(Default, Network) != Network || Higher("", Default) != Default || Higher(Network, "") != Network {
		t.Error("Higher")
	}
}

// The network profile reserves the stack's ports within its range of local ports, and keeps the
// host's own.
func TestTheNetworkProfileReservesTheStacksPorts(t *testing.T) {
	t.Parallel()
	h := netHost(4096, 2)
	h.Reserved = []int{443, 15432, 9999, 10000, 51820, 15432, 65535}
	var res *Sysctl
	for _, c := range h.Sysctls() {
		if c.Key == "net.ipv4.ip_local_reserved_ports" {
			res = &c
		}
	}
	if res == nil || res.Want != "10000,15432,51820,65535" {
		t.Fatalf("reserved ports %+v", res)
	}
	h.Reserved = []int{443, 9999}
	if slices.Contains(sysctlKeys(h), "net.ipv4.ip_local_reserved_ports") {
		t.Error("ports below the range reserved")
	}
	for _, c := range []struct {
		cur, value string
		ok         bool
	}{
		{"", "10000,15432,51820,65535", false},
		{"8080", "8080,10000,15432,51820,65535", false},
		{"10000-20000,51820,65535", "10000-20000,51820,65535", true},
		{"10000,15432", "10000,15432,51820,65535", false},
		{"x", "10000,15432,51820,65535", false},
	} {
		if got := res.Satisfied(c.cur); got != c.ok {
			t.Errorf("%q satisfied = %v", c.cur, got)
		}
		if got := res.Value(c.cur); got != c.value {
			t.Errorf("over %q: %q, want %q", c.cur, got, c.value)
		}
	}
}

func TestNetworkProfileLeansHarder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mem                   uint64
		cpus                  int
		buf, backlog, conn    uint64
		tunq, rings, perQueue uint64
	}{
		// RAM/128 as a power of two from 16 MiB, 2 % backlogs from 65536, 4 % conntrack, rings
		// within 1 %.
		{mem: 1024, cpus: 1, buf: 16 * mib, backlog: 65536, conn: 134217, tunq: 10000, rings: 2048, perQueue: 8192},
		{mem: 4096, cpus: 4, buf: 32 * mib, backlog: 65536, conn: 536870, tunq: 10000, rings: 2048, perQueue: 8192},
		{mem: 65536, cpus: 8, buf: 128 * mib, backlog: 83886, conn: 8589934, tunq: 10000, rings: 4096, perQueue: 8192},
		{mem: 1 << 20, cpus: 2, buf: 128 * mib, backlog: 262144, conn: 137438953, tunq: 10000, rings: 4096, perQueue: 32768},
		{mem: 256, cpus: 2, buf: 16 * mib, backlog: 65536, conn: 33554, tunq: 2621, rings: 256, perQueue: 2048},
	} {
		h := host(c.mem, c.cpus)
		h.Profile = Network
		got := []uint64{h.SocketBuffer(), h.Backlog(), h.ConntrackMax(), h.TunQueueLen(), h.RingEntries(c.cpus, 4096), h.QueueFlows()}
		want := []uint64{c.buf, c.backlog, c.conn, c.tunq, c.rings, c.perQueue}
		if !slices.Equal(got, want) {
			t.Errorf("%d MiB, %d CPUs: buf, backlog, conntrack, tun queue, rings, flows a queue = %v, want %v", c.mem, c.cpus, got, want)
		}
	}
	big := host(4096, 1)
	big.Profile = Network
	if w := big.ringWant(nic{queues: 1}, 8192, 8192); w != 0 {
		t.Errorf("a ring of 8192 shrunk to %d", w)
	}
	if w := big.ringWant(nic{queues: 1}, 256, 8192); w != 8192 {
		t.Errorf("a ring of 256 grown to %d, want 8192", w)
	}
	h := host(64, 4)
	h.Profile = Network
	if r := h.RingEntries(4, 4096); r != 0 {
		t.Errorf("a ring below 64 slots: %d, want the NIC's own", r)
	}
	// Three CPUs share 32768 flows: the kernel rounds 10922 up, so 8192 each reads back as written.
	three := host(4096, 3)
	three.Profile = Network
	if f := three.QueueFlows(); f != 8192 {
		t.Errorf("3 CPUs: %d flows a queue, want 8192", f)
	}
	if r := host(4096, 4).RingEntries(4, 4096); r != 0 {
		t.Errorf("the default profile resizes rings: %d", r)
	}
	if f := host(4096, 4).QueueFlows(); f != 0 {
		t.Errorf("the default profile steers a NIC's queues: %d", f)
	}
	if k := sysctlKeys(h); !slices.Contains(k, "net.core.netdev_budget") || slices.Contains(sysctlKeys(host(64, 4)), "net.core.netdev_budget") {
		t.Errorf("netdev_budget is the network profile's alone: %v", k)
	}
}

func sysctlKeys(h Host) []string {
	var k []string
	for _, c := range h.Sysctls() {
		k = append(k, c.Key)
	}
	return k
}

func TestNoCeilingBelowTheKernelsDefault(t *testing.T) {
	t.Parallel()
	// 8 GiB is 2097152 pages: the kernel's tcp_mem is 98304 131072 196608 and its udp_mem 196608
	// 262144 393216.
	for _, c := range netHost(8192, 2).Sysctls() {
		if c.Key == "net.ipv4.tcp_mem" && (c.Want != "196608 262144 393216" || c.Rule != AtLeast) || c.Key == "net.ipv4.udp_mem" && (c.Want != "294912 393216 589824" || c.Rule != AtLeast) {
			t.Errorf("%s = %q (%v)", c.Key, c.Want, c.Rule)
		}
	}
	// The conntrack table's default (65536 between 1 and 4 GiB) is a floor: a quarter of 2 % of 2
	// GiB is below it.
	for mem, buckets := range map[uint64]uint64{2048: 65536, 1024: 16777, 8192: 262144, 65536: 1073741} {
		if got := host(mem, 1).ConntrackBuckets(); got != buckets {
			t.Errorf("%d MiB: %d buckets, want %d", mem, got, buckets)
		}
	}
	if got := socketMem(10, 3, 2); got != "144 192 288" {
		t.Errorf("a tiny budget = %q: the kernel's floor is 128 pages", got)
	}
}

func TestSatisfied(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		s   Sysctl
		cur string
		ok  bool
	}{
		{Sysctl{Want: "100", Rule: AtLeast}, "100", true},
		{Sysctl{Want: "100", Rule: AtLeast}, "99", false},
		{Sysctl{Want: "100", Rule: AtLeast}, "101", true},
		{Sysctl{Want: "4096 131072 8388608", Rule: AtLeast}, "4096\t131072\t8388608", true},
		{Sysctl{Want: "4096 131072 8388608", Rule: AtLeast}, "4096 131072 6291456", false},
		{Sysctl{Want: "4096 131072 8388608", Rule: AtLeast}, "4096 131072", false},
		{Sysctl{Want: "131072", Rule: AtMost}, "131072", true},
		{Sysctl{Want: "131072", Rule: AtMost}, "131073", false},
		{Sysctl{Want: "131072", Rule: AtMost}, "4294967295", false},
		{Sysctl{Want: "0", Rule: Exact}, "1", false},
		{Sysctl{Want: "fq", Rule: Exact}, "fq", true},
		{Sysctl{Want: "fq", Rule: Exact}, "fq_codel", false},
		{Sysctl{Want: "2", Rule: NotStrict}, "0", true},
		{Sysctl{Want: "2", Rule: NotStrict}, "2", true},
		{Sysctl{Want: "2", Rule: NotStrict}, "1", false},
		{Sysctl{Want: "10000 65535", Rule: Range}, "10000 65535", true},
		{Sysctl{Want: "10000 65535", Rule: Range}, "1024 65535", true},
		{Sysctl{Want: "10000 65535", Rule: Range}, "10001 65535", false},
		{Sysctl{Want: "10000 65535", Rule: Range}, "10000 65534", false},
		{Sysctl{Want: "10000 65535", Rule: Range}, "32768 60999", false},
		{Sysctl{Want: "1", Rule: Exact}, "2", false},
	} {
		if got := c.s.Satisfied(c.cur); got != c.ok {
			t.Errorf("%v %q against %q = %v, want %v", c.s.Rule, c.s.Want, c.cur, got, c.ok)
		}
	}
}

func TestValueKeepsWhatTheHostHoldsBeyond(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		s        Sysctl
		cur, out string
	}{
		{Sysctl{Want: "100", Rule: AtLeast}, "99", "100"},
		{Sysctl{Want: "100", Rule: AtLeast}, "101", "101"},
		{Sysctl{Want: "4096 131072 8388608", Rule: AtLeast}, "4096 87380 33554432", "4096 131072 33554432"},
		{Sysctl{Want: "131072", Rule: AtMost}, "4294967295", "131072"},
		{Sysctl{Want: "131072", Rule: AtMost}, "16384", "16384"},
		{Sysctl{Want: "83886 125829 167772", Rule: Exact}, "1 2 3", "83886 125829 167772"},
		{Sysctl{Want: "2", Rule: NotStrict}, "0", "0"},
		{Sysctl{Want: "2", Rule: NotStrict}, "1", "2"},
		{Sysctl{Want: "100", Rule: AtLeast}, "1 2", "100"},
		{Sysctl{Want: "fq", Rule: Exact}, "fq_codel", "fq"},
		{Sysctl{Want: "10000 65535", Rule: Range}, "32768 60999", "10000 65535"},
		{Sysctl{Want: "10000 65535", Rule: Range}, "1024 60999", "1024 65535"},
		{Sysctl{Want: "10000 65535", Rule: Range}, "60999", "10000 65535"},
	} {
		if got := c.s.Value(c.cur); got != c.out {
			t.Errorf("%v %q over %q = %q, want %q", c.s.Rule, c.s.Want, c.cur, got, c.out)
		}
	}
}

func TestCPUList(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][]int{"0": {0}, "0-3": {0, 1, 2, 3}, "0-1,8,10-11": {0, 1, 8, 10, 11}} {
		if got, ok := cpuList(in); !ok || !slices.Equal(got, want) {
			t.Errorf("%q = %v %v", in, got, ok)
		}
	}
	for _, bad := range []string{"", "a", "3-1", "0-", "-1", "0-99999", "1,,2"} {
		if _, ok := cpuList(bad); ok {
			t.Errorf("%q reads", bad)
		}
	}
	if m := (Host{CPUs: 2, Online: []int{0, 33}}).RPSMask(); m != "00000002,00000001" {
		t.Errorf("CPUs 0 and 33: %s", m)
	}
}

func TestRPSMask(t *testing.T) {
	t.Parallel()
	for cpus, want := range map[int]string{
		1: "00000001", 4: "0000000f", 32: "ffffffff", 33: "00000001,ffffffff", 64: "ffffffff,ffffffff",
	} {
		if got := host(1024, cpus).RPSMask(); got != want {
			t.Errorf("%d CPUs: %s, want %s", cpus, got, want)
		}
	}
	if !sameMask("00000000,0000000f", "0000000f") || sameMask("", "0000000f") || sameMask("00000007", "0000000f") {
		t.Error("sameMask compares the masks' values")
	}
}

// The default profile gives a container the host's own values; the network profile its own where
// the host holds less.
func TestContainerKeepsTheNamespacedSettings(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "9001")
	c := s.Container(host(4096, 2))
	if len(c.Sysctls) != len(containerKeys) || c.MTU != 9001 || c.Nofile != NofileLimit {
		t.Fatalf("container %+v", c)
	}
	if c.Sysctls["net.core.somaxconn"] != "1" || c.Sysctls["net.ipv4.tcp_rmem"] != "4096 131072 6291456" {
		t.Errorf("the default profile's container settings are not the host's: %v", c.Sysctls)
	}
	c = s.Container(netHost(4096, 2))
	for k, want := range map[string]string{"net.ipv4.tcp_wmem": "4096 16384 33554432", "net.core.somaxconn": "8192", "net.ipv4.tcp_tw_reuse": "1"} {
		if c.Sysctls[k] != want {
			t.Errorf("the network profile's %s = %q, want %q", k, c.Sysctls[k], want)
		}
	}
	// The range of local ports stays the kernel's in a container: a widened one could take a port
	// a service of its namespace listens on.
	if v, ok := c.Sysctls["net.ipv4.ip_local_port_range"]; ok {
		t.Errorf("a container's range of local ports is set: %q", v)
	}
	for k := range c.Sysctls {
		if strings.HasPrefix(k, "vm.") || strings.Contains(k, "netfilter") || strings.Contains(k, "rmem_max") || strings.Contains(k, "neigh") {
			t.Errorf("%s is the host's, not a namespace's", k)
		}
	}
	// fs.nr_open and the engine's own hard limit bound the open files.
	s, _ = fakeHost(t, "1500")
	write(t, s.Root, "proc/sys/fs/nr_open", "524288\n")
	if c := s.Container(host(1024, 1)); c.MTU != 1500 || c.Nofile != 524288 {
		t.Errorf("MTU 1500, nr_open 524288: %+v", c)
	}
	write(t, s.Root, "proc/sys/fs/nr_open", "1073741816\n")
	if c := s.Container(host(1024, 1)); c.Nofile != NofileLimit {
		t.Errorf("a huge nr_open: %d open files", c.Nofile)
	}
	write(t, s.Root, "proc/9100/comm", "containerd\n")
	write(t, s.Root, "proc/9100/status", "Uid:\t0\t0\t0\t0\n")
	write(t, s.Root, "proc/9100/limits", "Max open files            1024                 524288               files\n")
	if c := s.Container(host(1024, 1)); c.Nofile != 524288 {
		t.Errorf("containerd's hard limit of 524288: %d open files", c.Nofile)
	}
	write(t, s.Root, "proc/9100/limits", "Max open files            unlimited            unlimited            files\n")
	if c := s.Container(host(1024, 1)); c.Nofile != NofileLimit {
		t.Errorf("an unlimited containerd: %d open files", c.Nofile)
	}
	// An engine in a container of its own (kind, dind) is not the host's.
	write(t, s.Root, "proc/9200/comm", "containerd\n")
	write(t, s.Root, "proc/9200/status", "Uid:\t0\t0\t0\t0\nNSpid:\t9200\t57\n")
	write(t, s.Root, "proc/9200/limits", "Max open files            1024                 4096                 files\n")
	if c := s.Container(host(1024, 1)); c.Nofile != NofileLimit {
		t.Errorf("a nested containerd's limit: %d open files", c.Nofile)
	}
	for _, pid := range []string{"9000", "9100"} {
		if err := os.RemoveAll(filepath.Join(s.Root, "proc", pid)); err != nil {
			t.Fatal(err)
		}
	}
	if c := s.Container(host(1024, 1)); c.Nofile != 0 {
		t.Errorf("no engine seen: %d open files", c.Nofile)
	}
}

// A pod is given a container's settings that no node's size enters, the same on every node.
func TestAPodGetsTheSettingsNoNodeSizes(t *testing.T) {
	t.Parallel()
	p := Pod()
	var keys []string
	for _, s := range p {
		keys = append(keys, s.Key)
	}
	if !slices.Equal(keys, podKeys) || !slices.IsSorted(keys) {
		t.Fatalf("pod settings %v, want %v sorted", keys, podKeys)
	}
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, Sysctl{Key: "net.ipv4.tcp_notsent_lowat"}.Path(), "4294967295\n")
	for _, h := range []Host{netHost(1024, 1), netHost(256*1024, 64)} {
		c := s.Container(h)
		for _, p := range p {
			if c.Sysctls[p.Key] != p.Want {
				t.Errorf("%s: a pod gets %s, a container on %d MiB gets %s", p.Key, p.Want, h.MemBytes/mib, c.Sysctls[p.Key])
			}
		}
	}
	if slices.Contains(keys, "net.ipv4.tcp_rmem") || slices.Contains(keys, "net.ipv4.tcp_max_syn_backlog") {
		t.Errorf("%v: a pod's namespace takes these from its node", keys)
	}
}

func TestReadHost(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, root, "proc/meminfo", "MemTotal:        8040000 kB\nMemFree:  100 kB\n")
	h, err := ReadHost(root)
	if err != nil || h.MemBytes != 122*MemStep || h.CPUs < 1 || h.PageSize < 1 {
		t.Fatalf("ReadHost = %+v, %v", h, err)
	}
	// A few KiB less is the same host; a step less is another.
	write(t, root, "proc/meminfo", "MemTotal: 7995392 kB\n")
	if h2, _ := ReadHost(root); h2.MemBytes != h.MemBytes {
		t.Errorf("7995392 kB = %d, want %d", h2.MemBytes, h.MemBytes)
	}
	write(t, root, "proc/meminfo", "MemTotal: 7995391 kB\n")
	if h2, _ := ReadHost(root); h2.MemBytes != 121*MemStep {
		t.Errorf("7995391 kB = %d, want 121 steps", h2.MemBytes)
	}
	write(t, root, "proc/meminfo", "MemTotal: 1000 kB\n")
	if h2, _ := ReadHost(root); h2.MemBytes != MemStep {
		t.Errorf("a tiny host = %d, want one step", h2.MemBytes)
	}
	write(t, root, "sys/devices/system/cpu/online", "4-7\n")
	if h2, _ := ReadHost(root); h2.CPUs != 4 || h2.RPSMask() != "000000f0" {
		t.Errorf("CPUs 4-7: %d CPUs, mask %s", h2.CPUs, h2.RPSMask())
	}
	write(t, root, "sys/devices/system/cpu/online", "x\n")
	if h2, _ := ReadHost(root); h2.Online != nil || h2.CPUs < 1 {
		t.Errorf("a list that does not read: %+v", h2)
	}
	write(t, root, "proc/meminfo", "MemFree:  100 kB\n")
	if _, err := ReadHost(root); err == nil {
		t.Error("a meminfo without MemTotal read")
	}
	write(t, root, "proc/meminfo", "MemTotal: 0 kB\n")
	if _, err := ReadHost(root); err == nil {
		t.Error("a MemTotal of 0 read")
	}
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// fakeHost is a root with a virtio NIC eth0 of mtu, one receive queue, a TUN device tun0, every
// setting at an untuned value, and the commands it ran.
func fakeHost(t *testing.T, mtu string) (System, *[]string) {
	t.Helper()
	root := t.TempDir()
	nh := host(4096, 2)
	nh.Profile = Network
	for _, c := range nh.Sysctls() {
		write(t, root, c.Path(), "1\n")
	}
	write(t, root, "proc/meminfo", "MemTotal: 4194304 kB\n")
	write(t, root, "sys/devices/system/cpu/online", "0-1\n")
	write(t, root, Sysctl{Key: "net.ipv4.tcp_rmem"}.Path(), "4096\t131072\t6291456\n")
	write(t, root, Sysctl{Key: "net.core.default_qdisc"}.Path(), "fq_codel\n")
	write(t, root, "sys/class/net/eth0/mtu", mtu+"\n")
	write(t, root, "sys/class/net/eth0/queues/rx-0/rps_cpus", "00000000\n")
	write(t, root, "sys/class/net/eth0/queues/rx-0/rps_flow_cnt", "0\n")
	write(t, root, "sys/class/net/eth0/flags", "0x1002\n") // not up: the boot's first pass
	if err := os.MkdirAll(filepath.Join(root, "drivers/virtio_net"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sys/class/net/eth0/device"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "drivers/virtio_net"), filepath.Join(root, "sys/class/net/eth0/device/driver")); err != nil {
		t.Fatal(err)
	}
	write(t, root, "sys/class/net/docker0/mtu", "1500\n")
	write(t, root, "sys/class/net/tun0/tun_flags", "0x1001\n")
	write(t, root, "sys/class/net/tun0/tx_queue_len", "500\n")
	write(t, root, "sys/class/net/tun0/queues/rx-0/rps_cpus", "00000000\n")
	write(t, root, "sys/class/net/tun0/queues/rx-0/rps_flow_cnt", "0\n")
	write(t, root, "proc/sys/kernel/osrelease", "6.8.0-45-generic\n")
	write(t, root, "proc/sys/fs/nr_open", "1048576\n")
	// The engine, without a command line to read: its limits alone.
	write(t, root, "proc/9000/comm", "dockerd\n")
	write(t, root, "proc/9000/status", "Uid:\t0\t0\t0\t0\n")
	write(t, root, "proc/9000/limits", "Limit                     Soft Limit           Hard Limit           Units\nMax open files            1048576              1048576              files\n")
	write(t, root, "proc/net/route", "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\nbr-x\t0011AC0A\t00000000\t0001\t0\t0\t0\t00FFFFFF\neth0\t00000000\t0100A8C0\t0003\t0\t0\t100\t00000000\n")
	var ran []string
	s := System{
		Root: root, Ctl: "acme-stow",
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			ran = append(ran, strings.Join(append([]string{name}, args...), " "))
			if name == "/usr/sbin/ethtool" && args[0] == "-k" {
				return []byte("Features for eth0:\nrx-gro-list: off\nrx-udp-gro-forwarding: off\n"), nil
			}
			if name == "/usr/sbin/ethtool" && args[0] == "-g" {
				return []byte("Ring parameters for eth0:\nPre-set maximums:\nRX:\t\t4096\nRX Mini:\tn/a\nTX:\t\t4096\nCurrent hardware settings:\nRX:\t\t256\nRX Mini:\tn/a\nTX:\t\t256\nRX Buf Len:\tn/a\n"), nil
			}
			return nil, nil
		},
		Look:   func(f string) (string, error) { return "/usr/sbin/" + f, nil },
		Euid:   func() int { return 0 },
		Docker: &Docker{},
	}
	return s, &ran
}

func find(items []Item, kind, name string) *Item {
	for i := range items {
		if items[i].Kind == kind && items[i].Name == name {
			return &items[i]
		}
	}
	return nil
}

func TestInspect(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1460")
	h := netHost(4096, 2)
	items := s.Inspect(context.Background(), h)
	for _, c := range []struct {
		kind, name string
		state      State
		have       string
	}{
		{"sysctl", "net.ipv4.tcp_rmem", Differs, "4096 131072 6291456"},
		{"sysctl", "net.core.default_qdisc", Differs, "fq_codel"},
		{"sysctl", "net.ipv4.tcp_mtu_probing", OK, "1"},
		{"sysctl", "net.ipv4.tcp_tw_reuse", OK, "1"},
		{"sysctl", "net.ipv4.ip_local_port_range", Differs, "1"},
		{"sysctl", "net.ipv4.conf.all.rp_filter", Differs, "1"},
		{"module", "tun", Differs, "absent"},
		{"nic", "eth0 rx-udp-gro-forwarding", Differs, "off"},
		{"nic", "eth0 rx-0 rps_cpus", Differs, "00000000"},
		{"tun", "tun0 tx_queue_len", Differs, "500"},
		{"tun", "tun0 rps_cpus", Differs, "00000000"},
		{"docker", "log-opts", Differs, "absent"},
	} {
		it := find(items, c.kind, c.name)
		if it == nil || it.State != c.state || it.Have != c.have {
			t.Errorf("%s %s = %+v, want %s with %q", c.kind, c.name, it, c.state, c.have)
		}
	}
	if a := find(items, "nic", "eth0 virtio_net"); a == nil || a.State != Advice || !strings.Contains(a.Have, "1 receive queue(s) for 2 vCPUs") {
		t.Errorf("the queue advice %+v", a)
	}
	if g := find(items, "cpu", "governor"); g != nil {
		t.Errorf("the network profile judges the governor: %+v", g)
	}
	s.Power = Performance
	if g := find(s.Inspect(context.Background(), h), "cpu", "governor"); g == nil || g.State != NA {
		t.Errorf("a host without cpufreq: %+v", g)
	}
	s.Power = ""
	// A kernel without IPv6 has no IPv6 settings to judge.
	off, _ := fakeHost(t, "1500")
	if err := os.RemoveAll(filepath.Join(off.Root, "proc/sys/net/ipv6")); err != nil {
		t.Fatal(err)
	}
	if it := find(off.Inspect(context.Background(), h), "sysctl", "net.ipv6.neigh.default.gc_thresh3"); it == nil || it.State != NA {
		t.Errorf("IPv6 off: %+v", it)
	}
	if it := find(items, "sysctl", "net.ipv6.neigh.default.gc_thresh3"); it == nil || it.State != Differs {
		t.Errorf("IPv6 on: %+v", it)
	}
	if find(items, "nic", "docker0 rx-udp-gro-forwarding") != nil {
		t.Error("a bridge's offload judged: only a NIC backed by a device is")
	}
	if Drift(items) == 0 {
		t.Error("an untuned host reports no drift")
	}
	var b strings.Builder
	if err := Print(&b, items); err != nil || !strings.Contains(b.String(), "differs  sysctl net.ipv4.tcp_rmem") {
		t.Errorf("Print:\n%s", b.String())
	}
	// The default profile judges Docker's path alone.
	items = s.Inspect(context.Background(), host(4096, 2))
	for _, it := range items {
		if it.Kind == "tun" || it.Kind == "cpu" || it.Kind == "docker" || it.Kind == "sysctl" && !slices.Contains(sysctlKeys(host(4096, 2)), it.Name) || strings.Contains(it.Name, "rings") || strings.Contains(it.Name, "rps") {
			t.Errorf("the default profile judges %s %s", it.Kind, it.Name)
		}
	}
	if it := find(items, "nic", "eth0 rx-udp-gro-forwarding"); it == nil || it.State != Differs {
		t.Errorf("the default profile leaves the forwarded UDP's offload: %+v", it)
	}
}

func TestInspectWithoutEthtoolOrADockerToTune(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Look = func(string) (string, error) { return "", errors.New("not found") }
	s.Docker.Rootless = true
	items := s.Inspect(context.Background(), host(4096, 2))
	// Nothing --apply could change: advice, no drift.
	if it := find(items, "nic", "eth0 rx-udp-gro-forwarding"); it == nil || it.State != Advice || !strings.Contains(it.Have, "ethtool is not installed") {
		t.Errorf("without ethtool: %+v", it)
	}
	if it := find(items, "docker", "daemon.json"); it == nil || it.State != NA {
		t.Errorf("rootless Docker: %+v", it)
	}
	s.Docker = &Docker{Desktop: true}
	if items := s.Inspect(context.Background(), host(4096, 2)); len(items) != 1 || items[0].State != NA {
		t.Errorf("Docker Desktop: %+v", items)
	}
}

func TestInspectLeavesWhatTheDriverFixesOut(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	for v, want := range map[string]State{"off [fixed]": NA, "on": OK, "off": Differs, "": NA} {
		s.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
			if v == "" {
				return []byte("Features for eth0:\nrx-gro-list: off\n"), nil
			}
			return []byte("Features for eth0:\nrx-udp-gro-forwarding: " + v + "\n"), nil
		}
		if it := find(s.Inspect(context.Background(), host(1024, 1)), "nic", "eth0 rx-udp-gro-forwarding"); it == nil || it.State != want {
			t.Errorf("%q: %+v, want %s", v, it, want)
		}
	}
}

// The project's modules: drift on the VM, whose image carries their files; advice on another
// host, whose kernel is its operator's.
func TestInspectJudgesTheProjectsModules(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	for path, v := range map[string]string{"sys/module/ice/parameters/a": "x", "sys/module/ice/parameters/b": "Y", "sys/module/irdma/refcnt": "0"} {
		write(t, s.Root, path, v)
	}
	s.Modules = []Module{
		{Name: "ice", Load: true, Options: map[string]string{"a": "x", "b": "on", "c": "1"}, Reason: "the NIC"},
		{Name: "irdma", Block: true, Reason: "the queues"},
		{Name: "tcp_bbr", Load: true, Reason: "BBR"},
		{Name: "gone", Options: map[string]string{"a": "1"}, Reason: "r"},
	}
	want := map[string]State{"ice": OK, "ice a": OK, "ice b": OK, "ice c": NA, "irdma": Differs, "tcp_bbr": Differs, "gone a": NA}
	s.Owned = true
	items := s.Inspect(context.Background(), host(4096, 2))
	for name, st := range want {
		if it := find(items, "module", name); it == nil || it.State != st {
			t.Errorf("owned, %s: %+v, want %s", name, it, st)
		}
	}
	if it := find(items, "module", "irdma"); it == nil || it.Have != "loaded" || it.Want != "blocked (the queues)" {
		t.Errorf("irdma: %+v", it)
	}
	s.Owned = false
	items = s.Inspect(context.Background(), host(4096, 2))
	if it := find(items, "module", "tcp_bbr"); it == nil || it.State != Advice || !strings.Contains(it.Have, "not loaded, the project asks for loaded (BBR): this host's kernel is its operator's") {
		t.Errorf("not owned: %+v", it)
	}
	if it := find(items, "module", "ice a"); it == nil || it.State != OK {
		t.Errorf("not owned, as asked: %+v", it)
	}
}

// The project's packages, read from dpkg's database: drift on the VM, advice with the command on
// another host, and not applicable without dpkg. A package dpkg removed but keeps the files of
// (config-files) is not installed.
func TestInspectJudgesTheProjectsPackages(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Packages = []Package{{Name: "tcpdump", Reason: "capture"}, {Name: "nfs-common", Reason: "a mount"}, {Name: "gone", Reason: "r"}}
	if items := s.Inspect(context.Background(), host(4096, 2)); find(items, "package", "tcpdump") == nil || find(items, "package", "tcpdump").State != NA {
		t.Errorf("no dpkg: %+v", find(items, "package", "tcpdump"))
	}
	write(t, s.Root, dpkgStatus, "Package: tcpdump\nStatus: install ok installed\nVersion: 4\n\nPackage: nfs-common\nStatus: deinstall ok config-files\n\nPackage: other\nStatus: install ok installed\n")
	s.Owned = true
	items := s.Inspect(context.Background(), host(4096, 2))
	for name, st := range map[string]State{"tcpdump": OK, "nfs-common": Differs, "gone": Differs} {
		if it := find(items, "package", name); it == nil || it.State != st {
			t.Errorf("owned, %s: %+v, want %s", name, it, st)
		}
	}
	s.Owned = false
	items = s.Inspect(context.Background(), host(4096, 2))
	if it := find(items, "package", "nfs-common"); it == nil || it.State != Advice || it.Want != "apt-get install nfs-common" || !strings.Contains(it.Have, "(a mount)") {
		t.Errorf("not owned: %+v", it)
	}
}

// The project's firmware, under /lib/firmware as it is or compressed: drift on the VM when
// missing, advice naming the firmware package elsewhere. A directory of the name is no file.
func TestInspectJudgesTheProjectsFirmware(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, "lib/firmware/intel/ice/ddp/ice.pkg.zst", "x")
	write(t, s.Root, "lib/firmware/plain.bin", "x")
	write(t, s.Root, "lib/firmware/adir/f", "x")
	s.Firmware = []Firmware{{"intel/ice/ddp/ice.pkg", "the E810"}, {"plain.bin", "r"}, {"gone.bin", "r"}, {"adir", "r"}}
	s.Owned = true
	items := s.Inspect(context.Background(), host(4096, 2))
	for path, st := range map[string]State{"intel/ice/ddp/ice.pkg": OK, "plain.bin": OK, "gone.bin": Differs, "adir": Differs} {
		if it := find(items, "firmware", path); it == nil || it.State != st {
			t.Errorf("owned, %s: %+v, want %s", path, it, st)
		}
	}
	s.Owned = false
	if it := find(s.Inspect(context.Background(), host(4096, 2)), "firmware", "gone.bin"); it == nil || it.State != Advice || !strings.Contains(it.Want, "linux-firmware") || !strings.Contains(it.Have, "(r)") {
		t.Errorf("not owned: %+v", it)
	}
}

// The project's kernel arguments, against the running command line's last value of each: drift
// on the VM, advice naming the boot loader elsewhere. On the network profile an IOMMU that
// translates DMA is advice, unless the command line or the project already says how.
func TestInspectJudgesTheProjectsKernelArgs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, "proc/cmdline", "BOOT_IMAGE=/boot/vmlinuz quiet mitigations=auto mitigations=off nosmt\n")
	s.KernelArgs = []KernelArg{{"mitigations", "off", "a sealed appliance"}, {"nosmt", "", "one thread per core"}, {"intel_idle.max_cstate", "1", "latency"}, {"quiet", "x", "r"}}
	s.Owned = true
	items := s.Inspect(ctx, host(4096, 2))
	for name, st := range map[string]State{"mitigations=off": OK, "nosmt": OK, "intel_idle.max_cstate=1": Differs, "quiet=x": Differs} {
		if it := find(items, "kernel", name); it == nil || it.State != st {
			t.Errorf("owned, %s: %+v, want %s", name, it, st)
		}
	}
	if it := find(items, "kernel", "quiet=x"); it.Have != "quiet" {
		t.Errorf("a flag given for a value: %+v", it)
	}
	s.Owned = false
	if it := find(s.Inspect(ctx, host(4096, 2)), "kernel", "intel_idle.max_cstate=1"); it == nil || it.State != Advice || !strings.Contains(it.Have, "absent, the project asks for intel_idle.max_cstate=1 (latency)") || !strings.Contains(it.Want, "GRUB_CMDLINE_LINUX") {
		t.Errorf("not owned: %+v", it)
	}
	pt := map[string]string{"amd64": "iommu=pt", "arm64": "iommu.passthrough=1"}[runtime.GOARCH]
	if pt == "" {
		t.Skip("no passthrough argument on " + runtime.GOARCH)
	}
	write(t, s.Root, "sys/kernel/iommu_groups/0/type", "identity\n")
	if find(s.Inspect(ctx, netHost(4096, 2)), "kernel", pt) != nil {
		t.Error("an IOMMU passing DMA through is advised")
	}
	write(t, s.Root, "sys/kernel/iommu_groups/1/type", "DMA-FQ\n")
	if find(s.Inspect(ctx, host(4096, 2)), "kernel", pt) != nil {
		t.Error("the default profile advises passthrough")
	}
	if it := find(s.Inspect(ctx, netHost(4096, 2)), "kernel", pt); it == nil || it.State != Advice || !strings.Contains(it.Want, "host.kernel_args "+pt) {
		t.Errorf("a translating IOMMU: %+v", it)
	}
	k, v, _ := strings.Cut(pt, "=")
	s.KernelArgs = append(s.KernelArgs, KernelArg{k, v, "r"})
	if it := find(s.Inspect(ctx, netHost(4096, 2)), "kernel", pt); it == nil || it.State != Advice || strings.Contains(it.Want, "host.kernel_args") {
		t.Errorf("declared, it is judged as the project's: %+v", it)
	}
}

// The project's settings follow the profile's: judged, planned into the sysctl file, written at
// boot; a key a profile sets keeps the profile's.
func TestTheProjectsSettingsFollowTheProfiles(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, "proc/sys/vm/swappiness", "60\n")
	s.Settings = []Sysctl{{Key: "vm.swappiness", Want: "10", Why: "the database's pages stay in RAM"}, {Key: "net.netfilter.nf_conntrack_max", Want: "1", Why: "r"}}
	h, _ := s.Host()
	keys := sysctlKeys(h)
	if keys[len(keys)-1] != "vm.swappiness" || slices.ContainsFunc(h.Sysctls(), func(c Sysctl) bool { return c.Key == "net.netfilter.nf_conntrack_max" && c.Want == "1" }) {
		t.Errorf("sysctls: %v", keys)
	}
	if it := find(s.Inspect(ctx, h), "sysctl", "vm.swappiness"); it == nil || it.State != Differs || it.Have != "60" {
		t.Errorf("before: %+v", it)
	}
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(p.Files[0].Content), "\n# the database's pages stay in RAM\nvm.swappiness = 10\n") {
		t.Errorf("%s:\n%s", p.Files[0].Path, p.Files[0].Content)
	}
	if _, err := s.Boot(ctx, h); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, "proc/sys/vm/swappiness"); got != "10\n" {
		t.Errorf("after the boot: %q", got)
	}
	if !slices.Contains(ProfileKeys(), "net.netfilter.nf_conntrack_max") || !slices.Contains(ProfileKeys(), "net.ipv4.tcp_congestion_control") || slices.Contains(ProfileKeys(), "vm.swappiness") || !slices.IsSorted(ProfileKeys()) {
		t.Errorf("profile keys: %v", ProfileKeys())
	}
}

func TestSameParam(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		have, want string
		ok         bool
	}{
		{"Y", "1", true}, {"Y", "y", true}, {"Y", "on", true}, {"Y", "True", true}, {"Y", "0", false}, {"Y", "off", false},
		{"N", "0", true}, {"N", "n", true}, {"N", "off", true}, {"N", "false", true}, {"N", "1", false}, {"N", "", false}, {"Y", "maybe", false},
		{"8", "8", true}, {"8", "08", false},
	} {
		if got := sameParam(c.have, c.want); got != c.ok {
			t.Errorf("sameParam(%q, %q) = %v", c.have, c.want, got)
		}
	}
}

func TestDockerdFlagsKeepTheirKeysOutOfTheFile(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "9001")
	write(t, s.Root, "proc/812/comm", "dockerd\n")
	write(t, s.Root, "proc/812/status", "Name:\tdockerd\nUid:\t0\t0\t0\t0\n")
	write(t, s.Root, "proc/812/cmdline", "/usr/bin/dockerd\x00--log-opt=max-size=1g\x00-H\x00fd://\x00")
	write(t, s.Root, "proc/900/comm", "containerd\n")
	p, err := s.Plan(netHost(1024, 1))
	if err != nil {
		t.Fatal(err)
	}
	if p.Daemon != nil || len(p.DaemonKeys) != 0 {
		t.Errorf("daemon keys %v", p.DaemonKeys)
	}
	if !slices.ContainsFunc(p.Notes, func(n string) bool { return strings.Contains(n, "dockerd runs with --log-opt") }) {
		t.Errorf("notes %v", p.Notes)
	}
	if it := find(s.Inspect(context.Background(), netHost(1024, 1)), "docker", "log-opts"); it == nil || it.State != NA {
		t.Errorf("report %+v", it)
	}
}

func TestContainerSettingsOnlyWhereANamespaceTakesThem(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "9001")
	h := host(1024, 1)
	if c := s.Container(h); len(c.Sysctls) != len(containerKeys) {
		t.Fatalf("a 6.8 kernel and a plain engine: %+v", c)
	}
	for name, c := range map[string]struct {
		d    *Docker
		want Container
	}{
		"rootless":       {&Docker{Rootless: true}, Container{}},
		"userns-remap":   {&Docker{UsernsRemap: true}, Container{MTU: 9001}},
		"Desktop":        {&Docker{Desktop: true}, Container{}},
		"unknown engine": {nil, Container{}},
	} {
		s.Docker = c.d
		if got := s.Container(h); got.MTU != c.want.MTU || got.Nofile != 0 || got.Sysctls != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	s.Docker = &Docker{}
	for rel, n := range map[string]int{"4.14.330": 0, "4.15.0-213-generic": len(containerKeys), "5.4": len(containerKeys), "3.10.0": 0, "x": 0,
		"6.10-rc1": len(containerKeys), "5.4-1-pve": len(containerKeys), "4.9-rc15": 0} {
		write(t, s.Root, "proc/sys/kernel/osrelease", rel+"\n")
		if got := s.Container(h); len(got.Sysctls) != n || got.Nofile != NofileLimit {
			t.Errorf("kernel %s: %d settings, want %d (%+v)", rel, len(got.Sysctls), n, got)
		}
	}
	// A key the host's kernel lacks is no container's.
	write(t, s.Root, "proc/sys/kernel/osrelease", "6.8\n")
	if err := os.Remove(filepath.Join(s.Root, Sysctl{Key: "net.ipv4.tcp_tw_reuse"}.Path())); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Container(netHost(1024, 1)).Sysctls["net.ipv4.tcp_tw_reuse"]; ok {
		t.Error("a key the kernel lacks given to a container")
	}
}

// A namespace copies the host's buffer sizes: a container is never given a ceiling below the one
// the host's kernel sized itself.
func TestAContainerKeepsTheHostsHigherCeilings(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	h := netHost(1024, 1)
	if c := s.Container(h); c.Sysctls["net.ipv4.tcp_rmem"] != "4096 131072 16777216" {
		t.Fatalf("a host below ours: tcp_rmem %q, want ours", c.Sysctls["net.ipv4.tcp_rmem"])
	}
	write(t, s.Root, Sysctl{Key: "net.ipv4.tcp_rmem"}.Path(), "4096\t131072\t30177216\n")
	write(t, s.Root, Sysctl{Key: "net.core.somaxconn"}.Path(), "4096\n")
	c := s.Container(h)
	if c.Sysctls["net.ipv4.tcp_rmem"] != "4096 131072 30177216" || c.Sysctls["net.core.somaxconn"] != "8192" {
		t.Errorf("tcp_rmem %q (want the host's top), somaxconn %q (want ours)", c.Sysctls["net.ipv4.tcp_rmem"], c.Sysctls["net.core.somaxconn"])
	}
}

func TestAShrunkHostIsNotKeptAtALargerHostsCeilings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	big, small := netHost(32768, 4), netHost(2048, 4)
	p, err := s.Plan(big)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	minFree := Sysctl{Key: "vm.min_free_kbytes"}.Path()
	if got := read(t, s.Root, minFree); got != "131072\n" {
		t.Fatalf("32 GiB: min_free_kbytes %q", got)
	}
	if it := find(s.Inspect(ctx, small), "sysctl", "vm.min_free_kbytes"); it == nil || it.State != Differs || it.Want != "≥ 10485" {
		t.Errorf("the 2 GiB report: %+v", it)
	}
	if p, err = s.Plan(small); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, minFree); got != "10485\n" {
		t.Errorf("2 GiB: min_free_kbytes %q, want 0.5 %% of it", got)
	}
}

func TestTheDaemonsConfigFileIsTheOneItReads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	snap := "var/snap/docker/current/config/daemon.json"
	write(t, s.Root, "proc/77/comm", "dockerd\n")
	write(t, s.Root, "proc/77/status", "Uid:\t0\t0\t0\t0\n")
	// A user's rootless engine, listed first, is not the system's.
	write(t, s.Root, "proc/1200/comm", "dockerd\n")
	write(t, s.Root, "proc/1200/status", "Uid:\t1000\t1000\t1000\t1000\n")
	write(t, s.Root, "proc/1200/cmdline", "dockerd\x00--config-file=/home/u/.config/docker/daemon.json\x00")
	write(t, s.Root, "proc/77/cmdline", "dockerd\x00--group\x00docker\x00--config-file\x00/"+snap+"\x00")
	write(t, s.Root, snap, `{"log-level": "error"}`)
	p, err := s.Plan(netHost(1024, 1))
	if err != nil || p.Daemon == nil || p.Daemon.Path != snap {
		t.Fatalf("plan: %v %+v", err, p)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, DaemonFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("/etc/docker/daemon.json written, which the engine does not read")
	}
	if it := find(s.Inspect(ctx, netHost(1024, 1)), "docker", "log-opts"); it == nil || it.State != OK {
		t.Errorf("report %+v", it)
	}
	// The revert finds the file the apply wrote, even with the engine gone.
	if err := os.RemoveAll(filepath.Join(s.Root, "proc/77")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Revert(ctx, false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, snap); strings.Contains(got, "max-size") || !strings.Contains(got, "log-level") {
		t.Errorf("after the revert:\n%s", got)
	}
}

func TestRecordsFollowTheModulesAndTheOperator(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	conntrack := Sysctl{Key: "net.netfilter.nf_conntrack_max"}.Path()
	if err := os.Remove(filepath.Join(s.Root, conntrack)); err != nil {
		t.Fatal(err)
	}
	run := s.Run
	s.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "modprobe" && args[0] == "nf_conntrack" {
			write(t, s.Root, conntrack, "65536\n")
		}
		return run(ctx, name, args...)
	}
	h := netHost(1024, 1)
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if st, err := s.readState(); err != nil || st.Sysctls["net.netfilter.nf_conntrack_max"] != "65536" {
		t.Errorf("the module's own value not recorded: %v %v", err, st)
	}
	// The operator raises a ceiling and turns the filter off: the host's own, kept.
	somaxconn, rp := Sysctl{Key: "net.core.somaxconn"}.Path(), Sysctl{Key: "net.ipv4.conf.all.rp_filter"}.Path()
	write(t, s.Root, somaxconn, "65535\n")
	write(t, s.Root, rp, "0\n")
	items := s.Inspect(ctx, h)
	for _, k := range []string{"net.core.somaxconn", "net.ipv4.conf.all.rp_filter"} {
		if it := find(items, "sysctl", k); it == nil || it.State != OK {
			t.Errorf("%s after the operator's change: %+v", k, it)
		}
	}
	if p, err = s.Plan(h); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if read(t, s.Root, somaxconn) != "65535\n" || read(t, s.Root, rp) != "0\n" {
		t.Errorf("an apply undid the operator's values: somaxconn %q, rp_filter %q", read(t, s.Root, somaxconn), read(t, s.Root, rp))
	}
	write(t, s.Root, StateFile, "{")
	if it := find(s.Inspect(ctx, h), "state", StateFile); it == nil || it.State != Differs {
		t.Errorf("a broken record reported as %+v", it)
	}
}

func TestEachDaemonFileIsReverted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, DaemonFile, "{}")
	p, err := s.Plan(netHost(1024, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	// The engine moves to a file of its own, relative to its working directory.
	write(t, s.Root, "proc/5/comm", "dockerd\n")
	write(t, s.Root, "proc/5/status", "Uid:\t0\t0\t0\t0\n")
	write(t, s.Root, "proc/5/cmdline", "dockerd\x00--config-file=etc/docker/alt.json\x00")
	write(t, s.Root, "etc/docker/alt.json", "{}")
	if p, err = s.Plan(netHost(1024, 1)); err != nil || p.Daemon == nil || p.Daemon.Path != "etc/docker/alt.json" {
		t.Fatalf("plan: %v %+v", err, p)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Revert(ctx, false); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{DaemonFile, "etc/docker/alt.json"} {
		if got := read(t, s.Root, f); strings.Contains(got, "max-size") {
			t.Errorf("%s after the revert:\n%s", f, got)
		}
	}
}

func TestPlanRefusesDockerDesktop(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Docker = &Docker{Desktop: true}
	if _, err := s.Plan(host(1024, 1)); err == nil {
		t.Error("a plan for Docker Desktop's host")
	}
}

func TestApplyThenRevert(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, ran := fakeHost(t, "9001")
	h := netHost(4096, 2)
	write(t, s.Root, DaemonFile, `{"log-driver": "json-file", "default-ulimits": {"core": {"Name": "core", "Soft": 0, "Hard": 0}}}`)
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if !p.Changes() || len(p.DaemonKeys) != 1 {
		t.Fatalf("plan: changes %v, daemon keys %v", p.Changes(), p.DaemonKeys)
	}
	var d strings.Builder
	p.Describe(&d, s.Root)
	if !strings.Contains(d.String(), "log-opts: absent →") {
		t.Errorf("Describe:\n%s", d.String())
	}
	notes, err := s.Apply(ctx, p, ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "systemctl restart docker") }) {
		t.Errorf("no word of the restart Docker needs: %v", notes)
	}
	if slices.Contains(*ran, "systemctl restart docker") {
		t.Error("Docker restarted without --restart-docker")
	}
	// One feature a command, and none already as wanted.
	if !slices.Contains(*ran, "/usr/sbin/ethtool -K eth0 rx-udp-gro-forwarding on") || slices.ContainsFunc(*ran, func(c string) bool { return strings.Contains(c, "rx-gro-list") }) || !slices.Contains(*ran, "modprobe tun") {
		t.Errorf("ran %v", *ran)
	}
	if !strings.Contains(read(t, s.Root, SysctlFile), "\nnet.core.rmem_max = 33554432\n") {
		t.Errorf("sysctl file:\n%s", read(t, s.Root, SysctlFile))
	}
	if !strings.Contains(read(t, s.Root, UdevFile), `RUN+="/usr/sbin/ethtool -K $name rx-udp-gro-forwarding on", RUN+="/usr/sbin/ethtool -K $name rx-gro-list off"`) {
		t.Errorf("udev file:\n%s", read(t, s.Root, UdevFile))
	}
	daemon := read(t, s.Root, DaemonFile)
	for _, want := range []string{`"log-driver": "json-file"`, `"core": {`, `"max-size": "20m"`} {
		if !strings.Contains(daemon, want) {
			t.Errorf("daemon.json lacks %s:\n%s", want, daemon)
		}
	}
	if got := read(t, s.Root, Sysctl{Key: "net.core.somaxconn"}.Path()); got != "8192\n" {
		t.Errorf("somaxconn live = %q", got)
	}
	if got := read(t, s.Root, "sys/class/net/tun0/tx_queue_len"); got != "10000\n" {
		t.Errorf("tun0 queue live = %q", got)
	}
	// What the fake cannot change still differs: the tun module, the offload its ethtool reads.
	if items := s.Inspect(ctx, h); Drift(items) != 2 {
		var b strings.Builder
		_ = Print(&b, items)
		t.Errorf("after an apply, %d items differ:\n%s", Drift(items), b.String())
	}
	// A second plan changes nothing; the operator then changes the rotation by hand.
	p, err = s.Plan(h)
	if err != nil || p.Changes() {
		t.Fatalf("plan after apply: %v, changes %v", err, p != nil && p.Changes())
	}
	// A second apply keeps what the first one found for the revert.
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Revert(ctx, true); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{SysctlFile, ModulesFile, UdevFile, StateFile} {
		if _, err := os.Stat(filepath.Join(s.Root, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s left by the revert", f)
		}
	}
	daemon = read(t, s.Root, DaemonFile)
	if strings.Contains(daemon, "max-size") || !strings.Contains(daemon, `"core"`) || !strings.Contains(daemon, "json-file") {
		t.Errorf("daemon.json after the revert:\n%s", daemon)
	}
	if !slices.Contains(*ran, "systemctl restart docker") {
		t.Error("--restart-docker did not restart it")
	}
	if got := read(t, s.Root, Sysctl{Key: "net.core.somaxconn"}.Path()); got != "1\n" {
		t.Errorf("somaxconn after the revert = %q, want the value the apply found", got)
	}
	if got := read(t, s.Root, Sysctl{Key: "net.ipv4.tcp_rmem"}.Path()); got != "4096 131072 6291456\n" {
		t.Errorf("tcp_rmem after the revert = %q", got)
	}
	// A key changed by hand since the apply set it is left as it is.
	if p, err = s.Plan(h); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	write(t, s.Root, DaemonFile, strings.Replace(read(t, s.Root, DaemonFile), `"20m"`, `"50m"`, 1))
	if notes, err = s.Revert(ctx, false); err != nil || !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "log-opts: left as it is") }) {
		t.Errorf("the hand-changed key's note missing: %v %v", err, notes)
	}
	if !strings.Contains(read(t, s.Root, DaemonFile), `"50m"`) {
		t.Error("the hand-changed rotation reverted")
	}
}

func TestApplyKeepsAHigherCeilingAndRefusesWithoutRoot(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, Sysctl{Key: "vm.min_free_kbytes"}.Path(), "67584\n")
	p, err := s.Plan(netHost(512, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(context.Background(), p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, Sysctl{Key: "vm.min_free_kbytes"}.Path()); got != "67584\n" {
		t.Errorf("min_free_kbytes lowered to %q", got)
	}
	if !strings.Contains(read(t, s.Root, SysctlFile), "\nvm.min_free_kbytes = 67584\n") {
		t.Error("the file lowers min_free_kbytes")
	}
	write(t, s.Root, DaemonFile, `{"log-opts": {"max-size": "1g", "max-file": "2"}}`)
	p, err = s.Plan(netHost(4096, 2))
	if err != nil || p.Daemon != nil {
		t.Fatalf("the admin's rotation is changed: %v %+v", err, p.Daemon)
	}
	if err := os.Remove(filepath.Join(s.Root, SysctlFile)); err != nil {
		t.Fatal(err)
	}
	s.Euid = func() int { return 1000 }
	if _, err := s.Apply(context.Background(), p, ApplyOptions{}); err == nil || !strings.Contains(err.Error(), "run it as root") {
		t.Errorf("an apply as a user: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, SysctlFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("a refused apply wrote")
	}
	write(t, s.Root, DaemonFile, `{"default-ulimits": [1]`)
	if _, err := s.Plan(netHost(4096, 2)); err == nil {
		t.Error("a daemon file that does not parse is merged")
	}
	d, _ := fakeHost(t, "1500")
	write(t, d.Root, DaemonFile, `{"default-ulimits": [1]`)
	if p, err := d.Plan(host(4096, 2)); err != nil || p.Daemon != nil {
		t.Errorf("the default profile reads the daemon's file: %v", err)
	}
}

func TestSystemLookIgnoresPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if p, err := SystemLook("sh"); err != nil || !filepath.IsAbs(p) || !strings.HasPrefix(p, "/") {
		t.Errorf("sh = %q, %v", p, err)
	}
	if _, err := SystemLook("stowage-no-such-program"); err == nil {
		t.Error("a missing program found")
	}
}

func TestPlanLeavesARelativeEthtoolOut(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Look = func(string) (string, error) { return "ethtool", nil }
	p, err := s.Plan(host(1024, 1))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(p.Files[2].Content), "ethtool") || len(p.Notes) != 1 {
		t.Errorf("udev file with a relative ethtool:\n%s", p.Files[2].Content)
	}
}

func TestBootTunesTheRunningHostAndLeavesNoFile(t *testing.T) {
	t.Parallel()
	s, ran := fakeHost(t, "1460")
	s.Profile = Network
	write(t, s.Root, Sysctl{Key: "net.core.somaxconn"}.Path(), "65535\n")
	write(t, s.Root, DaemonFile, `{"data-root": "/x"}`)
	h, err := s.Host()
	if err != nil {
		t.Fatal(err)
	}
	if h.Profile != Network {
		t.Fatalf("profile %q", h.Profile)
	}
	if _, err := s.Boot(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{SysctlFile, ModulesFile, UdevFile, StateFile} {
		if _, err := os.Stat(filepath.Join(s.Root, f)); err == nil {
			t.Errorf("%s written: a boot writes nothing that outlives it", f)
		}
	}
	if !strings.Contains(read(t, s.Root, BootUdevFile), "tun_flags") {
		t.Error("no runtime udev rule")
	}
	if got := read(t, s.Root, Sysctl{Key: "net.core.netdev_budget"}.Path()); got != "600\n" {
		t.Errorf("netdev_budget = %q", got)
	}
	// A value the kernel holds higher stays.
	if got := read(t, s.Root, Sysctl{Key: "net.core.somaxconn"}.Path()); got != "65535\n" {
		t.Errorf("somaxconn = %q, want the kernel's higher 65535", got)
	}
	if d := read(t, s.Root, DaemonFile); !strings.Contains(d, `"max-size": "20m"`) || !strings.Contains(d, `"data-root": "/x"`) {
		t.Errorf("daemon file:\n%s", d)
	}
	for _, c := range []string{"modprobe tun", "udevadm control --reload", "/usr/sbin/ethtool -G eth0 rx 4096 tx 4096"} {
		if !slices.Contains(*ran, c) {
			t.Errorf("%q not run: %v", c, *ran)
		}
	}
	if slices.ContainsFunc(*ran, func(c string) bool { return strings.Contains(c, "restart") }) {
		t.Errorf("a boot restarts something: %v", *ran)
	}
	if got := read(t, s.Root, "sys/class/net/eth0/queues/rx-0/rps_flow_cnt"); got != "16384\n" {
		t.Errorf("eth0's steered flows = %q", got)
	}
	items := s.Inspect(context.Background(), h)
	if it := find(items, "nic", "eth0 rx-0 rps_flow_cnt"); it == nil || it.State != OK {
		t.Errorf("after the boot: %+v", it)
	}
	// A driver may refuse a ring it lists: what the apply cannot change is never drift.
	if it := find(items, "nic", "eth0 rings"); it == nil || it.State != Advice || it.Want != "rx ≥ 4096 tx ≥ 4096" {
		t.Errorf("rings (the fake ethtool keeps 256): %+v", it)
	}
	if it := find(items, "docker", "log-opts"); it == nil || it.State != OK {
		t.Errorf("log-opts after the boot: %+v", it)
	}
	s.Euid = func() int { return 1000 }
	if _, err := s.Boot(context.Background(), h); err == nil {
		t.Error("a boot as a user ran")
	}
}

func TestTheLastApplysProfileIsTheHosts(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Profile = Network
	h, err := s.Host()
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(context.Background(), p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	s.Profile = ""
	if h, _ := s.Host(); h.Profile != Network {
		t.Errorf("after a network apply: %q", h.Profile)
	}
	if _, err := s.Revert(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if h, _ := s.Host(); h.Profile != Default {
		t.Errorf("after the revert: %q", h.Profile)
	}
}

func TestBootTunesAroundADaemonFileThatDoesNotMerge(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Profile = Network
	write(t, s.Root, DaemonFile, `{"default-ulimits": [1]`)
	h, _ := s.Host()
	notes, err := s.Boot(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, Sysctl{Key: "net.ipv4.tcp_congestion_control"}.Path()); got != "bbr\n" {
		t.Errorf("congestion control = %q: the boot stopped at the daemon file", got)
	}
	if read(t, s.Root, DaemonFile) != `{"default-ulimits": [1]` || !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "Docker's file is left as it is") }) {
		t.Errorf("daemon file changed, or not said: %v", notes)
	}
}

func TestLogRotationLeavesTheAdminsLogging(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ daemon, cmdline, note string }{
		"log-opts":         {daemon: `{"log-opts": {"tag": "{{.Name}}"}}`, note: "log-opts is left out: the daemon's file has log options of its own"},
		"another driver":   {daemon: `{"log-driver": "journald"}`, note: `log-opts is left out: the daemon's file chooses "journald"`},
		"dockerd's flag":   {daemon: `{}`, cmdline: "/usr/bin/dockerd\x00--log-opt=labels=team\x00", note: "log-opts is left out: dockerd runs with --log-opt"},
		"dockerd's driver": {daemon: `{}`, cmdline: "/usr/bin/dockerd\x00--log-driver=journald\x00", note: "log-opts is left out: dockerd runs with --log-driver journald"},
	} {
		s, _ := fakeHost(t, "1500")
		s.Profile = Network
		write(t, s.Root, DaemonFile, c.daemon)
		if c.cmdline != "" {
			write(t, s.Root, "proc/812/comm", "dockerd\n")
			write(t, s.Root, "proc/812/status", "Name:\tdockerd\nUid:\t0\t0\t0\t0\n")
			write(t, s.Root, "proc/812/cmdline", c.cmdline)
		}
		h, _ := s.Host()
		p, err := s.Plan(h)
		if err != nil {
			t.Fatal(err)
		}
		if p.Daemon != nil && strings.Contains(string(p.Daemon.Content), "max-size") || !slices.ContainsFunc(p.Notes, func(n string) bool { return strings.HasPrefix(n, c.note) }) {
			t.Errorf("%s: the plan rotates the logs: %v", name, p.Notes)
		}
		if it := find(s.Inspect(context.Background(), h), "docker", "log-opts"); it == nil || it.State != NA {
			t.Errorf("%s: log-opts item %+v", name, it)
		}
	}
	// No options, json-file or no driver named: json-file's rotation is set.
	for _, daemon := range []string{`{"data-root": "/x"}`, `{"log-driver": "json-file"}`} {
		s, _ := fakeHost(t, "1500")
		s.Profile = Network
		write(t, s.Root, DaemonFile, daemon)
		h, _ := s.Host()
		if p, err := s.Plan(h); err != nil || p.Daemon == nil || !strings.Contains(string(p.Daemon.Content), `"max-file": "5"`) {
			t.Errorf("%s: %v", daemon, err)
		}
	}
}

func TestRingsGrowOnlyOnALinkNotYetUp(t *testing.T) {
	t.Parallel()
	// Up, down, and flags that do not read: taken as up.
	for flags, resized := range map[string]bool{"0x1003": false, "0x1002": true, "": false} {
		s, ran := fakeHost(t, "1500")
		s.Profile = Network
		if flags == "" {
			if err := os.Remove(filepath.Join(s.Root, "sys/class/net/eth0/flags")); err != nil {
				t.Fatal(err)
			}
		} else {
			write(t, s.Root, "sys/class/net/eth0/flags", flags+"\n")
		}
		h, _ := s.Host()
		p, err := s.Plan(h)
		if err != nil {
			t.Fatal(err)
		}
		rules := string(p.Files[2].Content)
		if !strings.Contains(rules, `ACTION=="add", SUBSYSTEM=="queues", KERNEL=="rx-*", DEVPATH!="/devices/virtual/*", ATTR{rps_flow_cnt}="16384"`+"\n") ||
			!strings.Contains(rules, `ACTION=="add", SUBSYSTEM=="queues", KERNEL=="rx-*", TEST=="../../tun_flags", ATTR{rps_cpus}="00000003", ATTR{rps_flow_cnt}="32768"`+"\n") {
			t.Errorf("no steering rule:\n%s", rules)
		}
		if strings.Contains(rules, " -G ") {
			t.Error("a ring resize in the udev rule: a re-trigger would reset an up link")
		}
		if _, err := s.Apply(context.Background(), p, ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
		if got := slices.ContainsFunc(*ran, func(c string) bool { return strings.Contains(c, " -G ") }); got != resized {
			t.Errorf("flags %s: resized %v, want %v: %v", flags, got, resized, *ran)
		}
		if it := find(s.Inspect(context.Background(), h), "nic", "eth0 rings"); !resized && (it == nil || it.State != Advice || !strings.Contains(it.Have, "ethtool -G eth0 rx 4096 tx 4096")) {
			t.Errorf("an up link's ring: %+v", it)
		}
	}
	s, _ := fakeHost(t, "1500")
	if p, _ := s.Plan(host(4096, 2)); strings.Contains(string(p.Files[2].Content), `DEVPATH!="/devices/virtual/*", ATTR{rps_flow_cnt}`) {
		t.Error("the default profile steers NICs")
	}
}

func TestANetworkHostIsRevertedBeforeItTakesTheDefault(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Profile = Network
	h, _ := s.Host()
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(context.Background(), p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	s.Profile = Default
	h, _ = s.Host()
	if _, err := s.Plan(h); err == nil || !strings.Contains(err.Error(), "tune --revert` first") {
		t.Errorf("a default plan over a network apply: %v", err)
	}
	if err := s.CheckProfile(h); err == nil {
		t.Error("a default report over a network apply")
	}
	s.Profile = Network
	if h, _ := s.Host(); s.CheckProfile(h) != nil {
		t.Error("the network report over a network apply refused")
	}
}

// The network profile spreads a NIC's interrupts that all land on one CPU, and its packets over
// every CPU when it has fewer queues than CPUs; never where irqbalance runs.
func TestTheNetworkProfileSpreadsTheNICsWork(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	s.Profile = Network
	for _, irq := range []string{"24", "25", "26"} {
		write(t, s.Root, "sys/class/net/eth0/device/msi_irqs/"+irq, "msix\n")
		write(t, s.Root, "proc/irq/"+irq+"/smp_affinity_list", "0-1\n")
		write(t, s.Root, "proc/irq/"+irq+"/effective_affinity_list", "0\n")
	}
	h, _ := s.Host()
	items := s.Inspect(ctx, h)
	if it := find(items, "nic", "eth0 interrupts"); it == nil || it.State != Advice {
		t.Errorf("interrupts all on CPU 0 (advice: the kernel may manage them): %+v", it)
	}
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if rules := string(p.Files[2].Content); !strings.Contains(rules, `ACTION=="add", SUBSYSTEM=="queues", KERNEL=="rx-*", DEVPATH=="*/net/eth0/queues/rx-*", ATTR{rps_cpus}="00000003"`+"\n") {
		t.Errorf("no RPS rule for eth0's single queue:\n%s", rules)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	for irq, cpu := range map[string]string{"24": "0\n", "25": "1\n", "26": "0\n"} {
		if got := read(t, s.Root, "proc/irq/"+irq+"/smp_affinity_list"); got != cpu {
			t.Errorf("IRQ %s on %q, want %q", irq, got, cpu)
		}
		write(t, s.Root, "proc/irq/"+irq+"/effective_affinity_list", cpu)
	}
	if got := read(t, s.Root, "sys/class/net/eth0/queues/rx-0/rps_cpus"); got != "00000003\n" {
		t.Errorf("eth0 rx-0 rps_cpus = %q", got)
	}
	items = s.Inspect(ctx, h)
	for _, n := range []string{"eth0 interrupts", "eth0 rx-0 rps_cpus"} {
		if it := find(items, "nic", n); it == nil || it.State != OK {
			t.Errorf("%s after the apply: %+v", n, it)
		}
	}
	// irqbalance moves them: left to it.
	for _, irq := range []string{"24", "25", "26"} {
		write(t, s.Root, "proc/irq/"+irq+"/smp_affinity_list", "0-1\n")
		write(t, s.Root, "proc/irq/"+irq+"/effective_affinity_list", "0\n")
	}
	write(t, s.Root, "proc/610/comm", "irqbalance\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != NA {
		t.Errorf("with irqbalance: %+v", it)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, "proc/irq/25/smp_affinity_list"); got != "0-1\n" {
		t.Errorf("an IRQ moved under irqbalance: %q", got)
	}
	// A NIC with a queue per CPU is not steered; the default profile steers none.
	write(t, s.Root, "sys/class/net/eth0/queues/rx-1/rps_cpus", "00000000\n")
	if p, _ := s.Plan(h); strings.Contains(string(p.Files[2].Content), "*/net/eth0/") {
		t.Error("a NIC with a queue per CPU steered")
	}
	if host(4096, 2).steers(nic{physical: true, queues: 1}) {
		t.Error("the default profile steers")
	}
}

// With a service's cores (irq off), every NIC interrupt goes off them, on any profile, though the
// kernel spread them already: one landing on an isolated core is drift until --apply moves it.
func TestTheNICsInterruptsLeaveTheServicesCores(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, "sys/devices/system/cpu/online", "0-3\n")
	for cpu := range 4 {
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/core_id", strconv.Itoa(cpu)+"\n")
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/physical_package_id", "0\n")
	}
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 2}}}
	for irq, eff := range map[string]string{"24": "2", "25": "3"} {
		write(t, s.Root, "sys/class/net/eth0/device/msi_irqs/"+irq, "msix\n")
		write(t, s.Root, "proc/irq/"+irq+"/smp_affinity_list", "0-3\n")
		write(t, s.Root, "proc/irq/"+irq+"/effective_affinity_list", eff+"\n")
	}
	h, _ := s.Host()
	if !slices.Equal(h.Isolated, []int{2, 3}) {
		t.Fatalf("isolated %v", h.Isolated)
	}
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Differs || it.Have != "2 of 2 on the services' cores (IRQ 24-25)" || it.Want != "off CPUs 2-3, the services' cores" {
		t.Errorf("spread onto the services' cores: %+v", it)
	}
	// One the last apply found the kernel manages (its write's EIO) is advice: no apply moves it.
	write(t, s.Root, ManagedIRQFile, "25\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Differs || !strings.HasPrefix(it.Have, "1 of 2 on the services' cores (IRQ 24), and 1 the kernel manages (IRQ 25: isolcpus=managed_irq,2-3 ") {
		t.Errorf("one the kernel manages: %+v", it)
	}
	write(t, s.Root, ManagedIRQFile, "24 25\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Advice || it.Have != "2 of 2 on the services' cores (IRQ 24-25), which the kernel manages:" || !strings.HasPrefix(it.Want, "isolcpus=managed_irq,2-3") {
		t.Errorf("all the kernel manages: %+v", it)
	}
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	// The apply moved both: its record of the ones the kernel manages is new, and empty.
	if got := read(t, s.Root, ManagedIRQFile); got != "\n" {
		t.Errorf("managed record %q", got)
	}
	for irq, cpu := range map[string]string{"24": "0\n", "25": "1\n"} {
		if got := read(t, s.Root, "proc/irq/"+irq+"/smp_affinity_list"); got != cpu {
			t.Errorf("IRQ %s on %q, want %q", irq, got, cpu)
		}
		write(t, s.Root, "proc/irq/"+irq+"/effective_affinity_list", cpu)
	}
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != OK || it.Have != "2, off the services' cores" {
		t.Errorf("after the apply: %+v", it)
	}
	// The asked affinity is read where the effective one is not.
	write(t, s.Root, "proc/irq/25/effective_affinity_list", "")
	write(t, s.Root, "proc/irq/25/smp_affinity_list", "1-2\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Differs || it.Have != "1 of 2 on the services' cores (IRQ 25)" {
		t.Errorf("an asked affinity reaching CPU 2: %+v", it)
	}
	// One whose CPUs do not read is not known to be off them.
	write(t, s.Root, "proc/irq/25/smp_affinity_list", "\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Advice || !strings.HasPrefix(it.Have, "1 of 2 whose CPUs do not read (IRQ 25)") {
		t.Errorf("an affinity that does not read: %+v", it)
	}
	// The kernel moves an MSI interrupt when it next fires: one that never fired (a virtio NIC's
	// config interrupt), its effective CPUs outside the ones asked, even in part, is judged by the
	// ones asked; one that fired, by its effective CPUs, outside the asked ones or not.
	write(t, s.Root, "proc/irq/25/smp_affinity_list", "1\n")
	for eff, want := range map[string]bool{"3\n": true, "1-3\n": true} {
		write(t, s.Root, "proc/irq/25/effective_affinity_list", eff)
		for count, ok := range map[string]bool{"0,0,0,0\n": want, "0,0,0,7\n": false, "": false} {
			if count == "" {
				_ = os.Remove(filepath.Join(s.Root, "sys/kernel/irq/25/per_cpu_count"))
			} else {
				write(t, s.Root, "sys/kernel/irq/25/per_cpu_count", count)
			}
			it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts")
			switch {
			case ok && (it == nil || it.State != OK || it.Have != "2, off the services' cores"):
				t.Errorf("effective %q, counts %q, judged by the asked CPU: %+v", eff, count, it)
			case !ok && (it == nil || it.State != Differs || it.Have != "1 of 2 on the services' cores (IRQ 25)"):
				t.Errorf("effective %q, counts %q, judged by the effective CPUs: %+v", eff, count, it)
			}
		}
	}
	// An asked affinity that does not read leaves the effective one to judge.
	write(t, s.Root, "sys/kernel/irq/25/per_cpu_count", "0,0,0,0\n")
	write(t, s.Root, "proc/irq/25/effective_affinity_list", "3\n")
	write(t, s.Root, "proc/irq/25/smp_affinity_list", "\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Differs || it.Have != "1 of 2 on the services' cores (IRQ 25)" {
		t.Errorf("an asked affinity that does not read: %+v", it)
	}
	_ = os.Remove(filepath.Join(s.Root, "sys/kernel/irq/25/per_cpu_count"))
	// A NIC of one interrupt is judged against the services' cores too: one that never fired, by
	// an effective affinity within the one asked.
	_ = os.Remove(filepath.Join(s.Root, "sys/class/net/eth0/device/msi_irqs/25"))
	write(t, s.Root, "sys/kernel/irq/24/per_cpu_count", "0,0,0,0\n")
	write(t, s.Root, "proc/irq/24/smp_affinity_list", "0-3\n")
	write(t, s.Root, "proc/irq/24/effective_affinity_list", "3\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Differs || it.Have != "1 of 1 on the services' cores (IRQ 24)" {
		t.Errorf("one interrupt on a service's core: %+v", it)
	}
	// Off them, it is ok on any profile.
	write(t, s.Root, "proc/irq/24/effective_affinity_list", "0\n")
	for _, p := range []Profile{Default, Network} {
		s.Profile = p
		if h, _ := s.Host(); find(s.Inspect(ctx, h), "nic", "eth0 interrupts") == nil || find(s.Inspect(ctx, h), "nic", "eth0 interrupts").State != OK {
			t.Errorf("%s: one interrupt off the services' cores: %+v", p, find(s.Inspect(ctx, h), "nic", "eth0 interrupts"))
		}
	}
	s.Profile = Default
	// No service's cores: the default profile leaves the interrupts where they are, and a NIC of
	// one interrupt is not judged, irqbalance or not.
	write(t, s.Root, "proc/610/comm", "irqbalance\n")
	s.Profile, s.ServiceCores = Network, nil
	if h, _ := s.Host(); find(s.Inspect(ctx, h), "nic", "eth0 interrupts") != nil {
		t.Errorf("one interrupt under irqbalance, no isolated core: %+v", find(s.Inspect(ctx, h), "nic", "eth0 interrupts"))
	}
	s.Profile = Default
	_ = os.Remove(filepath.Join(s.Root, "proc/610/comm"))
	write(t, s.Root, "sys/class/net/eth0/device/msi_irqs/25", "msix\n")
	write(t, s.Root, "proc/irq/25/smp_affinity_list", "1-2\n")
	s.ServiceCores = nil
	h, _ = s.Host()
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it != nil {
		t.Errorf("the default profile judges the interrupts: %+v", it)
	}
	p, _ = s.Plan(h)
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, "proc/irq/25/smp_affinity_list"); got != "1-2\n" {
		t.Errorf("the default profile moved an interrupt: %q", got)
	}
}

// An interrupt that fired before the apply moved it (a virtio NIC's config interrupt, at probe)
// keeps its old effective CPU until it next fires: the apply records its counts, and the report
// judges it by the CPU asked while they have not grown, by its effective CPU once they have.
func TestAnInterruptQuietSinceItsMoveIsJudgedByTheCPUAsked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, "sys/devices/system/cpu/online", "0-3\n")
	for cpu := range 4 {
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/core_id", strconv.Itoa(cpu)+"\n")
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/physical_package_id", "0\n")
	}
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 2}}}
	for irq, eff := range map[string]string{"24": "2", "25": "3"} {
		write(t, s.Root, "sys/class/net/eth0/device/msi_irqs/"+irq, "msix\n")
		write(t, s.Root, "proc/irq/"+irq+"/smp_affinity_list", "0-3\n")
		write(t, s.Root, "proc/irq/"+irq+"/effective_affinity_list", eff+"\n")
	}
	write(t, s.Root, "sys/kernel/irq/24/per_cpu_count", "0,0,9,0\n")
	write(t, s.Root, "sys/kernel/irq/25/per_cpu_count", "0,0,0,1\n")
	h, _ := s.Host()
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, IRQCountFile); got != "24 0,0,9,0\n25 0,0,0,1\n" {
		t.Errorf("recorded counts %q", got)
	}
	// 24 fired since and moved; 25 did not fire since, and keeps CPU 3.
	write(t, s.Root, "proc/irq/24/effective_affinity_list", "0\n")
	write(t, s.Root, "sys/kernel/irq/24/per_cpu_count", "1,0,9,0\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != OK || it.Have != "2, off the services' cores" {
		t.Errorf("one quiet since its move: %+v", it)
	}
	write(t, s.Root, "sys/kernel/irq/25/per_cpu_count", "0,0,0,2\n")
	if it := find(s.Inspect(ctx, h), "nic", "eth0 interrupts"); it == nil || it.State != Differs || it.Have != "1 of 2 on the services' cores (IRQ 25)" {
		t.Errorf("one that fired since on its old CPU: %+v", it)
	}
}

// The apply records an interrupt's counts after it writes its affinity: a firing before the write
// keeps the old CPU, one between the write and the read moved it. Here the affinity file is the
// count's, so the record shows which came first.
func TestTheCountsAreReadAfterTheAffinityIsWritten(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, "sys/devices/system/cpu/online", "0-3\n")
	for cpu := range 4 {
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/core_id", strconv.Itoa(cpu)+"\n")
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/physical_package_id", "0\n")
	}
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 2}}}
	write(t, s.Root, "sys/class/net/eth0/device/msi_irqs/24", "msix\n")
	write(t, s.Root, "proc/irq/24/effective_affinity_list", "2\n")
	write(t, s.Root, "sys/kernel/irq/24/per_cpu_count", "before\n")
	if err := os.Symlink(filepath.Join(s.Root, "sys/kernel/irq/24/per_cpu_count"), filepath.Join(s.Root, "proc/irq/24/smp_affinity_list")); err != nil {
		t.Fatal(err)
	}
	h, _ := s.Host()
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply(context.Background(), p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, IRQCountFile); got != "24 0\n" {
		t.Errorf("recorded %q, want the counts after the write", got)
	}
}

// A user under /proc's hidepid sees no dockerd: the report says so rather than judge
// /etc/docker/daemon.json where the engine may read another file. Root, or a visible dockerd, is
// judged.
func TestTuneAsAUserWhoSeesNoDockerd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	s.Docker, s.Profile = &Docker{}, Network
	h, _ := s.Host()
	hidden := func() *Item { return find(s.Inspect(ctx, h), "docker", "daemon.json") }
	s.Euid = func() int { return 1000 }
	if it := hidden(); it != nil {
		t.Errorf("a visible dockerd: %+v", it)
	}
	if err := os.Remove(filepath.Join(s.Root, "proc/9000/comm")); err != nil {
		t.Fatal(err)
	}
	if it := hidden(); it == nil || it.State != NA || it.Have != "dockerd is not visible to this user (/proc hidepid)" || it.Want != "run tune as root to judge its file" {
		t.Errorf("hidden: %+v", it)
	}
	s.Euid = func() int { return 0 }
	if it := hidden(); it != nil {
		t.Errorf("root: %+v", it)
	}
}

// host.power performance runs every CPU at its full speed on any profile: the performance governor
// where offered, the preference where exposed (one already performance kept), intel_pstate's floor
// at 100; a daemon that re-asserts its own profile is advice and a note, left running. Platform
// judges and sets none of it.
func TestPowerPerformanceRunsTheCPUsAtFullSpeed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	s.Power = Performance
	cpu := "sys/devices/system/cpu/"
	for f, v := range map[string]string{
		"cpu0/cpufreq/scaling_governor": "powersave", "cpu0/cpufreq/scaling_available_governors": "performance powersave",
		"cpu0/cpufreq/energy_performance_preference": "balance_power", "cpu0/cpufreq/energy_performance_available_preferences": "default performance balance_power",
		"cpu1/cpufreq/scaling_governor": "schedutil", "cpu1/cpufreq/scaling_available_governors": "schedutil",
		"intel_pstate/min_perf_pct": "20",
	} {
		write(t, s.Root, cpu+f, v+"\n")
	}
	write(t, s.Root, "proc/77/comm", "tuned\n")
	h, _ := s.Host()
	items := s.Inspect(ctx, h)
	for name, want := range map[string]string{"governor": "powersave,schedutil", "energy_performance_preference": "balance_power", "intel_pstate min_perf_pct": "20"} {
		if it := find(items, "cpu", name); it == nil || it.State != Differs || it.Have != want {
			t.Errorf("%s before: %+v", name, it)
		}
	}
	if it := find(items, "cpu", "tuned"); it == nil || it.State != Advice || it.Want != "systemctl disable --now tuned" {
		t.Errorf("tuned: %+v", it)
	}
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	notes, err := s.Apply(ctx, p, ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "tuned runs and re-asserts its own power profile") }) {
		t.Errorf("notes: %v", notes)
	}
	for f, want := range map[string]string{"cpu0/cpufreq/scaling_governor": "performance", "cpu1/cpufreq/scaling_governor": "schedutil", "cpu0/cpufreq/energy_performance_preference": "performance", "intel_pstate/min_perf_pct": "100"} {
		if got := read(t, s.Root, cpu+f); got != want+"\n" {
			t.Errorf("%s after the apply: %q", f, got)
		}
	}
	for _, name := range []string{"governor", "energy_performance_preference", "intel_pstate min_perf_pct"} {
		if it := find(s.Inspect(ctx, h), "cpu", name); it == nil || it.State != OK {
			t.Errorf("%s after: %+v", name, it)
		}
	}
	s.Power = Platform
	write(t, s.Root, cpu+"cpu0/cpufreq/scaling_governor", "powersave\n")
	if find(s.Inspect(ctx, h), "cpu", "governor") != nil {
		t.Error("platform judges the governor")
	}
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil || read(t, s.Root, cpu+"cpu0/cpufreq/scaling_governor") != "powersave\n" {
		t.Errorf("platform sets the governor: %v", err)
	}
}

// A boot of the default profile tunes Docker's path alone.
func TestABootOfTheDefaultProfile(t *testing.T) {
	t.Parallel()
	s, ran := fakeHost(t, "1500")
	s.Profile = Default
	h, _ := s.Host()
	if _, err := s.Boot(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, Sysctl{Key: "net.netfilter.nf_conntrack_max"}.Path()); got != "268435\n" {
		t.Errorf("nf_conntrack_max = %q", got)
	}
	if got := read(t, s.Root, Sysctl{Key: "net.ipv4.tcp_congestion_control"}.Path()); got != "1\n" {
		t.Errorf("the default profile set the congestion control: %q", got)
	}
	if slices.Contains(*ran, "modprobe tcp_bbr") || !slices.Contains(*ran, "modprobe nf_conntrack") {
		t.Errorf("modules: %v", *ran)
	}
	if rules := read(t, s.Root, BootUdevFile); strings.Contains(rules, "tun_flags") || !strings.Contains(rules, "rx-udp-gro-forwarding on") {
		t.Errorf("the default profile's udev rule:\n%s", rules)
	}
	if _, err := os.Stat(filepath.Join(s.Root, DaemonFile)); err == nil {
		t.Error("the default profile wrote Docker's file")
	}
	if p, ports, ok := s.Booted(); !ok || p != Default || ports != nil || read(t, s.Root, BootProfileFile) != "default\n" {
		t.Errorf("the boot's profile record: %q %v %v", p, ports, ok)
	}
	write(t, s.Root, BootProfileFile, "shared\n")
	if _, _, ok := s.Booted(); ok {
		t.Error("a record that names no profile read")
	}
	// Stowage's own VM rotates the containers' logs on the default profile too.
	s.Owned = true
	if _, err := s.Boot(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if d := read(t, s.Root, DaemonFile); !strings.Contains(d, `"max-size": "20m"`) {
		t.Errorf("the VM's daemon file on the default profile:\n%s", d)
	}
	h.Reserved = []int{15432, 443}
	if _, err := s.Boot(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if p, ports, ok := s.Booted(); !ok || p != Default || !slices.Equal(ports, []int{15432, 443}) {
		t.Errorf("the record of the ports: %q %v %v", p, ports, ok)
	}
}

// A record of a Stowage before profiles names "shared": the default profile now.
func TestASharedRecordIsTheDefault(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, StateFile, `{"sysctls": {"net.core.somaxconn": "4096"}, "wrote": {"net.core.somaxconn": "8192"}, "daemon": [], "profile": "shared"}`)
	h, err := s.Host()
	if err != nil || h.Profile != Default || s.CheckProfile(h) != nil {
		t.Errorf("a shared record: %q %v", h.Profile, err)
	}
	if _, err := s.Revert(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, Sysctl{Key: "net.core.somaxconn"}.Path()); got != "4096\n" {
		t.Errorf("the revert of a shared record: somaxconn %q", got)
	}
}

// The services' whole cores: from the last core down, a core's threads together, never CPU 0's
// core, the services in their names' order; more than the host has is refused, naming them.
func TestAllocateGivesWholeCoresFromTheTop(t *testing.T) {
	t.Parallel()
	cores := [][]int{{0, 4}, {1, 5}, {2, 6}, {3, 7}}
	got, err := Allocate([]CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 2}}, {Service: "dns", Cores: spec.Cores{Count: 1}, IRQ: true}}, cores)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got["dns"], []int{3, 7}) || !slices.Equal(got["proxy"], []int{1, 2, 5, 6}) {
		t.Errorf("sets %v", got)
	}
	if _, err := Allocate([]CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 3}}}, cores); err != nil {
		t.Errorf("three cores of four, CPU 0's aside: %v", err)
	}
	if _, err := Allocate([]CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 3}}, {Service: "dns", Cores: spec.Cores{Count: 1}}}, cores); err == nil || !strings.Contains(err.Error(), "dns, proxy ask 4 whole cores, and this host has 3 beside the one of CPU 0") {
		t.Errorf("four of four: %v", err)
	}
	if got, err := Allocate(nil, cores); got != nil || err != nil {
		t.Errorf("none: %v %v", got, err)
	}
}

// A share of the host's cores resolves on the cores beside CPU 0's at each allocation: a host given
// more cores gives its service more, beside a fixed count; a share's floor that does not fit fails,
// the message saying what the share resolved to.
func TestAllocateResolvesAShareOnTheHost(t *testing.T) {
	t.Parallel()
	share := CoreRequest{Service: "api", Cores: spec.Cores{Percent: 50, Min: 1, Max: 8}}
	fixed := CoreRequest{Service: "echo", Cores: spec.Cores{Count: 1}}
	host := func(n int) [][]int {
		var out [][]int
		for i := range n {
			out = append(out, []int{i})
		}
		return out
	}
	for _, c := range []struct {
		cpus      int
		api, echo []int
	}{
		{3, []int{2}, []int{1}},
		{5, []int{3, 4}, []int{2}},
		{40, []int{32, 33, 34, 35, 36, 37, 38, 39}, []int{31}},
	} {
		got, err := Allocate([]CoreRequest{share, fixed}, host(c.cpus))
		if err != nil || !slices.Equal(got["api"], c.api) || !slices.Equal(got["echo"], c.echo) {
			t.Errorf("%d CPUs: %v %v", c.cpus, got, err)
		}
	}
	// A count under 1 (a payload lint did not judge) is refused, never sliced.
	if _, err := Allocate([]CoreRequest{{Service: "echo", Cores: spec.Cores{Count: -1}}}, host(4)); err == nil || !strings.Contains(err.Error(), "services.echo.cpus: -1: whole cores, 1 to 64") {
		t.Errorf("a negative count: %v", err)
	}
	if _, err := Allocate([]CoreRequest{{Service: "echo", Cores: spec.Cores{Count: 65}}}, host(80)); !errors.Is(err, ErrCoresSpec) || !strings.Contains(err.Error(), "services.echo.cpus: 65: whole cores, 1 to 64") {
		t.Errorf("a count over 64: %v", err)
	}
	if _, err := Allocate([]CoreRequest{{Service: "echo", Cores: spec.Cores{Count: 64}}}, host(80)); err != nil {
		t.Errorf("64 cores: %v", err)
	}
	// A share has no cap but its max: 100 % of the 79 beside CPU 0's.
	if got, err := Allocate([]CoreRequest{{Service: "api", Cores: spec.Cores{Percent: 100}}}, host(80)); err != nil || len(got["api"]) != 79 {
		t.Errorf("an uncapped share: %d cores, %v", len(got["api"]), err)
	}
	if _, err := Allocate([]CoreRequest{share, fixed}, host(2)); err == nil || !strings.Contains(err.Error(), "api (1 of cpus: { percent: 50, min: 1, max: 8 }), echo ask 2 whole cores, and this host has 1 beside the one of CPU 0") {
		t.Errorf("two CPUs: %v", err)
	}
}

// Cores read sysfs's topology: SMT siblings together; a CPU whose topology does not read is a
// core of its own. The NICs' steering stays off the isolated cores (IRQ off), every CPU else.
func TestCoresAndTheSteeringOffTheServicesCores(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	for cpu, core := range map[int]string{0: "0", 1: "1", 2: "0", 3: "1"} {
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/core_id", core+"\n")
		write(t, s.Root, "sys/devices/system/cpu/cpu"+strconv.Itoa(cpu)+"/topology/physical_package_id", "0\n")
	}
	h := Host{CPUs: 5, Online: []int{0, 1, 2, 3, 4}}
	if got := s.Cores(h); len(got) != 3 || !slices.Equal(got[0], []int{0, 2}) || !slices.Equal(got[1], []int{1, 3}) || !slices.Equal(got[2], []int{4}) {
		t.Errorf("cores %v", got)
	}
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 1}}}
	h.Isolated = s.isolated(h)
	if !slices.Equal(h.Isolated, []int{4}) || h.RPSMask() != "0000000f" || !slices.Equal(h.steerCPUs(), []int{0, 1, 2, 3}) {
		t.Errorf("isolated %v, mask %s", h.Isolated, h.RPSMask())
	}
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 1}, IRQ: true}}
	if got := s.isolated(h); len(got) != 0 {
		t.Errorf("irq on: isolated %v", got)
	}
	if got := (Host{CPUs: 2, Isolated: []int{0, 1}}).steerCPUs(); !slices.Equal(got, []int{0, 1}) {
		t.Errorf("all isolated: %v", got)
	}
	if got := cpuRanges([]int{0, 1, 2, 5, 7, 8}); got != "0-2,5,7-8" {
		t.Errorf("ranges %s", got)
	}
	// The report gives each service's set as a start gives it, a share resolved on the 2 cores
	// beside CPU 0's; services asking more than this host has, the start's refusal as advice; a
	// spec lint refuses, the release's to fix, as n/a.
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 1}}, {Service: "api", Cores: spec.Cores{Percent: 50}}}
	items := s.inspectCores(h)
	if it := find(items, "cpu", "service api cores"); it == nil || it.State != OK || it.Have != "CPUs 4" || it.Want != "1 whole core of the 2 beside CPU 0's (cpus: { percent: 50 }), given by each start" {
		t.Errorf("api: %+v", it)
	}
	if it := find(items, "cpu", "service proxy cores"); it == nil || it.Have != "CPUs 1,3" || it.Want != "1 whole core (cpus: 1), given by each start" {
		t.Errorf("proxy: %+v", it)
	}
	// A count lint refuses (a payload it did not judge) is the release's to fix: n/a, never advice.
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: -1}}}
	if it := find(s.inspectCores(h), "cpu", "services' cores"); it == nil || it.State != NA || !strings.Contains(it.Want, "a release whose spec lint accepts") {
		t.Errorf("a refused count: %+v", it)
	}
	// So are shares lint refuses together: at 100 % uncapped beside a count, and over 100 %.
	for _, api := range []spec.Cores{{Percent: 100}, {Percent: 60}} {
		s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 1}}, {Service: "api", Cores: api}}
		if api.Percent == 60 {
			s.ServiceCores[0].Cores = spec.Cores{Percent: 41}
		}
		if it := find(s.inspectCores(h), "cpu", "services' cores"); it == nil || it.State != NA {
			t.Errorf("refused shares %+v: %+v", api, it)
		}
	}
	// A share's percent over 100, a payload's: refused, never multiplied.
	if _, err := Allocate([]CoreRequest{{Service: "api", Cores: spec.Cores{Percent: 1 << 62}}}, [][]int{{0}, {1}}); !errors.Is(err, ErrCoresSpec) || !strings.Contains(err.Error(), "services.api.cpus.percent: ") {
		t.Errorf("a huge percent: %v", err)
	}
	s.ServiceCores = []CoreRequest{{Service: "proxy", Cores: spec.Cores{Count: 1}}, {Service: "api", Cores: spec.Cores{Percent: 100, Max: 2}}}
	// Advice, never drift: no apply gives the host cores.
	if it := find(s.inspectCores(h), "cpu", "services' cores"); it == nil || it.State != Advice || !strings.Contains(it.Have, "api (2 of cpus: { percent: 100, max: 2 }), proxy ask 3 whole cores, and this host has 2") || Drift([]Item{*it}) != 0 {
		t.Errorf("over: %+v", it)
	}
}

// The project's interfaces: on the VM, each NIC by its role's name, its MTU (drift when another),
// a tun device n/a until its service opens it, and each ethtool setting it asks; elsewhere advice
// with networkd's settings and the ethtool commands.
func TestInspectJudgesTheProjectsInterfaces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := fakeHost(t, "1500")
	write(t, s.Root, "sys/class/net/edge/mtu", "9000\n")
	write(t, s.Root, "sys/class/net/uplink/mtu", "1500\n")
	s.Interfaces = []Interface{
		{Role: "uplink", Kind: "nic", Reason: "the default route"},
		{Role: "edge", Kind: "nic", MTU: 1500, RoutingPolicyRules: []map[string]string{{"FirewallMark": "0x1", "Table": "100"}}, Reason: "the probes",
			NIC: &NICSettings{Combined: "max", RX: "max", Features: map[string]string{"rx-gro-list": "on", "rx-udp-gro-forwarding": "off"}}},
		{Role: "vpn0", Kind: "tun", Reason: "the peers"},
		{Role: "lost", Kind: "nic", Reason: "r"},
		{Role: "spare", Kind: "nic", Optional: true, Reason: "r"},
		{Role: "air", Kind: "wifi", Reason: "r"},
		{Role: "home", Kind: "bridge", Reason: "r"},
		{Role: "cell", Kind: "wwan", Reason: "r"},
	}
	write(t, s.Root, "sys/class/net/cell/mtu", "1430\n")
	s.Owned = true
	items := s.Inspect(ctx, host(4096, 2))
	for name, st := range map[string]State{"spare": NA, "uplink": OK, "edge": Differs, "vpn0": NA, "lost": Differs, "home": Differs, "air": NA, "cell": OK, "edge rx-gro-list": Differs, "edge rx-udp-gro-forwarding": OK, "edge rings": Differs} {
		if it := find(items, "interface", name); it == nil || it.State != st {
			t.Errorf("owned, %s: %+v, want %s", name, it, st)
		}
	}
	if it := find(items, "interface", "edge rings"); it.Want != "rx 4096 tx 256" {
		t.Errorf("rings want %q", it.Want)
	}
	s.Owned = false
	it := find(s.Inspect(ctx, host(4096, 2)), "interface", "edge")
	if it == nil || it.State != Advice || !strings.Contains(it.Want, "[RoutingPolicyRule] FirewallMark=0x1 Table=100") || !strings.Contains(it.Want, "ethtool -L <its NIC> combined max") || !strings.Contains(it.Want, "ethtool -K <its NIC> rx-gro-list on") {
		t.Errorf("not owned: %+v", it)
	}
	for name, want := range map[string]string{"air": "a Wi-Fi client plays it, which this host's own", "cell": "a cellular modem plays it, which this host's own", "home": "a bridge over its ports plays it, which this host's own"} {
		if it := find(s.Inspect(ctx, host(4096, 2)), "interface", name); it == nil || it.State != Advice || !strings.HasPrefix(it.Want, want) {
			t.Errorf("not owned, %s: %+v", name, it)
		}
	}
	// A role the host forwards from, and one a service intercepts on: its firewall's rules, in
	// DOCKER-USER for IPv4 and IPv6, as advice beside the interface's own. Neither, none.
	s.Interfaces[2].Forward, s.Interfaces[2].Transparent = []string{"uplink"}, true
	var fw []Item
	for _, it := range s.Inspect(ctx, host(4096, 2)) {
		if it.Kind == "interface" && strings.Contains(it.Have, "forwards or intercepts") {
			fw = append(fw, it)
		}
	}
	if len(fw) != 1 || fw[0].Name != "vpn0" || fw[0].State != Advice || fw[0].Want != "iptables -I DOCKER-USER -i vpn0 -o uplink -j ACCEPT; "+
		"iptables -I DOCKER-USER -i uplink -o vpn0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT; "+
		"ip6tables -I DOCKER-USER -i vpn0 -o uplink -j ACCEPT; "+
		"ip6tables -I DOCKER-USER -i uplink -o vpn0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT; "+
		`nft: iifname "vpn0" meta l4proto { tcp, udp } socket transparent 1 accept, in an input chain that drops` {
		t.Errorf("firewall advice %+v", fw)
	}
}

// The project's NIC settings on the VM: each feature on its own where the driver lets it (a fixed
// one left, noted), the channels to their maximum, the rings on a link not up yet; an E810 whose
// RDMA holds the port is said so when it refuses its channels.
func TestTheProjectsNICSettingsApply(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, ran := fakeHost(t, "1500")
	run := s.Run
	s.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch {
		case args[0] == "-k":
			return []byte("Features for edge:\nrx-gro-list: off\ntx-checksumming: on [fixed]\n"), nil
		case args[0] == "-l":
			return []byte("Channel parameters for edge:\nPre-set maximums:\nRX:\t\tn/a\nTX:\t\tn/a\nOther:\t\t1\nCombined:\t16\nCurrent hardware settings:\nRX:\t\tn/a\nTX:\t\tn/a\nOther:\t\t1\nCombined:\t8\n"), nil
		case args[0] == "-L":
			*ran = append(*ran, strings.Join(append([]string{name}, args...), " "))
			return nil, errors.New("Device or resource busy")
		}
		return run(ctx, name, args...)
	}
	write(t, s.Root, "sys/class/net/edge/flags", "0x1002\n")
	write(t, s.Root, "sys/module/irdma/refcnt", "0\n")
	if err := os.MkdirAll(filepath.Join(s.Root, "sys/bus/pci/drivers/ice"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(s.Root, "sys/class/net/edge/device"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(s.Root, "sys/bus/pci/drivers/ice"), filepath.Join(s.Root, "sys/class/net/edge/device/driver")); err != nil {
		t.Fatal(err)
	}
	i := Interface{Role: "edge", NIC: &NICSettings{Combined: "max", RX: "max", Features: map[string]string{"rx-gro-list": "on", "tx-checksumming": "off"}}}
	notes := s.applyNIC(ctx, "/usr/sbin/ethtool", i)
	for _, want := range []string{"/usr/sbin/ethtool -K edge rx-gro-list on", "/usr/sbin/ethtool -L edge combined 16", "/usr/sbin/ethtool -G edge rx 4096"} {
		if !slices.Contains(*ran, want) {
			t.Errorf("did not run %q: %v", want, *ran)
		}
	}
	if slices.ContainsFunc(*ran, func(c string) bool { return strings.Contains(c, "tx-checksumming") }) {
		t.Errorf("set a fixed feature: %v", *ran)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "edge tx-checksumming: on [fixed], the driver's: left") || !strings.Contains(joined, "the E810's RDMA driver holds the port's queues (irdma); host.modules { irdma: { block: true } } frees them") {
		t.Errorf("notes:\n%s", joined)
	}
	if s.Interfaces = []Interface{i}; !s.declaresRings("edge") || s.declaresRings("uplink") {
		t.Error("declaresRings")
	}
}

// irqbalance's ban, as the report compares it with the services' cores: the running daemon's
// environment, else the file its family's unit reads (its last assignment), the mask before the
// list, and the CPUs the kernel isolates when neither is set.
func TestIrqbalanceBansTheServicesCores(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	if s.irqbalanceBans([]int{2, 3}) {
		t.Error("no file bans")
	}
	write(t, s.Root, "etc/sysconfig/irqbalance", "IRQBALANCE_BANNED_CPULIST=2-3\n")
	if !s.irqbalanceBans([]int{2, 3}) || s.irqbalanceFile() != "etc/sysconfig/irqbalance" {
		t.Error("the RHEL family's file")
	}
	for line, bans := range map[string]bool{
		"IRQBALANCE_BANNED_CPULIST=\"2\"":                                       false,
		"IRQBALANCE_BANNED_CPULIST=2-3\nIRQBALANCE_BANNED_CPULIST=0":            false,
		"# IRQBALANCE_BANNED_CPULIST=0\nexport IRQBALANCE_BANNED_CPULIST='1-3'": true,
		"IRQBALANCE_BANNED_CPULIST=2,3":                                         true,
		"IRQBALANCE_BANNED_CPUS=0000000c":                                       true,
		"IRQBALANCE_BANNED_CPUS=00000002\nIRQBALANCE_BANNED_CPULIST=2-3":        false,
	} {
		write(t, s.Root, "etc/default/irqbalance", line+"\n")
		if s.irqbalanceBans([]int{2, 3}) != bans || s.irqbalanceFile() != "etc/default/irqbalance" {
			t.Errorf("%q: bans %v", line, !bans)
		}
	}
	write(t, s.Root, "etc/default/irqbalance", "IRQBALANCE_BANNED_CPULIST=0\n")
	write(t, s.Root, "sys/devices/system/cpu/isolated", "2-3\n")
	if s.irqbalanceBans([]int{2, 3}) {
		t.Error("isolcpus counted beside a list")
	}
	write(t, s.Root, "etc/default/irqbalance", "\n")
	if !s.irqbalanceBans([]int{2, 3}) {
		t.Error("isolcpus without a ban")
	}
	// The running daemon's own environment wins over the file.
	write(t, s.Root, "proc/4242/comm", "irqbalance\n")
	write(t, s.Root, "proc/4242/environ", "PATH=/bin\x00IRQBALANCE_BANNED_CPULIST=0\x00")
	write(t, s.Root, "etc/default/irqbalance", "IRQBALANCE_BANNED_CPULIST=2-3\n")
	if s.irqbalanceBans([]int{2, 3}) {
		t.Error("the file over the daemon's environment")
	}
}

// Where roles are not their interfaces' names, a rule names the role's device, or a placeholder
// naming the NIC to put there.
func TestAFirewallRuleNamesARolesDevice(t *testing.T) {
	t.Parallel()
	i := Interface{Role: "vpn0", Forward: []string{"uplink", "lan"}, Transparent: true, Devices: map[string]string{"vpn0": "vpn0", "uplink": "enp1s0"}}
	got := strings.Join(i.Firewall("DOCKER-USER"), "\n")
	for _, want := range []string{
		"iptables -I DOCKER-USER -i vpn0 -o enp1s0 -j ACCEPT",
		"iptables -I DOCKER-USER -i enp1s0 -o vpn0 -m conntrack",
		"iptables -I DOCKER-USER -i vpn0 -o <the NIC playing lan> -j ACCEPT",
		`nft: iifname "vpn0"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "uplink") {
		t.Errorf("a role named:\n%s", got)
	}
	// A tun role naming its device: that device, on a host Stowage owns too, where it is read.
	i = Interface{Role: "vpn0", Kind: "tun", Device: "ovl-0-0", Forward: []string{"uplink"}, Transparent: true}
	if got := strings.Join(i.Firewall("FORWARD"), "\n"); !strings.Contains(got, "-i ovl-0-0 -o uplink") || strings.Contains(got, "vpn0") || i.AsDevice() != " as ovl-0-0" {
		t.Errorf("the device's rules:\n%s", got)
	}
	s, _ := fakeHost(t, "1500")
	s.Owned, s.Interfaces = true, []Interface{i}
	write(t, s.Root, "sys/class/net/ovl-0-0/mtu", "1400\n")
	if it := find(s.Inspect(context.Background(), host(4096, 2)), "interface", "vpn0"); it == nil || it.State != OK {
		t.Errorf("the device present: %+v", it)
	}
}

// Consented, the forwarding is the starts' to apply: reported so, never advised again; the
// transparent accept stays advice.
func TestAppliedForwardingIsNotAdvised(t *testing.T) {
	t.Parallel()
	s := System{Look: func(string) (string, error) { return "", errors.New("no") }, Interfaces: []Interface{{
		Role: "vpn0", Kind: "tun", Forward: []string{"uplink"}, Transparent: true, Applied: true, Devices: map[string]string{"vpn0": "vpn0", "uplink": "enp1s0"},
	}}}
	items := s.inspectInterfaces(context.Background())
	var advice, ok []string
	for _, it := range items {
		switch it.State {
		case Advice:
			advice = append(advice, it.Want)
		case OK:
			ok = append(ok, it.Have)
		}
	}
	if a := strings.Join(advice, "\n"); strings.Contains(a, "iptables") || !strings.Contains(a, "socket transparent") {
		t.Errorf("advice: %s", a)
	}
	if !slices.Contains(ok, "its forwarding out of uplink applied by each start (tune --apply)") {
		t.Errorf("ok: %v", ok)
	}
}

// Devices not known (the install's record does not read as this user): the forwarding is not
// judged, never advised with a placeholder for the NIC.
func TestUnjudgedForwardingIsNotAdvised(t *testing.T) {
	t.Parallel()
	s := System{Look: func(string) (string, error) { return "", errors.New("no") }, Interfaces: []Interface{{
		Role: "vpn0", Kind: "tun", Forward: []string{"uplink"}, Devices: map[string]string{"vpn0": "vpn0", "uplink": ""}, Unjudged: "the record does not read",
	}}}
	var got []Item
	for _, it := range s.inspectInterfaces(context.Background()) {
		if strings.Contains(it.Have, "forward") {
			got = append(got, it)
		}
	}
	if len(got) != 1 || got[0].State != NA || got[0].Have != "its forwarding or interception not judged: the record does not read" {
		t.Errorf("items %+v", got)
	}
}

// Whether a NIC's interrupts are stacked is where they run now: one that never fired, asked
// elsewhere, does not make the queues look spread.
func TestStackedInterruptsAreWhereTheyRunNow(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	for _, irq := range []string{"24", "25", "26"} {
		write(t, s.Root, "proc/irq/"+irq+"/effective_affinity_list", "0\n")
		write(t, s.Root, "proc/irq/"+irq+"/smp_affinity_list", "0-3\n")
	}
	write(t, s.Root, "proc/irq/26/smp_affinity_list", "2\n")
	write(t, s.Root, "sys/kernel/irq/26/per_cpu_count", "0,0,0,0\n")
	if !s.irqsStacked([]int{24, 25, 26}) {
		t.Error("the queues on CPU 0 are not stacked")
	}
	if cpus, _ := s.irqCPUs(26); cpus != "2" {
		t.Errorf("the never-fired interrupt judged on %q, want the asked 2", cpus)
	}
}

func TestDockersJournalLimitOnANetworkHost(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	systemd := func(s System) System {
		if err := os.MkdirAll(filepath.Join(s.Root, "run/systemd/system"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(t, s.Root, "usr/lib/systemd/system/docker.service", "[Service]\n")
		return s
	}
	has := func(p *Plan) bool {
		return slices.ContainsFunc(p.Files, func(f File) bool { return f.Path == JournalFile })
	}
	// Neither the default profile, Stowage's own VM (its image carries it), a host without
	// systemd, rootless Docker, nor an engine under another unit (a snap's) writes it.
	for name, mk := range map[string]func() System{
		"default profile": func() System { s, _ := fakeHost(t, "1500"); return systemd(s) },
		"owned":           func() System { s, _ := fakeHost(t, "1500"); s.Profile = Network; s.Owned = true; return systemd(s) },
		"no systemd":      func() System { s, _ := fakeHost(t, "1500"); s.Profile = Network; return s },
		"rootless": func() System {
			s, _ := fakeHost(t, "1500")
			s.Profile = Network
			s.Docker = &Docker{Rootless: true}
			return systemd(s)
		},
		"another unit": func() System {
			s, _ := fakeHost(t, "1500")
			s.Profile = Network
			s = systemd(s)
			if err := os.Remove(filepath.Join(s.Root, "usr/lib/systemd/system/docker.service")); err != nil {
				t.Fatal(err)
			}
			write(t, s.Root, "etc/systemd/system/snap.docker.dockerd.service", "[Service]\n")
			return s
		},
	} {
		s := mk()
		h, _ := s.Host()
		p, err := s.Plan(h)
		if err != nil {
			t.Fatal(err)
		}
		if has(p) || find(s.Inspect(ctx, h), "docker", "journal rate limit") != nil {
			t.Errorf("%s: the journal limit is planned or judged", name)
		}
	}
	s, ran := fakeHost(t, "1500")
	s.Profile = Network
	s = systemd(s)
	loadsDropIns(&s)
	h, _ := s.Host()
	if it := find(s.Inspect(ctx, h), "docker", "journal rate limit"); it == nil || it.State != Differs {
		t.Fatalf("before the apply: %+v", it)
	}
	p, err := s.Plan(h)
	if err != nil || !has(p) {
		t.Fatalf("the plan has no %s: %v", JournalFile, err)
	}
	notes, err := s.Apply(ctx, p, ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Root, JournalFile); !strings.HasSuffix(got, JournalLimit) || !strings.HasPrefix(got, "# Written by `acme-stow tune --apply`") {
		t.Errorf("%s: %q", JournalFile, got)
	}
	if !slices.Contains(*ran, "systemctl daemon-reload") || slices.Contains(*ran, "systemctl restart docker") ||
		!slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "its file and its journal limit when it restarts") }) {
		t.Errorf("apply ran %q, noted %q", *ran, notes)
	}
	if it := find(s.Inspect(ctx, h), "docker", "journal rate limit"); it == nil || it.State != OK {
		t.Errorf("after the apply: %+v", it)
	}
	// A second apply changes nothing: no reload, no restart.
	*ran = nil
	p, _ = s.Plan(h)
	if _, err := s.Apply(ctx, p, ApplyOptions{RestartDocker: true}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(*ran, "systemctl daemon-reload") || slices.Contains(*ran, "systemctl restart docker") {
		t.Errorf("an unchanged apply ran %q", *ran)
	}
	*ran = nil
	if _, err := s.Revert(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, JournalFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the revert left %s: %v", JournalFile, err)
	}
	if !slices.Contains(*ran, "systemctl daemon-reload") || !slices.Contains(*ran, "systemctl restart docker") {
		t.Errorf("revert ran %q", *ran)
	}
	// The limit alone changed: the restart is the unit's.
	s2, ran2 := fakeHost(t, "1500")
	s2.Profile = Network
	s2 = systemd(s2)
	loadsDropIns(&s2)
	write(t, s2.Root, DaemonFile, `{"log-opts": {"max-size": "20m", "max-file": "5"}}`)
	h2, _ := s2.Host()
	p2, _ := s2.Plan(h2)
	if p2.Daemon != nil {
		t.Fatalf("the daemon file is planned: %s", p2.Daemon.Content)
	}
	if _, err := s2.Apply(ctx, p2, ApplyOptions{RestartDocker: true}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(*ran2, "systemctl restart docker") {
		t.Errorf("a changed journal limit alone restarts nothing: %q", *ran2)
	}
}

func TestDockersJournalLimitIsReloadedByTheRunAfterOneCutOff(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, ran := fakeHost(t, "1500")
	s.Profile = Network
	if err := os.MkdirAll(filepath.Join(s.Root, "run/systemd/system"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, s.Root, "lib/systemd/system/docker.service", "[Service]\n")
	// systemd's view: the drop-in as the last reload found it; reloadFails makes a reload fail.
	loaded, reloadFails := false, false
	run := s.Run
	s.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && slices.Equal(args, []string{"show", "-p", "DropInPaths", "docker.service"}) {
			if loaded {
				return []byte("DropInPaths=/etc/systemd/system/docker.service.d/override.conf /" + JournalFile + "\n"), nil
			}
			return []byte("DropInPaths=/etc/systemd/system/docker.service.d/override.conf\n"), nil
		}
		if name == "systemctl" && slices.Equal(args, []string{"daemon-reload"}) {
			*ran = append(*ran, "systemctl daemon-reload")
			if reloadFails {
				return nil, errors.New("timed out")
			}
			_, err := os.Stat(filepath.Join(s.Root, JournalFile))
			loaded = err == nil
			return nil, nil
		}
		return run(ctx, name, args...)
	}
	h, _ := s.Host()
	// An earlier apply wrote the drop-in as planned, and stopped before its reload.
	p, err := s.Plan(h)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range p.Files {
		if f.Path == JournalFile {
			write(t, s.Root, JournalFile, string(f.Content))
			if strings.Contains(string(f.Content), "MiB") {
				t.Errorf("the drop-in names the host's size: a resize would rewrite it\n%s", f.Content)
			}
		}
	}
	p, _ = s.Plan(h)
	if _, err := s.Apply(ctx, p, ApplyOptions{RestartDocker: true}); err != nil {
		t.Fatal(err)
	}
	if !loaded || !slices.Contains(*ran, "systemctl daemon-reload") || !slices.Contains(*ran, "systemctl restart docker") {
		t.Errorf("the next apply ran %q", *ran)
	}
	// Loaded: a further apply leaves Docker alone.
	*ran = nil
	p, _ = s.Plan(h)
	if _, err := s.Apply(ctx, p, ApplyOptions{RestartDocker: true}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(*ran, "systemctl daemon-reload") || slices.Contains(*ran, "systemctl restart docker") {
		t.Errorf("a loaded drop-in reloaded or restarted: %q", *ran)
	}
	// A revert whose reload fails: systemd still holds the limit, and the next revert, with no
	// state left, reloads it away.
	reloadFails, *ran = true, nil
	notes, err := s.Revert(ctx, true)
	if err != nil || !slices.ContainsFunc(notes, func(n string) bool {
		return strings.Contains(n, "daemon-reload: timed out: Docker's journal limit is not taken; run this again")
	}) || !loaded {
		t.Fatalf("revert: %v, %q, ran %q", err, notes, *ran)
	}
	reloadFails, *ran = false, nil
	if _, err := s.Revert(ctx, true); err != nil {
		t.Fatal(err)
	}
	if loaded || !slices.Contains(*ran, "systemctl daemon-reload") || !slices.Contains(*ran, "systemctl restart docker") {
		t.Errorf("the next revert ran %q", *ran)
	}
	// Neither runs for another file of the unit that systemd has not loaded: its author's.
	*ran = nil
	if _, err := s.Revert(ctx, true); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(*ran, "systemctl daemon-reload") {
		t.Errorf("a revert with nothing of tune's reloaded: %q", *ran)
	}
}

// loadsDropIns makes s's systemd answer DropInPaths for docker.service with JournalFile once a
// daemon-reload found it on disk, as systemd does.
func loadsDropIns(s *System) {
	loaded := false
	run := s.Run
	root := s.Root
	s.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && slices.Equal(args, []string{"show", "-p", "DropInPaths", "docker.service"}) {
			if loaded {
				return []byte("DropInPaths=/" + JournalFile + "\n"), nil
			}
			return []byte("DropInPaths=\n"), nil
		}
		if name == "systemctl" && slices.Equal(args, []string{"daemon-reload"}) {
			_, err := os.Stat(filepath.Join(root, JournalFile))
			loaded = err == nil
		}
		return run(ctx, name, args...)
	}
}

// systemd's answer unread: a run whose file did not change reloads and restarts nothing.
func TestAnUnreadSystemdAnswerRestartsNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, ran := fakeHost(t, "1500")
	s.Profile = Network
	if err := os.MkdirAll(filepath.Join(s.Root, "run/systemd/system"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, s.Root, "lib/systemd/system/docker.service", "[Service]\n")
	h, _ := s.Host()
	p, _ := s.Plan(h)
	if _, err := s.Apply(ctx, p, ApplyOptions{}); err != nil { // fakeHost's systemd answers nothing
		t.Fatal(err)
	}
	*ran = nil
	p, _ = s.Plan(h)
	if _, err := s.Apply(ctx, p, ApplyOptions{RestartDocker: true}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(*ran, "systemctl daemon-reload") || slices.Contains(*ran, "systemctl restart docker") {
		t.Errorf("an unread answer reloaded or restarted: %q", *ran)
	}
}

// A host tuned with the network profile takes the default one only through --revert, which
// removes the journal limit: no apply leaves it behind.
func TestTheDefaultProfileAfterTheNetworkOneRevertsFirst(t *testing.T) {
	t.Parallel()
	s, _ := fakeHost(t, "1500")
	s.Profile = Network
	if err := os.MkdirAll(filepath.Join(s.Root, "run/systemd/system"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, s.Root, "lib/systemd/system/docker.service", "[Service]\n")
	h, _ := s.Host()
	p, _ := s.Plan(h)
	if _, err := s.Apply(context.Background(), p, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	s.Profile = Default
	h, _ = s.Host()
	if _, err := s.Plan(h); err == nil || !strings.Contains(err.Error(), "tune --revert` first") {
		t.Errorf("the default profile's plan on a network-tuned host: %v", err)
	}
}

// A reload that fails restarts nothing for the journal limit alone: Docker would take the unit
// systemd still holds.
func TestAFailedReloadRestartsNothingForTheLimitAlone(t *testing.T) {
	t.Parallel()
	s, ran := fakeHost(t, "1500")
	s.Profile = Network
	if err := os.MkdirAll(filepath.Join(s.Root, "run/systemd/system"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, s.Root, "lib/systemd/system/docker.service", "[Service]\n")
	write(t, s.Root, DaemonFile, `{"log-opts": {"max-size": "20m", "max-file": "5"}}`)
	run := s.Run
	s.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "systemctl" && slices.Equal(args, []string{"daemon-reload"}) {
			*ran = append(*ran, "systemctl daemon-reload")
			return nil, errors.New("timed out")
		}
		return run(ctx, name, args...)
	}
	h, _ := s.Host()
	p, _ := s.Plan(h)
	notes, err := s.Apply(context.Background(), p, ApplyOptions{RestartDocker: true})
	if err != nil || slices.Contains(*ran, "systemctl restart docker") || !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "run this again") }) {
		t.Errorf("%v: ran %q, noted %q", err, *ran, notes)
	}
}
