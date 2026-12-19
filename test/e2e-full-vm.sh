#!/usr/bin/env bash
# End-to-end test of examples/full (atlas) on the Kairos shape, a real VM on TrueNAS: this month's
# signed CalVer release .1 is shipped with its installer ISO, .2 without one (it records .1's), and
# .2 crosses to a TLS mirror of its own CA; the suite's OpenTofu root (test/metal-truenas, on
# truenas/truenas, a plan after its apply changing nothing) makes, from `vm seed --json --platform
# metal` of .2, a bare-metal machine that a TrueNAS VM plays (an empty disk and the machine's
# installer, .1's ISO with the seed written into it, as its one USB stick, left in), which installs
# .1's OS on the disk and powers off; an apply (the
# power button) starts it again; the installed system's first boot writes .2's OS bundle and reboots
# into it, where its first install waits for the secret input the seed's --answers holds (the
# search extension's key, in no seed); given over SSH pinned to the seed's one-time host key
# (`install --given -`), it installs from the cloud-config's settings with the search extension's
# input set (to the api itself, standing in for a search service); the provision hook registers the administrator through the api;
# the api reaches the host daemon's app socket and reads the front's local CA (`exec` through the
# host daemon, its exit status carried); an event goes through ingest; the ops route refuses
# everyone until a re-run gives `--client-ca`, then takes a certificate that CA issued alone, and
# its login (basic_auth, the generated OPS_PASSWORD, then one `secrets set` records); then `tofu
# destroy`, the machine's zvol holding a snapshot (force_destroy), leaves nothing on TrueNAS.
# Upgrade, rollback and the health gate's fallback are the VM machinery's: e2e-vm. Needs what
# e2e-vm needs: Docker (privileged containers, loop devices), network access, about 15 GB on disk
# under XDG_CACHE_HOME, OpenTofu's `tofu`, genisoimage (its isoinfo reads the installer's config),
# Python's websocket-client, ssh, and a TrueNAS host.
#
#   STOWAGE_VM_ENV=<file> make e2e-full-vm        (builds ./bin/stowage first)
#
# The file is the one e2e-vm reads (test/vm.sh, vm_env), never copied or printed.
set -euo pipefail

# The amd64 image of the example's postgres: the one e2e-docker mirrors.
. "$(dirname "$0")/vm.sh"
vm_env
command -v isoinfo >/dev/null || { echo "FAIL: no isoinfo on PATH (genisoimage's: it reads the installer's config)" >&2; exit 1; }
. "$(dirname "$0")/lib.sh"

# status <field>…: those fields of one answer of the api's /api/v1/status, through the VM's front,
# joined by /.
status() {
	curl -sfk --max-time 10 --resolve "api.atlas.test:443:$IP" https://api.atlas.test/api/v1/status |
		python3 -c 'import json,sys; s=json.load(sys.stdin); print("/".join(str(s[k]) for k in sys.argv[1:]))' "$@"
}
# atlas_on <version> <schema>: the api answers as that release on that migration, within 5
# minutes; the console and ingest routes serve.
atlas_on() {
	local got="" end=$((SECONDS + 300))
	while ((SECONDS < end)); do
		got=$(status version schema 2>/dev/null) || true
		[[ $got == "$1/$2" ]] && break
		sleep 5
	done
	[[ $got == "$1/$2" ]] || { on_vm at-stow ps >&2 || true; fail "the api answers $got (version/migration), want $1/$2"; }
	[[ $(curl -sfk --max-time 10 --resolve "console.atlas.test:443:$IP" https://console.atlas.test/) == *'<title>Atlas'* ]] ||
		fail "the console route does not serve the ui"
	[[ $(curl -sk -o /dev/null -w '%{http_code}' --max-time 10 --resolve "ingest.atlas.test:443:$IP" https://ingest.atlas.test/health) == 200 ]] ||
		fail "the ingest route does not serve"
	# The status route: the console's domain, under its path, to the api.
	[[ $(curl -sfk --max-time 10 --resolve "console.atlas.test:443:$IP" https://console.atlas.test/api/v1/status) == *'"version"'* ]] ||
		fail "the status route does not serve the api's status on the console's domain"
}

step "start zot"
start_zot

step "project: examples/full with its kairos shape, its installer ISO and netboot alone, a short health gate"
KAIROS=1 new_full
V1=$CALVER.1
sed -i 's/^    disk_formats: \[raw, qcow2, ova, vhd, gce, iso, netboot\]$/    disk_formats: [iso, netboot]/; s/^    health_gate: { deadline_s: 600, /    health_gate: { deadline_s: 300, /' "$P/stowage.yaml"
grep -qx '    disk_formats: \[iso, netboot\]' "$P/stowage.yaml" && grep -q '^    health_gate: { deadline_s: 300, ' "$P/stowage.yaml" || fail "the kairos shape was not edited"
"${S[@]}" lint

step "ship $V1 with its disks (--disks): images, the OS bundle, its installer ISO and netboot"
"${S[@]}" ship --channel stable --disks 2>"$WORK/ship-$V1.log" || { tail -50 "$WORK/ship-$V1.log"; fail "ship $V1"; }
for f in iso netboot; do
	grep -q "disk $f: tag .* → v$V1-$f" "$WORK/ship-$V1.log" || { grep -i disk "$WORK/ship-$V1.log"; fail "the $f disk was not tagged"; }
done

V2=$CALVER.2
step "ship $V2 (a migration) without disks: it records $V1's as the disk its VMs boot"
full_release 2 002_event_source.sql "-- 002: where an event came from
ALTER TABLE events ADD COLUMN source text;"
grep -q "no disk published: a VM of this release boots v$V1's disks" "$WORK/ship-$V2.log" || { grep -i disk "$WORK/ship-$V2.log"; fail "$V2 does not record $V1's disk"; }
! grep -q 'disks: make' "$WORK/ship-$V2.log" || fail "$V2 made disks"

step "the published at-stow of $V2, the site's mirror, $V2 in it with $V1's disk"
vm_ctl "v$V2"
vm_mirror
mirror "$WORK/r1.oci.tar"
grep -q "^Exported atlas $V2" "$WORK/r1.oci.tar.txt" || { cat "$WORK/r1.oci.tar.txt"; fail "export of $V2"; }

# netboot_serve <dir>: dir served over https on this host's address toward TrueNAS with the
# mirror's certificate, as a site serves a netboot's files: NB_URL its URL, NB_LOG each request's
# client address and path.
netboot_serve() {
	local port
	port=$(free_port)
	NB_URL=https://$MIRROR_IP:$port NB_LOG=$WORK/netboot-access.log
	python3 -I - "$1" "$MIRROR_IP" "$port" "$WORK/mirror/tls.crt" "$WORK/mirror/tls.key" "$NB_LOG" <<'PY' &
import functools, http.server, ssl, sys
d, ip, port, crt, key, log = sys.argv[1:]
class Handler(http.server.SimpleHTTPRequestHandler):
    def log_message(self, fmt, *args):
        with open(log, "a") as f:
            f.write("%s %s\n" % (self.client_address[0], self.path))
srv = http.server.ThreadingHTTPServer((ip, int(port)), functools.partial(Handler, directory=d))
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(crt, key)
srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
srv.serve_forever()
PY
	CLEANUP+=("kill $! 2>/dev/null")
	for _ in $(seq 1 50); do
		! curl -sf --cacert "$MIRROR_CA" -o /dev/null "$NB_URL/" || return 0
		sleep 0.2
	done
	fail "the netboot's file server did not come up"
}

step "a machine of $V2 on metal booted from the network (iPXE), from the suite's root and vm seed --json against the mirror, --network boot: its files served over https with the mirror's CA, which its iPXE trusts and its boot script gives the installer; $V1's installer installs on its disk and reboots into it, it takes $V2's OS on the address its boot was given, static; the stack's IPv6 alone (--stack-ipv6) serves an overlay client by its own address"
vm_names
vm_host "stowage-e2e-$RUN-nb"
vm_root metal-truenas
NB_UPLINK=02:5e:${RUN:1:2}:${RUN:3:2}:00:03
NB_EDGE=02:5e:${RUN:1:2}:${RUN:3:2}:00:04
mkdir -p "$WORK/netboot" "$WORK/ipxe"
netboot_serve "$WORK/netboot"
# The ingest route admits one address of an overlay interface (below), the stack's IPv6 on alone.
OVL=fd7a:115c:a1e0:5e::
vm_seed --platform metal-ipxe --network boot --stack-ipv6 --base-url "$NB_URL/" --device /dev/vda --interface uplink=mac="$NB_UPLINK" --interface edge=dhcp,mac="$NB_EDGE" \
	--tls internal --domains console=console.atlas.test,api=api.atlas.test,ingest=ingest.atlas.test,ops=ops.atlas.test,echo-tls=echo.atlas.test \
	--set "INGEST_SOURCES=${OVL}1/128" --set ADMIN_EMAIL=admin@atlas.test --set ORG_NAME=Atlas --set SUPPORT_EMAIL=support@atlas.test --set SEARCH_URL=http://api:9090 \
	--registry "$SITE" --registry-ca "$MIRROR_CA"
jq -e --arg u "$NB_URL" '.platform == "metal-ipxe" and .netboot.base_url == $u and (.netboot.files | length) == 3 and .netboot.ca_pem != "" and (has("disk_file") | not)' "$STATE/seed.json" >/dev/null ||
	{ jq 'del(.host_key_private, .user_data)' "$STATE/seed.json"; fail "vm seed --json of metal-ipxe gives no netboot files"; }
# The files the site serves: the release's three, the machine's boot script, cloud-config and CA.
jq -r '.netboot.files[]' "$STATE/seed.json" | while read -r f; do mv "$f" "$WORK/netboot/"; done
jq -j .netboot.boot_script "$STATE/seed.json" >"$WORK/netboot/$(jq -r .netboot.script_name "$STATE/seed.json")"
jq -j .user_data "$STATE/seed.json" >"$WORK/netboot/$(jq -r .netboot.user_data_name "$STATE/seed.json")"
jq -j .netboot.ca_pem "$STATE/seed.json" >"$WORK/netboot/$(jq -r .netboot.ca_name "$STATE/seed.json")"
case $(jq -r .netboot.kernel_name "$STATE/seed.json") in
"atlas-v$V1-kernel" | "atlas-$V1-kernel") ;;
*) jq .netboot "$STATE/seed.json"; fail "vm seed did not take $V1's netboot" ;;
esac
# The machine's firmware: iPXE trusting the mirror's CA alone, chaining the boot script over its
# first NIC; its DHCP asked again until it answers, as a new port of TrueNAS's bridge forwards only
# after its STP delay, which iPXE's DHCP gives up before.
IPXE_IMAGE=stowage-e2e-ipxe:$(sha256sum "$(dirname "$0")/metal-truenas/ipxe/Dockerfile" | cut -c1-16)
docker buildx build --load --tag "$IPXE_IMAGE" "$(dirname "$0")/metal-truenas/ipxe" >"$WORK/ipxe/build.log" 2>&1 || { tail -30 "$WORK/ipxe/build.log"; fail "the iPXE image"; }
printf '#!ipxe\n:dhcp\ndhcp net0 || goto dhcp\nchain %s/%s\n' "$NB_URL" "$(jq -r .netboot.script_name "$STATE/seed.json")" >"$WORK/ipxe/chain.ipxe"
cp "$MIRROR_CA" "$WORK/ipxe/ca.pem"
docker run --rm --user "$(id -u):$(id -g)" -v "$WORK/ipxe:/out" "$IPXE_IMAGE" >"$WORK/ipxe/link.log" 2>&1 || { tail -30 "$WORK/ipxe/link.log"; fail "the iPXE ISO"; }
jq -n --slurpfile s "$STATE/seed.json" --arg name "$VMNAME" --arg pool "$POOL" --arg dataset "$DATASET" --arg bridge "$BRIDGE" --arg ctl "$STATE/ctl" --argjson insecure "$TN_INSECURE" \
	--arg image "$WORK/ipxe/ipxe.iso" --arg sha "$(sha256sum "$WORK/ipxe/ipxe.iso" | cut -d' ' -f1)" \
	'$s[0] as $s | {insecure: $insecure, name: $name, pool: $pool, parent_dataset: $dataset, nic_attach: $bridge, cpus: 3, memory_mib: 4096,
	disk_gib: ($s.disk["metal-ipxe"].os_gib + 20), image: $image, image_sha256: $sha, nics: ($s.interfaces | sort_by(.primary != true) | map({role, mac, attach: (.attach // "")})), ctl: $ctl}' \
	>"$STATE/terraform.tfvars.json" || fail "the root's variables of $H"
vm_apply "the netbooted machine"
# Its address: the client that read its cloud-config (none registers its name: no DHCP after the boot).
deadline=$((SECONDS + 1200))
NB_SEED=/$(jq -r .netboot.user_data_name "$STATE/seed.json")
[[ $NB_SEED =~ ^/$H-[0-9a-f]{16}-user-data\.yaml$ ]] || fail "the cloud-config's name $NB_SEED carries no token: its URL could be guessed"
until VM_IP=$(awk -v p="$NB_SEED" '$2 == p {print $1; exit}' "$NB_LOG" 2>/dev/null) && [[ -n $VM_IP ]]; do
	((SECONDS < deadline)) || { cat "$NB_LOG" 2>/dev/null; fail "the netbooted machine read no cloud-config within 20 min"; }
	sleep 10
done
grep -q "^$VM_IP /atlas-.*\.squashfs$" "$NB_LOG" || { cat "$NB_LOG"; fail "the installer's root filesystem was not read from the site"; }
# What the machine read from the site tells how far a boot that never answers went.
(vm_await "${E2E_VM_WAIT:-60m}" 0 "$V2") || { echo "the site's requests:"; cat "$NB_LOG"; fail "the netbooted machine did not come up"; }
on_vm sudo cat "/etc/systemd/network/05-atlas-static.network" >"$WORK/nb-network.txt" || fail "the netbooted machine's network file"
grep -q "^Address=$VM_IP/" "$WORK/nb-network.txt" && grep -qx 'Name=uplink' "$WORK/nb-network.txt" || { cat "$WORK/nb-network.txt"; fail "the netbooted machine's network is not the address its boot was given, static, on uplink"; }
# ssh joins its words for the VM's shell, which splits them again: a pattern of spaces goes quoted once more.
on_vm sudo grep -qx "'mode: static'" /etc/atlas/install-network.yaml || fail "the install's network is not static"
on_vm sudo test -e /oem/94_atlas-boot-network.yaml -a -e /oem/95_userdata/userdata.yaml || { on_vm sudo ls -la /oem; fail "the installer did not keep the boot's network and the cloud-config"; }
cmdline=$(on_vm cat /proc/cmdline) || fail "the netbooted machine's command line over SSH"
[[ $(tr ' ' '\n' <<<"$cmdline" | grep '^console=' | tail -n1) == console=tty1 ]] || fail "console=tty1 is not the netbooted machine's last console: $cmdline"
! grep -q 'netboot\|install-mode' <<<"$cmdline" || fail "the netbooted machine boots the installer again: $cmdline"
state=$(on_vm lsblk -bno SIZE,LABEL | awk '$2 == "COS_STATE" {print int($1 / 1048576)}')
want=$(jq -r .user_data "$STATE/seed.json" | awk '/state:/ {s = 1} s && !w && /size:/ {print $2; w = 1}')
[[ -n $want && $state -ge $want ]] || fail "the netbooted machine's state partition is ${state:-?} MiB, its seed asked $want"
# --stack-ipv6: the stack's network has IPv6, the link none, so no boot waited for an IPv6 route.
(vm_await "${E2E_VM_WAIT:-60m}" 1 "$V2") || fail "the netbooted machine's first install did not finish"
[[ -n $(on_vm sudo docker network ls -q --filter label=io.stowage.ipv6=true) ]] || fail "the stack's network has no IPv6 (--stack-ipv6)"
not_on_vm "ipv6: true" /etc/atlas/install-network.yaml
on_vm "${SHORT}-stow" status --json >"$WORK/nb-status.json" && on_vm "${SHORT}-stow" events --json >"$WORK/nb-events.json" || fail "status and events of the netbooted machine"
jq -e '(.network_warning // "") == ""' "$WORK/nb-status.json" >/dev/null && jq -se '[.[] | select(.kind == "network.no_ipv6_route")] | length == 0' "$WORK/nb-events.json" >/dev/null ||
	{ jq . "$WORK/nb-status.json" "$WORK/nb-events.json"; fail "the boot waited for an IPv6 route the link does not have"; }
# Two addresses of an overlay interface, as a mesh VPN gives a node: the front judges each request
# by its own address (served from ::1, which the ingest route admits, 403 from ::2), where an
# IPv4-only stack would see the bridge's gateway for both.
on_vm sudo ip link add ovl0 type dummy && on_vm sudo ip link set ovl0 up &&
	on_vm sudo ip -6 addr add "${OVL}1/64" dev ovl0 nodad && on_vm sudo ip -6 addr add "${OVL}2/64" dev ovl0 nodad || fail "the overlay interface on the netbooted machine"
from() { on_vm curl -sk -o /dev/null -w '%{http_code}' --max-time 10 --interface "${OVL}$1" --resolve "'ingest.atlas.test:443:[${OVL}1]'" https://ingest.atlas.test/health; }
[[ $(from 1) == 200 && $(from 2) == 403 ]] || fail "the front judged the overlay's clients as $(from 1) and $(from 2), not by their own addresses (200, 403)"
vm_destroy
unset VM_IP

step "the machine of $V2 on metal (a TrueNAS VM), from the suite's root and vm seed --json against the mirror, search set: $V1's installer installs, the power button starts the machine again, it takes $V2's OS, waits for the search key over the pinned SSH, and installs $V2"
vm_names
vm_root metal-truenas
# The server's two NICs (host.interfaces' uplink and edge), both on the bridge, by MACs of this run.
MAC_UPLINK=02:5e:${RUN:1:2}:${RUN:3:2}:00:01
MAC_EDGE=02:5e:${RUN:1:2}:${RUN:3:2}:00:02
# The secret input in --answers, in no seed: the extension's key, which the first install waits for.
SEARCH_KEY_GIVEN=$(token)
(umask 077; printf 'SEARCH_KEY: %s\n' "$SEARCH_KEY_GIVEN" >"$WORK/vm-answers.yaml")
vm_seed --answers "$WORK/vm-answers.yaml" --platform metal --device /dev/vda --interface uplink=mac="$MAC_UPLINK" --interface edge=dhcp,mac="$MAC_EDGE" \
	--tls internal --domains console=console.atlas.test,api=api.atlas.test,ingest=ingest.atlas.test,ops=ops.atlas.test,echo-tls=echo.atlas.test \
	--set ADMIN_EMAIL=admin@atlas.test --set ORG_NAME=Atlas --set SUPPORT_EMAIL=support@atlas.test --set SEARCH_URL=http://api:9090 \
	--registry "$SITE" --registry-ca "$MIRROR_CA"
# The disk is the machine's installer: $V1's ISO, the one $V2 records, its /config.yaml the seed's
# user_data (padded with comment lines), the machine's only medium.
jq -e --arg p "$WORK/disks/$H-installer.iso" '.platform == "metal" and .disk_file.format == "iso" and .disk_file.path == $p' "$STATE/seed.json" >/dev/null ||
	{ jq 'del(.host_key_private, .user_data)' "$STATE/seed.json"; fail "vm seed --json of metal gives no installer ISO of the machine"; }
grep -Eq "fetching atlas's iso disk of v?$V1 " "$STATE/seed.log" || { cat "$STATE/seed.log"; fail "vm seed did not take $V1's installer"; }
isoinfo -i "$(jq -r .disk_file.path "$STATE/seed.json")" -R -x /config.yaml >"$WORK/installer-config.yaml" || fail "the installer's /config.yaml"
n=$(wc -c <"$STATE/seed/user-data")
cmp -s "$STATE/seed/user-data" <(head -c "$n" "$WORK/installer-config.yaml") && [[ -z $(tail -c "+$((n + 1))" "$WORK/installer-config.yaml" | tr -d '#\n') ]] ||
	{ head -c 300 "$WORK/installer-config.yaml"; fail "the installer's /config.yaml is not the seed's user_data, padded with comment lines"; }
rm "$WORK/installer-config.yaml"
jq -e --arg u "$MAC_UPLINK" --arg e "$MAC_EDGE" '[.interfaces[] | {role, mac}] == [{role: "edge", mac: $e}, {role: "uplink", mac: $u}]' "$STATE/seed.json" >/dev/null ||
	{ jq .interfaces "$STATE/seed.json"; fail "the seed's NICs are not uplink's and edge's of this run's MACs"; }
jq -e '.await_given == ["SEARCH_KEY"] and (has("await_secrets") | not)' "$STATE/seed.json" >/dev/null ||
	{ jq 'del(.host_key_private, .user_data)' "$STATE/seed.json"; fail "the seed does not say the first install waits for SEARCH_KEY"; }
rm "$WORK/vm-answers.yaml"
vm_vars 3 4096 20
vm_apply "the machine"
# On $V2's OS, past the switch, the first install waits for the key: none made yet.
vm_await "${E2E_VM_WAIT:-60m}" 0 "$V2" power
[[ $(on_vm sudo cat /etc/atlas/install.yaml.given) == given ]] || fail "the cloud-config does not say the first install waits for given inputs"
# Waiting, not installing: within 5 min, this boot's run says it waits for what install --given
# gives (a line only the given mark leads to: without it the run waits for a secrets export, or
# installs), having begun no install, and a minute on still has none, nor one under way or failed.
waits='the first install waits for the secret inputs and TLS material the cloud-config never carries'
said_by=$((SECONDS + 300))
until on_vm sudo journalctl -b -u atlas.service --no-pager >"$WORK/first-boot.log" 2>&1 && grep -qF "$waits" "$WORK/first-boot.log"; do
	((SECONDS < said_by)) || { tail -40 "$WORK/first-boot.log"; fail "the first boot's run did not say within 5 min that it waits for the given inputs"; }
	sleep 5
done
sleep 60
on_vm sudo journalctl -b -u atlas.service --no-pager >"$WORK/first-boot.log" 2>&1 || fail "the first boot's journal over SSH"
! grep -q 'installing atlas ' "$WORK/first-boot.log" || { tail -40 "$WORK/first-boot.log"; fail "the first boot's run began an install instead of waiting for the given inputs"; }
on_vm at-stow status --json >"$WORK/waiting.json" || fail "status over SSH"
jq -e '.installed == null and ((.installing // false) | not) and (.install_failed // "") == ""' "$WORK/waiting.json" >/dev/null ||
	{ jq . "$WORK/waiting.json"; fail "the first install did not wait for the secret input"; }
# Given over SSH pinned to the seed's one-time host key, the first install takes it.
(umask 077; printf 'project: atlas\ninputs:\n  SEARCH_KEY: %s\n' "$SEARCH_KEY_GIVEN" >"$WORK/vm-given.yaml")
vm_given "$WORK/vm-given.yaml"
rm "$WORK/vm-given.yaml"
vm_await 10m 1 "$V2"
vm_retire
! grep -rqF -- "$TRUENAS_API_KEY" "$STATE" || fail "the API key is in the machine's root or state"
! grep -rqaF -- "$SEARCH_KEY_GIVEN" "$STATE" "$XDG_STATE_HOME" || fail "the secret input is in the machine's root, seed or state"
on_vm sudo grep -rqF admin@atlas.test /oem || fail "/oem does not read in the clear: the search below would see nothing"
not_on_vm "$SEARCH_KEY_GIVEN" /oem
IP=$(getent hosts "$ADDR" | awk 'NR == 1 {print $1}')
[[ -n $IP ]] || fail "$ADDR does not resolve"

step "on the VM: $V2 runs from the mirror on its own OS, the administrator registered, search set"
on_vm at-stow status >"$WORK/status.txt" || fail "status over SSH"
grep -q "^os         atlas $V2 (revision 1)" "$WORK/status.txt" || { cat "$WORK/status.txt"; fail "the VM does not run $V2's OS"; }
grep -q "^installed  atlas $V2 (revision 1)" "$WORK/status.txt" && grep -q '^channel    stable' "$WORK/status.txt" ||
	{ cat "$WORK/status.txt"; fail "status does not show the install"; }
atlas_on "$V2" 2
[[ $(status organisation admins search) == Atlas/1/True ]] || fail "the api answers $(status organisation admins search) (organisation/admins/search), want Atlas/1/True"
on_vm sudo cat /usr/local/atlas/.env >"$WORK/vm.env"
grep -qx "STOWAGE_REGISTRY='$SITE'" "$WORK/vm.env" || fail "the install does not record the mirror"
grep -qx "SEARCH_URL='\{0,1\}http://api:9090'\{0,1\}" "$WORK/vm.env" || fail "the install does not record SEARCH_URL"
grep -qx "SEARCH_KEY='\{0,1\}$SEARCH_KEY_GIVEN'\{0,1\}" "$WORK/vm.env" || fail "the install does not record the secret input given over SSH"
on_vm sudo grep -qE "'^ADMIN_PASSWORD=[A-Za-z0-9]{20}$'" /usr/local/atlas/credentials.txt || fail "the hook's outputs file holds no credentials"
[[ $(on_vm sudo stat -c %a /usr/local/atlas/credentials.txt) == 600 ]] || fail "the credentials file is not 0600"

step "on metal: the installer's copy of the cloud-config kept as the first boot's, never pulled again with the seed left in; the screen owns the console; the state partition the installer's config gave"
on_vm sudo test -e /oem/95_userdata && on_vm sudo test ! -e /oem/90_custom.yaml || { on_vm sudo ls -la /oem; fail "the installed system does not keep the cloud-config as /oem/95_userdata alone"; }
on_vm test ! -e /run/.userdata_load || fail "the installed system pulled the seed again"
[[ $(on_vm cat /proc/cmdline | tr ' ' '\n' | grep '^console=' | tail -n1) == console=tty1 ]] || { on_vm cat /proc/cmdline; fail "console=tty1 is not the last console"; }
state=$(on_vm lsblk -bno SIZE,LABEL | awk '$2 == "COS_STATE" {print int($1 / 1048576)}')
want=$(on_vm sudo cat /oem/95_userdata/userdata.yaml | awk '/state:/ {s = 1} s && !w && /size:/ {print $2; w = 1}') || fail "the installer's config on the machine"
[[ -n $want && $state -ge $want ]] || fail "the state partition is ${state:-?} MiB, the installer's config asked $want"
# The install wrote a UEFI boot entry of the disk it installed, first in BootOrder, so a firmware
# whose list names another system boots this one: the first entry's device path is a partition of
# the EFI partition's GUID (Kairos labels it COS_GRUB) and the loader \EFI\BOOT\BOOTX64.EFI on
# it, which Kairos's writer alone makes on the suite's firmware (OVMF): its own entries name the
# whole disk, with no partition, and shim's fallback names its own loader. A firmware making
# removable-media entries of its own (much real hardware) would pass it without Kairos's. EFI_GLOBAL_VARIABLE is the variables' vendor.
EFI_GLOBAL=8be4df61-93ca-11d2-aa0d-00e098032b8c
esp=$(on_vm lsblk -no PARTUUID,LABEL | awk '$2 == "COS_GRUB" {print $1}') || fail "lsblk on the machine"
[[ $esp =~ ^[0-9a-f-]{36}$ ]] || { on_vm lsblk -o NAME,LABEL,PARTUUID || true; fail "not one EFI partition (COS_GRUB) on the machine: ${esp//$'\n'/, }"; }
mkdir -p "$WORK/efivars"
on_vm "cd /sys/firmware/efi/efivars && sudo tar -cf - BootOrder-$EFI_GLOBAL Boot[0-9A-F][0-9A-F][0-9A-F][0-9A-F]-$EFI_GLOBAL" | tar -xf - -C "$WORK/efivars" ||
	{ on_vm ls /sys/firmware/efi/efivars || true; fail "the machine's UEFI boot variables"; }
# first_boot_entry <dir> <vendor GUID>: BootOrder's first entry, tab-separated: its name, its
# description, the partition GUIDs and the files of its device path (- for none).
first_boot_entry() {
	python3 -I -c '
import os, sys, uuid
d, g = sys.argv[1], "-" + sys.argv[2]
order = open(os.path.join(d, "BootOrder" + g), "rb").read()[4:]
if len(order) < 2:
    sys.exit("BootOrder is empty")
name = "Boot%04X" % int.from_bytes(order[0:2], "little")
v = open(os.path.join(d, name + g), "rb").read()[4:]
plen, rest = int.from_bytes(v[4:6], "little"), v[6:]
end = next(i for i in range(0, len(rest) - 1, 2) if rest[i:i + 2] == b"\0\0")
dp, parts, files, i = rest[end + 2:end + 2 + plen], [], [], 0
while i + 4 <= len(dp):
    t, st, ln = dp[i], dp[i + 1], int.from_bytes(dp[i + 2:i + 4], "little")
    if ln < 4:
        break
    if t == 4 and st == 1 and ln >= 42 and dp[i + 41] == 2:
        parts.append(str(uuid.UUID(bytes_le=bytes(dp[i + 24:i + 40]))))
    if t == 4 and st == 4:
        files.append(dp[i + 4:i + ln].decode("utf-16-le").rstrip("\0"))
    i += ln
print("\t".join([name, rest[:end].decode("utf-16-le") or "-", ",".join(parts) or "-", ",".join(files) or "-"]))
' "$1" "$2"
}
first=$(first_boot_entry "$WORK/efivars" "$EFI_GLOBAL") || fail "the machine's BootOrder cannot be read"
IFS=$'\t' read -r _ _ parts files <<<"$first"
[[ $parts == "$esp" && ${files^^} == '\EFI\BOOT\BOOTX64.EFI' ]] ||
	fail "the first UEFI boot entry ($first) is not the install's: the EFI partition $esp, \\EFI\\BOOT\\BOOTX64.EFI"
echo "UEFI: $first"

step "on the VM: the api reaches the host daemon's app socket; an event goes through ingest"
api=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api)
on_vm sudo docker inspect --format "'{{range .Mounts}}{{.Source}}:{{.Destination}}:{{.RW}}{{println}}{{end}}'" "$api" |
	drained -qx '/run/atlas/app:/run/stowage-host:false' || fail "the api service does not mount the app directory read-only"
# Its token reaches the groups host_api gives it (status, sets), and no other: the route asked changes
# nothing were it served (no change awaits confirmation).
on_vm sudo cat /usr/local/atlas/.env >"$WORK/vm-app.env" || fail "reading the VM's .env"
app_token=$(sed -n "s/^STOWAGE_HOST_TOKEN_API='\{0,1\}\([0-9a-f]*\).*/\1/p" "$WORK/vm-app.env")
rm -f "$WORK/vm-app.env"
[[ ${#app_token} == 64 ]] || fail "no token of the api's is recorded on the VM"
app_call() { on_vm curl -s -o /dev/null -w '%{http_code}' --unix-socket /run/atlas/app/app.sock -X "$1" -H "'Authorization: Bearer $app_token'" "http://host/v1/$2"; }
[[ $(app_call GET status) == 200 ]] || fail "the app socket refuses the api its status routes"
[[ $(app_call POST network/confirm) == 403 ]] || fail "the app socket serves the api the network routes, which host_api does not give it"
# The front's local CA reaches the api (front.publish_ca): a client trusting it alone reaches the
# api route.
on_vm sudo at-stow exec api -- cat /etc/atlas/ca/ca.crt >"$WORK/vm-ca.crt" && grep -q 'BEGIN CERTIFICATE' "$WORK/vm-ca.crt" || fail "the api reads no CA (exec through the host daemon)"
on_vm sudo at-stow exec api -- sh -c "'exit 3'" && fail "exec did not carry the command's exit status"
[[ $? == 3 ]] || fail "exec's exit status is not the command's"
[[ $(printf 'piped-in' | on_vm sudo at-stow exec --stdin api -- cat) == piped-in ]] || fail "exec --stdin did not pass its input to the command"
out=$(printf 'unread' | on_vm sudo at-stow exec api -- cat) || fail "exec api -- cat without --stdin"
[[ -z $out ]] || fail "exec without --stdin passed its input to the command"
curl -sf --max-time 10 --cacert "$WORK/vm-ca.crt" --resolve "api.atlas.test:443:$IP" https://api.atlas.test/health >/dev/null ||
	fail "the api route's certificate does not chain to the CA the front published"
code=$(curl -sk -o /dev/null -w '%{http_code}' --max-time 10 --resolve "ingest.atlas.test:443:$IP" -X POST -H 'Content-Type: application/json' -d '{"kind": "probe"}' https://ingest.atlas.test/events)
[[ $code == 201 ]] || fail "ingest answered $code to an event"
[[ $(status events) == 1 ]] || fail "the ingested event did not reach the api"

step "on the VM: the ops route refuses everyone until --client-ca, then a client certificate its CA issued alone, and its login"
ops() { curl -sk -o /dev/null -w '%{http_code}' --max-time 10 --resolve "ops.atlas.test:443:$IP" "$@" https://ops.atlas.test/health; }
[[ $(ops) == 403 ]] || fail "the ops route serves without a client CA"
for n in client rogue; do
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$WORK/$n-ca.key" -out "$WORK/$n-ca.pem" -days 1 -subj "/CN=$n CA" \
		-addext basicConstraints=critical,CA:TRUE -addext keyUsage=critical,keyCertSign 2>/dev/null &&
		openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -keyout "$WORK/$n.key" -out "$WORK/$n.csr" -subj "/CN=$n" 2>/dev/null &&
		openssl x509 -req -in "$WORK/$n.csr" -CA "$WORK/$n-ca.pem" -CAkey "$WORK/$n-ca.key" -CAcreateserial -out "$WORK/$n.pem" -days 1 \
			-extfile <(printf 'extendedKeyUsage=clientAuth\n') 2>/dev/null || fail "openssl: the $n certificate"
done
on_vm 'cat >/tmp/client-ca.pem' <"$WORK/client-ca.pem" || fail "copying the client CA"
on_vm sudo at-stow install --no-input --client-ca /tmp/client-ca.pem >"$WORK/client-ca.txt" 2>&1 || { cat "$WORK/client-ca.txt"; fail "the re-run with --client-ca"; }
ops_pw=$(sed -n "s/^OPS_PASSWORD='\{0,1\}\([^']*\).*/\1/p" "$WORK/vm.env")
[[ -n $ops_pw ]] || fail "no OPS_PASSWORD recorded on the VM"
[[ $(ops --cert "$WORK/client.pem" --key "$WORK/client.key") == 401 ]] || fail "the ops route serves a certificate without its login"
[[ $(ops --cert "$WORK/client.pem" --key "$WORK/client.key" -u "ops:wrong") == 401 ]] || fail "the ops route takes a wrong password"
[[ $(ops --cert "$WORK/client.pem" --key "$WORK/client.key" -u "ops:$ops_pw") == 200 ]] || fail "the ops route refuses a certificate its client CA issued, with its login"
on_vm sudo test -s /usr/local/atlas/.stowage-front-logins || fail "the login's hash is not kept"
# secrets set through the operator's socket: the new password logs in, the old one no more.
printf 'a-chosen-password\n' | on_vm sudo at-stow secrets set OPS_PASSWORD >"$WORK/set.txt" 2>&1 || { cat "$WORK/set.txt"; fail "secrets set OPS_PASSWORD on the VM"; }
[[ $(ops --cert "$WORK/client.pem" --key "$WORK/client.key" -u "ops:a-chosen-password") == 200 ]] || fail "the ops route refuses the password secrets set recorded"
[[ $(ops --cert "$WORK/client.pem" --key "$WORK/client.key" -u "ops:$ops_pw") == 401 ]] || fail "the ops route still takes the password secrets set replaced"
[[ $(ops) == 000 && $(ops --cert "$WORK/rogue.pem" --key "$WORK/rogue.key") == 000 ]] || fail "the ops route takes a client without a certificate its client CA issued"
[[ $(curl -sk -o /dev/null -w '%{http_code}' --max-time 10 --resolve "api.atlas.test:443:$IP" https://api.atlas.test/health) == 200 ]] || fail "the api route asks for a client certificate"

step "on metal: the input picking ingest's table: observe first, enforce on a re-run (the connection tracking flushed, an SSH session and a connection through the front's published port open across it kept), a value without a file refused"
on_vm sudo nft list table inet ingest >"$WORK/ingest.txt" && ! grep -q 'tcp dport 9 ' "$WORK/ingest.txt" || { cat "$WORK/ingest.txt"; fail "ingest's table is not the observe posture's (INGEST_POSTURE's default)"; }
on_vm sudo at-stow install --no-input --set INGEST_POSTURE=count >"$WORK/posture.txt" 2>&1 && fail "a value picking no table was taken"
grep -q 'INGEST_POSTURE: "count" picks no table of ingest' "$WORK/posture.txt" || { cat "$WORK/posture.txt"; fail "the refusal of a value picking no table"; }
# An SSH session open across the re-run: the flush of the connection tracking (ingest's
# flush_conntrack) leaves its next packets to the firewall as new ones, which it accepts.
on_vm rm -f /tmp/e2e-ticks-stop
on_vm 'while [ ! -e /tmp/e2e-ticks-stop ]; do echo tick; sleep 1; done' >"$WORK/ticks.txt" 2>&1 &
ticks=$!
# stop_ticks ends the session's subshell and its ssh.
stop_ticks() { pkill -P "$ticks" 2>/dev/null; kill "$ticks" 2>/dev/null; }
for _ in $(seq 30); do grep -q tick "$WORK/ticks.txt" && break; sleep 1; done
grep -q tick "$WORK/ticks.txt" || { stop_ticks; fail "the SSH session to keep open across the re-run did not start"; }
# A connection through the front's published port open across the re-run, one HTTPS request a
# second on it (the console's route: its ui is not recreated by ingest's load): Docker's DNAT is
# made again on its next packet after the flush, so it goes on.
rm -f "$WORK/front-stop"
{
	while [[ ! -e $WORK/front-stop ]]; do printf 'GET / HTTP/1.1\r\nHost: console.atlas.test\r\n\r\n'; sleep 1; done
	printf 'GET / HTTP/1.1\r\nHost: console.atlas.test\r\nConnection: close\r\n\r\n'
} | openssl s_client -quiet -connect "$IP:443" -servername console.atlas.test >"$WORK/front-ticks.txt" 2>/dev/null &
front=$!
stop_front() { touch "$WORK/front-stop"; pkill -P "$front" 2>/dev/null; kill "$front" 2>/dev/null; }
for _ in $(seq 30); do grep -q '^HTTP/1.1 200' "$WORK/front-ticks.txt" && break; sleep 1; done
grep -q '^HTTP/1.1 200' "$WORK/front-ticks.txt" || { stop_ticks; stop_front; fail "the connection through the front to keep open across the re-run did not start"; }
on_vm sudo at-stow install --no-input --set INGEST_POSTURE=enforce >"$WORK/posture.txt" 2>&1 || { stop_ticks; stop_front; cat "$WORK/posture.txt"; fail "the re-run picking the enforce table"; }
grep -q "flushed the host's connection-tracking table (services.ingest.flush_conntrack)" "$WORK/posture.txt" || { stop_ticks; stop_front; cat "$WORK/posture.txt"; fail "the re-run loading another table of ingest flushed no connection tracking"; }
before=$(grep -c tick "$WORK/ticks.txt")
front_before=$(grep -c '^HTTP/1.1 200' "$WORK/front-ticks.txt")
sleep 5
(( $(grep -c tick "$WORK/ticks.txt") > before )) || { stop_ticks; stop_front; fail "the SSH session open across the connection tracking's flush went silent after it"; }
(( $(grep -c '^HTTP/1.1 200' "$WORK/front-ticks.txt") > front_before )) || { stop_ticks; stop_front; fail "the connection through the front's published port open across the connection tracking's flush went silent after it"; }
on_vm touch /tmp/e2e-ticks-stop
touch "$WORK/front-stop"
# A session cut hangs until TCP gives up: it gets 30 s to see the stop and end.
for _ in $(seq 30); do kill -0 "$ticks" 2>/dev/null || kill -0 "$front" 2>/dev/null || break; sleep 1; done
if kill -0 "$ticks" 2>/dev/null; then stop_ticks; stop_front; fail "the SSH session open across the connection tracking's flush was cut"; fi
if kill -0 "$front" 2>/dev/null; then stop_front; fail "the connection through the front's published port open across the connection tracking's flush was cut"; fi
wait "$ticks" || { cat "$WORK/ticks.txt"; fail "the SSH session open across the connection tracking's flush ended in error"; }
on_vm sudo nft list table inet ingest >"$WORK/ingest.txt" && grep -q 'tcp dport 9 ' "$WORK/ingest.txt" || { cat "$WORK/ingest.txt"; fail "ingest's table is not the enforce posture's after the re-run"; }

step "on metal: each NIC named by its role from its MAC, the edge's lease neither the default route nor the host's name, its policy routing, the tun device's route once opened; the firewall opens the front on uplink alone and the UDP echo on edge alone"
for r in uplink:$MAC_UPLINK edge:$MAC_EDGE; do
	[[ $(on_vm cat "/sys/class/net/${r%%:*}/address") == "${r#*:}" ]] || { on_vm ip -o link; fail "no NIC ${r%%:*} of MAC ${r#*:}"; }
done
[[ $(on_vm ip -o route show default | awk '{for (n = 1; n < NF; n++) if ($n == "dev") print $(n+1)}' | sort -u) == uplink ]] || { on_vm ip route; fail "the default route is not uplink's alone"; }
on_vm ip -4 -o addr show dev edge | drained -q ' inet ' || { on_vm networkctl status edge --no-pager; fail "edge took no lease"; }
[[ $(on_vm cat /sys/class/net/edge/mtu) == 1500 ]] || fail "edge's MTU is not 1500"
on_vm ip rule | drained -q 'fwmark 0x1 lookup 100' || { on_vm ip rule; fail "no rule of fwmark 0x1 to table 100"; }
on_vm ip route show table 100 | drained -q '^local default dev edge' || { on_vm ip route show table 100; fail "no local route in table 100 on edge"; }
on_vm sudo ip tuntap add vpn0 mode tun && on_vm sudo ip link set vpn0 up || fail "a tun device vpn0 could not be opened"
deadline=$((SECONDS + 30))
until on_vm ip route show 10.99.0.0/24 | drained -q 'dev vpn0'; do
	((SECONDS < deadline)) || { on_vm networkctl status vpn0 --no-pager; fail "networkd gave vpn0 no route to 10.99.0.0/24"; }
	sleep 2
done
on_vm sudo ip tuntap del vpn0 mode tun
on_vm sudo nft list ruleset >"$WORK/ruleset.txt"
grep -q 'iifname "uplink" tcp dport { 80, 443 } accept' "$WORK/ruleset.txt" && grep -q 'iifname "edge" udp dport 17007 ' "$WORK/ruleset.txt" ||
	{ grep -n 'dport' "$WORK/ruleset.txt"; fail "the front's or the UDP echo's ports are not on their interfaces alone"; }
# Docker DNATs the front's ports past the input chain: the forward chain holds them to the uplink,
# so the edge NIC's address, which this host reaches on the same bridge, gets no answer.
grep -q 'ct original proto-dst { 80, 443 } oifname "br-\*" iifname != "uplink" drop' "$WORK/ruleset.txt" ||
	{ grep -n 'proto-dst' "$WORK/ruleset.txt"; fail "the forward chain does not hold the front's ports to the uplink"; }
edge_ip=$(on_vm ip -4 -o addr show dev edge | awk 'NR == 1 {split($4, a, "/"); print a[1]}') || fail "ip addr of edge on the VM"
[[ -n $edge_ip ]] || fail "edge has no IPv4 address"
# The controls: the edge address is reachable (ICMP, which the input chain accepts) through the
# edge NIC itself — both NICs are on one bridge, so the VM answers ARP for an address on the NIC
# that holds it alone — and the front answers on the uplink's.
on_vm sudo sysctl -qw net.ipv4.conf.all.arp_ignore=1 net.ipv4.conf.all.arp_announce=2 || fail "the VM's ARP settings could not be set"
ip neigh flush to "$edge_ip" 2>/dev/null || sudo -n ip neigh flush to "$edge_ip" 2>/dev/null || true # an entry from before the settings
ping -c 1 -W 5 "$edge_ip" >/dev/null || fail "this host does not reach the edge NIC ($edge_ip): the check below would prove nothing"
ip neigh show "$edge_ip" | drained -qi "lladdr $MAC_EDGE" || { ip neigh show "$edge_ip"; fail "this host reaches $edge_ip at another MAC than the edge NIC's ($MAC_EDGE): the check below would prove nothing"; }
# Each by a route's domain (the front's certificate is a site's: a handshake with no server name
# fails whatever the firewall does); the edge's connection is dropped, not answered (curl's
# connect timeout, 28: a TLS or HTTP answer would be another exit).
[[ $(curl -sk --max-time 10 -o /dev/null -w '%{http_code}' --resolve "console.atlas.test:443:$IP" https://console.atlas.test/) == 200 ]] ||
	fail "the front does not answer on the uplink ($IP)"
rc=0; curl -sk --connect-timeout 5 --max-time 10 -o /dev/null --resolve "console.atlas.test:443:$edge_ip" https://console.atlas.test/ || rc=$?
[[ $rc == 28 ]] || fail "the front answers on the edge NIC ($edge_ip), a role front.interfaces leaves out (curl exited $rc, not dropped)"
# The vpn service's table steers vpn0's traffic to its sockets, which the input chain accepts on
# vpn0 alone (services.vpn.transparent); vpn0's traffic out of the uplink and its replies pass
# Docker's FORWARD policy (host.interfaces.vpn0.forward), for IPv4 and IPv6.
grep -q 'tproxy to :17008' "$WORK/ruleset.txt" || { grep -n 'tproxy' "$WORK/ruleset.txt"; fail "the vpn service's table is not loaded"; }
grep -q 'iifname "vpn0" meta l4proto { tcp, udp } socket transparent 1 accept' "$WORK/ruleset.txt" ||
	{ grep -n 'socket' "$WORK/ruleset.txt"; fail "the input chain does not accept vpn0's intercepted traffic"; }
for t in iptables ip6tables; do
	on_vm sudo $t -S DOCKER-USER >"$WORK/docker-user.txt" && on_vm sudo $t -S STOWAGE-FORWARD >"$WORK/forward.txt" || fail "$t lists no DOCKER-USER or STOWAGE-FORWARD"
	grep -qxF -e '-A DOCKER-USER -j STOWAGE-FORWARD' "$WORK/docker-user.txt" &&
		grep -qxF -e '-A STOWAGE-FORWARD -i vpn0 -o uplink -j ACCEPT' "$WORK/forward.txt" &&
		grep -qxF -e '-A STOWAGE-FORWARD -i uplink -o vpn0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT' "$WORK/forward.txt" &&
		[[ $(wc -l <"$WORK/forward.txt") == 3 ]] ||
		{ cat "$WORK/docker-user.txt" "$WORK/forward.txt"; fail "$t does not forward vpn0 out of the uplink alone"; }
done
on_vm at-stow tune >"$WORK/tune-ifaces.txt" 2>&1 || true
for r in uplink edge; do
	grep -qE "^ok +interface $r " "$WORK/tune-ifaces.txt" || { cat "$WORK/tune-ifaces.txt"; fail "tune does not report $r ok"; }
done
grep -qE '^ok +firmware intel/ice/ddp/ice.pkg ' "$WORK/tune-ifaces.txt" || { cat "$WORK/tune-ifaces.txt"; fail "tune does not report the E810's firmware ok"; }

step "on the VM: the echo L4 routes' service and the vpn service run on the host's network"
echo_id=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=echo)
[[ -n $echo_id && $(on_vm sudo docker inspect --format "'{{.HostConfig.NetworkMode}}'" "$echo_id") == host ]] ||
	fail "the echo L4 routes' service is not on the host's network"
vpn_id=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=vpn)
[[ -n $vpn_id && $(on_vm sudo docker inspect --format "'{{.HostConfig.NetworkMode}}'" "$vpn_id") == host ]] ||
	fail "the vpn service (host_network) is not on the host's network"

step "on the VM: the front terminates TLS on the echo-tls L4 route with its local CA's certificate for the route's domain, and the echo on the host's network gets the plaintext; its plaintext port is closed to this host"
# -brief, not -quiet (which never ends on its input's end): the line sent, then the echo's answer.
tls_echo=$( (echo tls-line; sleep 2) | timeout 20 openssl s_client -connect "$IP:17443" -servername echo.atlas.test -verify_hostname echo.atlas.test \
	-CAfile "$WORK/vm-ca.crt" -verify_return_error -brief 2>&1) || true
grep -q 'Verification: OK' <<<"$tls_echo" && grep -q ' tls-line$' <<<"$tls_echo" ||
	{ echo "$tls_echo"; fail "the echo-tls route did not verify by echo.atlas.test, or the echo did not answer the plaintext line"; }
tls_echo=$( (echo no-sni; sleep 2) | timeout 20 openssl s_client -connect "$IP:17443" -noservername -verify_hostname echo.atlas.test \
	-CAfile "$WORK/vm-ca.crt" -verify_return_error -brief 2>&1) || true
grep -q ' no-sni$' <<<"$tls_echo" || { echo "$tls_echo"; fail "a client sending no server name did not get the route's certificate"; }
if timeout 5 bash -c "exec 3<>/dev/tcp/$IP/17009" 2>/dev/null; then fail "the echo's plaintext port 17009 answers this host"; fi

# api_cores <n>: within 3 minutes (a boot's start recreates the api when its set changes), the api's
# container runs on n whole cores (its cpuset, a core a CPU on this VM), their count in its
# environment (STOWAGE_CPUS); and tune reports its set.
api_cores() {
	local id set env n deadline=$((SECONDS + 180))
	while :; do
		id=$(on_vm sudo docker ps -q --filter label=com.docker.compose.service=api | sed -n 1p)
		set='' env='' n=0
		if [[ -n $id ]]; then
			set=$(on_vm sudo docker inspect -f '{{.HostConfig.CpusetCpus}}' "$id" || true)
			# ssh joins its words for the VM's shell, which splits them again: a template of spaces goes quoted once more.
			env=$(on_vm sudo docker inspect -f "'{{range .Config.Env}}{{println .}}{{end}}'" "$id" | sed -n 's/^STOWAGE_CPUS=//p' || true)
			n=$(tr ',' '\n' <<<"$set" | grep -c . || true)
		fi
		[[ $n == "$1" && $env == "$1" ]] && break
		((SECONDS < deadline)) || fail "the api runs on CPUs '$set' with STOWAGE_CPUS=$env (container '${id:-none}'), not $1 whole cores of its share"
		sleep 10
	done
	on_vm at-stow tune 2>&1 | drained -qE "^ok +cpu service api cores +CPUs .* $1 whole cores? of the [0-9]+ beside CPU 0's" ||
		{ on_vm at-stow tune 2>&1 | grep -i cores || true; fail "tune does not report the api's $1 cores"; }
}

step "on the VM: the api's share of the cores (services.api.cpus) on 3 CPUs: 1 of the 2 beside CPU 0's"
api_cores 1

step "on the VM: powered off and given 5 CPUs, a boot loads the services' tables before Docker brings their containers back, the api's share now 2 cores"
# The first boot switched to $V2's OS on trial, the install made over SSH after the health gate:
# the gate marked it good, or this reboot would fall back to $V1's OS, which refuses the install.
marks=$(on_vm sudo cat /run/initramfs/cos-state/boot_assessment 2>&1) || fail "the boot assessment does not read: $marks"
if grep -q '^boot_assessment_tentative=yes' <<<"$marks"; then
	echo "$marks"
	on_vm sudo cat /usr/local/atlas.os-switch 2>&1 || true
	on_vm sudo journalctl -u atlas-health.service --no-pager 2>&1 | tail -60
	fail "the boot is still on trial before the reboot: the next boot would fall back to $V1's OS"
fi
boot=$(boot_id)
on_vm sudo systemctl poweroff >/dev/null 2>&1 || true
deadline=$((SECONDS + 300))
until [[ $(vm_state) == STOPPED ]]; do
	((SECONDS < deadline)) || fail "the VM did not power off"
	sleep 5
done
# The root's cores changed in place (truenas_vm's update), applied at the start its power button makes.
vm_vars 5 4096 20
vm_apply "the machine at 5 CPUs"
deadline=$((SECONDS + 900))
until [[ $(boot_id 2>/dev/null) != "$boot" ]] && [[ $(on_vm systemctl is-active atlas.service 2>/dev/null) == active ]]; do
	((SECONDS < deadline)) || { on_vm sudo journalctl -b -u atlas.service --no-pager 2>&1 | tail -40; fail "the VM did not boot again at 5 CPUs"; }
	sleep 10
done
on_vm sudo journalctl -b -u atlas-tables.service --no-pager >"$WORK/tables.log" 2>&1 || true
grep -q 'loaded the nftables table inet vpn, before the containers start' "$WORK/tables.log" || { cat "$WORK/tables.log"; fail "the boot did not load the vpn table"; }
tables=$(on_vm systemctl show -p ExecMainExitTimestampMonotonic --value atlas-tables.service)
docker=$(on_vm systemctl show -p ExecMainStartTimestampMonotonic --value docker.service)
((tables > 0 && tables <= docker)) || fail "the tables loaded at $tables µs, after Docker started at $docker µs (since boot)"
on_vm sudo nft list table inet vpn | drained -q 'tproxy to :17008' || fail "the vpn table is not loaded after the reboot"
[[ $(on_vm nproc) == 5 ]] || fail "the VM booted with $(on_vm nproc) CPUs, not the 5 the root gives it"
api_cores 2

step "on the VM: what the project asks of its host (host): kernel modules, packages, kernel arguments, settings, power"
on_vm test -d /sys/module/tcp_diag || fail "tcp_diag is not loaded at boot"
on_vm '! test -d /sys/module/pcspkr' || fail "pcspkr is loaded, though blocked"
on_vm '! sudo modprobe pcspkr' 2>/dev/null || fail "modprobe loads pcspkr, though blocked"
[[ $(on_vm cat /sys/module/overlay/parameters/redirect_always_follow) == Y ]] || fail "overlay lacks its option"
on_vm at-stow tune >"$WORK/tune.txt" 2>&1 || true
for m in tcp_diag pcspkr "overlay redirect_always_follow"; do
	grep -qE "^ok +module $m " "$WORK/tune.txt" || { cat "$WORK/tune.txt"; fail "tune does not report module $m as asked"; }
done
on_vm tcpdump --version >/dev/null 2>&1 || fail "tcpdump (host.packages) is not on the VM"
grep -qE "^ok +package tcpdump " "$WORK/tune.txt" || { cat "$WORK/tune.txt"; fail "tune does not report package tcpdump as installed"; }
on_vm cat /proc/cmdline | drained -qw 'iommu=pt' || fail "the VM booted without its kernel argument iommu=pt (host.kernel_args)"
[[ $(on_vm cat /proc/sys/vm/swappiness) == 10 ]] || fail "vm.swappiness is not the project's 10 (host.sysctls)"
grep -qE "^ok +kernel iommu=pt " "$WORK/tune.txt" && grep -qE "^ok +sysctl vm.swappiness " "$WORK/tune.txt" ||
	{ cat "$WORK/tune.txt"; fail "tune does not report the kernel argument and the setting as asked"; }
# Two NIC roles on one bridge: each NIC answers ARP for its own addresses alone.
[[ $(on_vm cat /proc/sys/net/ipv4/conf/all/arp_ignore)/$(on_vm cat /proc/sys/net/ipv4/conf/all/arp_announce) == 1/2 ]] ||
	fail "arp_ignore/arp_announce are not 1/2 on a VM of two NIC roles"
grep -qE "^ok +sysctl net.ipv4.conf.all.arp_ignore " "$WORK/tune.txt" && grep -qE "^ok +sysctl net.ipv4.conf.all.arp_announce " "$WORK/tune.txt" ||
	{ cat "$WORK/tune.txt"; fail "tune does not report the ARP settings of two NIC roles"; }
# host.power performance: the VM has no cpufreq (the hypervisor drives the CPUs' frequency).
grep -qE "^n/a +cpu governor " "$WORK/tune.txt" || { cat "$WORK/tune.txt"; fail "tune does not report the governor as the hypervisor's"; }
# One status a line, each package's, its second letter the installed state (dpkg-query exits 1 for
# a package it does not know: purged).
# shellcheck disable=SC2016 # expanded on the VM
on_vm 'dpkg-query -W -f="\${db:Status-Abbrev}\n" nfs-common rpcbind snmpd 2>/dev/null; true' | lacks -q '^.i' ||
	fail "a package the bundle purges is on the VM"

step "tofu destroy: the machine, its disk and its media go, their snapshots with them"
vm_destroy

printf '\nPASS\n'
