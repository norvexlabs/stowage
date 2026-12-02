#!/usr/bin/env bash
# The input table a consented Docker host loads for its L4 routes on the host's network, proven
# with the kernel: internal/install/testdata/input.nft (the generator's output, which a unit test
# keeps equal to it) is loaded with nft into a network namespace of this script's own, and probed
# from client namespaces over veth pairs. No root and no Docker: an unprivileged user namespace
# (unshare -rn) holds every namespace, so the host's own ruleset is never touched.
#
#   test/nft-input.sh
#
# The script's routes: tcp/5300 held to the uplink role's NIC (veth0) and to the sources
# 10.9.0.2, 10.9.1.2 and fd09::2; tcp/5301 with an empty list; udp/5302 held to the same sources;
# the stack's named bridge stack0 left alone, the host's own link br-lan judged. Probes: a listed
# IPv4 and IPv6 source is let through, an unlisted one of each family dropped (a timeout: a refused
# connection or any other error fails the probe); a listed source on another interface (veth2)
# dropped; an empty list drops a listed address; the loopback interface, a link named br-* (a
# bridge Docker names) and the stack's named bridge are let through; the host's own br-lan is
# judged; a UDP broadcast from an unlisted source dropped, from a listed one received; a datagram
# a raw table's notrack leaves untracked judged as any other; a reply to a connection the host
# opened from a route's port is let through; the script loaded twice holds once. Then sabotages,
# each of which a probe must catch: the replies' accept taken out, the rules matching `ct
# direction original` (untracked packets pass), the broadcast judged (fib daddr type local alone), the IPv4 source rule, the IPv6
# source rule, the interface rule, the bridges' exemption, the named bridge's exemption and the
# host link's rules, each taken out. Not probed: a packet a service's table steers to its own
# transparent socket (its destination no address of the host's), which needs a TPROXY rule.
set -euo pipefail
cd "$(dirname "$0")/.."

for tool in nft ip unshare nsenter python3; do
	command -v "$tool" >/dev/null || { echo "nft-input: $tool is missing" >&2; exit 1; }
done
script=$PWD/internal/install/testdata/input.nft
[[ -f $script ]] || { echo "nft-input: $script is missing" >&2; exit 1; }

if [[ ${NFT_INPUT_INNER:-} != 1 ]]; then
	exec env NFT_INPUT_INNER=1 unshare --user --map-root-user --net --mount -- "$0" "$@"
fi

work=$(mktemp -d)
pids=()
cleanup() {
	for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
	rm -rf "$work"
}
trap cleanup EXIT

cat >"$work/probe.py" <<'EOF'
import os, socket, sys, time
# probe.py connect <src> <dst> <port> [<sport>]: ok, blocked (no answer in 1 s), refused, or
#   error: <why>.
# probe.py udp <src> <dst> <port> <file>: sends a datagram (broadcast allowed) and answers
#   received when the listener wrote it to file within 1 s, else blocked.
# probe.py serve <addr> <port>: a TCP listener that accepts and closes, forever.
# probe.py udpserve <addr> <port> <file>: writes each datagram received to file, forever.
mode = sys.argv[1]
def family(a):
    return socket.AF_INET6 if ":" in a else socket.AF_INET
if mode == "serve":
    s = socket.socket(family(sys.argv[2]), socket.SOCK_STREAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    if family(sys.argv[2]) == socket.AF_INET6:
        s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 0)
    s.bind((sys.argv[2], int(sys.argv[3])))
    s.listen(16)
    print("listening", flush=True)
    while True:
        c, _ = s.accept()
        c.close()
if mode == "udpserve":
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind((sys.argv[2], int(sys.argv[3])))
    print("listening", flush=True)
    while True:
        data, _ = s.recvfrom(512)
        with open(sys.argv[4], "a") as f:
            f.write(data.decode() + "\n")
if mode == "udp":
    src, dst, port, out = sys.argv[2], sys.argv[3], int(sys.argv[4]), sys.argv[5]
    token = "%s-%d" % (src, time.monotonic_ns())
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
    s.bind((src, 0))
    s.sendto(token.encode(), (dst, port))
    for _ in range(20):
        time.sleep(0.05)
        if os.path.exists(out) and token in open(out).read():
            print("received")
            sys.exit(0)
    print("blocked")
    sys.exit(0)
src, dst, port = sys.argv[2], sys.argv[3], int(sys.argv[4])
sport = int(sys.argv[5]) if len(sys.argv) > 5 else 0
s = socket.socket(family(dst), socket.SOCK_STREAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
try:
    s.bind((src, sport))
    s.settimeout(1)
    s.connect((dst, port))
    print("ok")
except socket.timeout:
    print("blocked")
except ConnectionRefusedError:
    print("refused")
except OSError as e:
    print("error: %s" % e)
EOF

# serve <netns pid or ""> <mode> <args…>: a listener, its pid kept (served); waits until it listens.
serve() {
	local ns=$1 out
	shift
	out=$(mktemp -p "$work")
	if [[ -n $ns ]]; then
		nsenter -t "$ns" -n python3 "$work/probe.py" "$@" >"$out" &
	else
		python3 "$work/probe.py" "$@" >"$out" &
	fi
	pids+=($!)
	served=$!
	for _ in $(seq 50); do grep -q listening "$out" && return 0; sleep 0.1; done
	echo "nft-input: no listener: $*" >&2
	exit 1
}

# A client namespace: a process of its own network namespace (its pid in client_pid), kept for
# nsenter.
client() {
	unshare --net -- sleep infinity </dev/null >/dev/null 2>&1 &
	pids+=($!)
	client_pid=$!
	sleep 0.2
}
# link <host link> <host address> <client pid> <client link> <client addresses…>
link() {
	local hl=$1 ha=$2 ns=$3 cl=$4 a
	shift 4
	ip link add "$hl" type veth peer name "$cl" netns "$ns"
	ip addr add "$ha" dev "$hl"
	ip link set "$hl" up
	nsenter -t "$ns" -n ip link set lo up
	for a in "$@"; do
		if [[ $a == *:* ]]; then
			nsenter -t "$ns" -n ip addr add "$a" dev "$cl" nodad
		else
			nsenter -t "$ns" -n ip addr add "$a" dev "$cl"
		fi
	done
	nsenter -t "$ns" -n ip link set "$cl" up
}
ip link set lo up
client
c1=$client_pid # the uplink role's NIC
link veth0 10.9.0.1/24 "$c1" veth1 10.9.0.2/24 10.9.0.3/24 fd09::2/64 fd09::3/64
ip addr add fd09::1/64 dev veth0 nodad
client
c2=$client_pid # another interface
link veth2 10.9.1.1/24 "$c2" veth3 10.9.1.2/24
client
c3=$client_pid # a container on a bridge Docker names itself (br-*)
link br-stack 10.9.2.1/24 "$c3" veth5 10.9.2.2/24
client
c4=$client_pid # a container on the stack's named bridge
link stack0 10.9.4.1/24 "$c4" veth7 10.9.4.2/24
client
c5=$client_pid # a client on the host's own bridge named br-* (no bridge of Docker's)
link br-lan 10.9.3.1/24 "$c5" veth9 10.9.3.2/24
sleep 0.5

# probe <netns pid or ""> <mode> <args…>
probe() {
	local ns=$1
	shift
	if [[ -n $ns ]]; then
		nsenter -t "$ns" -n python3 "$work/probe.py" "$@"
	else
		python3 "$work/probe.py" "$@"
	fi
}

fails=0
expect() { # expect <want> <what> <probe args…>
	local want=$1 what=$2 got
	shift 2
	got=$(probe "$@")
	if [[ $got == "$want" ]]; then
		echo "  ok    $what: $got"
	else
		echo "  FAIL  $what: $got, want $want"
		fails=$((fails + 1))
	fi
}

udp=$work/udp.log
serve "$c1" serve 10.9.0.2 6000 # the client's own service, which the host dials from the route's port
# The reply probe first: the host's dial binds the route's port, which a listener would hold.
nft -f "$script"
nft -f "$script" # loaded again: replaced whole, never doubled
n=$(nft list table inet stowage-in-0123abcd | grep -c ' drop$')
if [[ $n != 14 ]]; then
	echo "nft-input: the table holds $n rules after two loads, want 14" >&2
	exit 1
fi
echo "the script as generated:"
expect ok "a reply to the host's own connection from a route's port (its list empty)" "" connect 10.9.0.1 10.9.0.2 6000 5301
serve "" serve :: 5300
serve "" serve :: 5301
closed=$served
serve "" udpserve 0.0.0.0 5302 "$udp"
expect ok "a listed IPv4 source on the role's NIC" "$c1" connect 10.9.0.2 10.9.0.1 5300
expect blocked "an unlisted IPv4 source" "$c1" connect 10.9.0.3 10.9.0.1 5300
expect ok "a listed IPv6 source" "$c1" connect fd09::2 fd09::1 5300
expect blocked "an unlisted IPv6 source" "$c1" connect fd09::3 fd09::1 5300
expect blocked "a listed source on another interface" "$c2" connect 10.9.1.2 10.9.1.1 5300
expect blocked "an empty list, IPv4" "$c1" connect 10.9.0.2 10.9.0.1 5301
expect blocked "an empty list, IPv6" "$c1" connect fd09::2 fd09::1 5301
expect ok "the loopback interface" "" connect 127.0.0.1 127.0.0.1 5300
expect ok "the host's own address, over the loopback interface" "" connect 10.9.0.1 10.9.0.1 5301
expect ok "an unlisted source on a bridge Docker names (br-*)" "$c3" connect 10.9.2.2 10.9.2.1 5301
expect ok "an unlisted source on the stack's named bridge" "$c4" connect 10.9.4.2 10.9.4.1 5301
expect blocked "an unlisted source on the host's own br-lan" "$c5" connect 10.9.3.2 10.9.3.1 5301
expect received "a UDP datagram from a listed source" "$c1" udp 10.9.0.2 10.9.0.1 5302 "$udp"
expect received "a UDP broadcast from a listed source" "$c1" udp 10.9.0.2 10.9.0.255 5302 "$udp"
expect blocked "a UDP broadcast from an unlisted source" "$c1" udp 10.9.0.3 10.9.0.255 5302 "$udp"
# Untracked (a raw table's notrack, as a resolver's host often sets for udp/53): judged all the same.
nft -f - <<'EOF'
table inet notrack-probe {
	chain pre {
		type filter hook prerouting priority raw; policy accept;
		udp dport 5302 notrack
	}
}
EOF
expect blocked "an untracked datagram from an unlisted source" "$c1" udp 10.9.0.3 10.9.0.1 5302 "$udp"
expect received "an untracked datagram from a listed source" "$c1" udp 10.9.0.2 10.9.0.1 5302 "$udp"

# Sabotages: each must be caught by a probe above.
sabotage() { # sabotage <what> <sed expression> <want> <probe args…>
	local what=$1 expr=$2 want=$3 got
	shift 3
	sed "$expr" "$script" >"$work/sabotaged.nft"
	nft -f "$work/sabotaged.nft"
	got=$(probe "$@")
	if [[ $got == "$want" ]]; then
		echo "  caught  $what: $got"
	else
		echo "  SURVIVED  $what: $got, want $want"
		fails=$((fails + 1))
	fi
	nft -f "$script"
}
echo "sabotages:"
kill "$closed"
wait "$closed" 2>/dev/null || true
sabotage "no reply accept" '/ct direction reply accept/d' blocked "" connect 10.9.0.1 10.9.0.2 6000 5301
serve "" serve :: 5301
sabotage "untracked packets not judged (ct direction original)" 's/fib daddr type { local, broadcast, multicast }/& ct direction original/' received "$c1" udp 10.9.0.3 10.9.0.1 5302 "$udp"
sabotage "a broadcast not judged" 's/fib daddr type { local, broadcast, multicast }/fib daddr type local/' received "$c1" udp 10.9.0.3 10.9.0.255 5302 "$udp"
sabotage "no IPv4 source rule" '/tcp dport 5300 ip saddr/d' ok "$c1" connect 10.9.0.3 10.9.0.1 5300
sabotage "no IPv6 source rule" '/tcp dport 5300 ip6 saddr/d' ok "$c1" connect fd09::3 fd09::1 5300
sabotage "no interface rule" '/tcp dport 5300 iifname != { "veth0" }/d' ok "$c2" connect 10.9.1.2 10.9.1.1 5300
sabotage "no bridge exemption" 's/ iifname != "br-\*"//' blocked "$c3" connect 10.9.2.2 10.9.2.1 5301
sabotage "no named bridge exemption" 's/ iifname != { "stack0" }//' blocked "$c4" connect 10.9.4.2 10.9.4.1 5301
sabotage "the host's br-lan not judged" '/iifname { "br-lan" }/d' ok "$c5" connect 10.9.3.2 10.9.3.1 5301

if ((fails > 0)); then
	echo "nft-input: FAIL ($fails)"
	exit 1
fi
echo "nft-input: PASS"
