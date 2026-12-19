#!/usr/bin/env bash
# End-to-end test of a real Kairos VM on a site without internet: the release goes to a TLS mirror
# of its own CA that asks for a sign-in (`mirror export`, `mirror import`; the VM's login given by
# `--registry-login-file` over SSH), a VM the suite's OpenTofu root makes on a TrueNAS host
# (test/vm-truenas on truenas/truenas, from `vm seed --json`'s disk and seed, with Stowage's `vm
# truenas` steps; a plan after each apply changing nothing) boots the disk `vm seed` reads from the
# mirror, whose first boot installs from the cloud-config, IPv6 on
# (`--ipv6`: the LAN's IPv6 address, SSH and the front reached over it);
# its firewall lets SSH in from this host alone (`--ssh-allow`) and the front's ports, and an L4
# route's port from the sources its allowlist holds (this host over IPv4: refused over IPv6, and
# from every source once a re-run changes the allowlist, through the upgrade's reboot), its service
# (the database) on the host's network and reached by name from the stack's, in the time
# zone given (`--timezone`); kits cross between it and a Docker install and a kind cluster beside
# the suite, both ways, and a second VM's first install comes from `vm kit take` of a kit Kubernetes
# issued, with a `byo` certificate and a secret input over the pinned SSH, in no seed; `reset-db` wipes the data and provisions again without a reboot; a
# backup goes, encrypted, to a WebDAV server on this host — the database and the uploads volume —
# and `restore` loads both back over newer data; `secrets export` writes the install's secrets encrypted to the operator's key; a newer release crosses the same way and the VM upgrades from the
# mirror (a backup first, kept on the host and pulled over SSH), its health gate marking the boot
# good; `rollback` takes the VM back to the passive system, where that backup, given back over SSH
# (`restore --input -`), restores; a release that never becomes ready
# fails its health gate, and Kairos falls back to the passive system, whose boot goes back; one that
# fails it past a rollback barrier is kept, as going back would leave nothing serving;
# the root gives the VM a NIC for the role 1.0.1 adds (truenas_vm_power power-cycles it), which
# `network attach` names from the next boot and `network set --role` re-addresses;
# `ssh-allow set` adds an SSH source, confirmed over a new connection, and a list leaving this host
# out shuts it out until its window ends, the confirmed list kept through the upgrade's reboot;
# `network set` keeps the lease as a static address, a unique local IPv6 address beside it, and a
# change not confirmed comes undone at its window's end and at a reboot; a release makes the two NICs
# its uplinks and forwards a tunnel out of them: the VM leaves the one that stops reaching the
# check and comes back to it, a mode moves the traffic, a metered uplink makes an upgrade wait, and
# the rules a VPN adds outlive networkd's reloads; then `tofu destroy`, the
# VM's zvol holding a snapshot (force_destroy), leaves nothing on TrueNAS. Along
# the way, the machine interface: the VM's `describe --json` and `status --json`, `--json` on its
# upgrade and rollback, a refusal exiting 3; `vm seed --json` against the mirror, and
# `--known-hosts-line` on every VM verb (the seed's one-time key, then the VM's own `vm host-key`
# reads). Needs Docker (privileged containers, loop devices), network access, about 15 GB on disk
# under XDG_CACHE_HOME, OpenTofu's `tofu`, genisoimage, Python's websocket-client, ssh, and a
# TrueNAS host the VM's DHCP lease is registered on.
#
#   STOWAGE_VM_ENV=<file> make e2e-vm        (builds ./bin/stowage first)
#
# The file is read by test/vm.sh's vm_env, never copied or printed.
#
# E2E_VM_FROM=<an earlier Stowage's binary> ships 1.0.0 (its disk, the VM's first system) with that
# binary, the project pinning the kairos-init its release's examples/minimal pins (the tag
# v<its --version>), and every later release with this tree's: the upgrade, the rollback and the
# fallback then cross between the two Stowages' OS bundles, both ways.
set -euo pipefail

PG=postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d
. "$(dirname "$0")/vm.sh"
vm_env
. "$(dirname "$0")/lib.sh"

FROM_INIT=
if [[ -n ${E2E_VM_FROM:-} ]]; then
	from_ver=$("$E2E_VM_FROM" --version) || fail "E2E_VM_FROM: $E2E_VM_FROM --version failed"
	from_ver=${from_ver#stowage version }
	FROM_INIT=$(git -C "$REPO" show "v$from_ver:examples/minimal/stowage.yaml" | drained -m1 '^    kairos_init: ') ||
		fail "E2E_VM_FROM: no kairos_init in examples/minimal at tag v$from_ver (git fetch --tags)"
	this_ver=$("$STOWAGE" --version) || fail "$STOWAGE --version failed"
	this_ver=${this_ver#stowage version }
	echo "1.0.0 shipped by Stowage $from_ver,$FROM_INIT"
fi

# The steps after the mirror, in order, each a function step_<id> below. E2E_VM_STEPS=<id>,… runs
# those, the steps they need (NEEDS, the state they leave) and the ones every run needs (the
# project, its ship and its mirror, the VM, its install, and its destroy unless E2E_KEEP_VM keeps
# it); a step checks what an earlier one left only when that one ran (ran <id>). Unset, every step.
STEPS=(docker-k8s kit-vm vm install firewall listen tune retune l4 app-socket mirror-login disk seed audit front kits reset-db backups restore allow sshallow upgrade nic rollback fallback barrier cross network uplinks radio lan recovery destroy)
declare -A NEEDS=([kit-vm]=docker-k8s [kits]=docker-k8s [restore]=backups [upgrade]="retune backups allow" [nic]=upgrade [rollback]=upgrade [fallback]=rollback [barrier]=fallback [cross]=barrier [uplinks]=nic [radio]=uplinks [lan]=radio)
declare -A WANT=() RAN=()
# want <id>: the step is asked for, with the steps it needs.
want() {
	local n
	[[ -z ${WANT[$1]:-} ]] || return 0
	WANT[$1]=1
	for n in ${NEEDS[$1]:-}; do want "$n"; done
}
ran() { [[ -n ${RAN[$1]:-} ]]; }
if [[ -n ${E2E_VM_STEPS:-} ]]; then
	IFS=$', \n' read -r -d '' -a ids <<<"$E2E_VM_STEPS" || true
	n=0
	for id in "${ids[@]}"; do
		[[ -n $id ]] || continue
		[[ " ${STEPS[*]} " == *" $id "* ]] || fail "E2E_VM_STEPS: no step '$id' (the steps: ${STEPS[*]})"
		[[ $id != destroy || -z ${E2E_KEEP_VM:-} ]] || fail "E2E_VM_STEPS names destroy, and E2E_KEEP_VM keeps the VM: drop one"
		want "$id"
		((++n))
	done
	((n > 0)) || fail "E2E_VM_STEPS names no step (the steps: ${STEPS[*]})"
	want vm
	want install
	[[ -n ${E2E_KEEP_VM:-} ]] || want destroy
else
	for id in "${STEPS[@]}"; do
		[[ $id == destroy && -n ${E2E_KEEP_VM:-} ]] || want "$id"
	done
fi
selected=()
for id in "${STEPS[@]}"; do [[ -z ${WANT[$id]:-} ]] || selected+=("$id"); done
echo "e2e-vm steps: ${selected[*]}"

# healthy_postgres <when>: ps shows postgres healthy within 2 minutes (its health check runs after
# the stack is up).
healthy_postgres() {
	local deadline=$((SECONDS + 120))
	until on_vm notes-stow ps >"$WORK/ps.txt" 2>&1 && grep -q '^postgres .*running (healthy)' "$WORK/ps.txt"; do
		((SECONDS < deadline)) || { cat "$WORK/ps.txt"; fail "ps does not show a healthy postgres $1"; }
		sleep 5
	done
}
# vm_result <file> <done|nothing> <version>: the file, a verb's standard output on the VM under
# --json, is one Result: format 1, that result, that release installed as the run ended (before
# the reboot its job schedules).
vm_result() {
	jq -se --arg r "$2" --arg v "$3" 'length == 1 and (.[0] | .format == 2 and .result == $r and .release == {version: $v, revision: 1})' "$1" >/dev/null ||
		{ cat "$1"; fail "$1 is not one Result: $2, release $3"; }
}
# vm_status_json <file> <installed> <previous|null|->: the VM's status --json over SSH, into the
# file: format 1, the release installed, the one the last upgrade replaced (-: not checked), the
# inputs as keys alone, and no value of a recorded input or secret anywhere in it.
vm_status_json() {
	on_vm sudo notes-stow status --json >"$1" 2>"$1.log" || { cat "$1.log" "$1"; fail "status --json on the VM"; }
	jq -se --arg v "$2" --arg p "$3" 'length == 1 and (.[0] | .format == 2 and .name == "notes" and .installed == {version: $v, revision: 1} and
		(if $p == "-" then true elif $p == "null" then .previous == null else .previous.version == $p and .previous.revision == 1 end) and
		(.inputs | type == "array" and index("ADMIN_EMAIL") != null and index("DB_SOURCES") != null and all(.[]; test("^[A-Z][A-Z0-9_]*$"))))' "$1" >/dev/null ||
		{ cat "$1"; fail "the VM's status --json does not show $2 installed, $3 replaced, the inputs by key"; }
	local k v
	on_vm sudo cat /usr/local/notes/.env >"$WORK/vm-status.env" || fail "reading the VM's .env"
	for k in SESSION_SECRET POSTGRES_PASSWORD STOWAGE_HOST_TOKEN_API ADMIN_EMAIL DB_SOURCES; do
		v=$(sed -n "s/^$k='\{0,1\}\([^']*\)'\{0,1\}\$/\1/p" "$WORK/vm-status.env")
		[[ -n $v ]] || { rm -f "$WORK/vm-status.env"; fail "the VM's .env records no $k: the search below would find nothing"; }
		! grep -qF -- "$v" "$1" "$1.log" || { rm -f "$WORK/vm-status.env"; fail "the VM's status --json prints the value of $k"; }
	done
	rm -f "$WORK/vm-status.env"
}
# beyond_loopback <ss -tulpn output> <allowed proto/port>…: the sockets listening on an address
# other than loopback's, as proto/port, that the list leaves out (none: success).
beyond_loopback() {
	local ss=$1
	shift
	awk 'NR > 1 { a = $5; p = a; sub(/.*:/, "", p); sub(/:[^:]*$/, "", a); gsub(/[][]/, "", a); i = ""
		if (a ~ /%/) { i = a; sub(/.*%/, "", i); sub(/%.*/, "", a) }
		if (a ~ /^127\./ || a == "::1" || i == "lo") next; print $1 "/" p }' "$ss" | sort -u |
		grep -vxF -f <(printf '%s\n' "$@") && return 1
	return 0
}
# The resolver file is the link to resolved's list of the lease's servers, at every boot, and a
# container on the host's network reads them (Docker copies the host's file into it).
resolv_ok() {
	[[ $(on_vm readlink /etc/resolv.conf) == ../run/systemd/resolve/resolv.conf ]] || { on_vm ls -l /etc/resolv.conf; fail "/etc/resolv.conf is not the link to resolved's servers ($1)"; }
	on_vm grep -q "'^nameserver '" /etc/resolv.conf || { on_vm resolvectl dns; fail "/etc/resolv.conf lists no server ($1)"; }
	local img
	img=$(on_vm sudo docker inspect --format "'{{.Config.Image}}'" "$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)")
	on_vm sudo docker run --rm --network host --entrypoint cat "$img" /etc/resolv.conf | drained -q '^nameserver ' || fail "a container on the host's network lists no DNS server ($1)"
}
# reach <address> <port>: a TCP connection opens within 8 s.
reach() { python3 -c 'import socket, sys; socket.create_connection((sys.argv[1], int(sys.argv[2])), timeout=8).close()' "$@" 2>/dev/null; }
# vm_lease: the VM's DHCPv4 client names itself by a DUID of the uplink's MAC (RFC 4361: ff, the IAID, then
# DUID-LL 0003, hardware type 0001, the MAC), as its recovery system does: the lease file says so.
# Its DHCPv6 DUID is that DUID-LL too. The seed's drop-ins are read by networkd as its own user:
# their directories, which the image does not ship, are searchable by all. Kairos's DHCP file,
# which configures the boot's first exchange before the seed's network file takes over, names
# itself by that DUID too: every DHCPv4 address networkd took on uplink this boot is one (the NIC
# is named uplink from the initramfs on, by the seed's .link file, so the first exchange is
# uplink's; the initrd's own, under the kernel's name, is left out). Sets VM_CLIENTID and VM_DUID6,
# which the recovery system's are compared with.
vm_lease() {
	local d mac addr4s
	local duid_dirs=(/etc/systemd/networkd.conf.d /etc/systemd/network/20-dhcp.network.d /etc/systemd/network/20-dhcp-legacy.network.d)
	# shellcheck disable=SC2016 # expanded on the VM
	on_vm 'echo "mac $(tr -d : </sys/class/net/uplink/address)"; sudo stat -c "dir %a %n" '"${duid_dirs[*]}"'; sudo grep -h "^CLIENTID=" /run/systemd/netif/leases/*
		networkctl status uplink --no-pager | sed -n "s/^ *DHCPv6 Client DUID: /duid6 /p"
		sudo journalctl -b -u systemd-networkd -o cat --no-pager | sed -n "s|^uplink: DHCPv4 address \([0-9.]*/[0-9]*\).*|addr4 \1|p" | sort -u' >"$WORK/lease.txt" 2>&1 ||
		{ cat "$WORK/lease.txt"; fail "the VM's lease"; }
	for d in "${duid_dirs[@]}"; do
		grep -qx "dir 755 $d" "$WORK/lease.txt" || { cat "$WORK/lease.txt"; fail "$d is not 0755: networkd, as its own user, skips the seed's drop-in"; }
	done
	mac=$(sed -n 's/^mac \([0-9a-f]\{12\}\)$/\1/p' "$WORK/lease.txt")
	VM_CLIENTID=$(grep -E "^CLIENTID=ff[0-9a-f]{8}00030001$mac\$" "$WORK/lease.txt") && [[ -n $mac ]] ||
		{ cat "$WORK/lease.txt"; fail "the VM's DHCPv4 client id is not a DUID of the uplink's MAC"; }
	VM_DUID6="duid6 DUID-LL:0001$mac"
	grep -qxF "$VM_DUID6" "$WORK/lease.txt" || { cat "$WORK/lease.txt"; fail "the VM's DHCPv6 DUID is not a DUID-LL of the uplink's MAC"; }
	addr4s=$(grep -c '^addr4 ' "$WORK/lease.txt" || true)
	((addr4s > 0)) || { cat "$WORK/lease.txt"; fail "no 'uplink: DHCPv4 address' line in networkd's journal this boot: its log format or the NIC's name changed"; }
	((addr4s == 1)) || { cat "$WORK/lease.txt"; fail "networkd took more than one DHCPv4 address on uplink this boot: the boot's first exchange named itself otherwise"; }
}
# beside_gone: the cluster and the Docker install beside have done their part (after kit-vm, or
# kits when it runs): the long steps left run without them.
beside_gone() {
	kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
	"${DOCKER_CTL[@]}" uninstall --dir "$D" --data --yes >"$WORK/docker-site-gone.log" 2>&1 || { cat "$WORK/docker-site-gone.log"; fail "uninstall of the Docker install beside"; }
}
# edge_v6_clean <when>: edge, a secondary NIC, carries no IPv6 address or route after this boot.
# Kairos's initrd brings every NIC up with DHCP and router advertisements; what it learns on
# edge, the LAN's prefix route among it, would leave this host's IPv6 replies by edge (on the
# same bridge as uplink) unless the initrd drops it at switch-root. Whether the router answered
# within the initrd varies by boot: each boot with edge is checked.
edge_v6_clean() {
	local v6
	# The kernel's own entries of the local table (a link up has ff00::/8 there) route nothing out:
	# every other table is read, main among them, where the initrd's advertised routes went.
	# shellcheck disable=SC2016 # expanded on the VM
	v6=$(on_vm 'a=$(ip -6 -o addr show dev edge) && r=$(ip -6 route show table all dev edge) || exit 1; printf "%s\n" "$a" "$r" | grep -v -e " table local " -e "^$" || true') || fail "edge's IPv6 state $1"
	[[ -z $v6 ]] || { printf '%s\n' "$v6"; on_vm "sudo journalctl -b -o short-monotonic --no-pager | grep -E 'zzzz-dracut-default|edge|ens|enp'" || true; fail "edge carries IPv6 $1: the initrd's network reached the system"; }
}
# release <version> [ready] [migration] [barriers]: ship it on beta (ready=false: its api never
# becomes ready; migration 1 and no barrier by default, barriers a JSON object), carry it through
# the mirror without disks.
release() {
	local barriers=${4:-}
	[[ -n $barriers ]] || barriers='{}'
	printf '%s\n' "$1" >"$P/VERSION"
	printf '### Changed\n- Release %s.\n' "$1" >"$P/changes/$1.md"
	printf '{"version": %s, "barriers": %s, "reads_newer": true, "ready": %s}\n' "${3:-1}" "$barriers" "${2:-true}" >"$P/api/schema.json"
	"${S[@]}" ship --channel beta 2>"$WORK/ship-$1.log" || { tail -50 "$WORK/ship-$1.log"; fail "ship $1"; }
	mirror "$WORK/$1.oci.tar" --disks none
}

step "start zot"
start_zot

step "project, with the kairos shape and its qcow2 and raw disks"
KAIROS=1 new_project "$PG"
# Two formats: the site's mirror carries the qcow2 one alone, which vm seed fetches the TrueNAS VM's disk from.
sed -i 's/^    disk_formats: \[qcow2\]$/    disk_formats: [qcow2, raw]/' "$P/stowage.yaml"
grep -qx '    disk_formats: \[qcow2, raw\]' "$P/stowage.yaml" || fail "the disk formats were not edited"
# A short health gate: the release that never becomes ready falls back sooner.
sed -i 's/^    host_api: \[api\]$/&\n    health_gate: { deadline_s: 120, deadline_after_reset_s: 600, poll_s: 10 }/' "$P/stowage.yaml"
grep -q '^    health_gate: ' "$P/stowage.yaml" || fail "no health_gate in the project"
# An L4 route to the database, which the VM's firewall opens to the sources DB_SOURCES holds: on
# the host's network, the database listens on the route's port itself. A kernel argument the
# active system boots with and the recovery system without (a module's parameter, which nothing
# reads), and a package of the project's. Its NIC named by a role, the primary (1.0.1 adds a
# secondary, which the root attaches).
python3 - "$P/stowage.yaml" <<'PY'
import sys
path = sys.argv[1]
s = open(path).read()
for old, new in [
    ("\nhealth:\n", "\nl4:\n  routes:\n    - { name: db, protocol: tcp, port: 5432, upstream: postgres:5432, allow_input: DB_SOURCES, bind_input: DB_BIND }\n\nhealth:\n"),
    ("  - { key: ADMIN_EMAIL, prompt: \"Administrator email\", required: true }\n",
     "  - { key: ADMIN_EMAIL, prompt: \"Administrator email\", required: true }\n  - { key: DEPLOY_TOKEN, prompt: \"Token of the second site\", secret: true, optional: true }\n  - { key: DB_SOURCES, prompt: \"Sources the firewall lets reach the database\", shapes: [docker, kairos] }\n  - { key: DB_BIND, prompt: \"Host address the database is published on\", advanced: true, shapes: [docker, kairos] }\n"),
    ("  loopback_ports: { app: 8080, api: 8000 }\n", "  loopback_ports: { app: 8080, api: 8000 }\n  publish_ca: { volume: ca }\n"),
    ("    uploads:  { uid: 1000 }\n", "    uploads:  { uid: 1000 }\n    ca:       { uid: 1000 }\n"),
    ("\n\nbackup:\n",
     "\n  - name: vm-site\n    for: notes\n    ask:\n      - { key: SITE_ADMIN, prompt: a }\n      - { key: GIVE_DEPLOY_TOKEN, prompt: t, secret: true }\n      - { key: GIVE_KIT_TLS_CERT, prompt: c }\n      - { key: GIVE_KIT_TLS_KEY, prompt: k, secret: true }\n      - { key: GIVE_KIT_TLS_CA, prompt: i }\n    run: { image: api, cmd: [notes-api, kit-issue], env: [] }\n    gives: [ADMIN_EMAIL, DEPLOY_TOKEN, KIT_TLS_CERT, KIT_TLS_KEY, KIT_TLS_CA]\n\nbackup:\n"),
]:
    assert s.count(old) == 1, old
    s = s.replace(old, new)
s += "\nhost:\n  interfaces:\n    uplink: { primary: true, reason: \"the default route's\" }\n  kernel_args:\n    stowage.e2e: { value: \"1\", reason: \"the recovery system boots without it\" }\n  packages:\n    tcpdump: { reason: \"the bundle installs a package of the project's\" }\n"
open(path, "w").write(s)
# The volume the front publishes its CA in, which the api reads.
path = path.replace("stowage.yaml", "deploy/compose.yaml")
s = open(path).read()
for old, new in [
    ("      - uploads:/data/uploads\n", "      - uploads:/data/uploads\n      - ca:/etc/notes/ca:ro\n"),
    ("  uploads: {}\n", "  uploads: {}\n  ca: {}\n"),
]:
    assert s.count(old) == 1, old
    s = s.replace(old, new)
open(path, "w").write(s)
PY
"${S[@]}" lint
vm_names

step "ship beta with its disk (--disks): images, the OS bundle, its disk"
if [[ -n $FROM_INIT ]]; then
	# swap_init <from> <to>: the project's kairos_init line, matched whole and literally, once.
	swap_init() {
		python3 - "$P/stowage.yaml" "$1" "$2" <<'PY' || fail "the project's kairos_init was not swapped"
import sys
path, old, new = sys.argv[1:]
lines = open(path).read().split("\n")
assert lines.count(old) == 1, (old, lines.count(old))
lines[lines.index(old)] = new
open(path, "w").write("\n".join(lines))
PY
	}
	init=$(grep -m1 '^    kairos_init: ' "$P/stowage.yaml") || fail "no kairos_init in the project"
	# The earlier Stowage ships with its own kairos-init and its own version pinned in the lock (a
	# publisher refuses a lock pinning another Stowage), on this tree's base, which must be its
	# release's too; this tree's pins come back after it, even when it fails or is interrupted (the
	# work directory is then left as this tree has it).
	from_base=$(git -C "$REPO" show "v$from_ver:examples/minimal/stowage.yaml" | drained -m1 '^    base: ') ||
		fail "E2E_VM_FROM: Stowage $from_ver's examples/minimal names no base"
	[[ $from_base == "$(grep -m1 '^    base: ' "$P/stowage.yaml")" ]] ||
		fail "E2E_VM_FROM: Stowage $from_ver's examples/minimal pins another base than this tree's: the crossing would build its kairos-init on a base it never shipped"
	swap_init "$init" "$FROM_INIT"
	trap 'swap_init "$FROM_INIT" "$init"; "${S[@]}" lock --update >/dev/null; exit 130' INT TERM
	rc=0
	"$E2E_VM_FROM" -C "$P" lock --update >"$WORK/lock-from.log" 2>&1 || rc=1
	((rc)) || "$E2E_VM_FROM" -C "$P" lint >"$WORK/lint-from.log" 2>&1 || rc=2
	((rc)) || "$E2E_VM_FROM" -C "$P" ship --channel beta --disks 2>"$WORK/ship.log" || rc=3
	trap - INT TERM
	swap_init "$FROM_INIT" "$init"
	"${S[@]}" lock --update >/dev/null || fail "this tree's lock --update after the earlier ship"
	case $rc in
	1) tail -20 "$WORK/lock-from.log"; fail "E2E_VM_FROM: Stowage $from_ver's lock --update failed on this tree's project" ;;
	2) tail -20 "$WORK/lint-from.log"; fail "E2E_VM_FROM: Stowage $from_ver's lint does not read this tree's project" ;;
	3) tail -50 "$WORK/ship.log"; fail "ship by $E2E_VM_FROM" ;;
	esac
	# Its disks are checked by what reads them next (the mirror's export of the qcow2 disk, vm
	# seed), not by the earlier Stowage's wording; its raw disk goes unchecked.
else
	"${S[@]}" ship --channel beta --disks 2>"$WORK/ship.log" || { tail -50 "$WORK/ship.log"; fail "ship"; }
	grep -q 'disk qcow2: tag .* → beta-1.0.0-qcow2' "$WORK/ship.log" && grep -q 'disk raw: tag .* → beta-1.0.0-raw' "$WORK/ship.log" || fail "the disks were not tagged"
fi

step "the published notes-stow; the site's mirror, TLS of its own CA, on the address the VM reaches this host at"
vm_ctl beta-1.0.0
MIRROR_SIGN_IN=1 # the mirror asks every reader for a sign-in: the operator's, the VM's
vm_mirror
mirror "$WORK/r1.oci.tar" --disks qcow2
grep -q '^Exported notes 1.0.0' "$WORK/r1.oci.tar.txt" || { cat "$WORK/r1.oci.tar.txt"; fail "export of 1.0.0"; }

# units_from_usr: systemd runs every unit of the bundle from its image's /usr/lib, none from the
# persistent /etc.
units_from_usr() {
	local paths
	paths=$(on_vm "systemctl show -p Id -p FragmentPath -p DropInPaths notes.service notes-hostd.service notes-health.service notes-tune.service notes-ssh.service notes-backup.timer ssh.service docker.service") || fail "systemctl show on the VM ($1)"
	[[ $(grep -c '^FragmentPath=/usr/lib/systemd/system/notes' <<<"$paths") == 6 ]] && ! grep -qE '^(FragmentPath|DropInPaths)=.*/etc/systemd/system/(notes|ssh\.service\.d/10-notes|docker\.service\.d/after-nftables)' <<<"$paths" &&
		grep -q '^DropInPaths=.*/usr/lib/systemd/system/docker.service.d/10-notes-after-nftables.conf' <<<"$paths" &&
		grep -q '^DropInPaths=.*/usr/lib/systemd/system/docker.service.d/20-notes-journal.conf' <<<"$paths" ||
		{ printf '%s\n' "$paths"; fail "systemd does not run the bundle's units from /usr/lib ($1)"; }
}

step_docker_k8s() {
	step "this release on Docker and on a kind cluster, beside the VMs: each issues a kit before any VM exists"
	DOCKER_OPERATOR=("${OPERATOR[@]}")
	k8s_tools
	NS=notes
	start_kind
	installer v1.sh beta-1.0.0
	ctl v1.sh k8s install --no-input --set ADMIN_EMAIL=admin@notes.test --timeout 5m >"$WORK/k8s-install.log" 2>&1 || { cat "$WORK/k8s-install.log"; cluster_logs >&2; fail "k8s install beside the VMs"; }
	# Its L4 route on the address the VM reaches this host at alone (an address of this host, as a bind
	# input's must be): this host's 127.0.0.1:5432 may be another stack's.
	docker_beside v1.sh --set "DB_BIND=$MIRROR_IP"
	# A CA and a certificate of the routes' domains, which the second VM's kit carries.
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$WORK/site-ca.key" -out "$WORK/site-ca.pem" -days 2 -subj "/CN=second site CA" \
		-addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign 2>/dev/null &&
		openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$WORK/site.key" -out "$WORK/site.csr" -subj /CN=app.notes.test 2>/dev/null &&
		openssl x509 -req -in "$WORK/site.csr" -CA "$WORK/site-ca.pem" -CAkey "$WORK/site-ca.key" -CAcreateserial -out "$WORK/site.pem" -days 2 \
			-extfile <(printf 'subjectAltName=DNS:app.notes.test,DNS:api.notes.test\nextendedKeyUsage=serverAuth\n') 2>/dev/null || fail "openssl: the second site's certificate"
	SITE_TOKEN=$(token)
	pem_given() { printf 'stowage-file:%s' "$(base64 -w0 "$1")"; }
	{
		printf 'SITE_ADMIN: from-k8s@notes.test\nGIVE_DEPLOY_TOKEN: %s\n' "$SITE_TOKEN"
		printf 'GIVE_KIT_TLS_CERT: %s\nGIVE_KIT_TLS_KEY: %s\nGIVE_KIT_TLS_CA: %s\n' "$(pem_given "$WORK/site.pem")" "$(pem_given "$WORK/site.key")" "$(pem_given "$WORK/site-ca.pem")"
	} >"$OP/vm-site.yaml"
	chmod 600 "$OP/vm-site.yaml"
	ctl v1.sh k8s kit create vm-site --name site-vm --answers vm-site.yaml -o vm-site.kit >"$WORK/kit-vm-site.log" 2>&1 || { cat "$WORK/kit-vm-site.log"; cluster_logs >&2; fail "k8s kit create of the second VM's kit"; }
	kit_code "$WORK/kit-vm-site.log" "$OP/vm-site.code"
	! grep -qF "$SITE_TOKEN" "$WORK/kit-vm-site.log" "$OP/vm-site.kit" || fail "the token in the clear"
	"${DOCKER_CTL[@]}" kit create second-site --dir "$D" --name site-vm --set SITE_ADMIN=from-docker@notes.test -o "$WORK/docker.kit" >"$WORK/kit-docker.log" 2>&1 || { cat "$WORK/kit-docker.log"; stack_logs >&2; fail "kit create on Docker"; }
	kit_code "$WORK/kit-docker.log" "$WORK/docker.code"
	[[ -n ${WANT[kit-vm]:-}${WANT[kits]:-} ]] || beside_gone
}

step_kit_vm() {
	step "a second VM from the root, of Kubernetes's kit: vm kit take gives its first install the byo certificate and the secret over the pinned SSH, and neither is in the seed"
	H_MAIN=$H
	vm_host "$H-kit"
	vm_root vm-truenas
	# The kit's plain input goes in the seed, as the operator gives it; its secret and its TLS material
	# go over SSH alone: the seed's first install waits for the certificate (--tls byo).
	DOCKER_CONFIG=$MIRROR_CONFIG vm_seed --platform truenas --tls byo --domains app=app.notes.test,api=api.notes.test --set ADMIN_EMAIL=from-k8s@notes.test \
		--registry "$SITE" --registry-ca "$MIRROR_CA" --registry-login-file "$MIRROR_VM_LOGIN"
	jq -e --arg m "$MIRROR" '.await_tls == true and .registry_login == $m' "$STATE/seed.json" >/dev/null ||
		{ jq 'del(.host_key_private, .user_data)' "$STATE/seed.json"; fail "the kit's VM's seed does not wait for its certificate, or names no login for $MIRROR"; }
	vm_vars 2 4096 16
	vm_apply "the kit's VM"
	vm_await "${E2E_VM_WAIT:-30m}" 0
	vm_login
	"$CTL" vm kit take "$H" "$OP/vm-site.kit" --kit-code-file "$OP/vm-site.code" --no-input --user ops --ssh-key "$KEY.pub" --host "$ADDR" --known-hosts-line "$VMLINE" \
		>"$WORK/vm-kit.txt" 2>"$WORK/vm-kit.log" || { tail -80 "$WORK/vm-kit.log"; fail "vm kit take on the kit's VM's first install"; }
	grep -q "installing on ops@$ADDR over SSH with " "$WORK/vm-kit.log" || { tail -30 "$WORK/vm-kit.log"; fail "the kit's material did not go over SSH"; }
	vm_await 10m 1
	on_vm notes-stow status | drained -q '^installed  notes 1.0.0 (revision 1)' || fail "the kit's VM does not run notes 1.0.0"
	vm_retire
	# The kit's plain input is in the seed and in what the VM's first boot kept, so the search below reads
	# them; its secret, its certificate and its key are in neither, nor anywhere in the VM's state.
	# Each as a line of its PEM and whole in the form the kit's answers carried it.
	key_line=$(sed -n 2p "$WORK/site.key")
	cert_line=$(sed -n 2p "$WORK/site.pem")
	key_given=$(base64 -w0 "$WORK/site.key")
	cert_given=$(base64 -w0 "$WORK/site.pem")
	grep -aqF from-k8s@notes.test "$STATE/seed.iso" || fail "the seed does not read in the clear: the search below would see nothing"
	on_vm sudo grep -rqF from-k8s@notes.test /oem || fail "/oem does not read in the clear: the search below would see nothing"
	for v in "$SITE_TOKEN" "$key_line" "$cert_line" "$key_given" "$cert_given"; do
		! grep -rqaF -- "$v" "$STATE" "$XDG_STATE_HOME" || fail "what vm kit take gives over SSH is in the VM's root, seed or state"
		! grep -qaF -- "$v" "$WORK/vm-kit.log" "$WORK/vm-kit.txt" || fail "what vm kit take gives over SSH reached its output"
		not_on_vm "$v" /oem
	done
	on_vm sudo cat /usr/local/notes/.env >"$WORK/vm-kit.env"
	grep -qx "DEPLOY_TOKEN='\{0,1\}$SITE_TOKEN'\{0,1\}" "$WORK/vm-kit.env" || fail "the kit's secret input was not recorded"
	grep -qx "ADMIN_EMAIL='\{0,1\}from-k8s@notes.test'\{0,1\}" "$WORK/vm-kit.env" || fail "the kit's input was not recorded"
	# The kit's CA reaches the api, and the front serves its certificate: a client trusting that CA alone
	# reaches both routes.
	want=$(openssl x509 -in "$WORK/site-ca.pem" -noout -fingerprint -sha256)
	deadline=$((SECONDS + 120))
	until on_vm sudo docker exec "$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)" cat /etc/notes/ca/ca.crt >"$WORK/vm-kit-ca.crt" 2>/dev/null &&
		[[ $(openssl x509 -in "$WORK/vm-kit-ca.crt" -noout -fingerprint -sha256 2>/dev/null) == "$want" ]]; do
		((SECONDS < deadline)) || { cat "$WORK/vm-kit-ca.crt"; fail "the CA the api reads is not the kit's"; }
		sleep 5
	done
	# At the address SSH reaches the VM at: the name may give others.
	# shellcheck disable=SC2016 # expanded on the VM
	ip=$(on_vm 'set -- $SSH_CONNECTION; echo "$3"') && [[ -n $ip ]] || fail "the kit's VM's address"
	[[ $ip != *:* ]] || ip="[$ip]"
	deadline=$((SECONDS + 120))
	until curl -fsS -o /dev/null --max-time 10 --cacert "$WORK/site-ca.pem" --resolve "app.notes.test:443:$ip" https://app.notes.test/ 2>"$WORK/vm-kit-curl.log" &&
		curl -fsS -o /dev/null --max-time 10 --cacert "$WORK/site-ca.pem" --resolve "api.notes.test:443:$ip" https://api.notes.test/healthz 2>"$WORK/vm-kit-curl.log"; do
		((SECONDS < deadline)) || {
			echo "--- at $ip; the name $ADDR gives:"
			getent ahosts "$ADDR" || true
			cat "$WORK/vm-kit-curl.log"
			# shellcheck disable=SC2016 # expanded on the VM
			on_vm 'sudo docker ps -a --format "{{.Names}} {{.Status}}"; sudo ss -tln; sudo nft list ruleset | grep -E "dport|policy"; sudo docker logs --tail 30 "$(sudo docker ps -aq --filter label=com.docker.compose.service=front)"' 2>&1 | cut -c1-300 || true
			fail "the front does not serve the kit's certificate"
		}
		sleep 5
	done
	vm_destroy
	vm_host "$H_MAIN"
	[[ -n ${WANT[kits]:-} ]] || beside_gone
}

step_vm() {
	step "the VM from the root on TrueNAS, from vm seed --json against the mirror, IPv6 on: the disk, the seed, the VM; it boots and installs"
	vm_root vm-truenas
	# SSH lets in this host alone: its address the VM reaches it at, and its global IPv6 addresses.
	mapfile -t HOST6 < <(ip -6 -o addr show scope global | awk '$2 !~ /^(docker|br-|veth)/ && $0 !~ / (tentative|dadfailed|deprecated) / {sub(/\/.*/, "", $4); print $4}')
	allow=$MIRROR_IP/32
	for a in "${HOST6[@]}"; do allow+=",$a/128"; done
	DOCKER_CONFIG=$MIRROR_CONFIG vm_seed --platform truenas --tls internal --domains app=app.notes.test,api=api.notes.test --set ADMIN_EMAIL=admin@notes.test --set "DB_SOURCES=$MIRROR_IP/32" \
		--registry "$SITE" --registry-ca "$MIRROR_CA" --registry-login-file "$MIRROR_VM_LOGIN" --ssh-allow "$allow" --ipv6 --timezone Europe/Paris
	vm_vars 2 4096 16
	vm_apply "the VM"
	vm_await "${E2E_VM_WAIT:-30m}" 1
	vm_login
	vm_retire
	! grep -rqF -- "$TRUENAS_API_KEY" "$STATE" || fail "the API key is in the VM's root or state"
}

step_install() {
	step "on the VM: the install, its status, its services"
	on_vm notes-stow status >"$WORK/status.txt" || fail "status over SSH"
	grep -q '^installed  notes 1.0.0 (revision 1)' "$WORK/status.txt" && grep -q '^channel    beta' "$WORK/status.txt" ||
		{ cat "$WORK/status.txt"; fail "status does not show the install"; }
	# The machine interface over SSH: describe reads the release the OS carries (a secret input's
	# default never printed; no channel, as the OS bundle serves every channel it is tagged on);
	# status --json the install, no release replaced yet.
	on_vm sudo notes-stow describe --json >"$WORK/vm-describe.json" 2>"$WORK/vm-describe.log" || { cat "$WORK/vm-describe.log"; fail "describe --json on the VM"; }
	jq -se 'length == 1 and (.[0] | .format == 2 and .name == "notes" and .short_name == "notes" and .release == {version: "1.0.0", revision: 1} and .channel == "" and
		(.shapes | index("kairos") != null) and (.inputs | map(.key) | index("ADMIN_EMAIL") != null and index("DB_SOURCES") != null) and
		(.inputs[] | select(.key == "DEPLOY_TOKEN") | .secret and (has("default") | not)) and
		.first_install_only == ["address", "registry", "registry_ca", "channel"])' "$WORK/vm-describe.json" >/dev/null ||
		{ cat "$WORK/vm-describe.json"; fail "the VM's describe --json does not describe 1.0.0, its inputs (no secret's default) and the first-install-only settings"; }
	vm_status_json "$WORK/vm-status1.json" 1.0.0 null
	healthy_postgres "after the install"
	# A healthy boot logs no error: the journal at priority err holds nothing of this boot.
	# Its standard output alone: SSH's banner comes on its standard error.
	on_vm sudo journalctl -b -p err --no-pager -q >"$WORK/journal-err.txt" 2>"$WORK/journal-err.log" || { cat "$WORK/journal-err.log"; fail "journalctl on the VM"; }
	# The test's own SSH logins are not the boot's: systemd's user manager, ending one, may find
	# logind released the session already (pam_systemd's ReleaseSession, NoSuchSession).
	grep -vE '\(sd-pam\)\[[0-9]+\]: pam_systemd\(systemd-user:session\): Varlink call io\.systemd\.Login\.ReleaseSession failed: io\.systemd\.Login\.NoSuchSession$' "$WORK/journal-err.txt" >"$WORK/journal-err-boot.txt" || true
	[[ ! -s $WORK/journal-err-boot.txt ]] || { cat "$WORK/journal-err-boot.txt"; fail "the VM's boot logged errors"; }
	on_vm sudo -n true || fail "the administrator has no passwordless sudo"
	on_vm id -nG | drained -qw admin || fail "the administrator is not in the admin group"
	# The first boot keeps the cloud-config it pulled as /oem/95_userdata, which no later boot pulls
	# again (the upgrade's boot is judged against it): a changed user-data is never applied.
	userdata=$(on_vm sudo stat -c "'%Y %s'" /oem/95_userdata) || fail "the first boot kept no user-data (/oem/95_userdata)"
	# The first boot's reset was the image's step, once udev's queue drained after its trigger
	# (52_notes_reset_settle.yaml), not auroraboot's (/oem/01_reset.yaml, whose reset reads udev's
	# database while its trigger rewrites it): that step's reset succeeded, its after-reset stage
	# recording it and removing its log, and auroraboot's removing that file.
	units_from_usr "on the first boot"
	reset=$(on_vm sudo cat /oem/.notes-first-reset) || reset=
	[[ $reset == *"udev's queue drained in "* ]] || fail "the first boot's reset was not the image's, after udev's queue: /oem/.notes-first-reset holds '${reset:-nothing}'"
	# Its layout ran with udev's watch off on the disk (51_notes_layout_nowatch.yaml): no re-read of
	# the partition table by udev removed the partitions the layout added before their format.
	[[ $reset == *"udev's watch off on /dev/"*" while the layout ran"* ]] || fail "the first boot's layout did not run with udev's watch off: /oem/.notes-first-reset holds '${reset:-nothing}'"
	on_vm sudo sh -c "'test ! -e /oem/01_reset.yaml && test ! -e /oem/.notes-first-reset.log'" ||
		fail "the first boot's reset left /oem/01_reset.yaml (a recovery boot would reset again) or its failure's log, or SSH failed"
	vm4=$(getent ahostsv4 "$ADDR" | awk 'NR == 1 {print $1}') # `getent hosts` gives IPv6 first
	[[ -n $vm4 ]] || fail "$ADDR has no IPv4 address"
}

step_firewall() {
	step "on the VM: the firewall lets SSH in from this host alone, and the front's ports; the time zone"
	on_vm sudo nft list table inet notes >"$WORK/nft.txt" 2>&1 || { cat "$WORK/nft.txt"; fail "the firewall has no table"; }
	grep -q 'hook input .*policy drop;' "$WORK/nft.txt" && grep -q "ip saddr $MIRROR_IP tcp dport 22 accept" "$WORK/nft.txt" &&
		grep -q 'tcp dport { 80, 443 } accept' "$WORK/nft.txt" && ! grep -qx '[[:space:]]*tcp dport 22 accept' "$WORK/nft.txt" ||
		{ cat "$WORK/nft.txt"; fail "the firewall is not the bundle's, with SSH from $MIRROR_IP and the front's ports"; }
	for a in "${HOST6[@]}"; do
		grep -q "ip6 saddr $a tcp dport 22 accept" "$WORK/nft.txt" || { cat "$WORK/nft.txt"; fail "the firewall does not let SSH in from $a"; }
	done
	on_vm cat /proc/cmdline | drained -qw 'stowage.e2e=1' || fail "the VM booted without the project's kernel argument (host.kernel_args)"
	on_vm tcpdump --version >/dev/null 2>&1 || fail "tcpdump (host.packages) is not on the VM"
	[[ $(on_vm readlink /etc/localtime) == */Europe/Paris && $(on_vm date +%Z) =~ ^CES?T$ ]] || fail "the VM is not in Europe/Paris's time zone"
}

step_listen() {
	step "on the VM: nothing listens beyond loopback but SSH, DHCP and the stack's ports, no account logs in with a password, root logs in by no password, no console autologin"
	on_vm sudo ss -tulpn >"$WORK/ss.txt" || fail "ss on the VM"
	# SSH, DHCP's clients, the front's ports (HTTP/3 among them) and the L4 route's: the purged
	# packages' services (rpcbind, snmpd, lldpd, iSCSI) and Kairos's agents listen nowhere.
	beyond_loopback "$WORK/ss.txt" tcp/22 tcp/80 tcp/443 udp/443 tcp/5432 udp/68 udp/546 ||
		{ cat "$WORK/ss.txt"; fail "the VM listens beyond loopback on more than SSH, DHCP and the stack's ports"; }
	! grep -E 'kairos-agent|edgevpn' "$WORK/ss.txt" || { cat "$WORK/ss.txt"; fail "a Kairos agent listens on the VM"; }
	# No extension image is merged over /usr or /etc: every unit of systemd-sysext and
	# systemd-confext but the initrd's is masked, the services among them.
	on_vm systemctl list-unit-files --no-legend "'systemd-sysext*'" "'systemd-confext*'" >"$WORK/exts.txt" || fail "systemctl list-unit-files on the VM"
	grep -q '^systemd-sysext\.service ' "$WORK/exts.txt" && grep -q '^systemd-confext\.service ' "$WORK/exts.txt" &&
		awk '$1 !~ /-initrd\.service$/ && $2 != "masked"' "$WORK/exts.txt" | lacks -q . ||
		{ cat "$WORK/exts.txt"; fail "a unit of systemd-sysext or systemd-confext is not masked on the VM"; }
	on_vm sudo passwd -S -a >"$WORK/passwd.txt" || fail "passwd -S on the VM"
	! awk '$2 == "P" {print; found = 1} END {exit !found}' "$WORK/passwd.txt" || fail "an account of the VM has a password"
	on_vm sudo sshd -T >"$WORK/sshd.txt" || fail "sshd -T on the VM"
	grep -qxE 'permitrootlogin (no|prohibit-password|without-password)' "$WORK/sshd.txt" && grep -qx 'passwordauthentication no' "$WORK/sshd.txt" ||
		{ grep -E '^(permitrootlogin|passwordauthentication) ' "$WORK/sshd.txt"; fail "sshd lets root or a password in"; }
	gettys=$(on_vm "systemctl cat serial-getty@ttyS0.service getty@tty1.service 2>/dev/null; true") || fail "systemctl cat of the consoles' gettys on the VM"
	# Both gettys printed, each by its template's file: one missing would hide its autologin.
	grep -qx '# /.*/serial-getty@\.service' <<<"$gettys" && grep -qx '# /.*/getty@\.service' <<<"$gettys" ||
		{ printf '%s\n' "$gettys"; fail "systemctl cat did not print both consoles' gettys: the search below would miss one"; }
	! grep -qi autologin <<<"$gettys" || fail "a console logs in by itself"
	# Docker's forward policy drops what no rule of its admits, for IPv4 and (--ipv6) IPv6.
	for t in iptables ip6tables; do
		[[ $(on_vm sudo $t -S FORWARD | awk 'NR == 1') == '-P FORWARD DROP' ]] || { on_vm sudo $t -S FORWARD; fail "$t's FORWARD policy is not DROP"; }
	done
	# /oem holds the boot's state alone: the user-data kept, GRUB's environment, the seed host key's
	# retirement, the first boot's pin of the one NIC to its MAC, the record of the first boot's
	# reset and the file system's lost+found; no other cloud-config lands there beside them.
	on_vm sudo ls -A /oem >"$WORK/oem.txt" || fail "ls /oem on the VM"
	! grep -vxE '95_userdata|96_notes-uplink-pinned\.yaml|grubenv|lost\+found|notes-seed-host-key\.retired|\.notes-first-reset' "$WORK/oem.txt" ||
		{ on_vm sudo ls -la /oem; fail "/oem holds more than the user-data, the NIC's pin, grubenv, the host key's retirement and the first reset's record"; }
}

step_tune() {
	step "on the VM: the boot tuned Docker's path (the release's default profile), and the containers as on the host"
	on_vm systemctl is-active notes-tune.service >/dev/null || { on_vm sudo journalctl -b -u notes-tune.service --no-pager | tail -30; fail "the tuning unit did not run"; }
	grep -q '^tune       default (release)$' "$WORK/status.txt" || { cat "$WORK/status.txt"; fail "status does not show the release's default profile"; }
	on_vm notes-stow tune --check >"$WORK/tune.txt" 2>&1 || { cat "$WORK/tune.txt"; fail "the VM's tune --check finds settings that differ"; }
	grep -q '^this host: .* the default profile$' "$WORK/tune.txt" && ! grep -q 'rmem_max' "$WORK/tune.txt" || { cat "$WORK/tune.txt"; fail "the VM's tune does not report the default profile alone"; }
	(($(on_vm cat /proc/sys/net/netfilter/nf_conntrack_max) > 65536)) || fail "the boot did not size the connection table"
	[[ $(on_vm cat /proc/sys/net/ipv4/tcp_congestion_control) != bbr ]] || fail "the default profile set BBR"
	on_vm test ! -e /etc/sysctl.d/60-stowage-net.conf || fail "the boot wrote a sysctl file"
	tuned=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	[[ $(on_vm sudo docker exec "$tuned" cat /proc/sys/net/core/somaxconn) == "$(on_vm cat /proc/sys/net/core/somaxconn)" ]] || fail "the api container's somaxconn is not the VM's"
	on_vm sudo docker inspect --format "'{{range .HostConfig.Ulimits}}{{.Name}} {{.Soft}} {{.Hard}}{{println}}{{end}}'" "$tuned" | drained -qE '^nofile 65536 [0-9]{6,}$' || fail "the api container is not given the VM's open files"
	on_vm sudo docker inspect --format "'{{json .HostConfig.LogConfig}}'" "$tuned" | drained -q '"max-size":"20m"' || fail "the api container's logs do not rotate on the default profile"

	resolv_ok "first boot"
}

step_retune() {
	step "the operator raises the VM to the network profile: a re-run tunes it at once, and the containers with it"
	on_vm sudo notes-stow install --no-input --tune-profile network >"$WORK/retune.txt" 2>&1 || { cat "$WORK/retune.txt"; fail "the re-run with --tune-profile network"; }
	grep -q 'tuning: the network profile, the operator' "$WORK/retune.txt" && grep -q 'tuned by the network profile' "$WORK/retune.txt" || { cat "$WORK/retune.txt"; fail "the re-run did not tune the VM"; }
	[[ $(on_vm cat /proc/sys/net/ipv4/tcp_congestion_control) == bbr && $(on_vm cat /proc/sys/net/core/default_qdisc) == fq ]] || fail "the re-run did not set BBR and fq"
	(($(on_vm cat /proc/sys/net/core/rmem_max) >= 16777216 && $(on_vm cat /proc/sys/net/core/netdev_budget) >= 600)) || {
		on_vm sudo sysctl net.core.rmem_max net.core.netdev_budget
		fail "the re-run did not give the network profile's ceilings"
	}
	[[ $(on_vm cat /proc/sys/net/ipv4/ip_local_port_range | awk '{print $1}') == 10000 ]] || fail "the network profile's local ports do not start at 10000"
	on_vm notes-stow status | drained -q '^tune       network (operator)$' || fail "status does not show the operator's network profile"
	tuned=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	[[ $(on_vm sudo docker exec "$tuned" cat /proc/sys/net/ipv4/tcp_rmem | awk '{print $3}') -ge 16777216 && $(on_vm sudo docker exec "$tuned" cat /proc/sys/net/ipv4/tcp_tw_reuse) == 1 ]] ||
		fail "the api container's settings are not the network profile's"
}

step_l4() {
	step "on the VM: the L4 route's port, open to its allowlist's sources alone (this host, over IPv4)"
	on_vm sudo nft list table inet notes >"$WORK/nft.txt" 2>&1 || { cat "$WORK/nft.txt"; fail "the firewall has no table"; }
	grep -q "tcp dport 5432 ip saddr $MIRROR_IP accept" "$WORK/nft.txt" && grep -qE 'iifname "br-\*" tcp dport (\{ )?5432( \})? accept' "$WORK/nft.txt" &&
		! grep -q 'ct original proto-dst' "$WORK/nft.txt" ||
		{ cat "$WORK/nft.txt"; fail "the firewall does not open the L4 route's port to $MIRROR_IP and the stack's bridges alone"; }
	on_vm test ! -e /usr/local/notes/nftables.d/notes-l4.nft || fail "the forward chain's allowlists are written"
	[[ $(on_vm sudo docker inspect --format "'{{.HostConfig.NetworkMode}}'" "$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=postgres)") == host ]] ||
		fail "the L4 route's service (postgres) is not on the host's network"
	reach "$vm4" 5432 || { on_vm sudo nft list chain inet notes input; on_vm sudo ss -ltn; fail "the L4 route's port ($vm4:5432) is not reachable from this host ($MIRROR_IP), which its allowlist holds"; }
}

step_app_socket() {
	step "on the VM: the api service reaches the host daemon's app socket with the api's own token"
	on_vm sudo cat /usr/local/notes/.env >"$WORK/vm.env"
	host_token=$(sed -n "s/^STOWAGE_HOST_TOKEN_API='\{0,1\}\([0-9a-f]*\).*/\1/p" "$WORK/vm.env")
	[[ ${#host_token} == 64 ]] || fail "no host token recorded on the VM"
	app_get() { on_vm curl -s -o /dev/null -w '%{http_code}' --unix-socket /run/notes/app/app.sock "$@" http://host/v1/status; }
	[[ $(app_get) == 401 ]] || fail "the app socket answered without the token"
	[[ $(app_get -H "'Authorization: Bearer $host_token'") == 200 ]] || fail "the app socket refused the api's token"
	[[ $(on_vm curl -s -o /dev/null -w '%{http_code}' --unix-socket /run/notes/app/app.sock -X POST -d "'{}'" -H "'Authorization: Bearer $host_token'" http://host/v1/secrets/export) == 403 ]] ||
		fail "the app socket serves secrets export"
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	on_vm sudo docker inspect --format "'{{range .Mounts}}{{.Source}}:{{.Destination}}:{{.RW}}{{println}}{{end}}'" "$api" |
		drained -qx '/run/notes/app:/run/stowage-host:false' || fail "the api service does not mount the app directory read-only"
}

step_mirror_login() {
	step "on the VM: the install reads the mirror, whose CA the VM trusts, with the login given over SSH"
	on_vm sudo cat /usr/local/notes/.env >"$WORK/vm.env" || fail "reading the VM's .env"
	grep -qx "STOWAGE_REGISTRY='$SITE'" "$WORK/vm.env" || fail "the install does not record the mirror"
	# TLS holds (000 would be a certificate refused), and the mirror asks for a sign-in.
	code=$(on_vm curl -s -o /dev/null -w '%{http_code}' "https://$MIRROR/v2/") || true
	[[ $code == 401 ]] || fail "the VM's anonymous read of the mirror answered $code, not 401 (000: the VM does not trust the mirror's CA)"
	code=$(curl -s -o /dev/null -w '%{http_code}' --cacert "$MIRROR_CA" "https://$MIRROR/v2/site/$NAME/$NAME-release/tags/list") || true
	[[ $code == 401 ]] || fail "an anonymous read of the mirror's release repository answered $code, not 401"
	on_vm "${SHORT}-stow" status --json >"$WORK/login-status.json" || fail "status --json"
	jq -e --arg h "$MIRROR" '.registry_login == $h and (has("registry_login_error") | not)' "$WORK/login-status.json" >/dev/null ||
		{ cat "$WORK/login-status.json"; fail "status --json does not say the VM holds a login for $MIRROR"; }
	[[ $(on_vm sudo stat -c %a "/usr/local/$NAME.registry-login.json") == 600 ]] || fail "the login file on the VM is not root's alone"
	auth=$(printf 'vm:%s' "$MIRROR_VM_TOKEN" | base64 -w0)
	for v in "$MIRROR_VM_TOKEN" "$auth"; do
		! grep -rqF -- "$v" "$STATE" "$XDG_STATE_HOME" "$WORK/login-status.json" || fail "the mirror's login is in the VM's root, seed, state or status"
	done
	not_on_vm "$MIRROR_VM_TOKEN" /oem
}

step_disk() {
	step "the disk: the app's 16 GiB on the persistent partition, Kairos's partitions beside it"
	size=$(on_vm "df -BG --output=size /usr/local | tail -1" | tr -dc 0-9)
	((size >= 15)) || { on_vm "df -h; lsblk" || true; fail "/usr/local holds ${size}G, not the app's 16 GiB"; }
}

step_seed() {
	step "vm seed --json from the mirror: a new VM's first-boot material, no VM made; a secret input given to it is refused"
	# shellcheck disable=SC2054 # --domains takes its routes comma-separated
	SEED=(--platform truenas --hostname "$H-seed" --user ops --ssh-key "$KEY.pub" --tls internal --domains app=app.notes.test,api=api.notes.test
		--set ADMIN_EMAIL=seed@notes.test --set "DB_SOURCES=$MIRROR_IP/32" --registry "$SITE" --registry-ca "$MIRROR_CA")
	DOCKER_CONFIG=$MIRROR_CONFIG "$CTL" vm seed --json "${SEED[@]}" >"$WORK/seed.json" 2>"$WORK/seed.log" || { cat "$WORK/seed.log"; fail "vm seed --json"; }
	# The project's one secret input is optional: no required secret input waits, so waiting is left out.
	jq -se --arg site "$SITE" 'length == 1 and (.[0] | .format == 2 and .platform == "truenas" and
		(.user_data | startswith("#cloud-config") and contains("seed@notes.test")) and
		(.host_keys | length == 1 and .[0].type == "ecdsa-sha2-nistp384" and (.[0].known_hosts_line | startswith("vm-seed-host-key ecdsa-sha2-nistp384 ")) and (.[0].fingerprint | startswith("SHA256:"))) and
		(.host_key_private | startswith("-----BEGIN OPENSSH PRIVATE KEY-----")) and
		.disk.truenas.format == "qcow2" and (.disk.truenas.image | startswith($site + "/notes-disk@sha256:")) and (has("waiting") | not))' "$WORK/seed.json" >/dev/null ||
		{ jq 'del(.host_key_private, .user_data)' "$WORK/seed.json"; fail "vm seed --json is not the first-boot material of a truenas VM from the mirror"; }
	[[ ! -e $XDG_STATE_HOME/$NAME/vms/$H-seed ]] || fail "vm seed wrote a VM's state"
	# Its known_hosts line, its fingerprint and its private key are the same key.
	jq -r '.host_keys[0].known_hosts_line' "$WORK/seed.json" >"$WORK/seed.known_hosts"
	(umask 077; jq -r .host_key_private "$WORK/seed.json" >"$WORK/seed.key")
	[[ $(ssh-keygen -lf "$WORK/seed.known_hosts" | awk '{print $2}') == "$(jq -r '.host_keys[0].fingerprint' "$WORK/seed.json")" ]] ||
		{ ssh-keygen -lf "$WORK/seed.known_hosts"; fail "the seed's fingerprint is not its known_hosts line's"; }
	[[ $(ssh-keygen -y -f "$WORK/seed.key" | awk '{print $1, $2}') == "$(awk '{print $2, $3}' "$WORK/seed.known_hosts")" ]] || fail "the seed's private key is not its known_hosts line's"
	rm -f "$WORK/seed.key"
	seed_token=$(token)
	rc=0; DOCKER_CONFIG=$MIRROR_CONFIG "$CTL" vm seed --json "${SEED[@]}" --set "DEPLOY_TOKEN=$seed_token" >"$WORK/seed2.json" 2>"$WORK/seed2.log" || rc=$?
	[[ $rc == 3 ]] && grep -q 'DEPLOY_TOKEN: a seed carries no secret input' "$WORK/seed2.log" &&
		jq -e '.refused.reason | startswith("DEPLOY_TOKEN: a seed carries no secret input")' "$WORK/seed2.json" >/dev/null ||
		{ cat "$WORK/seed2.log" "$WORK/seed2.json"; fail "vm seed given a secret input exited $rc, not 3 naming it, its refusal one JSON object on standard output"; }
	! grep -qF -- "$seed_token" "$WORK/seed2.json" "$WORK/seed2.log" "$WORK/seed.json" || fail "the secret input given to vm seed reached its output"
}

step_audit() {
	step "audit off the VM: the operator's notes-stow reads the VM's release's SBOMs from the mirror, by its version alone, and scans them; --os the VM's OS alone"
	grype_db
	scanner_fresh "$SITE"
	DOCKER_CONFIG=$MIRROR_CONFIG "$CTL" audit --version 1.0.0 --channel beta --registry "$SITE" --registry-ca "$MIRROR_CA" --db "$GRYPE_DB" --json >"$WORK/audit-run.json" 2>"$WORK/audit-run.log" ||
		{ cat "$WORK/audit-run.log" "$WORK/audit-run.json"; fail "audit of the VM's release"; }
	[[ $(jq '[.subjects[] | select(.error)] | length' "$WORK/audit-run.json") == 0 && $(jq '[.subjects[] | select(.name == "os" or (.name | startswith("disk-")))] | length' "$WORK/audit-run.json") == 0 &&
		$(jq '[.subjects[] | select(.name == "installer")] | length' "$WORK/audit-run.json") -ge 1 ]] ||
		{ cat "$WORK/audit-run.json"; fail "the audit without --os read the VM's OS, or not every other artifact"; }
	grep -q "pulling $SITE/notes-audit@" "$WORK/audit-run.log" || { cat "$WORK/audit-run.log"; fail "the scanner was not pulled from the mirror"; }
	DOCKER_CONFIG=$MIRROR_CONFIG "$CTL" audit --os --version 1.0.0 --channel beta --registry "$SITE" --registry-ca "$MIRROR_CA" --db "$GRYPE_DB" --json >"$WORK/audit.json" 2>"$WORK/audit.log" ||
		{ cat "$WORK/audit.log" "$WORK/audit.json"; fail "audit --os of the VM's release"; }
	[[ $(jq '[.subjects[] | select(.error)] | length' "$WORK/audit.json") == 0 && $(jq '[.subjects[] | select(.name == "os" or .name == "disk-qcow2")] | length' "$WORK/audit.json") == 2 &&
		$(jq '.subjects | length' "$WORK/audit.json") == 2 ]] ||
		{ cat "$WORK/audit.json"; fail "audit --os did not read the VM's OS alone"; }
	# The mirror carries the qcow2 disk alone: the raw one is left out, not failed.
	grep -q "^disk-raw sha256:[0-9a-f]* is not in $SITE (a mirror carries the shapes and the disk formats its export named): not read$" "$WORK/audit.log" ||
		{ cat "$WORK/audit.log"; fail "the raw disk the mirror lacks was not left out"; }
	DOCKER_CONFIG=$MIRROR_CONFIG "$CTL" sbom export --version 1.0.0 --channel beta --registry "$SITE" --registry-ca "$MIRROR_CA" "$WORK/sbom" >"$WORK/sbom.txt" 2>&1 || { cat "$WORK/sbom.txt"; fail "sbom export"; }
	jq -e '[.artifacts[] | select(.file)] | length > 0 and all(.[]; .error == null)' "$WORK/sbom/index.json" >/dev/null &&
		jq -e '.spdxVersion' "$WORK/sbom/os.spdx.json" >/dev/null || { cat "$WORK/sbom/index.json"; fail "the exported SBOMs"; }
	# The kernel is its distribution's packages: no SBOM lists it by upstream's version, nor its
	# modules (syft's SPDX IDs carry the package type: linux-kernel, linux-kernel-module).
	jq -e '[.packages[] | select(.name == "linux-kernel" or (.SPDXID | test("^SPDXRef-Package-linux-kernel")))] | length == 0' "$WORK/sbom/os.spdx.json" >/dev/null ||
		fail "the OS bundle's SBOM lists the kernel itself"
	! on_vm 'sudo test -e /usr/local/notes/.stowage-grype' || fail "the VM holds a scanner's database"
}

step_front() {
	step "the front serves HTTPS from the VM"
	ip=$(getent hosts "$ADDR" | awk 'NR == 1 {print $1}')
	code=$(curl -sk -o /dev/null -w '%{http_code}' --resolve "app.notes.test:443:$ip" https://app.notes.test/)
	[[ $code =~ ^[23] ]] || fail "https://app.notes.test/ on the VM answered $code"
}

step_kits() {
	step "vm kit on the VM over the pinned SSH, through the daemon: the kit written here, taken by vm kit take, by a Docker install and by a release on Kubernetes; Docker's by the VM; vm kit check"
	VMREACH=(--user ops --ssh-key "$KEY.pub" --host "$ADDR")
	VMKIT=("${VMREACH[@]}" --known-hosts-line "$VMLINE")
	"$CTL" vm kit create "$H" second-site --name site-2 --set SITE_ADMIN=second@notes.test -o "$OP/vm.kit" --no-input "${VMKIT[@]}" >"$WORK/kit.log" 2>&1 || { cat "$WORK/kit.log"; fail "vm kit create"; }
	code=$(sed -n 's/^code  //p' "$WORK/kit.log")
	[[ -n $code && -s $OP/vm.kit ]] || { cat "$WORK/kit.log"; fail "vm kit create wrote no kit or printed no code"; }
	[[ $(stat -c %a "$OP/vm.kit") == 600 ]] || fail "the kit is not 0600"
	(umask 077; printf '%s\n' "$code" >"$OP/vm.code")
	not_on_vm "$code" /tmp
	not_on_vm "$code" /home/ops
	"$CTL" vm kit take "$H" "$OP/vm.kit" --kit-code-file "$OP/vm.code" --no-input "${VMKIT[@]}" >"$WORK/kit-take.log" 2>&1 || { cat "$WORK/kit-take.log"; fail "vm kit take"; }
	grep -qF 'changing ADMIN_EMAIL: ' "$WORK/kit-take.log" || { cat "$WORK/kit-take.log"; fail "the change was not logged"; }
	"$CTL" vm kit check "$H" second-site site-2 "${VMKIT[@]}" | drained -q 'proven$' || fail "vm kit check of a site"
	# --known-hosts-line of another key is refused by ssh before it logs in.
	ssh-keygen -q -t ed25519 -N '' -C '' -f "$WORK/wrong-host-key" || fail "ssh-keygen"
	rc=0; "$CTL" vm kit check "$H" second-site site-2 "${VMREACH[@]}" --known-hosts-line "$ADDR $(awk '{print $1, $2}' "$WORK/wrong-host-key.pub")" >"$WORK/kit-wrong.txt" 2>"$WORK/kit-wrong.log" || rc=$?
	[[ $rc != 0 ]] && ! grep -q 'proven$' "$WORK/kit-wrong.txt" && grep -q 'Host key verification failed' "$WORK/kit-wrong.log" ||
		{ cat "$WORK/kit-wrong.txt" "$WORK/kit-wrong.log"; fail "vm kit check with another key's --known-hosts-line exited $rc, not refused by ssh's host key check"; }
	# The VM's other keys host-key lists are served too: a verb pinned to its ed25519 key reaches
	# the VM; and the ECDSA key sshd serves is the P-384 one, never a P-256 one.
	VMLINEED=$(jq -r '.host_keys[] | select(.type == "ssh-ed25519") | .known_hosts_line' "$STATE/host-key.json")
	[[ $VMLINEED == "$ADDR ssh-ed25519 "* ]] || { cat "$STATE/host-key.json"; fail "vm host-key listed no ed25519 host key"; }
	"$CTL" vm kit check "$H" second-site site-2 "${VMREACH[@]}" --known-hosts-line "$VMLINEED" | drained -q 'proven$' || fail "vm kit check pinned to the VM's ed25519 host key"
	ssh-keyscan -t ecdsa "$ADDR" 2>/dev/null >"$WORK/keyscan.txt"
	awk '{print $2}' "$WORK/keyscan.txt" | drained -qx ecdsa-sha2-nistp384 && awk '{print $2}' "$WORK/keyscan.txt" | lacks -q nistp256 ||
		{ cat "$WORK/keyscan.txt"; fail "the VM's sshd serves no P-384 ECDSA host key, or a P-256 one"; }
	rc=0; "$CTL" vm kit check "$H" second-site site-unknown "${VMKIT[@]}" >/dev/null 2>&1 || rc=$?
	[[ $rc == 2 ]] || fail "vm kit check of an unknown site exited $rc, not 2"
	"${DOCKER_CTL[@]}" --dir "$D" --no-input --kit "$OP/vm.kit" --kit-code-file "$OP/vm.code" >"$WORK/kit-vm-docker.log" 2>&1 || { cat "$WORK/kit-vm-docker.log"; stack_logs >&2; fail "--kit of the VM's kit on Docker"; }
	grep -q "^ADMIN_EMAIL='second@notes.test'\$" "$D/.env" || fail "the VM's kit did not replace Docker's recorded input"
	ctl v1.sh k8s upgrade --kit vm.kit --kit-code-file vm.code --no-input --timeout 5m >"$WORK/kit-vm-k8s.log" 2>&1 || { cat "$WORK/kit-vm-k8s.log"; cluster_logs >&2; fail "k8s upgrade --kit of the VM's kit"; }
	[[ $(kubectl get -n "$NS" secret notes-stowage -o jsonpath='{.data.ADMIN_EMAIL}' | base64 -d) == second@notes.test ]] || fail "the VM's kit did not replace Kubernetes's recorded input"
	"$CTL" vm kit take "$H" "$WORK/docker.kit" --kit-code-file "$WORK/docker.code" --no-input "${VMKIT[@]}" >"$WORK/kit-docker-vm.log" 2>&1 || { cat "$WORK/kit-docker-vm.log"; fail "vm kit take of Docker's kit"; }
	on_vm sudo cat /usr/local/notes/.env >"$WORK/vm-docker.env" || fail "reading the VM's .env"
	grep -qx "ADMIN_EMAIL='\{0,1\}from-docker@notes.test'\{0,1\}" "$WORK/vm-docker.env" || fail "Docker's kit did not replace the VM's recorded input"
	beside_gone
}

step_reset_db() {
	step "reset-db on the VM: the data wiped and provisioned again, without a reboot"
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	on_vm sudo docker exec "$api" touch /data/uploads/marker || fail "no marker written in the uploads volume"
	pw=$(on_vm sudo grep '^ADMIN_PASSWORD=' /usr/local/notes/provision.env) || fail "the VM's install recorded no ADMIN_PASSWORD"
	boot=$(boot_id)
	on_vm sudo notes-stow reset-db --yes >"$WORK/reset.txt" 2>&1 || { cat "$WORK/reset.txt"; fail "reset-db"; }
	grep -q 'deleting the volume ' "$WORK/reset.txt" || { cat "$WORK/reset.txt"; fail "reset-db deleted no volume"; }
	[[ $(boot_id) == "$boot" ]] || fail "reset-db rebooted the VM"
	healthy_postgres "after reset-db"
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	if on_vm sudo docker exec "$api" test -e /data/uploads/marker; then fail "the uploads volume was not wiped"; fi
	[[ $(on_vm sudo grep '^ADMIN_PASSWORD=' /usr/local/notes/provision.env) != "$pw" ]] || fail "the provision hook was given what it returned before the reset"
}

step_backups() {
	step "backups on the VM: set over SSH, the timer on their schedule; one taken now to a WebDAV server on this host, decrypted with the key"
	age_key
	start_dav "$MIRROR_IP"
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	on_vm sudo notes-stow backup config --destination dav:backups --rclone-config - --recipient "$AGE_RECIPIENT" --schedule "'*-*-* 04:30:00 UTC'" \
		<"$DAV_CONF" >"$WORK/backup-config.txt" 2>&1 || { cat "$WORK/backup-config.txt"; fail "backup config"; }
	on_vm systemctl show notes-backup.timer --property TimersCalendar --value | drained -q '04:30:00' || fail "the timer does not take the schedule"
	pg=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=postgres)
	# Partitioned, with a key: the restore brings it back whole, its partition's inherited key with it.
	on_vm sudo docker exec "$pg" psql -U notes -d notes -c "'CREATE TABLE e2e_backup (n int PRIMARY KEY) PARTITION BY RANGE (n); CREATE TABLE e2e_backup_all PARTITION OF e2e_backup DEFAULT; INSERT INTO e2e_backup VALUES (1)'" >/dev/null || fail "a table to back up"
	on_vm sudo docker exec "$api" sh -c "'echo at-the-backup >/data/uploads/e2e.txt'" || fail "a file to back up in the uploads volume"
	on_vm sudo notes-stow backup run >"$WORK/backup-run.txt" 2>&1 || { cat "$WORK/backup-run.txt"; fail "backup run"; }
	backups=("$WORK"/dav/backups/notes-full-*-1.0.0-r1.pgdump.age)
	[[ ${#backups[@]} == 1 && -s ${backups[0]} ]] || { ls -la "$WORK/dav/backups"; fail "no backup in the destination"; }
	check_backup "${backups[0]}" "$PG" e2e_backup_all
	# The listing is read whole before it is searched: grep -q ending at its match could stop tar
	# with SIGPIPE, failing the pipeline under pipefail.
	listing=$("$BIN/age" -d -i "$AGE_KEY" "${backups[0]%.pgdump.age}.uploads.tar.age" | tar -t) || fail "the uploads volume's archive does not decrypt and list"
	grep -qx './e2e.txt' <<<"$listing" || fail "the backup holds no archive of the uploads volume"
	on_vm notes-stow backup status | drained -q "^last  .*${backups[0]##*/}" || fail "backup status does not show the backup"
}

step_restore() {
	step "restore on the VM: the backup loaded back over newer data; the secrets exported, encrypted to the operator's key"
	on_vm sudo docker exec "$pg" psql -U notes -d notes -c "'INSERT INTO e2e_backup VALUES (2)'" >/dev/null || fail "a row after the backup"
	on_vm sudo docker exec "$api" sh -c "'echo since >/data/uploads/e2e.txt && echo later >/data/uploads/later.txt'" || fail "files after the backup"
	on_vm sudo notes-stow restore "${backups[0]##*/}" --yes <"$AGE_KEY" >"$WORK/restore.txt" 2>&1 || { cat "$WORK/restore.txt"; fail "restore"; }
	grep -q "restored ${backups[0]##*/}" "$WORK/restore.txt" || { cat "$WORK/restore.txt"; fail "restore did not say it restored"; }
	healthy_postgres "after restore"
	pg=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=postgres)
	[[ $(on_vm sudo docker exec "$pg" psql -U notes -d notes -Atc "'SELECT count(*) FROM e2e_backup'") == 1 ]] || fail "the restore did not bring the backup's data back"
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	[[ $(on_vm sudo docker exec "$api" sh -c "'cat /data/uploads/e2e.txt; stat -c %u /data/uploads/e2e.txt; test -e /data/uploads/later.txt || echo gone'") == $'at-the-backup\n1000\ngone' ]] ||
		{ on_vm sudo docker exec "$api" ls -lan /data/uploads; fail "the restore did not bring the uploads volume back as it was"; }
	# A backup cut short (named as one, a later time): its restore fails and the data stays as it was.
	cut=${backups[0]##*/}; cut=${cut/-full-????????T??????Z-/-full-29991231T235959Z-}
	head -c $(($(stat -c %s "${backups[0]}") / 2)) "${backups[0]}" >"$WORK/cut.pgdump.age"
	# The cut dump and its archive whole beside it, sent through the server, whose listing a file
	# written behind its back reaches only once its directory cache expires.
	dav_rclone() { docker run --rm --network host --user "$(id -u):$(id -g)" -v "$WORK:$WORK" "$RCLONE" --config "$DAV_CONF" "$@"; }
	dav_rclone copyto "$WORK/cut.pgdump.age" "dav:backups/$cut" || fail "the cut backup's dump"
	dav_rclone copyto "${backups[0]%.pgdump.age}.uploads.tar.age" "dav:backups/${cut%.pgdump.age}.uploads.tar.age" || fail "the cut backup's archive"
	on_vm sudo docker exec "$pg" psql -U notes -d notes -c "'INSERT INTO e2e_backup VALUES (3)'" >/dev/null || fail "a row before the restore cut short"
	on_vm sudo docker exec "$api" touch /data/uploads/since-cut || fail "a file before the restore cut short"
	# No backup of this install uploaded it: refused before anything stops, unless --unrecorded.
	if on_vm sudo notes-stow restore "$cut" --yes <"$AGE_KEY" >"$WORK/restore-unrecorded.txt" 2>&1; then cat "$WORK/restore-unrecorded.txt"; fail "a backup this install did not record restored"; fi
	grep -q 'this install recorded no digest of it' "$WORK/restore-unrecorded.txt" || { cat "$WORK/restore-unrecorded.txt"; fail "a backup this install did not record was not refused as unrecorded"; }
	if on_vm sudo notes-stow restore "$cut" --unrecorded --yes <"$AGE_KEY" >"$WORK/restore-cut.txt" 2>&1; then cat "$WORK/restore-cut.txt"; fail "a backup cut short restored"; fi
	grep -q 'the database is as it was' "$WORK/restore-cut.txt" || { cat "$WORK/restore-cut.txt"; fail "the restore cut short did not fail loading the dump"; }
	healthy_postgres "after the restore cut short"
	pg=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=postgres)
	[[ $(on_vm sudo docker exec "$pg" psql -U notes -d notes -Atc "'SELECT count(*) FROM e2e_backup'") == 2 ]] || fail "the restore cut short changed the data"
	[[ $(on_vm sudo docker exec "$pg" psql -U notes -d postgres -Atc "\"SELECT count(*) FROM pg_database WHERE datname LIKE 'notes_stowage%'\"") == 0 ]] || fail "the restore cut short left its database"
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	[[ $(on_vm sudo docker exec "$api" sh -c "'cat /data/uploads/e2e.txt; ls -A /data/uploads | grep -c -e since-cut -e stowage'") == $'at-the-backup\n1' ]] || fail "the restore cut short changed the uploads volume, or left its staging"
	rm -f "$WORK/dav/backups/$cut"
	dav_rclone deletefile "dav:backups/${cut%.pgdump.age}.uploads.tar.age" || fail "removing the cut backup's archive"
	on_vm notes-stow secrets export --recipient "$AGE_RECIPIENT" -o - >"$WORK/secrets.age" 2>"$WORK/secrets.log" || { cat "$WORK/secrets.log"; fail "secrets export"; }
	"$BIN/age" -d -i "$AGE_KEY" "$WORK/secrets.age" >"$WORK/secrets.yaml" || fail "the exported secrets do not decrypt with the key"
	on_vm sudo cat /usr/local/notes/.env >"$WORK/vm.env" || fail "reading the VM's .env"
	host_token=$(sed -n "s/^STOWAGE_HOST_TOKEN_API='\{0,1\}\([0-9a-f]*\).*/\1/p" "$WORK/vm.env")
	[[ ${#host_token} == 64 ]] || fail "no host token recorded on the VM: the search below would find nothing"
	grep -qx 'project: notes' "$WORK/secrets.yaml" && grep -q "$host_token" "$WORK/secrets.yaml" || fail "the exported secrets are not the install's"
	rm -f "$WORK/secrets.yaml"
}

step_allow() {
	step "a re-run on the VM changes the L4 route's allowlist: this host is refused"
	on_vm sudo notes-stow install --no-input --set DB_SOURCES=192.0.2.1/32 >"$WORK/allow.txt" 2>&1 || { cat "$WORK/allow.txt"; fail "the re-run changing DB_SOURCES"; }
	! reach "$vm4" 5432 || fail "the L4 route's port still answers this host, which its allowlist no longer holds"
}

step_sshallow() {
	step "ssh-allow on the VM: a source added, confirmed over a new connection; a list leaving this host out shuts it out until its window ends, then the list before it is back"
	on_vm notes-stow ssh-allow --json >"$WORK/ssh-allow.json" 2>"$WORK/ssh-allow.err" && jq -e --arg a "$MIRROR_IP/32" '.from == "cloud-config" and (.sources | index($a))' "$WORK/ssh-allow.json" >/dev/null ||
		{ cat "$WORK/ssh-allow.json" "$WORK/ssh-allow.err"; fail "ssh-allow does not show the seed's sources"; }
	local allow=$MIRROR_IP/32 a
	for a in "${HOST6[@]}"; do allow+=",$a/128"; done
	on_vm notes-stow ssh-allow set "$allow,192.0.2.0/24" --revert-secs 30 --json >"$WORK/ssh-set.json" 2>"$WORK/ssh-set.err" && jq -e '.pending.secs_left > 0' "$WORK/ssh-set.json" >/dev/null ||
		{ cat "$WORK/ssh-set.json" "$WORK/ssh-set.err"; fail "ssh-allow set"; }
	# Each on_vm is a new connection: the confirmation proves the new list lets this host in.
	on_vm notes-stow ssh-allow confirm --json >"$WORK/ssh-confirm.json" 2>"$WORK/ssh-confirm.err" && jq -e '.from == "set" and .pending == null' "$WORK/ssh-confirm.json" >/dev/null ||
		{ cat "$WORK/ssh-confirm.json" "$WORK/ssh-confirm.err"; fail "ssh-allow confirm"; }
	on_vm sudo nft list chain inet notes input | drained -q 'ip saddr 192.0.2.0/24 tcp dport 22 accept' || fail "the firewall does not hold the source ssh-allow set added"
	# A list leaving this host out: the session that sets it stays, a new one is refused, and the
	# window's end brings the confirmed list back.
	on_vm notes-stow ssh-allow set 192.0.2.0/24 --revert-secs 30 >"$WORK/ssh-out.txt" 2>&1 || { cat "$WORK/ssh-out.txt"; fail "ssh-allow set leaving this host out"; }
	! on_vm true 2>/dev/null || fail "a new SSH connection from this host is let in by a list without it"
	local end=$((SECONDS + 90))
	until on_vm true 2>/dev/null; do ((SECONDS < end)) || fail "SSH never let this host in again after the window"; sleep 5; done
	on_vm notes-stow ssh-allow --json >"$WORK/ssh-back.json" 2>"$WORK/ssh-back.err" && jq -e --arg a "$MIRROR_IP/32" '.from == "set" and .pending == null and (.sources | index($a)) and (.sources | index("192.0.2.0/24"))' "$WORK/ssh-back.json" >/dev/null ||
		{ cat "$WORK/ssh-back.json" "$WORK/ssh-back.err"; fail "the window's end did not bring the confirmed list back"; }
}

step_upgrade() {
	step "ship beta 1.0.1, which names a second NIC and adds a required secret input, carry it through the mirror; the VM upgrades from it, given that input, and its health gate keeps it"
	sed -i 's/^    uplink: { primary: true, reason: "the default route'"'"'s" }$/&\n    edge: { mtu: 1400, reason: "a NIC the root attaches" }/' "$P/stowage.yaml"
	grep -q '^    edge: ' "$P/stowage.yaml" || fail "no edge NIC in the project"
	sed -i 's/^  - { key: ADMIN_EMAIL, prompt: "Administrator email", required: true }$/&\n  - { key: RELAY_TOKEN, prompt: "Relay token", secret: true, required: true }/' "$P/stowage.yaml"
	grep -q '^  - { key: RELAY_TOKEN, ' "$P/stowage.yaml" || fail "no RELAY_TOKEN input in the project"
	release 1.0.1
	on_vm notes-stow updates >"$WORK/updates.txt" 2>&1 || { cat "$WORK/updates.txt"; fail "updates"; }
	grep -q '1.0.1 (revision 1) on beta' "$WORK/updates.txt" || { cat "$WORK/updates.txt"; fail "updates does not offer 1.0.1 from the mirror"; }
	# Without the input 1.0.1 adds, the host daemon refuses the upgrade as the boot into it would,
	# naming the flag that gives it; with an input 1.0.1 does not add, too.
	# A host daemon of an earlier Stowage (E2E_VM_FROM) leaves that judgement to the boot into the
	# release, naming what its own rules would refuse, and its dry run passes.
	local code=0 refuse=3
	[[ -z ${E2E_VM_FROM:-} ]] || refuse=0
	on_vm sudo notes-stow upgrade --dry-run >"$WORK/upgrade-dry.txt" 2>&1 || code=$?
	[[ $code == "$refuse" ]] && grep -q 'missing required input(s) the release adds, which the upgrade did not give: RELAY_TOKEN' "$WORK/upgrade-dry.txt" && grep -q 'sudo notes-stow upgrade --version 1.0.1 --set KEY=VALUE' "$WORK/upgrade-dry.txt" ||
		{ cat "$WORK/upgrade-dry.txt"; fail "a dry run without the input 1.0.1 adds is not refused (exit $code), naming upgrade --set"; }
	[[ -z ${E2E_VM_FROM:-} ]] || grep -q "not checked here: beta-1.0.1 was published by Stowage $this_ver, and the host daemon is Stowage $from_ver's" "$WORK/upgrade-dry.txt" ||
		{ cat "$WORK/upgrade-dry.txt"; fail "Stowage $from_ver's host daemon does not leave 1.0.1's inputs to the boot into it"; }
	code=0
	on_vm sudo notes-stow upgrade --dry-run --set RELAY_TOKEN=x --set NOT_AN_INPUT=x >"$WORK/upgrade-dry.txt" 2>&1 || code=$?
	[[ $code == "$refuse" ]] && grep -qE 'no input this release adds is named NOT_AN_INPUT \(it adds: ([A-Z_]+, )*RELAY_TOKEN[,)]' "$WORK/upgrade-dry.txt" ||
		{ cat "$WORK/upgrade-dry.txt"; fail "a dry run giving an input 1.0.1 does not add is not refused (exit $code)"; }
	# The backup first is kept on the host (no destination), as a tool pulling backups over SSH has it.
	on_vm sudo notes-stow backup config --keep-local 2 >"$WORK/keep-config.txt" 2>&1 || { cat "$WORK/keep-config.txt"; fail "backup config --keep-local"; }
	local relay=relay-$RANDOM$RANDOM
	printf 'RELAY_TOKEN: %s\n' "$relay" | on_vm "umask 077; cat >/tmp/relay.yaml" || fail "writing the answers file on the VM"
	# An earlier bundle's files in Kairos's persistent /etc, as it shipped them (its units, the links
	# enabling them, their drop-ins, the SR-IOV network, the SSH settings): the boot into 1.0.1 parks
	# each one, and systemd runs the image's units.
	on_vm sudo sh -c "'set -e; cd /usr/lib/systemd/system
		for u in notes*.service notes*.timer; do cp \$u /etc/systemd/system/; echo /etc/systemd/system/\$u; done
		for l in multi-user.target.wants/notes*; do ln -s /etc/systemd/system/\${l#*/} /etc/systemd/system/\$l; echo /etc/systemd/system/\$l; done
		for d in ssh.service.d ssh.socket.d; do mkdir -p /etc/systemd/system/\$d; cp \$d/10-notes-live.conf /etc/systemd/system/\$d/; echo /etc/systemd/system/\$d/10-notes-live.conf; done
		mkdir -p /etc/systemd/system/docker.service.d; cp docker.service.d/10-notes-after-nftables.conf /etc/systemd/system/docker.service.d/after-nftables.conf
		echo /etc/systemd/system/docker.service.d/after-nftables.conf
		cp /usr/lib/systemd/network/00-notes-sriov.network /etc/systemd/network/; echo /etc/systemd/network/00-notes-sriov.network
		cp /usr/lib/notes/sshd_config.d/10-notes.conf /etc/ssh/sshd_config.d/; echo /etc/ssh/sshd_config.d/10-notes.conf'" >"$WORK/earlier-bundle.txt" ||
		fail "planting an earlier bundle's files in /etc"
	(($(wc -l <"$WORK/earlier-bundle.txt") == 31)) || { cat "$WORK/earlier-bundle.txt"; fail "the earlier bundle's files planted are not its 31"; }
	boot=$(boot_id)
	# Under --json: its Result alone on standard output, the release installed as its job ends (1.0.0);
	# its text, the job's log among it, on standard error. The input 1.0.1 adds is staged root-only
	# for the boot into it, never logged; --no-reboot leaves time to look, then the reboot runs it.
	on_vm sudo notes-stow upgrade --yes --json --no-reboot --answers /tmp/relay.yaml >"$WORK/upgrade.json" 2>"$WORK/upgrade.txt" || { cat "$WORK/upgrade.txt" "$WORK/upgrade.json"; fail "upgrade --json"; }
	on_vm rm -f /tmp/relay.yaml
	! grep -qF -- "$relay" "$WORK/upgrade.json" "$WORK/upgrade.txt" || fail "the upgrade printed the input it gives"
	[[ $(on_vm sudo stat -c %a /usr/local/notes.os-upgrade-inputs) == 600 ]] || fail "the upgrade did not stage the input root-only for its boot"
	rc=0; on_vm sudo notes-stow reboot --drain-secs 0 >"$WORK/upgrade-reboot.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/upgrade-reboot.txt"; fail "reboot into 1.0.1 exited $rc"; }
	vm_result "$WORK/upgrade.json" "done" 1.0.0
	grep -q 'a backup first: notes-full-' "$WORK/upgrade.txt" && grep -q 'backed up: /usr/local/notes/backups/notes-full-' "$WORK/upgrade.txt" ||
		{ cat "$WORK/upgrade.txt"; fail "the upgrade took no backup first, kept on the host"; }
	# The VM reboots into 1.0.1, whose boot upgrades the install, given the staged input, then
	# removes it; the gate marks the boot good.
	back_on 1.0.1 active "after the upgrade" "$boot"
	healthy_postgres "after the upgrade"
	# shellcheck disable=SC2016
	on_vm sudo sh -c "'for f in $(tr '\n' ' ' <"$WORK/earlier-bundle.txt"); do { test -e \$f || test -L \$f; } && echo \"left: \$f\"; { test -e /etc/systemd/notes-retired\$f || test -L /etc/systemd/notes-retired\$f; } || echo \"not parked: \$f\"; done; true'" >"$WORK/parked.txt" ||
		fail "reading the earlier bundle's files on the VM"
	[[ ! -s $WORK/parked.txt ]] || { cat "$WORK/parked.txt"; fail "the boot into 1.0.1 did not park the earlier bundle's files"; }
	units_from_usr "after the upgrade"
	# Docker runs with the bundle's journal limit, and the journal kept the boot before the upgrade.
	limit=$(on_vm "systemctl show -p LogRateLimitIntervalUSec -p LogRateLimitBurst docker.service") || fail "systemctl show docker.service after the upgrade"
	[[ $limit == *LogRateLimitIntervalUSec=30s* && $limit == *LogRateLimitBurst=1000000* ]] || { printf '%s\n' "$limit"; fail "Docker does not run with the bundle's journal limit"; }
	on_vm "sudo journalctl --list-boots --no-pager" >"$WORK/boots.txt" || fail "journalctl --list-boots after the upgrade"
	grep -q "${boot//-/}" "$WORK/boots.txt" || { cat "$WORK/boots.txt"; fail "the journal lost the boot before the upgrade"; }
	# The backup the upgrade took first survives on the host, listed as local, pulled over SSH.
	pre_upgrade=$(on_vm notes-stow backup list | awk '/local: kept on the host/ {print $1}')
	[[ $pre_upgrade == notes-full-*-1.0.0-r1.pgdump.age ]] || { on_vm notes-stow backup list; fail "the backup the upgrade took first is not listed as kept on the host"; }
	on_vm sudo notes-stow backup export "$pre_upgrade" -o - >"$WORK/pre-upgrade.tar" 2>"$WORK/pre-upgrade.log" || { cat "$WORK/pre-upgrade.log"; fail "backup export over SSH"; }
	[[ $(tar -tf "$WORK/pre-upgrade.tar" | tail -n1) == "$pre_upgrade" ]] || fail "the backup pulled over SSH does not end with its dump"
	tar -xOf "$WORK/pre-upgrade.tar" "$pre_upgrade" >"$WORK/pre-upgrade.pgdump.age" || fail "the dump of the backup pulled over SSH"
	check_backup "$WORK/pre-upgrade.pgdump.age" "$PG" e2e_backup_all
	on_vm sudo cat /usr/local/notes/.env >"$WORK/upgraded.env" || fail "reading the VM's .env"
	[[ $(sed -n "s/^RELAY_TOKEN='\{0,1\}\([^']*\)'\{0,1\}\$/\1/p" "$WORK/upgraded.env") == "$relay" ]] || { rm -f "$WORK/upgraded.env"; fail "the install does not record the input the upgrade gave"; }
	rm -f "$WORK/upgraded.env"
	! on_vm sudo test -e /usr/local/notes.os-upgrade-inputs || fail "the boot left the staged input"
	vm_status_json "$WORK/vm-status2.json" 1.0.1 1.0.0
	[[ $(on_vm systemctl is-active notes-health.service) == active ]] || fail "the health gate did not pass 1.0.1"
	# The boot keeps the operator's profile, and its Docker file, written before Docker starts, rotates
	# the logs. Until the root gives it a NIC, edge is the one setting that differs.
	on_vm notes-stow tune --check >"$WORK/tune.txt" 2>&1 || true
	grep -q '^this host: .* the network profile$' "$WORK/tune.txt" && grep -qE '^differs +interface edge +absent' "$WORK/tune.txt" &&
		[[ $(grep '^differs ' "$WORK/tune.txt" | grep -cvE '^differs +interface edge ') == 0 ]] ||
		{ cat "$WORK/tune.txt"; fail "the upgraded boot's tuning differs beyond edge's missing NIC, or is not the network profile"; }
	grep -qE "^ok +package tcpdump " "$WORK/tune.txt" && grep -qE "^ok +kernel stowage.e2e=1 " "$WORK/tune.txt" ||
		{ cat "$WORK/tune.txt"; fail "tune does not report the project's package and kernel argument as asked"; }
	tuned=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	on_vm sudo docker inspect --format "'{{json .HostConfig.LogConfig}}'" "$tuned" | drained -q '"max-size":"20m"' || fail "the api container's logs do not rotate"
	# The allowlist outlives the reboot: the boot's input chain drops the port until the install's
	# start opens it to the allowlist's sources again.
	on_vm sudo nft list chain inet notes input | drained -q 'tcp dport 5432 ip saddr 192.0.2.1 accept' || fail "the upgraded boot lost the L4 route's allowlist"
	! reach "$vm4" 5432 || fail "the L4 route's port answers this host after the upgrade"
	# The list ssh-allow set outlives the reboot: the boot's unit writes it over the seed's sources.
	if ran sshallow; then
		[[ $(on_vm systemctl is-active notes-ssh.service) == active ]] || fail "the boot's unit did not write ssh-allow set's sources"
		on_vm sudo nft list chain inet notes input | drained -q 'ip saddr 192.0.2.0/24 tcp dport 22 accept' || fail "the upgraded boot put the seed's SSH sources back over ssh-allow set's"
	fi
	assessment >"$WORK/assess.txt" || { cat "$WORK/assess.txt"; fail "the boot assessment cannot be read"; }
	grep -qx 'enable_boot_assessment=' "$WORK/assess.txt" && grep -qx 'boot_assessment_tentative=' "$WORK/assess.txt" ||
		{ cat "$WORK/assess.txt"; fail "the health gate did not mark the upgraded boot good"; }
	on_vm notes-stow health >"$WORK/health.txt" 2>&1 && grep -qx ready "$WORK/health.txt" || { cat "$WORK/health.txt"; fail "health"; }
	[[ $(on_vm sudo stat -c "'%Y %s'" /oem/95_userdata) == "$userdata" ]] && on_vm test ! -e /run/.userdata_load ||
		fail "the upgrade's boot pulled the user-data again: /oem/95_userdata is not the first boot's"
}

step_nic() {
	step "a NIC for the role 1.0.1 names: the root adds it and power-cycles the VM, uplink kept by the first boot's pin, network attach names it from the next boot; network set --role re-addresses it, confirmed; a reset not confirmed comes undone"
	# The seed of one NIC role gives it no MAC: the root made it with its own, and the VM's first boot
	# pinned uplink's name to that MAC on the OEM partition. The root's NICs now: the primary's as
	# before, and edge's on the primary's bridge, by a MAC of this run: once the VM restarts with
	# both, uplink must still be the NIC it was — the proof of the pin.
	jq -e '[.interfaces[] | select(.role == "uplink" and .primary and (has("mac") | not))] | length == 1' "$STATE/seed.json" >/dev/null ||
		{ jq .interfaces "$STATE/seed.json"; fail "the seed of one NIC role gives uplink a MAC"; }
	MAC_UPLINK=$(on_vm cat /sys/class/net/uplink/address)
	[[ $MAC_UPLINK =~ ^[0-9a-f]{2}(:[0-9a-f]{2}){5}$ ]] || { on_vm ip -br link || true; fail "the VM names no NIC uplink: $MAC_UPLINK"; }
	# The pin replaced the seed's own .link file of uplink, which matched by the original name: the
	# role has that one file, matching by the MAC and the Driver= value of the NIC's driver — this
	# VM's NIC is virtio_net, not a virtual function's driver, so those are left out (a physical
	# Mellanox NIC would be matched by its own driver).
	PIN_LINK=/etc/systemd/network/10-notes-uplink.link
	[[ $(on_vm udevadm info --query=property /sys/class/net/uplink | sed -n 's/^ID_NET_DRIVER=//p') == virtio_net ]] ||
		{ on_vm udevadm info /sys/class/net/uplink || true; fail "uplink's NIC is not virtio_net, the driver this step expects"; }
	on_vm sudo grep -qF "MACAddress=$MAC_UPLINK" /oem/96_notes-uplink-pinned.yaml && on_vm sudo grep -qx "MACAddress=$MAC_UPLINK" "$PIN_LINK" &&
		on_vm sudo grep -qx "'Driver=!mlx4_en mlx5_core mana'" "$PIN_LINK" && [[ $(on_vm sudo grep -c '^Driver=' "$PIN_LINK") == 1 ]] &&
		not_on_vm OriginalName= "$PIN_LINK" && [[ $(on_vm ls /etc/systemd/network | grep -c -- '-notes-uplink\.link$') == 1 ]] ||
		{ on_vm sudo cat /oem/96_notes-uplink-pinned.yaml "$PIN_LINK" || true; fail "the first boot did not pin uplink to its MAC $MAC_UPLINK, the virtual functions' drivers left out"; }
	MAC_EDGE=02:5e:${RUN:1:2}:${RUN:3:2}:00:02
	nics=$(jq -c --arg mac "$MAC_EDGE" '. + [{role: "edge", mac: $mac, attach: ""}]' <<<"$(jq -c '.interfaces | sort_by(.primary != true) | map({role, mac: (.mac // ""), attach: (.attach // "")})' "$STATE/seed.json")")
	[[ $(jq length <<<"$nics") == 2 ]] || fail "the root's NICs are not the primary's and edge's: $nics"
	vm_vars 2 4096 16 "$nics"
	boot=$(boot_id)
	vm_apply "edge's NIC"
	[[ $(truenas_api vm.query "[[[\"id\", \"=\", $VM_ID]]]" | jq --arg mac "$MAC_EDGE" '[.[0].devices[] | select(.attributes.dtype == "NIC" and .attributes.mac == $mac)] | length') == 1 ]] ||
		fail "the VM has no NIC of MAC $MAC_EDGE on TrueNAS"
	back_on 1.0.1 active "after the NIC's power cycle" "$boot"
	[[ $(on_vm cat /sys/class/net/uplink/address) == "$MAC_UPLINK" ]] || { on_vm ip -br link || true; fail "the NIC added took uplink's name"; }
	# The proof of the pin, by what udev applied: uplink's NIC took the pinned file, and edge's new
	# NIC, which the seed's match by the original name (en* eth*) would have named uplink, carries no
	# role's name — its kernel's. Sabotage: a pin of a wrong MAC matches no NIC, so no NIC is named
	# uplink (udevadm and the address above fail) or edge's NIC takes the name through a file still
	# matching by the original name (its link file is then the pinned path, its name uplink).
	applied=$(on_vm udevadm info --query=property /sys/class/net/uplink | sed -n 's/^ID_NET_LINK_FILE=//p')
	[[ $applied == "$PIN_LINK" ]] || { on_vm udevadm info /sys/class/net/uplink || true; fail "udev named uplink by $applied, not the pinned $PIN_LINK"; }
	edge_nic=$(on_vm ip -br link | awk -v mac="$MAC_EDGE" '$3 == mac {print $1}')
	[[ $edge_nic =~ ^(en|eth)[[:alnum:]]+$ ]] || { on_vm ip -br link || true; fail "edge's new NIC ($MAC_EDGE) is named ${edge_nic:-nothing}, not the kernel's name"; }
	[[ $(on_vm udevadm info --query=property "/sys/class/net/$edge_nic" | sed -n 's/^ID_NET_LINK_FILE=//p') != "$PIN_LINK" ]] ||
		fail "udev applied uplink's pinned file to edge's new NIC $edge_nic"
	# No role names it yet: the cloud-config's file for unnamed NICs leaves it with no address, IPv4
	# or IPv6, link-local included, and no route (Kairos's DHCP default would configure it, and on
	# uplink's LAN it would take uplink's routes), and `network` lists it by its MAC with the
	# command that names it.
	unnamed_state=$(on_vm "ip -o addr show dev $edge_nic; ip route show dev $edge_nic; ip -6 route show dev $edge_nic") || fail "the state of edge's new NIC $edge_nic"
	[[ -z $unnamed_state ]] || { printf '%s\n' "$unnamed_state"; on_vm networkctl status "$edge_nic" --no-pager || true; fail "edge's new NIC $edge_nic, no role's yet, carries an address or a route"; }
	# Its link is left up, not held down: a NIC the kernel enslaves to another keeps carrying it.
	on_vm ip -o link show dev "$edge_nic" | drained -q '[<,]UP[,>]' || { on_vm ip -o link show dev "$edge_nic" || true; fail "edge's new NIC $edge_nic, no role's yet, is held down"; }
	on_vm notes-stow network >"$WORK/net-unnamed.txt" 2>&1 || { cat "$WORK/net-unnamed.txt"; fail "network"; }
	grep -qF "unnamed    $edge_nic $MAC_EDGE: no address, as no role names it; \`sudo notes-stow network attach --role <role> --mac $MAC_EDGE\` names it" "$WORK/net-unnamed.txt" ||
		{ cat "$WORK/net-unnamed.txt"; fail "network does not list edge's new NIC as unnamed"; }
	# An address of TEST-NET-1 on the primary's bridge, which nothing else on the LAN holds.
	on_vm sudo notes-stow network attach --role edge --mac "$MAC_EDGE" --mode static --address 192.0.2.10/24 >"$WORK/attach.txt" 2>&1 || { cat "$WORK/attach.txt"; fail "network attach --role edge"; }
	grep -qF "edge: the NIC $MAC_EDGE is named and addressed (static 192.0.2.10/24) from the next boot: the NIC is there: \`sudo notes-stow reboot\` names it" "$WORK/attach.txt" ||
		{ cat "$WORK/attach.txt"; fail "network attach does not see the NIC the root added"; }
	# The NIC there, its driver is recorded (virtio_net), and its link leaves the virtual functions'
	# drivers out, as uplink's pin does.
	on_vm sudo grep -qx "'  driver: virtio_net'" /usr/local/notes/interfaces.yaml && on_vm sudo grep -qxE "' *Driver=!mlx4_en mlx5_core mana'" /oem/96_notes-interfaces.yaml ||
		{ on_vm sudo cat /usr/local/notes/interfaces.yaml /oem/96_notes-interfaces.yaml || true; fail "network attach did not record edge's driver, or its link does not leave the virtual functions' drivers out"; }
	boot=$(boot_id)
	rc=0; on_vm sudo notes-stow reboot --drain-secs 0 >"$WORK/attach-reboot.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/attach-reboot.txt"; fail "the reboot after network attach exited $rc"; }
	back_on 1.0.1 active "after network attach's reboot" "$boot"
	edge_v6_clean "after network attach's reboot"
	healthy_postgres "after network attach"
	on_vm ip -4 -o addr show dev edge | drained -q ' 192\.0\.2\.10/24 ' || { on_vm ip -o addr || true; fail "the attached NIC is not named edge with its address"; }
	# Named, it is no longer listed among the NICs no role names — the file leaving them unaddressed still
	# there, and the daemon read the claims (it logs when it cannot), so the empty list is a reading.
	on_vm notes-stow network >"$WORK/net-unnamed.txt" 2>&1 || { cat "$WORK/net-unnamed.txt"; fail "network"; }
	! grep -q "^unnamed " "$WORK/net-unnamed.txt" || { cat "$WORK/net-unnamed.txt"; fail "network still lists a NIC no role names once edge is attached"; }
	on_vm test -e /etc/systemd/network/15-notes-unnamed.network || fail "the file leaving the NICs no role names unaddressed is gone once edge is attached"
	hostd_log=$(on_vm sudo journalctl -b -u notes-hostd.service --no-pager) || fail "the daemon's journal"
	! grep -q 'the NICs no role names are not listed' <<<"$hostd_log" || { grep 'not listed' <<<"$hostd_log"; fail "the daemon could not list the NICs no role names"; }
	[[ $(on_vm cat /sys/class/net/uplink/address) == "$MAC_UPLINK" ]] || { on_vm ip -br link || true; fail "the primary NIC lost its name as edge joined it"; }
	on_vm notes-stow tune --check >"$WORK/tune.txt" 2>&1 || { cat "$WORK/tune.txt"; fail "tune still finds a setting that differs once edge is attached"; }
	# role_line: the edge role's line of `notes-stow network`.
	role_line() { on_vm notes-stow network >"$WORK/net-role.txt" 2>&1 || { cat "$WORK/net-role.txt"; fail "network"; }; sed -n 's/^role       edge: //p' "$WORK/net-role.txt"; }
	[[ $(role_line) == *"192.0.2.10/24; set by the cloud-config or \`network attach\`" ]] || { cat "$WORK/net-role.txt"; fail "network does not show the attached NIC"; }
	on_vm notes-stow network set --role edge --mode static --address 192.0.2.11/24 --revert-secs 600 >"$WORK/net-set.txt" 2>&1 ||
		{ cat "$WORK/net-set.txt"; fail "network set --role edge"; }
	grep -q 'network confirm` keeps it within 600 s' "$WORK/net-set.txt" || { cat "$WORK/net-set.txt"; fail "the secondary's change does not await confirmation"; }
	role_line >/dev/null
	grep -q '^pending    not confirmed' "$WORK/net-role.txt" || { cat "$WORK/net-role.txt"; fail "the secondary's change does not await confirmation"; }
	[[ $(on_vm notes-stow network confirm) == confirmed ]] || fail "network confirm of edge's change"
	[[ $(role_line) == *"192.0.2.11/24; set by \`notes-stow network set --role edge\`: 192.0.2.11/24" ]] && ! grep -q '^pending' "$WORK/net-role.txt" ||
		{ cat "$WORK/net-role.txt"; fail "edge's override is not kept"; }
	on_vm ip -4 -o addr show dev edge | drained -q ' 192\.0\.2\.11/24 ' || fail "edge does not have its override's address"
	# The override's file under /run, and the release's MTU drop-in applied to it.
	on_vm test -e /run/systemd/network/09-notes-edge-override.network || fail "no override file for edge under /run"
	on_vm test -e /usr/lib/systemd/network/09-notes-edge-override.network.d/50-notes.conf || fail "the release ships no drop-in for edge's override"
	on_vm ip -o link show dev edge | drained -q ' mtu 1400 ' || { on_vm ip -o link show dev edge || true; fail "edge's override runs without the release's MTU"; }
	# Reset, not confirmed: the attach's address now, the override back at the window's end.
	on_vm notes-stow network reset --role edge --revert-secs 60 >"$WORK/net-reset.txt" 2>&1 || { cat "$WORK/net-reset.txt"; fail "network reset --role edge"; }
	[[ $(role_line) == *"set by the cloud-config or \`network attach\`" ]] && grep -q '^pending    not confirmed' "$WORK/net-role.txt" ||
		{ cat "$WORK/net-role.txt"; fail "the reset of edge's override does not await confirmation"; }
	deadline=$((SECONDS + 240))
	until [[ $(role_line) == *"set by \`notes-stow network set --role edge\`: 192.0.2.11/24" ]] && ! grep -q '^pending' "$WORK/net-role.txt"; do
		((SECONDS < deadline)) || { cat "$WORK/net-role.txt"; fail "edge's reset was not undone at its window's end"; }
		sleep 10
	done
	on_vm ip -4 -o addr show dev edge | drained -q ' 192\.0\.2\.11/24 ' || fail "edge does not have its override's address back"
}

step_rollback() {
	step "rollback: the VM reboots into the passive system, whose boot goes back to 1.0.0"
	# The job reboots the VM itself: the reboot may close the session following it (ssh: 255), once
	# the run printed its Result. Under --json, the Result alone on standard output: the release
	# installed as the job schedules the reboot (1.0.1); the text on standard error.
	boot=$(boot_id)
	rc=0; on_vm sudo notes-stow rollback --yes --json >"$WORK/rollback.json" 2>"$WORK/rollback.txt" || rc=$?
	[[ $rc == 0 ]] || { [[ $rc == 255 ]] && grep -q 'rebooting into the passive system' "$WORK/rollback.txt"; } ||
		{ cat "$WORK/rollback.txt" "$WORK/rollback.json"; fail "rollback --json exited $rc"; }
	vm_result "$WORK/rollback.json" "done" 1.0.1
	grep -q 'the passive system carries notes 1.0.0 (revision 1)' "$WORK/rollback.txt" || { cat "$WORK/rollback.txt"; fail "rollback did not name 1.0.0"; }
	back_on 1.0.0 passive "after rollback" "$boot"
	! ran nic || edge_v6_clean "after rollback"
	healthy_postgres "after rollback"
	# The backup pulled before the upgrade, given back over SSH on standard input, the identity a
	# root-only file: this install recorded it, so it restores as it is.
	if ran upgrade && [[ -s $WORK/pre-upgrade.tar ]]; then
		on_vm "sudo sh -c 'umask 077; cat >/run/restore.key'" <"$AGE_KEY" || fail "writing the identity on the VM"
		on_vm sudo notes-stow restore --input - --identity /run/restore.key --yes <"$WORK/pre-upgrade.tar" >"$WORK/restore-input.txt" 2>&1 || { on_vm sudo rm -f /run/restore.key; cat "$WORK/restore-input.txt"; fail "restore --input over SSH"; }
		on_vm sudo rm -f /run/restore.key
		grep -q "restored $pre_upgrade" "$WORK/restore-input.txt" || { cat "$WORK/restore-input.txt"; fail "restore --input did not say it restored the backup pulled"; }
		healthy_postgres "after the restore of the backup pulled"
	fi
	vm_status_json "$WORK/vm-status3.json" 1.0.0 -
	# A refusal: exit 3, and under --json a Result of nothing, its reason and its fix.
	rc=0; on_vm sudo notes-stow rollback --yes --json >"$WORK/rollback2.json" 2>"$WORK/rollback2.txt" || rc=$?
	[[ $rc == 3 ]] || { cat "$WORK/rollback2.txt"; fail "a rollback from the passive system exited $rc, not 3 (refused)"; }
	grep -q 'runs the passive system already' "$WORK/rollback2.txt" || { cat "$WORK/rollback2.txt"; fail "the refusal does not say why"; }
	vm_result "$WORK/rollback2.json" nothing 1.0.0
	jq -e '(.refused.reason | test("runs the passive system already")) and (.refused.fix | length > 0)' "$WORK/rollback2.json" >/dev/null ||
		{ cat "$WORK/rollback2.json"; fail "the Result does not give the refusal's reason and fix"; }

	resolv_ok "after the rollback's reboot"
}

step_fallback() {
	step "ship 1.0.2, which never becomes ready: its health gate fails, and Kairos falls back to the passive system"
	release 1.0.2 false
	boot=$(boot_id)
	# The install keeps RELAY_TOKEN through the rollback to 1.0.0: 1.0.2 does not add it.
	on_vm sudo notes-stow upgrade --yes >"$WORK/upgrade3.txt" 2>&1 || { cat "$WORK/upgrade3.txt"; fail "upgrade to 1.0.2 from the passive system"; }
	# The fallback left the last attempt marked; the upgrade clears it (Kairos's after-upgrade, or the
	# host daemon's job after it) before the 30 s reboot, so that reboot tries 1.0.2. That 1.0.2 then
	# ran and was judged is the failed boot status below.
	assessment >"$WORK/assess3.txt" || { cat "$WORK/assess3.txt"; fail "the boot assessment cannot be read"; }
	grep -qx 'enable_boot_assessment=yes' "$WORK/assess3.txt" && grep -qx 'boot_assessment_tentative=' "$WORK/assess3.txt" ||
		{ cat "$WORK/upgrade3.txt" "$WORK/assess3.txt"; fail "the upgrade did not give 1.0.2 a trial of its own"; }
	back_on 1.0.0 passive "after 1.0.2 failed its health gate" "$boot"
	! ran nic || edge_v6_clean "after 1.0.2 failed its health gate"
	healthy_postgres "after the fallback"
	grep -q '^failed     notes 1.0.2 (revision 1) at .*healthz/ready answered 503, not 200' "$WORK/status.txt" ||
		{ cat "$WORK/status.txt"; fail "status does not tell the failed boot"; }
	dir=$(sed -n 's/^ *diagnostics: //p' "$WORK/status.txt")
	on_vm sudo test -s "$dir/logs-api.txt" -a -s "$dir/boot.log" || fail "the failed boot's diagnostics are not kept in $dir"
	on_vm notes-stow updates >"$WORK/updates3.txt" 2>&1 || { cat "$WORK/updates3.txt"; fail "updates after the fallback"; }
	grep -q 'went back from 1.0.2' "$WORK/updates3.txt" || { cat "$WORK/updates3.txt"; fail "updates offers 1.0.2 again"; }
}

step_barrier() {
	step "ship 1.0.3, a rollback barrier that never becomes ready: its health gate fails, and keeps it, as going back is refused"
	release 1.0.3 false 2 '{"2": "notes moved to a new table"}'
	boot=$(boot_id)
	on_vm sudo notes-stow upgrade --yes >"$WORK/upgrade4.txt" 2>&1 || { cat "$WORK/upgrade4.txt"; fail "upgrade to 1.0.3"; }
	back_on 1.0.3 active "after 1.0.3 failed its health gate past a barrier" "$boot"
	! ran nic || edge_v6_clean "after 1.0.3 failed its health gate past a barrier"
	[[ $(on_vm systemctl is-active notes-health.service) == failed ]] || fail "the health gate passed 1.0.3"
	grep -q '^failed     notes 1.0.3 (revision 1) at ' "$WORK/status.txt" && grep -q '^           kept on this system, as going back is refused: refusing: the database carries notes moved to a new table' "$WORK/status.txt" ||
		{ cat "$WORK/status.txt"; fail "status does not tell why 1.0.3 is kept"; }
	assessment >"$WORK/assess.txt" || { cat "$WORK/assess.txt"; fail "the boot assessment cannot be read"; }
	grep -qx 'enable_boot_assessment=' "$WORK/assess.txt" && grep -qx 'boot_assessment_tentative=' "$WORK/assess.txt" ||
		{ cat "$WORK/assess.txt"; fail "the kept boot is not marked: the next boot would fall back"; }
}

step_cross() {
	step "ship 1.0.4 at schema baseline 2, adding a required input: upgrade refuses it, naming reset-db --new-baseline; that refuses without the input, naming --set; given it, the VM reboots into 1.0.4, whose boot wipes the data and records the input"
	# The schema compat becomes sql at baseline 2 (the earlier releases', command's, is 1): the last
	# release this suite ships, as the steps after it ship none.
	python3 - "$P/stowage.yaml" <<'PY'
import re, sys
path = sys.argv[1]
s = open(path).read()
s, k = re.subn(r"  schema_compat:\n(    .*\n)+", "  schema_compat:\n    provider: sql\n    current: \"SELECT 1\"\n    baseline: 2\n", s, count=1)
assert k == 1, "schema_compat"
open(path, "w").write(s)
PY
	sed -i 's/^  - { key: ADMIN_EMAIL, prompt: "Administrator email", required: true }$/&\n  - { key: CROSS_TOKEN, prompt: "Cross token", secret: true, required: true }/' "$P/stowage.yaml"
	grep -q '^  - { key: CROSS_TOKEN, ' "$P/stowage.yaml" || fail "no CROSS_TOKEN input in the project"
	release 1.0.4
	local code=0
	on_vm sudo notes-stow upgrade --dry-run >"$WORK/cross-up.txt" 2>&1 || code=$?
	[[ $code == 3 ]] && grep -q 'notes 1.0.4 starts schema baseline 2, and the install runs notes 1.0.3, at baseline 1' "$WORK/cross-up.txt" && grep -q 'sudo notes-stow reset-db --new-baseline' "$WORK/cross-up.txt" ||
		{ cat "$WORK/cross-up.txt"; fail "an upgrade across the baseline is not refused (exit $code), naming reset-db --new-baseline"; }
	# Refused before anything is written: the input 1.0.4 adds, its fix naming --set.
	local boot api rc
	boot=$(boot_id)
	code=0
	on_vm sudo notes-stow reset-db --new-baseline --yes >"$WORK/cross-refused.txt" 2>&1 || code=$?
	[[ $code == 3 ]] && grep -q 'missing required input(s) the release adds, which reset-db --new-baseline did not give: CROSS_TOKEN' "$WORK/cross-refused.txt" &&
		grep -q 'sudo notes-stow reset-db --new-baseline .*--set KEY=VALUE' "$WORK/cross-refused.txt" ||
		{ cat "$WORK/cross-refused.txt"; fail "a crossing without the input 1.0.4 adds is not refused (exit $code), naming --set"; }
	[[ $(boot_id) == "$boot" ]] && ! on_vm sudo test -e /usr/local/notes.new-baseline -o -e /usr/local/notes.os-upgrade-inputs || fail "the refused crossing marked or staged something"
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	[[ $api =~ ^[0-9a-f]+$ ]] || fail "not one api container before the crossing: '$api'"
	on_vm sudo docker exec "$api" touch /data/uploads/marker || fail "no marker written in the uploads volume"
	local cross=cross-$RANDOM$RANDOM
	rc=0; on_vm sudo notes-stow reset-db --new-baseline --yes --set "CROSS_TOKEN=$cross" >"$WORK/cross.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/cross.txt"; fail "reset-db --new-baseline exited $rc"; }
	! grep -qF -- "$cross" "$WORK/cross.txt" || fail "the crossing printed the input it gives"
	back_on 1.0.4 active "after the crossing" "$boot"
	healthy_postgres "after the crossing"
	on_vm sudo journalctl -b -u notes.service --no-pager >"$WORK/cross-boot.txt" 2>&1 || true
	grep -q 'which reset-db --new-baseline asked: wiping the data and installing it' "$WORK/cross-boot.txt" || { tail -40 "$WORK/cross-boot.txt"; fail "the boot did not log the crossing"; }
	api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
	[[ $api =~ ^[0-9a-f]+$ ]] || fail "not one api container after the crossing: '$api'"
	# What the container answers, not an exit status: an exec that could not run proves nothing.
	local marker
	marker=$(on_vm sudo docker exec "$api" sh -c "'test -e /data/uploads/marker && echo present || echo absent'") || fail "the api container did not answer whether the marker is there"
	[[ $marker == absent ]] || fail "the crossing did not wipe the uploads volume (the marker is $marker)"
	# The recorded input alone, never the .env's other secrets, read into this host.
	local recorded
	recorded=$(on_vm sudo sed -n "\"s/^CROSS_TOKEN='\\{0,1\\}\\([^']*\\)'\\{0,1\\}\\\$/\\1/p\"" /usr/local/notes/.env) || fail "reading CROSS_TOKEN from the VM's .env"
	[[ $recorded == "$cross" ]] || fail "the install does not record the input the crossing gave"
	! on_vm sudo test -e /usr/local/notes.os-upgrade-inputs -o -e /usr/local/notes.new-baseline || fail "the boot left the staged input or the crossing's mark"
	[[ $(on_vm systemctl is-active notes-health.service) == active ]] || fail "the health gate did not pass 1.0.4"
}

step_network() {
	step "network: the lease kept as a static address, a static IPv6 address beside it, confirmed; a change not confirmed comes undone, at its window's end and at a reboot"
	# net_field <field>: the field of `notes-stow network`, as the last call printed it.
	net() { on_vm notes-stow network >"$WORK/net.txt" 2>&1 || { cat "$WORK/net.txt"; fail "network $1"; }; }
	net_field() { sed -n "s/^$1 *//p" "$WORK/net.txt"; }
	net "on DHCP"
	vm_lease
	# edge's override, kept through 1.0.0 (which names no edge), rendered again by the boot of the last release shipped (1.0.3, or 1.0.4 once cross ran): the
	# VM runs a release naming edge once nic ran, unless a rollback took it back to 1.0.0 since.
	if ran nic && { ran barrier || ! ran rollback; }; then
		grep -q "^role       edge: .*192\.0\.2\.11/24; set by \`notes-stow network set --role edge\`: 192\.0\.2\.11/24$" "$WORK/net.txt" ||
			{ cat "$WORK/net.txt"; fail "edge's override did not come back with a release naming edge"; }
	fi
	# The seed's network, DHCP with IPv6 on: the cloud-config's file, which asks DHCPv6 without
	# waiting for a router's advertisement, as a cloud gives IPv6 addresses.
	[[ $(net_field 'set by') == "the VM's cloud-config, as \`vm create\` gave it: DHCP, automatic IPv6" ]] || { cat "$WORK/net.txt"; fail "the network is not the cloud-config's"; }
	on_vm cat /etc/systemd/network/05-notes-static.network >"$WORK/net-file.txt" || fail "no network file from the cloud-config"
	grep -qx 'DHCP=yes' "$WORK/net-file.txt" && grep -qx 'WithoutRA=solicit' "$WORK/net-file.txt" && ! grep -q 'IPv6AcceptRA=no' "$WORK/net-file.txt" ||
		{ cat "$WORK/net-file.txt"; fail "the cloud-config's network is not DHCP with IPv6"; }
	# The stack's network has IPv6 (vm seed --ipv6 reaches the install).
	[[ -n $(on_vm sudo docker network ls -q --filter label=io.stowage.ipv6=true) ]] || fail "the stack's network on the VM has no IPv6"
	# On a LAN with IPv6 (this host has a global address), the VM gets a global IPv6 address and an
	# IPv6 default route, and this host reaches it over IPv6: SSH (the firewall's ip6 rule) and the front.
	if ((${#HOST6[@]})); then
		deadline=$((SECONDS + 300))
		until vm6=$(net_field address | tr ',' '\n' | tr -d ' ' | drained -m1 -E '^[23][0-9a-f]{0,3}:') && net_field gateway | drained -q ':'; do
			((SECONDS < deadline)) || { cat "$WORK/net.txt"; fail "the LAN gave the VM no global IPv6 address and IPv6 default route"; }
			sleep 10
			net "IPv6"
		done
		vm6=${vm6%/*}
		! ran nic || edge_v6_clean "as the network step starts"
		# A new address answers once neighbour discovery settles on both sides: tried for 90 s, each
		# try said, and on failure both sides' neighbour tables, the VM's addresses, routes, RA settings and ip6 rules.
		tries=0
		until VM_IP=$vm6 on_vm true; do
			((++tries < 9)) || {
				echo "== this host: route and neighbour of $vm6"; ip -6 route get "$vm6"; ip -6 neigh show | grep -F "$vm6"
				echo "== the VM (over IPv4): addresses, neighbours, ip6 rules"
				# shellcheck disable=SC2016 # expanded on the VM
				on_vm 'ip -6 addr show scope global; ip -6 neigh show; ip -6 route show table all; for n in /proc/sys/net/ipv6/conf/*/; do echo "$(basename "$n"): accept_ra=$(cat "$n/accept_ra") forwarding=$(cat "$n/forwarding") disable_ipv6=$(cat "$n/disable_ipv6")"; done; networkctl list; networkctl status edge uplink; sudo nft list ruleset | grep -n -E "ip6|dport 22"' || true
				fail "no SSH over IPv6 to $vm6"
			}
			echo "SSH over IPv6 to $vm6: no answer yet (try $tries)"
		done
		code=$(curl -6 -sk --connect-timeout 10 --max-time 30 -o /dev/null -w '%{http_code}' --resolve "app.notes.test:443:[$vm6]" https://app.notes.test/)
		[[ $code =~ ^[23] ]] || fail "https://app.notes.test/ over IPv6 ([$vm6]) answered $code"
		! reach "$vm6" 5432 || fail "the L4 route's port answered over IPv6, which its allowlist leaves out"
		# The boot waited for the IPv6 default route before Docker started. With the advertised route
		# dropped, the wait run again at once sends a router solicitation, and the route comes back
		# from the router's answer (networkd solicits no more once a router answered): its line counts
		# the solicitations, so a route brought back by an unsolicited advertisement alone fails.
		[[ $(on_vm systemctl is-active notes-route6.service) == active ]] || fail "the boot's wait for the IPv6 default route did not run"
		on_vm 'for _ in 1 2 3 4 5 6 7 8; do sudo ip -6 route del default proto ra 2>/dev/null || break; done; sudo notes-stow route6-boot' >"$WORK/route6.txt" 2>&1 || { cat "$WORK/route6.txt"; fail "route6-boot"; }
		grep -qE '^the IPv6 default route on [^ ]+ came after [1-9][0-9]* router solicitations$' "$WORK/route6.txt" ||
			{ cat "$WORK/route6.txt"; fail "the router solicitation did not bring the IPv6 default route back"; }
		[[ -n $(on_vm ip -6 route show default proto ra) ]] || fail "no advertised IPv6 default route after route6-boot"
	else
		echo "this host has no global IPv6 address: the VM's IPv6 address, SSH and HTTPS over it are not checked"
	fi
	# The VM routes nothing for others between its own interfaces, IPv4 and (with a global IPv6
	# address here) IPv6 alike, whatever Docker's FORWARD policies (the project forwards no role): a
	# namespace behind a veth of the VM's, no bridge of the stack's, connects to this host through it,
	# and the firewall's forward chain drops it: its drop's counter moves by each family's SYNs (the
	# probe's sources have no way back from this host, so the counter alone is the evidence).
	fwd_dsts=("$MIRROR_IP")
	if ((${#HOST6[@]})); then
		[[ $(on_vm cat /proc/sys/net/ipv6/conf/all/forwarding) == 1 ]] || fail "the VM does not forward IPv6: the probe below would prove nothing"
		fwd_dsts+=("${HOST6[0]}")
	fi
	fwd_drops() { on_vm sudo nft list chain inet notes forward | awk '/counter packets .* drop/ {print $3}'; }
	before=$(fwd_drops)
	[[ $before =~ ^[0-9]+$ ]] || { on_vm sudo nft list chain inet notes forward; fail "the forward chain has no counted drop"; }
	on_vm "sudo ip netns add e2efwd && sudo ip link add e2efwd0 type veth peer name e2efwd1 netns e2efwd &&
		sudo ip addr add 10.254.254.1/30 dev e2efwd0 && sudo ip addr add fd5f:6677::1/64 dev e2efwd0 nodad && sudo ip link set e2efwd0 up &&
		sudo ip -n e2efwd addr add 10.254.254.2/30 dev e2efwd1 && sudo ip -n e2efwd addr add fd5f:6677::2/64 dev e2efwd1 nodad && sudo ip -n e2efwd link set e2efwd1 up &&
		sudo ip -n e2efwd route add default via 10.254.254.1 && sudo ip -n e2efwd -6 route add default via fd5f:6677::1" >"$WORK/fwd.txt" 2>&1 ||
		{ cat "$WORK/fwd.txt"; on_vm "sudo ip netns del e2efwd; sudo ip link del e2efwd0" 2>/dev/null; fail "the forwarding probe's namespace"; }
	for dst in "${fwd_dsts[@]}"; do
		on_vm "sudo ip netns exec e2efwd timeout 3 bash -c 'exec 3<>/dev/tcp/$dst/22'" >/dev/null 2>&1 || true
		after=$(fwd_drops)
		((after > before)) || {
			on_vm sudo nft list chain inet notes forward
			on_vm "sudo ip netns del e2efwd; sudo ip link del e2efwd0" 2>/dev/null
			fail "the forward chain did not drop the probe's connection to $dst (drops $before → $after)"
		}
		before=$after
	done
	on_vm "sudo ip netns del e2efwd; sudo ip link del e2efwd0 2>/dev/null; true"
	lease=$(net_field address) gw=$(net_field gateway) dns=$(net_field dns)
	# The first address and gateway are IPv4's, the IPv6 ones follow.
	lease=${lease%%,*} gw=${gw%%,*} dns=${dns// /}
	# A unique local address: no router needed, and duplicate address detection runs on the LAN.
	ula=fd5f:7465:7374::10/64
	[[ $lease == */* && -n $gw && $gw != none ]] || { cat "$WORK/net.txt"; fail "no address and gateway on the VM"; }
	# Another link holds the preferred default route (a dummy one, of a lower metric than the lease's):
	# the primary interface stays the same, with its own gateway, and a change of it is applied, not
	# undone. Then no IPv4 default route at all: the same interface, without an IPv4 gateway.
	primary=$(net_field interface)
	on_vm 'sudo ip link add e2ewwan0 type dummy && sudo ip addr add 100.64.0.2/30 dev e2ewwan0 && sudo ip link set e2ewwan0 up && sudo ip route add default via 100.64.0.1 dev e2ewwan0 metric 50' ||
		fail "the link of a preferred default route"
	[[ $(on_vm ip route show default | sed -n 1p) == *"dev e2ewwan0 metric 50"* ]] || { on_vm ip route show default; fail "the dummy link's default route is not the preferred one: the checks below would prove nothing"; }
	net "beside a preferred default route"
	[[ -n $primary && $(net_field interface) == "$primary" && $(net_field gateway) == "$gw"* ]] || { cat "$WORK/net.txt"; fail "the primary interface is not $primary via $gw while another link is preferred"; }
	on_vm notes-stow network set --mode dhcp --ipv6 --address6 "$ula" --revert-secs 600 >"$WORK/net-set.txt" 2>&1 || [[ $? == 255 ]] || { cat "$WORK/net-set.txt"; fail "network set beside a preferred default route"; }
	# The lease, which the VM is reached at, is asked again at each change: no answer for a moment.
	deadline=$((SECONDS + 120))
	until on_vm notes-stow network >"$WORK/net.txt" 2>&1 && grep -q '^pending    not confirmed' "$WORK/net.txt" && [[ $(net_field address) == "$lease"*"$ula"* ]]; do
		((SECONDS < deadline)) || { cat "$WORK/net-set.txt" "$WORK/net.txt"; fail "the change beside a preferred default route is not in force"; }
		sleep 3
	done
	on_vm notes-stow network revert >"$WORK/net-set.txt" 2>&1 || [[ $? == 255 ]] || { cat "$WORK/net-set.txt"; fail "network revert"; }
	deadline=$((SECONDS + 120))
	until on_vm notes-stow network >"$WORK/net.txt" 2>&1 && ! grep -q '^pending' "$WORK/net.txt" && [[ $(net_field address) == "$lease"* && $(net_field gateway) == "$gw"* ]]; do
		((SECONDS < deadline)) || { cat "$WORK/net.txt"; fail "the lease did not come back after the revert"; }
		sleep 3
	done
	on_vm 'sudo ip link del e2ewwan0; while sudo ip route del default 2>/dev/null; do :; done; [ -z "$(ip route show default)" ]' || fail "drop the VM's default routes"
	net "without a default route"
	[[ $(net_field interface) == "$primary" && $(net_field gateway) != "$gw"* && -n $(net_field gateway) ]] || { cat "$WORK/net.txt"; fail "without a default route, network does not show $primary without an IPv4 gateway"; }
	# Kept static, the VM may lose the DHCP lease its name was registered with: it is reached at its
	# address from here on.
	VM_IP=${lease%/*}
	on_vm notes-stow network set --mode static --address "$lease" --gateway "$gw" --ipv6 --address6 "$ula" ${dns:+--dns "$dns"} --revert-secs 600 >"$WORK/net-set.txt" 2>&1 ||
		{ cat "$WORK/net-set.txt"; fail "network set"; }
	grep -q 'network confirm` keeps it within 600 s' "$WORK/net-set.txt" || { cat "$WORK/net-set.txt"; fail "the change does not await confirmation"; }
	net "awaiting confirmation"
	grep -q '^pending    not confirmed' "$WORK/net.txt" || { cat "$WORK/net.txt"; fail "nothing awaits confirmation"; }
	[[ $(on_vm notes-stow network confirm) == confirmed ]] || fail "network confirm"
	net "confirmed"
	grep -q "^set by     \`notes-stow network set\`: $lease via $gw, $ula" "$WORK/net.txt" && ! grep -q '^pending' "$WORK/net.txt" &&
		grep -q "^address    .*$ula" "$WORK/net.txt" || { cat "$WORK/net.txt"; fail "the override is not kept"; }
	on_vm cat /etc/issue.d/06-notes-network.issue | drained -q "^network: $lease via $gw, $ula" || fail "the console banner does not tell the override"
	# Back to DHCP (the same lease), not confirmed: the static address comes back at the window's end.
	# A change of addressing may cut the session that makes it (ssh: 255); the daemon applies it all
	# the same.
	on_vm notes-stow network set --mode dhcp --revert-secs 30 >"$WORK/net-set.txt" 2>&1 || [[ $? == 255 ]] || { cat "$WORK/net-set.txt"; fail "network set dhcp"; }
	deadline=$((SECONDS + 180))
	until on_vm notes-stow network >"$WORK/net.txt" 2>&1 && grep -q "^set by     \`notes-stow network set\`: $lease" "$WORK/net.txt" && ! grep -q '^pending' "$WORK/net.txt"; do
		((SECONDS < deadline)) || { cat "$WORK/net.txt"; fail "the change was not undone at its window's end"; }
		sleep 10
	done
	# Again, and a reboot inside the window: the boot undoes it before networkd starts. DHCP may hand
	# the VM another lease, out of reach from here: the reboot is scheduled on the VM first, and the
	# boot's journal tells the change was pending.
	boot=$(boot_id)
	on_vm sudo systemd-run --on-active=90 --unit=e2e-net-reboot notes-stow reboot --drain-secs 0 >/dev/null 2>&1 || fail "schedule the reboot"
	on_vm notes-stow network set --mode dhcp --revert-secs 3600 >"$WORK/net-set.txt" 2>&1 || [[ $? == 255 ]] || { cat "$WORK/net-set.txt"; fail "network set dhcp"; }
	deadline=$((SECONDS + 900))
	# The IPv6 address is shown once duplicate address detection passed: waited for too.
	until [[ $(boot_id 2>/dev/null) != "$boot" ]] && on_vm notes-stow network >"$WORK/net.txt" 2>/dev/null && grep -q "^address    $lease.*$ula" "$WORK/net.txt"; do
		# net.txt is written only once the boot changed: on a timeout, what the VM answers now.
		((SECONDS < deadline)) || {
			echo "boot id now: $(boot_id 2>&1) (before the reboot: $boot)"
			on_vm notes-stow network 2>&1 || true
			fail "the VM did not come back from the reboot with its addresses"
		}
		sleep 15
	done
	grep -q "^set by     \`notes-stow network set\`: $lease" "$WORK/net.txt" && ! grep -q '^pending' "$WORK/net.txt" ||
		{ cat "$WORK/net.txt"; fail "the boot did not undo the change not confirmed"; }
	on_vm sudo journalctl -b -u notes-network.service --no-pager | drained -q 'not confirmed before the reboot' || fail "the boot does not say it undid the change"
}

step_uplinks() {
	step "a release whose uplinks are the primary NIC and edge, and which forwards a tunnel out of them: NetworkManager takes edge over; the VM leaves the uplink that stops reaching the check, and comes back; prefer and force move the traffic; a metered uplink makes the upgrade wait; a VPN's rules outlive a reload"
	# The check's page, NetworkManager's header on a 204, on the address the VM reaches this host at,
	# and any other path as a page: what the tunnel's client fetches. It logs each client.
	local port boot rc=0 pid
	port=$(free_port)
	cat >"$WORK/check.py" <<'PY'
import http.server, sys
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        page = b"" if self.path == "/check" else b"reached as %s\n" % self.client_address[0].encode()
        self.send_response(200 if page else 204)
        self.send_header("X-NetworkManager-Status", "online")
        self.send_header("Content-Length", str(len(page)))
        self.end_headers()
        self.wfile.write(page)
http.server.ThreadingHTTPServer((sys.argv[1], int(sys.argv[2])), H).serve_forever()
PY
	python3 "$WORK/check.py" "$MIRROR_IP" "$port" 2>"$WORK/check.log" &
	pid=$!
	CLEANUP+=("kill $pid 2>/dev/null")
	python3 - "$P/stowage.yaml" "http://$MIRROR_IP:$port/check" <<'PY'
import re, sys
path, check = sys.argv[1:]
s = open(path).read()
s, n = re.subn(r"    edge: \{ mtu: 1400, reason: .*\}\n", "    edge: { reason: \"the second uplink\" }\n    ts: { kind: tun, device: tailscale0, forward: [uplink, edge], reason: \"a VPN's clients go out by the uplinks\" }\n", s)
assert n == 1, "edge"
assert s.count("  kernel_args:\n") == 1
s = s.replace("  kernel_args:\n", "  uplinks: { order: [uplink, edge], check: \"%s\" }\n  kernel_args:\n" % check)
open(path, "w").write(s)
PY
	release 1.0.5
	boot=$(boot_id)
	on_vm sudo notes-stow upgrade --yes --skip-backup >"$WORK/uplinks-upgrade.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/uplinks-upgrade.txt"; fail "the upgrade to the release with uplinks exited $rc"; }
	back_on 1.0.5 active "with uplinks" "$boot"
	healthy_postgres "with uplinks"
	# uplinks_are <jq test> <what>: `uplinks --json` passes the test within 3 minutes.
	uplinks_are() {
		local deadline=$((SECONDS + 180))
		until on_vm notes-stow uplinks --json >"$WORK/uplinks.json" 2>"$WORK/uplinks.err" && jq -e "$1" "$WORK/uplinks.json" >/dev/null; do
			((SECONDS < deadline)) || {
				cat "$WORK/uplinks.err" "$WORK/uplinks.json"
				on_vm 'ip route show default; nmcli device; nmcli connection show; sudo journalctl -b -u NetworkManager -u notes-hostd --no-pager | tail -40' || true
				fail "$2"
			}
			sleep 3
		done
	}
	# way_out: the link the VM sends to an address off its LAN by.
	way_out() { on_vm ip -4 route get 198.51.100.1 | sed -n 's/.* dev \([^ ]*\).*/\1/p'; }
	local both='.mode == "auto" and .active == "uplink" and ([.uplinks[] | .role + " " + .state] == ["uplink online", "edge online"]) and all(.uplinks[]; .addresses | length > 0)'
	uplinks_are "$both" "the two uplinks are not online, the first in use"
	[[ $(way_out) == uplink ]] || { on_vm ip route; fail "the traffic does not leave by the first uplink"; }
	on_vm nmcli -t -f DEVICE,STATE device >"$WORK/nm.txt" && grep -qx 'edge:connected' "$WORK/nm.txt" && grep -qx 'uplink:unmanaged' "$WORK/nm.txt" ||
		{ cat "$WORK/nm.txt"; fail "NetworkManager does not have edge alone"; }
	# Its address is its DHCP's: the override and the attach's static one, of the releases before, set nothing.
	on_vm ip -4 -o addr show dev edge | lacks -q ' 192\.0\.2\.' || fail "edge keeps the address networkd gave it before it was an uplink"
	# The containers ask names at the VM's own resolver: one on the stack's bridge reaches it through
	# the VM's firewall (postgres runs on the host's network: its image alone is used).
	local img net
	img=$(on_vm sudo docker inspect --format "'{{.Config.Image}}'" "$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=postgres)")
	net=$(on_vm sudo docker inspect --format "'{{range \$n, \$_ := .NetworkSettings.Networks}}{{\$n}} {{end}}'" "$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)")
	net=${net%% *}
	[[ -n $img && -n $net && $net != host ]] || fail "the postgres image '$img' and the api's network '$net'"
	# lookup <server>: what a container of the stack's network is answered for the VM's name, by the
	# server given or (empty) by its own, in one order.
	lookup() {
		on_vm "sudo docker run --rm --network $net --entrypoint sh $img -c 'cat /etc/resolv.conf; echo ==; nslookup $ADDR $1 2>&1; true'" >"$WORK/named.txt" 2>&1 || { cat "$WORK/named.txt"; fail "a lookup in a container"; }
		sed '1,/^==$/d' "$WORK/named.txt" | sed '1,/^$/d' | grep -E '^(Name|Address)|find' | sort -u || true
	}
	named() { # <when> <the uplink in use>
		local deadline=$((SECONDS + 60)) server own direct
		# resolved asks the servers of the uplink in use alone.
		until on_vm resolvectl domain >"$WORK/domains.txt" && grep -qE "\\($2\\):.* ~\\.\$" "$WORK/domains.txt" && [[ $(grep -c '~\.' "$WORK/domains.txt") == 1 ]]; do
			((SECONDS < deadline)) || { on_vm resolvectl domain || true; fail "resolved does not ask $2's servers alone $1"; }
			sleep 2
		done
		# The VM's name is the network's to answer, whatever it answers (the network step made the
		# address static: the LAN's DNS may have dropped the lease's): never an address resolved makes up.
		deadline=$((SECONDS + 60))
		until own=$(lookup "") && grep -q '169\.254\.53\.53' "$WORK/named.txt" &&
			server=$(on_vm resolvectl status "$2" | sed -n 's/^ *Current DNS Server: *//p') && [[ -n $server ]] &&
			direct=$(lookup "$server") && [[ -n $own && $own == "$direct" ]] && ! grep -qE 'SERVFAIL|REFUSED' <<<"$own"; do
			((SECONDS < deadline)) || {
				printf 'the VM'"'"'s resolver:\n%s\n%s, asked directly:\n%s\n' "$own" "${server:-no server}" "${direct:-}"
				cat "$WORK/named.txt"; on_vm "cat /etc/docker/daemon.json; resolvectl status; ip addr show lo; sudo ss -lunp; sudo nft list chain inet notes input" || true
				fail "a container asking the VM's own resolver is not told of the VM's name what the network's DNS answers $1"
			}
			sleep 3
		done
	}
	named "with both uplinks" uplink
	[[ $(on_vm readlink /etc/resolv.conf) == ../run/systemd/resolve/stub-resolv.conf ]] || fail "the VM's own lookups do not go through resolved's stub"
	# A VPN's shape on the VM: its device, a client behind it in a namespace of its own, the rules and
	# the table it adds itself, and its masquerade.
	on_vm "cat >/tmp/vpn.sh" <<'SH'
set -e
ip netns add vpnclient
ip link add tailscale0 type veth peer name c0 netns vpnclient
ip addr add 100.64.0.1/24 dev tailscale0
ip link set tailscale0 up
ip -n vpnclient addr add 100.64.0.2/24 dev c0
ip -n vpnclient link set c0 up
ip -n vpnclient link set lo up
ip -n vpnclient route add default via 100.64.0.1
ip rule add pref 5210 fwmark 0x80000/0xff0000 lookup main
ip rule add pref 5230 fwmark 0x80000/0xff0000 lookup default
ip rule add pref 5250 fwmark 0x80000/0xff0000 unreachable
ip rule add pref 5270 lookup 52
ip route add 100.64.9.0/24 dev tailscale0 table 52
SH
	on_vm sudo sh /tmp/vpn.sh || fail "the VPN's device and its client on the VM"
	vpn_kept() {
		[[ $(on_vm ip rule show | grep -cE '^52[1357]0:') == 4 && $(on_vm ip route show table 52) == "100.64.9.0/24 dev tailscale0"* ]] ||
			{ on_vm 'ip rule show; ip route show table 52' || true; fail "the VPN's rules or routes are gone $1"; }
	}
	# client_out <address> <what>: the tunnel's client reaches this host, masqueraded to that address.
	client_out() {
		[[ $(on_vm sudo ip netns exec vpnclient curl -s -m 10 "http://$MIRROR_IP:$port/page") == "reached as $1" ]] ||
			{ on_vm 'sudo nft list table inet notes; ip route; ip rule' || true; tail -5 "$WORK/check.log"; fail "the tunnel's client does not get out $2"; }
	}
	vpn_kept "before anything"
	on_vm sudo networkctl reload
	vpn_kept "after networkd's reload"
	on_vm sudo systemctl restart systemd-networkd
	uplinks_are "$both" "the uplinks after networkd's restart"
	vpn_kept "after networkd's restart"
	# Both uplinks are on this host's link, each with a route to it ranked as its default one: what the
	# tunnel's client sends here leaves by the uplink in use too.
	local ip_uplink ip_edge gw
	ip_uplink=$(on_vm ip -4 -o addr show dev uplink | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | sed -n 1p)
	ip_edge=$(on_vm ip -4 -o addr show dev edge | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | sed -n 1p)
	[[ -n $ip_uplink && -n $ip_edge && $ip_uplink != "$ip_edge" ]] || fail "the uplinks' addresses: '$ip_uplink', '$ip_edge'"
	client_out "$ip_uplink" "by the first uplink"
	# The resolver is the containers' alone: the tunnel's client gets no answer of it.
	! on_vm sudo ip netns exec vpnclient timeout 5 bash -c "'echo >/dev/tcp/169.254.53.53/53'" 2>/dev/null || fail "the tunnel's client reaches the VM's resolver"
	# The primary reaches nothing on the check's port: the VM goes by edge, its address and this SSH
	# session's kept; and comes back.
	on_vm sudo nft "'add table inet cut; add chain inet cut out { type filter hook output priority -300; }; add rule inet cut out oifname uplink tcp dport $port drop'" || fail "cutting the first uplink"
	uplinks_are '.active == "edge" and .uplinks[0].state == "no-internet" and .uplinks[1].state == "online"' "the VM does not leave the uplink that stopped reaching the check"
	[[ $(way_out) == edge ]] || { on_vm ip route; fail "the traffic does not leave by edge"; }
	on_vm ip -4 -o addr show dev uplink | drained -qF " $ip_uplink/" || fail "the primary lost its address with its rank"
	vpn_kept "after the primary's change of rank"
	client_out "$ip_edge" "by the second uplink"
	named "by the second uplink" edge
	on_vm sudo nft delete table inet cut || fail "giving the first uplink back"
	uplinks_are "$both" "the VM does not come back to the first uplink"
	# prefer, then force: edge alone, the primary's default route behind one to nowhere.
	on_vm notes-stow uplinks prefer edge >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks prefer"; }
	uplinks_are '.mode == "prefer" and .active == "edge" and .uplinks[0].state == "online"' "edge preferred is not in use"
	on_vm notes-stow uplinks force edge >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks force"; }
	uplinks_are '.mode == "force" and .active == "edge" and .uplinks[0].state == "off"' "edge forced is not in use"
	on_vm sudo ip link set edge down
	uplinks_are '(has("active") | not) and .uplinks[1].state == "down"' "with the forced uplink down, another is in use"
	! on_vm ip -4 route get 198.51.100.1 >"$WORK/route.txt" 2>&1 || { cat "$WORK/route.txt"; fail "the traffic takes another way than the uplink forced"; }
	on_vm sudo ip link set edge up
	uplinks_are '.active == "edge"' "the forced uplink does not come back"
	# The other way: the primary forced, edge disconnected; then metered, whatever uplink is in use.
	on_vm notes-stow uplinks force uplink >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks force uplink"; }
	uplinks_are '.active == "uplink" and .uplinks[1].state == "off"' "the primary forced is not in use"
	[[ $(on_vm nmcli -t -f DEVICE,STATE device | sed -n 's/^edge://p') != connected ]] || fail "edge is connected with the primary forced"
	# A mode outlives a reboot, and the boot renders it before the network starts.
	on_vm notes-stow uplinks force edge >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks force edge"; }
	uplinks_are '.active == "edge"' "edge forced again"
	boot=$(boot_id)
	rc=0; on_vm sudo notes-stow reboot --drain-secs 0 >"$WORK/uplinks-reboot.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/uplinks-reboot.txt"; fail "the reboot with an uplink forced exited $rc"; }
	back_on 1.0.5 active "with an uplink forced" "$boot"
	uplinks_are '.mode == "force" and .active == "edge" and .uplinks[0].state == "off"' "the mode did not outlive the reboot"
	# Metered: an upgrade is refused before it looks for anything (asked of the daemon, as the verb finds
	# no later release to ask it for); --metered goes on to its checks, which find that same release.
	# ssh prints the VM's banner on stderr: the answer is stdout alone.
	upgrade_asked() { on_vm "curl -s --unix-socket /run/notes/host.sock -d '$1' http://host/v1/upgrade" >"$WORK/metered.txt" 2>"$WORK/metered.err" || { cat "$WORK/metered.txt" "$WORK/metered.err"; fail "asking the daemon for an upgrade"; }; }
	on_vm sudo nmcli connection modify --temporary notes-edge connection.metered yes && on_vm sudo nmcli device reapply edge >/dev/null || fail "marking edge metered"
	uplinks_are '.metered and .active == "edge"' "edge is not told metered"
	upgrade_asked '{"dry_run": true, "version": "1.0.5"}'
	jq -e '.refused and (.error | contains("the uplink in use, edge, is metered: the upgrade waits")) and (.fix | contains("notes-stow upgrade --metered"))' "$WORK/metered.txt" >/dev/null ||
		{ cat "$WORK/metered.txt"; fail "an upgrade on a metered uplink is not refused, naming --metered"; }
	upgrade_asked '{"dry_run": true, "version": "1.0.5", "metered": true}'
	jq -e '.error | contains("does not come after")' "$WORK/metered.txt" >/dev/null || { cat "$WORK/metered.txt"; fail "--metered does not go on to the upgrade's checks"; }
	on_vm notes-stow status >"$WORK/status.txt" 2>&1 && grep -q '^uplink     edge (metered: .*; mode force edge$' "$WORK/status.txt" || { cat "$WORK/status.txt"; fail "status does not tell the metered uplink"; }
	on_vm notes-stow uplinks auto >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks auto"; }
	uplinks_are "$both" "auto does not bring the first uplink back"
	[[ -z $(on_vm sudo ls /run/NetworkManager/system-connections) ]] && ! on_vm sudo test -e /usr/local/notes/uplinks.yaml || fail "auto leaves a mode's files"
	kill "$pid" 2>/dev/null || true
}

# The access point on the VM (its second simulated radio in a namespace of its own, /tmp/ap.sh <radio>):
# a WPA2 network with a DHCP server, its way out the tunnel device the release forwards out of its uplinks.
AP_SH=$(cat <<'SH'
set -e
radio=$1
ip netns add ap
iw phy "$(cat "/sys/class/net/$radio/phy80211/name")" set netns name ap
ip link add tailscale0 type veth peer name c0 netns ap
ip addr add 100.64.0.1/24 dev tailscale0
ip link set tailscale0 up
ip -n ap addr add 100.64.0.2/24 dev c0
ip -n ap link set c0 up
ip -n ap link set lo up
ip -n ap route add default via 100.64.0.1
ip -n ap addr add 10.91.0.1/24 dev "$radio"
ip netns exec ap sysctl -qw net.ipv4.ip_forward=1
ip netns exec ap nft 'add table ip out; add chain ip out nat { type nat hook postrouting priority srcnat; }; add rule ip out nat oifname c0 masquerade'
printf 'network={\n ssid="probe"\n mode=2\n frequency=2412\n key_mgmt=WPA-PSK\n proto=RSN\n pairwise=CCMP\n psk="probe-passphrase"\n}\n' >/run/ap.conf
ip netns exec ap wpa_supplicant -B -D nl80211 -i "$radio" -c /run/ap.conf -P /run/ap.pid
ip netns exec ap dnsmasq --interface="$radio" --bind-interfaces --port=0 --dhcp-range=10.91.0.10,10.91.0.20,1h --dhcp-leasefile=/run/ap.leases --pid-file=/run/ap-dhcp.pid
SH
)

step_radio() {
	step "a release with a Wi-Fi radio among its uplinks: the stack's service connects it over the system bus under its own uid, which reaches no more than the uplinks; it is ranked whatever metric its profile has, closed to what names no interface; the VM boots and is up with its primary down"
	python3 - "$P" <<'PY'
import sys
root = sys.argv[1]
def edit(path, *pairs):
    s = open(path).read()
    for old, new in pairs:
        assert s.count(old) == 1, (path, old)
        s = s.replace(old, new)
    open(path, "w").write(s)
edit(root + "/stowage.yaml",
    ("    edge: { reason: \"the second uplink\" }\n", "    edge: { reason: \"the second uplink\" }\n    air: { kind: wifi, reason: \"the third uplink\" }\n"),
    ("  uplinks: { order: [uplink, edge], ", "  modules:\n    mac80211_hwsim: { load: true, options: { radios: \"2\" }, reason: \"the VM has no radio: two simulated ones, the second the access point's\" }\n  uplinks: { order: [uplink, edge, air], app: { service: radio, uid: 10001 }, "),
    ("    tcpdump: {", "    iw: { reason: \"the access point's radio\" }\n    dnsmasq-base: { reason: \"the access point's DHCP\" }\n    tcpdump: {"))
# The service: the host's own nmcli, under the host's loader, in a container of Docker's defaults.
edit(root + "/deploy/compose.yaml", ("\nservices:\n", """
services:
  radio:
    image: ${STOWAGE_IMAGE_POSTGRES}
    user: "10001:10001"
    entrypoint: ["sleep", "infinity"]
    healthcheck: { disable: true }
    volumes:
      - /run/dbus/system_bus_socket:/run/dbus/system_bus_socket
      - /usr:/host/usr:ro
    restart: unless-stopped
"""))
PY
	release 1.0.6
	local boot rc=0 app
	boot=$(boot_id)
	on_vm sudo notes-stow upgrade --yes --skip-backup >"$WORK/radio-upgrade.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/radio-upgrade.txt"; fail "the upgrade to the release with a radio exited $rc"; }
	back_on 1.0.6 active "with a radio" "$boot"
	# The check's page is gone with the step before: the uplinks are up and reach nothing, which ranks them as well.
	uplinks_are '[.uplinks[] | .role] == ["uplink", "edge", "air"] and .uplinks[2].state == "down"' "the radio no one connected is not told down"
	local radio
	radio=$(on_vm 'for d in /sys/class/net/*; do [ ! -e $d/phy80211 ] || echo ${d##*/}; done' | grep -v '^air$')
	[[ $radio == wlan[0-9] ]] || { on_vm ip -br link; fail "of the two radios, one named air and the other by the kernel: '$radio'"; }
	on_vm "cat >/tmp/ap.sh" <<<"$AP_SH"
	on_vm sudo sh /tmp/ap.sh "$radio" || fail "the access point on the VM"
	app=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=radio)
	[[ -n $app ]] || { on_vm notes-stow ps || true; fail "the radio's service does not run"; }
	# app_nm <args>: nmcli in the service's container.
	app_nm() { on_vm sudo docker exec "$app" /host/usr/lib64/ld-linux-x86-64.so.2 --library-path /host/usr/lib/x86_64-linux-gnu /host/usr/bin/nmcli "$@"; }
	app_nm -t general permissions >"$WORK/radio-perm.txt" 2>&1 || {
		cat "$WORK/radio-perm.txt"; on_vm 'sudo docker info --format "{{.SecurityOptions}}"; sudo journalctl -b -k --no-pager | grep -i apparmor | tail -5; sudo journalctl -b -u dbus -u polkit --no-pager | tail -20' || true
		fail "the service does not reach NetworkManager on the host's bus"
	}
	[[ $(sed -n 's/^org\.freedesktop\.NetworkManager\.\(.*\):yes$/\1/p' "$WORK/radio-perm.txt" | sort | tr '\n' ' ') == "enable-disable-wifi enable-disable-wwan network-control settings.modify.system wifi.scan " ]] ||
		{ cat "$WORK/radio-perm.txt"; fail "what polkit lets the service do"; }
	app_nm connection add save no type wifi con-name app ifname air ssid probe wifi-sec.key-mgmt wpa-psk wifi-sec.psk probe-passphrase ipv4.route-metric 5 ipv6.method disabled >"$WORK/radio-add.txt" 2>&1 ||
		{ cat "$WORK/radio-add.txt"; fail "the service adds no connection"; }
# NetworkManager connects it by itself, and tries again when the access point answers no scan in its
	# 25 s, as one just started may.
	uplinks_are '.uplinks[2] | (.state == "online" or .state == "no-internet") and (.addresses | length > 0)' "the radio the service gave a connection is not up"
	# air_metric <most> <least>: the radio's default route is ranked between them within 30 s.
	air_metric() {
		local m until=$((SECONDS + 30))
		until m=$(on_vm ip -4 route show default dev air | sed -n 's/.* metric \([0-9]*\).*/\1/p') && [[ -n $m ]] && ((m == $1 || m == $1 + 20000)); do
			((SECONDS < until)) || { on_vm ip route show default; fail "the radio's default route has the metric '$m' $2, not $1"; }
			sleep 2
		done
	}
	air_metric 300 "with one of its profile's own"
	# The primary is out of the service's reach, as is what is no connection's.
	app_nm device set uplink managed yes >/dev/null 2>&1 || true
	app_nm connection add save no type ethernet con-name grab ifname uplink ipv4.method manual ipv4.addresses 203.0.113.9/24 ipv6.method disabled >/dev/null 2>&1 || fail "adding a connection for the primary, the check's control"
	! app_nm -w 20 connection up grab >"$WORK/radio-grab.txt" 2>&1 || { cat "$WORK/radio-grab.txt"; fail "the service takes the primary"; }
	on_vm nmcli -t -f DEVICE,STATE device | drained -qx 'uplink:unmanaged' || fail "NetworkManager manages the primary"
	app_nm connection delete grab >/dev/null 2>&1 || true
	! app_nm networking off >/dev/null 2>&1 || fail "the service turns all networking off"
	! app_nm general hostname other >/dev/null 2>&1 || fail "the service changes the host's name"
	# Closed on the radio, as nothing names it: SSH open to all is the image's rule, and this VM's has sources.
	local at
	at=$(on_vm ip -4 -o addr show dev air | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p')
	on_vm sudo ip netns exec ap ping -c 2 -W 3 "$at" >/dev/null || fail "the access point does not reach the radio: the check's control"
	timeout 10 bash -c "exec 3<>/dev/tcp/$ADDR/443" || fail "the front is not open on the primary: the check's control"
	! on_vm sudo ip netns exec ap timeout 5 bash -c "'exec 3<>/dev/tcp/$at/443'" 2>/dev/null || fail "the front is open on the radio"
	on_vm sudo nft list chain inet notes input | drained -q 'iifname != "air" tcp dport' || { on_vm sudo nft list chain inet notes input; fail "the front's ports are not held off the radio"; }
	# prefer and force move it, its connection kept.
	on_vm notes-stow uplinks prefer air >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks prefer air"; }
	air_metric 50 "preferred"
	uplinks_are '.active == "air"' "the radio preferred is not in use"
	[[ $(way_out) == air ]] || { on_vm ip route; fail "the traffic does not leave by the radio"; }
	on_vm notes-stow uplinks force edge >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks force edge"; }
	air_metric 26300 "with another forced"
	uplinks_are '.active == "edge" and .uplinks[2].state == "off"' "edge forced is not in use beside the radio"
	on_vm nmcli -t -f DEVICE,STATE device | drained -qx 'air:connected' || fail "the radio is disconnected with another forced"
	app_nm -w 60 connection up app >/dev/null 2>&1 || fail "the service connects the radio again"
	air_metric 26300 "connected again, with another forced"
	on_vm notes-stow uplinks auto >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks auto"; }
	air_metric 300 "back in auto"
	# A boot with the primary down, its link kept so from before networkd starts: this host reaches the VM at edge's address.
	local file edge started
	file=$(on_vm networkctl status uplink | sed -n 's/^ *Network File: *//p'); file=${file##*/}
	edge=$(on_vm ip -4 -o addr show dev edge | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p')
	[[ -n $file && -n $edge ]] || fail "the primary's network file '$file' and edge's address '$edge'"
	on_vm sudo tee /etc/systemd/system/cable-out.service >/dev/null <<UNIT
[Unit]
DefaultDependencies=no
Before=systemd-networkd.service
After=local-fs.target
[Service]
Type=oneshot
ExecStart=/bin/sh -c 'mkdir -p "/run/systemd/network/$file.d" && printf "[Link]\\\\nActivationPolicy=always-down\\\\nRequiredForOnline=yes\\\\n" >"/run/systemd/network/$file.d/99-cable.conf"'
[Install]
WantedBy=systemd-networkd.service
UNIT
	on_vm sudo systemctl enable --quiet cable-out.service || fail "taking the primary down at the next boot"
	boot=$(boot_id)
	rc=0; on_vm sudo notes-stow reboot --drain-secs 0 >"$WORK/radio-reboot.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/radio-reboot.txt"; fail "the reboot with the primary down exited $rc"; }
	local VM_IP=$edge
	back_on 1.0.6 active "with its primary down" "$boot"
	healthy_postgres "with its primary down"
	on_vm ip -br link show uplink | drained -q '^uplink .*DOWN' || { on_vm ip -br addr; fail "the primary is up: the check proves nothing"; }
	uplinks_are '.active == "edge" and .uplinks[0].state == "down"' "with the primary down, edge is not in use"
	started=$(on_vm systemctl show -P ExecMainExitTimestampMonotonic systemd-networkd-wait-online.service)
	started=$((started / 1000000 - $(on_vm systemctl show -P ExecMainStartTimestampMonotonic systemd-networkd-wait-online.service) / 1000000))
	((started >= 14 && started <= 60)) || fail "the boot waited $started s for the network with the primary down"
	on_vm "sudo systemctl disable --quiet cable-out.service; sudo rm -rf /etc/systemd/system/cable-out.service '/run/systemd/network/$file.d/99-cable.conf'; sudo networkctl reload; sudo networkctl up uplink" || fail "bringing the primary back"
	uplinks_are '.uplinks[0] | .state != "down" and (.addresses | length > 0)' "the primary does not come back"
}

# The VM's LAN without a NIC for it: each port a veth pair, its other end a client in a namespace of
# its own. The DHCP server answers there alone, never on the network the VM is on.
LAN_SH=$(cat <<'SH'
set -e
for n in 1 2; do
	ip netns add "pc$n"
	ip link add "port$n" type veth peer name e netns "pc$n"
	ip -n "pc$n" link set e address "02:00:00:00:77:0$n"
	ip -n "pc$n" link set lo up
	ip -n "pc$n" link set e up
done
ip link show tailscale0 >/dev/null 2>&1 || {
	ip netns add vpnpeer
	ip link add tailscale0 type veth peer name c0 netns vpnpeer
	ip addr add 100.64.0.1/24 dev tailscale0
	ip link set tailscale0 up
	ip -n vpnpeer addr add 100.64.0.2/24 dev c0
	ip -n vpnpeer link set c0 up
	ip -n vpnpeer route add default via 100.64.0.1
}
# In /run: the VM's /tmp runs no program (noexec), and udhcpc says nothing of a script it cannot run.
cat >/run/lease.sh <<'L'
#!/bin/sh
case $1 in bound|renew) ip addr flush dev $interface; ip addr add $ip/$mask dev $interface; ip route replace default via $router; echo "$ip $router $dns";; esac
L
chmod +x /run/lease.sh
SH
)

step_lan() {
	step "a release with a LAN: a bridge over two ports, up with neither there, leases its clients an address, answers their DNS, and lets them reach each other, out by the uplink in use and a VPN's peer; the operator moves it, the app only reads it; its leases outlive a reboot"
	local port boot rc=0 pid
	port=$(free_port)
	python3 "$WORK/check.py" "$MIRROR_IP" "$port" 2>"$WORK/check.log" &
	pid=$!
	CLEANUP+=("kill $pid 2>/dev/null")
	python3 - "$P/stowage.yaml" "http://$MIRROR_IP:$port/check" <<'PY'
import re, sys
path, check = sys.argv[1:]
s = open(path).read()
air = "    air: { kind: wifi, reason: \"the third uplink\" }\n"
assert s.count(air) == 1
s = s.replace(air, air + """    port1: { optional: true, reason: "the LAN's first port" }
    port2: { optional: true, reason: "the LAN's second port" }
    lan: { kind: bridge, members: [port1, port2], address: 192.168.77.1/24, dhcp: { pool: 192.168.77.100-192.168.77.149, lease: 1h }, forward: [uplink, edge, ts], reason: "the box's LAN" }
""")
s, n = re.subn(r"(ts: \{ kind: tun, device: tailscale0, forward: \[uplink, edge)\]", r"\1, lan]", s)
assert n == 1, "ts"
s, n = re.subn(r'check: "[^"]*"', 'check: "%s"' % check, s)
assert n == 1, "check"
assert s.count("    tcpdump: {") == 1
s = s.replace("    tcpdump: {", "    busybox: { reason: \"a DHCP client for the test's LAN\" }\n    tcpdump: {")
open(path, "w").write(s)
PY
	release 1.0.7
	boot=$(boot_id)
	on_vm sudo notes-stow upgrade --yes --skip-backup >"$WORK/lan-upgrade.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/lan-upgrade.txt"; fail "the upgrade to the release with a LAN exited $rc"; }
	back_on 1.0.7 active "with a LAN" "$boot"
	healthy_postgres "with a LAN"
	# lan_is <jq test> <what>: `lan --json` passes the test within a minute.
	lan_is() {
		local deadline=$((SECONDS + 60))
		until on_vm notes-stow lan --json >"$WORK/lan.json" 2>"$WORK/lan.err" && jq -e "$1" "$WORK/lan.json" >/dev/null; do
			((SECONDS < deadline)) || {
				cat "$WORK/lan.err" "$WORK/lan.json"
				on_vm 'networkctl list; networkctl status lan; systemctl status systemd-networkd-persistent-storage.service var-lib-systemd-network.mount --no-pager; sudo ls -lR /usr/local/networkd; sudo nft list table inet notes; sudo journalctl -b -u systemd-networkd -u notes-hostd --no-pager | tail -40' || true
				fail "$2"
			}
			sleep 2
		done
	}
	lan_is '.lans[0] | .role == "lan" and .addresses == ["192.168.77.1/24"] and ([.ports[].state] == ["absent", "absent"]) and .leases == [] and (has("clash") or has("error") | not)' "the LAN is not up with no port there"
	on_vm findmnt -n -o SOURCE /var/lib/systemd/network | drained -q '\[/networkd\]$' || { on_vm findmnt /var/lib/systemd/network || true; fail "networkd's leases are not on the persistent partition"; }
	on_vm "cat >/tmp/lan.sh" <<<"$LAN_SH"
	on_vm sudo sh /tmp/lan.sh || fail "the LAN's ports and clients on the VM"
	lan_is '[.lans[0].ports[].state] == ["up", "up"]' "the ports are not the bridge's"
	# lease <n>: the client n's address, router and DNS server, by DHCP.
	lease() { on_vm sudo ip netns exec "pc$1" busybox udhcpc -i e -n -q -t 5 -T 3 -s /run/lease.sh -x "hostname:pc$1" 2>"$WORK/lease$1.err" | sed -n '/^[0-9.]* [0-9.]* /p'; }
	local a b
	a=$(lease 1); b=$(lease 2)
	[[ $a =~ ^192\.168\.77\.1[0-4][0-9]\ 192\.168\.77\.1\ 192\.168\.77\.1$ && $b =~ ^192\.168\.77\.1[0-4][0-9]\ 192\.168\.77\.1\ 192\.168\.77\.1$ && $a != "$b" ]] ||
		{ cat "$WORK"/lease[12].err; on_vm 'findmnt -T /run/lease.sh; ls -l /run/lease.sh; sudo /run/lease.sh; echo "lease.sh: $?"; sudo journalctl -b -k --no-pager | grep -i apparmor | tail -5; sudo nft list table inet notes; networkctl status lan' || true; fail "the clients' leases: '$a', '$b'"; }
	lan_is '[.lans[0].leases[] | .hostname + " " + .mac] | sort == ["pc1 02:00:00:00:77:01", "pc2 02:00:00:00:77:02"]' "the leases told are not the clients'"
	on_vm notes-stow status >"$WORK/status.txt" 2>&1 && grep -q '^lan        lan 192.168.77.1/24; 2 DHCP client(s)$' "$WORK/status.txt" || { cat "$WORK/status.txt"; fail "status does not tell the LAN"; }
	pc() { local n=$1; shift; on_vm sudo ip netns exec "pc$n" "$@"; }
	pc 1 ping -c 2 -W 3 "${b%% *}" >/dev/null || { on_vm 'sudo nft list chain inet notes forward; sudo iptables -S' || true; fail "the LAN's clients do not reach each other"; }
	pc 1 ping -c 2 -W 3 100.64.0.2 >/dev/null || fail "a LAN client does not reach the VPN's peer"
	local peer
	peer=$(on_vm 'ip netns list' | sed -n 's/^\(vpnpeer\|vpnclient\|ap\).*/\1/p' | sed -n 1p)
	on_vm sudo ip netns exec "$peer" ping -c 2 -W 3 "${a%% *}" >/dev/null || fail "the VPN's peer does not reach a LAN client"
	# Names: the VM's resolver behind the LAN's address, over UDP and TCP, and by no other way in.
	pc 1 busybox nslookup "$ADDR" 192.168.77.1 >"$WORK/lan-dns.txt" 2>&1 || grep -qE 'NXDOMAIN|find' "$WORK/lan-dns.txt" || { cat "$WORK/lan-dns.txt"; fail "a LAN client's DNS question is not answered"; }
	pc 1 timeout 5 bash -c "'echo >/dev/tcp/192.168.77.1/53'" || fail "the LAN's DNS does not answer over TCP"
	! pc 1 timeout 5 bash -c "'echo >/dev/tcp/169.254.53.53/53'" 2>/dev/null || fail "a LAN client reaches the VM's resolver by its own address"
	# Out, by each uplink in turn, under its address.
	local ip_uplink ip_edge
	ip_uplink=$(on_vm ip -4 -o addr show dev uplink | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | sed -n 1p)
	ip_edge=$(on_vm ip -4 -o addr show dev edge | sed -n 's/.* inet \([0-9.]*\)\/.*/\1/p' | sed -n 1p)
	lan_out() {
		[[ $(pc 1 curl -s -m 10 "http://$MIRROR_IP:$port/page") == "reached as $1" ]] || { on_vm 'ip route; sudo nft list table inet notes' || true; tail -5 "$WORK/check.log"; fail "a LAN client does not get out $2"; }
	}
	uplinks_are '.active == "uplink" and .uplinks[0].state == "online" and .uplinks[1].state == "online"' "the uplinks beside the LAN"
	lan_out "$ip_uplink" "by the first uplink"
	on_vm notes-stow uplinks prefer edge >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks prefer edge beside the LAN"; }
	uplinks_are '.active == "edge"' "edge preferred is not in use beside the LAN"
	lan_out "$ip_edge" "by the second uplink"
	on_vm notes-stow uplinks auto >"$WORK/uplinks.txt" 2>&1 || { cat "$WORK/uplinks.txt"; fail "uplinks auto beside the LAN"; }
	# An address kept for a client moves nothing; a move waits for its confirmation, and comes back.
	on_vm notes-stow network set --role lan --mode static --dhcp-reserve 02:00:00:00:77:02=192.168.77.20 >"$WORK/lan-set.txt" 2>&1 && grep -q '^applied' "$WORK/lan-set.txt" && ! grep -q confirm "$WORK/lan-set.txt" ||
		{ cat "$WORK/lan-set.txt"; fail "an address kept for a client"; }
	b=$(lease 2)
	[[ $b == "192.168.77.20 "* ]] || fail "the client with an address kept has '$b'"
	! on_vm notes-stow network set --role lan --mode static --address 10.77.0.1/24 >"$WORK/lan-set.txt" 2>&1 && grep -q -- '--dhcp-pool' "$WORK/lan-set.txt" || { cat "$WORK/lan-set.txt"; fail "a move out of the pool is not refused, naming the flag"; }
	on_vm notes-stow network set --role lan --mode static --address 10.77.0.1/24 --dhcp-pool 10.77.0.100-10.77.0.149 --dhcp-reserve none >"$WORK/lan-set.txt" 2>&1 || { cat "$WORK/lan-set.txt"; fail "moving the LAN"; }
	a=$(lease 1)
	[[ $a =~ ^10\.77\.0\.1[0-4][0-9]\ 10\.77\.0\.1\ 10\.77\.0\.1$ ]] || fail "the moved LAN leases '$a'"
	lan_out "$ip_uplink" "from the LAN moved"
	on_vm notes-stow network revert >"$WORK/lan-set.txt" 2>&1 || { cat "$WORK/lan-set.txt"; fail "the LAN's revert"; }
	lan_is '.lans[0].addresses == ["192.168.77.1/24"] and .lans[0].reservations == [{"mac": "02:00:00:00:77:02", "address": "192.168.77.20"}]' "the LAN does not come back"
	a=$(lease 1); b=$(lease 2)
	[[ $a == "192.168.77.1"??\ * && $b == "192.168.77.20 "* ]] || fail "the leases after the revert: '$a', '$b'"
	# A reboot, the clients gone with it: the leases are networkd's table's, as no client asks again.
	boot=$(boot_id)
	rc=0; on_vm sudo notes-stow reboot --drain-secs 0 >"$WORK/lan-reboot.txt" 2>&1 || rc=$?
	[[ $rc == 0 || $rc == 255 ]] || { cat "$WORK/lan-reboot.txt"; fail "the reboot with a LAN exited $rc"; }
	back_on 1.0.7 active "with a LAN, rebooted" "$boot"
	# networkd starts the server, and reads its table, once a port is plugged: one is, with no client.
	lan_is '[.lans[0].ports[].state] == ["absent", "absent"]' "a port of the LAN is there after the reboot"
	on_vm 'sudo ip link add port1 type veth peer name cable1 && sudo ip link set cable1 up' || fail "plugging the LAN's port after the reboot"
	lan_is '.lans[0] | .ports[0].state == "up" and ([.leases[].address] | sort == (["'"${a%% *}"'", "192.168.77.20"] | sort))' "the leases did not outlive the reboot"
	kill "$pid" 2>/dev/null || true
}

step_recovery() {
	step "the recovery system answers over SSH, behind the bundle's firewall, without the project's kernel arguments; nothing but SSH and DHCP listens beyond loopback, no account has a password"
	# The recovery system serves a host key of its own, not the active system's that known_hosts
	# holds: each attempt takes the key it is served into a file of its own (one taken from the active
	# system before it rebooted is never kept), and the recovery mark tells which system answered. It
	# holds the VM's lease and name, both checked once it answers: the wait tries the address, then
	# the name, so a recovery system that answers elsewhere fails on what it holds, not on a timeout.
	on_recovery() {
		rm -f "$WORK/known_hosts.recovery"
		ssh -o BatchMode=yes -o ConnectTimeout=10 -o StrictHostKeyChecking=accept-new -o UserKnownHostsFile="$WORK/known_hosts.recovery" \
			-i "$KEY" -o IdentitiesOnly=yes "ops@$RECOVERY" -- "$@"
	}
	# recovery_lost <what>: a system that answered stopped answering, which fails the step; what this host
	# sees, and what the VM's journal says once it answers again within 5 minutes, tell why.
	recovery_lost() {
		echo "--- $1: the recovery system stopped answering at $RECOVERY; the name $ADDR gives:"
		getent ahosts "$ADDR" || true
		ip neigh show | grep -F "$RECOVERY" || true
		local until=$((SECONDS + 300)) r
		while ((SECONDS < until)); do
			for r in "$RECOVERY" "$VM_IP" "$ADDR"; do
				# shellcheck disable=SC2016 # expanded on the VM
				if RECOVERY=$r on_recovery 'echo "--- answers at '"$r"', up $(cut -d" " -f1 /proc/uptime) s:"; ip -br addr; sudo journalctl -b -u systemd-networkd --no-pager | tail -40'; then
					fail "the recovery system stopped answering ($1), and answered again"
				fi
			done
			sleep 15
		done
		fail "the recovery system stopped answering ($1)"
	}
	# recovery_failed <exit status> <what>: ssh's own 255 is a system that stopped answering; any other is
	# what ran failing on a system that answers.
	recovery_failed() {
		[[ $1 != 255 ]] || recovery_lost "$2"
		fail "$2 on the recovery system exited $1"
	}
	# Without the network step, the active system's IPv4 address and lease are read here.
	VM_IP=${VM_IP:-$vm4}
	[[ -n ${VM_CLIENTID:-} ]] || vm_lease
	on_vm 'sudo grub2-editenv /oem/grubenv set next_entry=recovery && sudo systemctl reboot' >/dev/null 2>&1 || true
	deadline=$((SECONDS + 600))
	until for RECOVERY in "$VM_IP" "$ADDR"; do on_recovery test -e /run/cos/recovery_mode 2>>"$WORK/recovery.log" && break; RECOVERY=; done; [[ -n $RECOVERY ]]; do
		((SECONDS < deadline)) || {
			tail -20 "$WORK/recovery.log"
			# shellcheck disable=SC2016 # expanded on the VM
			on_vm 'echo "the active system answers, boot $(cat /proc/sys/kernel/random/boot_id)"; sudo grub2-editenv /oem/grubenv list' || true
			fail "the recovery system was not reached over SSH within 10 minutes"
		}
		sleep 15
	done
	echo "recovery: answers at $RECOVERY"
	# The address that answered is kept from here on.
	recovery_name=$RECOVERY
	# shellcheck disable=SC2016 # expanded on the VM
	RECOVERY=$(on_recovery 'set -- $SSH_CONNECTION; echo "$3"') && [[ -n $RECOVERY ]] || { RECOVERY=$recovery_name; recovery_lost "its address"; }
	echo "recovery: its address is $RECOVERY"
	# It keeps the VM's name (Kairos names a recovery system cos-recovery), which its DHCP request
	# carries: a DHCP server registering names maps the VM's name to it.
	rname=$(on_recovery hostname) || recovery_failed $? hostname
	[[ $rname == "$H" ]] || fail "the recovery system is named '$rname', not the VM's $H"
	# And its leases are the VM's: it holds the VM's address, and networkd's DHCPv4 client id and
	# DHCPv6 DUID are the active system's (a DUID of the uplink's MAC), not the MAC alone nor a DUID of
	# its own machine-id.
	# shellcheck disable=SC2016 # expanded on the VM
	on_recovery 'ip -4 -o addr show; echo "mac $(tr -d : </sys/class/net/uplink/address)"; sudo grep -h "^CLIENTID=" /run/systemd/netif/leases/*; networkctl status uplink --no-pager | sed -n "s/^ *DHCPv6 Client DUID: /duid6 /p"' >"$WORK/lease.recovery.txt" 2>&1 ||
		{ rc=$?; cat "$WORK/lease.recovery.txt"; recovery_failed $rc "its lease"; }
	grep -qF " $VM_IP/" "$WORK/lease.recovery.txt" || { cat "$WORK/lease.recovery.txt"; fail "the recovery system does not hold the VM's address $VM_IP"; }
	mac=$(sed -n 's/^mac \([0-9a-f]\{12\}\)$/\1/p' "$WORK/lease.recovery.txt")
	[[ -n $mac ]] || { cat "$WORK/lease.recovery.txt"; fail "the recovery system names no NIC uplink"; }
	grep -qxF "$VM_CLIENTID" "$WORK/lease.recovery.txt" ||
		{ cat "$WORK/lease.recovery.txt"; fail "the recovery system's DHCPv4 client id is not the active system's, $VM_CLIENTID"; }
	grep -qxF "$VM_DUID6" "$WORK/lease.recovery.txt" ||
		{ cat "$WORK/lease.recovery.txt"; fail "the recovery system's DHCPv6 DUID is not the active system's, $VM_DUID6"; }
	rc=0
	on_recovery sudo nft list table inet notes >"$WORK/nft.recovery.txt" 2>&1 || rc=$?
	[[ $rc != 255 ]] || { cat "$WORK/nft.recovery.txt"; recovery_lost nft; }
	[[ $rc == 0 ]] && grep -q 'hook input .*policy drop;' "$WORK/nft.recovery.txt" ||
		{ cat "$WORK/nft.recovery.txt"; fail "the recovery system runs without the bundle's firewall"; }
	on_recovery sudo ss -tulpn >"$WORK/ss.recovery.txt" || recovery_failed $? ss
	beyond_loopback "$WORK/ss.recovery.txt" tcp/22 udp/68 udp/546 ||
		{ cat "$WORK/ss.recovery.txt"; fail "the recovery system listens beyond loopback on more than SSH and DHCP"; }
	on_recovery sudo passwd -S -a >"$WORK/passwd.recovery.txt" || recovery_failed $? "passwd -S"
	cmdline=$(on_recovery cat /proc/cmdline) || recovery_failed $? /proc/cmdline
	[[ $cmdline != *stowage.e2e* ]] || fail "the recovery system booted with the project's kernel argument: $cmdline"
	! awk '$2 == "P" {print; found = 1} END {exit !found}' "$WORK/passwd.recovery.txt" || fail "an account of the recovery system has a password"
}

step_destroy() {
	step "tofu destroy: the VM, its disk and its uploads go, their snapshots with them"
	vm_destroy
}

for id in "${selected[@]}"; do
	"step_${id//-/_}"
	RAN[$id]=1
done
# The suite is every step, but destroy when E2E_KEEP_VM keeps the VM (which refuses it named).
kept=0
[[ -z ${E2E_KEEP_VM:-} ]] || kept=1
if ((${#selected[@]} == ${#STEPS[@]} - kept)); then
	printf '\nPASS%s\n' "${E2E_KEEP_VM:+ (the VM kept)}"
else
	printf '\nPARTIAL: the steps %s alone passed, not the suite\n' "${selected[*]}"
fi
