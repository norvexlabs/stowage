#!/usr/bin/env bash
# End-to-end test of examples/full (atlas) on the Docker shape: the real stowage and <short>-stow
# binaries, a real registry (zot, as in e2e-registry.sh) and the local Docker engine. Needs Docker
# and network access.
#
#   make e2e-full          (builds ./bin/stowage first)
#
# The example as it stands — CalVer releases, token pushes, signed with a key its environment
# holds, a private registry the installer pulls with its baked account — with a real Postgres its
# api migrates through two roles, and a provision hook that registers the administrator through
# the api. Walks: ship this month's .1 → the bootstrap one-liner installs it in loopback mode
# (every route serves but ops, which asks for a client certificate plain HTTP never carries; a
# one-shot service no other one waits for exits 0; the hook's credentials file; the endpoint printed, the tip of the search
# extension, not published; the ui's SBOM, exported, takes a package from the document its image ships) → re-runs set the search extension's input, then clear it, the hook
# handed back the key it minted → the app's users revoke that key: `provision` fails
# naming `--set`, `provision --set ADMIN_API_KEY=` mints and registers another, the next run keeps
# it → its record lost, `provision --set ADMIN_API_KEY=<key>` gives the key the hook never returned
# (the spec declares it in hooks.provision.returns) and no other is minted → re-runs turn the api route's forward auth on and off, narrow the ingest route's allowlist,
# set an advanced input and give it back to its default → an api that declines its overlap while
# the old one serves is replaced stop-first → `secrets rotate` takes the internal
# secret through its three passes, each value accepted while it must be → `secrets rotate` replaces
# the session secret (replace: true) in one pass, once --yes confirms it (the database's password refused) → `secrets set` records a
# chosen login password, its hash made again → ship .2 (a migration) → upgrade --version → the data kept → rollback is allowed (the
# previous api reads the newer schema, by its label) → ship .3, whose api ends as it starts: the
# upgrade fails quoting its last lines, the old api serves on, and rollback goes back → ship .4 (a
# migration that is a rollback barrier) → upgrade → rollback is refused, naming the barrier and the snapshot →
# `uninstall --data` deletes the volume and the network of the relay too, turned off since.
set -euo pipefail

# The amd64 image of the example's postgres: the one e2e-docker mirrors.
. "$(dirname "$0")/lib.sh"

D=$WORK/stowage-e2e-install
# The installer runs as an operator's would (OPERATOR).
CTL=("${OPERATOR[@]}" "$D/at-stow")
CLEANUP+=('remove_install')

# status <field>…: those fields of one answer of the api's /api/v1/status (through the front's
# api route), joined by /.
status() {
	curl -sf --max-time 10 "http://127.0.0.1:$API_PORT/api/v1/status" |
		python3 -c 'import json,sys; s=json.load(sys.stdin); print("/".join(str(s[k]) for k in sys.argv[1:]))' "$@"
}
# atlas_running <version> <schema>: the api answers as that release on that migration, ready; the
# console and ingest routes serve.
atlas_running() {
	local got="" end=$((SECONDS + 60))
	while ((SECONDS < end)); do
		got=$(status version schema 2>/dev/null) || true
		[[ $got == "$1/$2" ]] && break
		sleep 0.2
	done
	[[ $got == "$1/$2" ]] || { stack_logs >&2; fail "the api answers $got (version/migration), want $1/$2"; }
	expect_code 200 "http://127.0.0.1:$API_PORT/ready"
	[[ $(curl -sf --max-time 10 "http://127.0.0.1:$CONSOLE_PORT/") == *'<title>Atlas'* ]] || fail "the console route does not serve the ui"
	expect_code 200 "http://127.0.0.1:$INGEST_PORT/health"
}

step "start zot"
start_zot

step "project, ship this month's first release"
new_full
V1=$CALVER.1 V2=$CALVER.2 V3=$CALVER.3 V4=$CALVER.4
# This run's api declines an overlap (update_decline_status) at LOG_LEVEL=e2e-decline while another
# api answers by the service's name: the old container beside it, none once it was replaced
# stop-first. The input is the suite's switch: no release is shipped for it.
python3 - "$P/server/atlas-server" <<'PY' || fail "the api that declines"
import sys
path = sys.argv[1]
s = open(path).read()
old = '    if role == "api":\n'
assert s.count(old) == 1, old
s = s.replace(old, old + '''        if os.environ.get("LOG_LEVEL") == "e2e-decline":
            own = {a[4][0] for a in socket.getaddrinfo(socket.gethostname(), None)}
            for a in socket.getaddrinfo("api", 9090, socket.AF_INET, socket.SOCK_STREAM):
                if a[4][0] not in own:
                    try:
                        socket.create_connection(a[4], 2).close()
                    except OSError:
                        continue
                    log("e2e: another api serves: declining")
                    sys.exit(75)
''')
open(path, "w").write(s)
PY
# The relay, on while its input holds a value alone, gets a volume and a network of its own: what
# Compose no longer sees once the input is cleared, and uninstall --data must still delete. An
# external volume no service names, which Compose does not render either, must stay.
SITE=e2e-site-$RUN
python3 - "$P/deploy/compose.yaml" "$SITE" <<'PY' || fail "the relay's volume and network"
import sys
path = sys.argv[1]
s = open(path).read()
for old, new in (("    profiles: [relay]\n", "    profiles: [relay]\n    volumes: [relayed:/var/lib/relayed]\n    networks: [default, relay]\n"),
                 ("\nvolumes:\n", "\nnetworks:\n  relay: {}\n\nvolumes:\n  relayed: {}\n  site: { name: \"${E2E_SITE_UNSET:-%s}\", external: true }\n" % sys.argv[2])):
    assert s.count(old) == 1, old
    s = s.replace(old, new)
open(path, "w").write(s)
PY
"${S[@]}" ship --channel stable 2>"$WORK/ship-$V1.log" || { cat "$WORK/ship-$V1.log"; fail "ship $V1"; }
grep -q 'not in the current month' "$WORK/ship-$V1.log" && fail "this month's release is out of its month"

step "install $V1 with the bootstrap one-liner (loopback)"
# Six distinct free ports for the stack, each assigned alone: set -e sees a failed draw.
CONSOLE_PORT=$(free_port)
API_PORT=$(free_port)
INGEST_PORT=$(free_port)
OPS_PORT=$(free_port)
STATUS_PORT=$(free_port)
ACCOUNT_PORT=$(free_port)
login_pull
docker run --rm --pull always "$REG/atlas/atlas-installer:latest" >"$WORK/atlas.sh" || fail "docker run of the installer image"
# The release's OpenTofu package, as an operator's deploy tool takes it: fetched with the pull
# login by the digest the signed manifest names, its roots unpacked whole, no state file in them.
"$STOWAGE" fetch "$REG/atlas/atlas-installer" "$V1" opentofu "$WORK/roots" --key "$P/keys/release-2026.pub" --json >"$WORK/fetch.json" 2>"$WORK/fetch.log" ||
	{ cat "$WORK/fetch.log"; fail "fetch of $V1's OpenTofu package"; }
[[ $(jq -r .opentofu "$WORK/fetch.json") == "$REG/atlas/atlas-opentofu@$(digest_of "atlas/atlas-opentofu:v$V1")" ]] ||
	{ cat "$WORK/fetch.json"; fail "fetch names another package than the release's tag holds"; }
for f in docker/main.tf docker/versions.tf docker/variables.tf docker/.terraform.lock.hcl; do
	cmp -s "$P/deploy/opentofu/$f" "$WORK/roots/$f" || fail "the fetched package's $f differs from the project's"
done
unset DOCKER_CONFIG # for the next ships; the installer's environment never has it (OPERATOR)
(cd "$WORK" && "${OPERATOR[@]}" sh atlas.sh --no-input --dir "$D" --ports "console=$CONSOLE_PORT,api=$API_PORT,ingest=$INGEST_PORT,ops=$OPS_PORT,status=$STATUS_PORT,account=$ACCOUNT_PORT" \
	--set ADMIN_EMAIL=admin@atlas.test --set ORG_NAME=Atlas) >"$WORK/install.log" 2>&1 || { cat "$WORK/install.log"; fail "install"; }
atlas_running "$V1" 1
# The one-shot echo-check, which no service waits for, exited 0: the install came up all the same.
[[ $(docker ps -a --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=echo-check --format '{{.State}} {{.Status}}') == "exited Exited (0)"* ]] ||
	{ stack_logs >&2; fail "echo-check did not exit 0"; }
# The vpn service runs on the host's network (services.vpn.host_network), where echo-check
# reached it by its name, at the host's gateway.
vpn_id=$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=vpn)
[[ -n $vpn_id && $(docker inspect --format '{{.HostConfig.NetworkMode}}' "$vpn_id") == host ]] ||
	{ stack_logs >&2; fail "the vpn service is not on the host's network"; }
# The ops route asks for a client certificate, which plain HTTP never carries: it refuses everyone.
expect_code 403 --max-time 10 "http://127.0.0.1:$OPS_PORT/health"
# The status route serves its path on its own port, the path kept for the api; nothing else there.
[[ $(curl -sf --max-time 10 "http://127.0.0.1:$STATUS_PORT/api/v1/status") == *'"version"'* ]] || fail "the status route does not serve the api's status"
expect_code 404 --max-time 10 "http://127.0.0.1:$STATUS_PORT/health"
grep -qx "STOWAGE_URL_STATUS='\{0,1\}http://[^:]*:$STATUS_PORT/api/v1/status'\{0,1\}" "$D/.env" || fail "the status route's URL does not carry its path"
# The account route asks the stack's own authentication service, with no input given: nobody passes
# without its answer, a client's own identity header included.
account="http://127.0.0.1:$ACCOUNT_PORT/api/v1/whoami"
expect_code 401 --max-time 10 -H 'X-Auth-Request-User: mallory' "$account"
[[ $(curl -sf --max-time 10 -H 'X-Atlas-User: alice' -H 'X-Auth-Request-User: mallory' "$account") == '{"user": "alice"}' ]] || fail "the account route does not pass the authentication service's answer alone"
grep -qF 'ops refuse(s) everyone in loopback mode' "$WORK/install.log" || { cat "$WORK/install.log"; fail "the install does not say the ops route refuses everyone"; }
kept "$V1"
[[ $(status organisation) == Atlas ]] || fail "the api did not record ORG_NAME"
[[ $(status admins) == 1 ]] || fail "the provision hook did not register the administrator"
grep -q '^ADMIN_LOGIN=admin@atlas.test$' "$D/credentials.txt" && grep -qE '^ADMIN_PASSWORD=[A-Za-z0-9]{20}$' "$D/credentials.txt" ||
	fail "the hook's outputs file holds no credentials"
[[ $(stat -c %a "$D/credentials.txt") == 600 ]] || fail "the credentials file is not 0600"
grep -qx "COOKIE_SECURE='\{0,1\}false'\{0,1\}" "$D/.env" || fail "loopback mode did not relax COOKIE_SECURE"
expect_code 201 -X POST -H 'Content-Type: application/json' -d '{"kind": "probe"}' "http://127.0.0.1:$INGEST_PORT/events"
[[ $(status events) == 1 ]] || fail "the ingested event did not reach the api"
expect_code 401 -X POST "http://127.0.0.1:$API_PORT/api/v1/maintenance/purge"
[[ $(status search) == False ]] || fail "the api reaches a search service while SEARCH_URL is empty"
# services.postgres.memory: its limit is 25 % of this host's RAM (in 64 MiB steps), at most its 16 GiB
# maximum, never under its own 256 MiB, and it sizes its cache from the variable it is given.
pg=$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=postgres)
host_mb=$(awk '/^MemTotal:/ { print int($2 / 65536) * 64 }' /proc/meminfo)
want_mb=$((host_mb * 25 / 100)); ((want_mb < 16384)) || want_mb=16384; ((want_mb > 256)) || want_mb=256
[[ $(docker inspect --format '{{.HostConfig.Memory}}' "$pg") == $((want_mb << 20)) ]] ||
	fail "postgres's memory limit is $(docker inspect --format '{{.HostConfig.Memory}}' "$pg"), want $want_mb MiB of $host_mb"
docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$pg" | drained -qxF "STOWAGE_HOST_MEM_MB=$host_mb" ||
	fail "postgres is not given the host's RAM"
docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$pg" | drained -qxF "STOWAGE_SHAPE=docker" ||
	fail "postgres is not told it runs on the docker shape"
[[ $(docker exec "$pg" psql -U atlas -d atlas -tAc "SELECT setting::bigint * 8 / 1024 FROM pg_settings WHERE name = 'shared_buffers'") == $((want_mb / 4)) ]] ||
	fail "postgres did not size shared_buffers from STOWAGE_MEM_LIMIT_MB"
# The release's network profile: each container gets the profile's settings and the host's open
# files, the stack's network the host route's MTU.
api=$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api)
# ENCRYPTION_KEY is delivered as a file (as_file): the api reads the file and has no such variable.
docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$api" | lacks -q '^ENCRYPTION_KEY=' ||
	fail "the api's environment holds ENCRYPTION_KEY: it is delivered as a file"
[[ $(docker exec "$api" cat /run/secrets/encryption_key) == "$(grep '^ENCRYPTION_KEY=' "$D/.env" | cut -d= -f2- | tr -d "'")" ]] ||
	fail "the api's /run/secrets/encryption_key is not the recorded ENCRYPTION_KEY"
read -r reuse somax < <(docker exec "$api" python3 -c 'print(*(open("/proc/sys/net/" + k).read().strip() for k in ("ipv4/tcp_tw_reuse", "core/somaxconn")))') ||
	fail "the api's namespace does not read"
[[ $reuse == 1 ]] && ((somax >= 8192)) || fail "the api's namespace holds tcp_tw_reuse $reuse, somaxconn $somax: not the network profile's"
# Its open files: fs.nr_open, bounded by the engine's own limit; the soft limit at most 65536.
read -r _ soft hard < <(docker inspect --format '{{range .HostConfig.Ulimits}}{{.Name}} {{.Soft}} {{.Hard}}{{println}}{{end}}' "$api" | grep '^nofile ') || true
[[ -n $hard ]] && ((hard > 1024 && hard <= $(cat /proc/sys/fs/nr_open) && soft == (hard < 65536 ? hard : 65536))) ||
	fail "the api is given ${soft:-no} open files (hard ${hard:-none})"
mtu=$(cat "/sys/class/net/$(ip -o route show default | awk '{print $5; exit}')/mtu")
net_mtu=$(docker network inspect --format '{{index .Options "com.docker.network.driver.mtu"}}' "$(project)_default")
[[ $net_mtu == "$mtu" ]] || fail "the stack's network has MTU '$net_mtu', the host's route $mtu"
# The loopback URL of the api route, as the install records it (STOWAGE_URL_API).
url=$(sed -n "s/^STOWAGE_URL_API='\{0,1\}\([^']*\)'\{0,1\}$/\1/p" "$D/.env")
[[ $url == http://*:$API_PORT ]] || fail "the install records the api route's URL as $url"
grep -qxF "endpoint  $url (loopback: this machine only; another compose project's containers cannot reach it, a project using atlas as an extension reaches it through a domain: a new install with --tls)" "$WORK/install.log" ||
	{ cat "$WORK/install.log"; fail "the install did not print its endpoint (the api route)"; }
grep -qF "tip: the extension atlas-search (Full-text search over the events) is off: SEARCH_URL is empty" "$WORK/install.log" &&
	grep -qF "$REG/atlas/atlas-search-installer is not published on the stable channel" "$WORK/install.log" &&
	grep -qF "then give its endpoint: $D/at-stow --dir $D --set SEARCH_URL=<its endpoint> --answers <a file: SEARCH_KEY: <its key>>" "$WORK/install.log" ||
	{ cat "$WORK/install.log"; fail "the install did not end with the search extension's tip"; }
"${CTL[@]}" status --dir "$D" >"$WORK/status.txt" 2>&1 || { cat "$WORK/status.txt"; fail "status"; }
grep -qxF "endpoint  $url" "$WORK/status.txt" || { cat "$WORK/status.txt"; fail "status does not show the endpoint"; }
grep -qx "tune      network (release)" "$WORK/status.txt" || { cat "$WORK/status.txt"; fail "status does not show the release's tuning profile"; }
# The stack's network declarations (its vpn table, forwarding, routing) are the Docker host's
# operator's until tune --apply: said by the install's end and by status.
grep -qF "are not in force on this host, whose firewall and routing are its operator's" "$WORK/install.log" &&
	grep -q "^gateway   not in force: " "$WORK/status.txt" ||
	{ cat "$WORK/install.log" "$WORK/status.txt"; fail "the install or status does not say the network declarations are not in force"; }
# The ui image ships a third-party script and the SBOM document declaring it: the image's attested
# SBOM takes the package from that document.
"${CTL[@]}" sbom export "$WORK/sbom" --dir "$D" >"$WORK/sbom.txt" 2>&1 || { cat "$WORK/sbom.txt"; fail "sbom export"; }
jq -e 'any(.packages[]; .name == "escape-html" and .versionInfo == "1.0.3" and .licenseDeclared == "MIT" and (.sourceInfo | endswith("from SBOM: /usr/share/sbom/ui.cdx.json")) and any(.externalRefs[]?; .referenceLocator == "pkg:npm/escape-html@1.0.3"))' "$WORK/sbom/ui.spdx.json" >/dev/null ||
	{ jq -c '[.packages[] | .name]' "$WORK/sbom/ui.spdx.json"; fail "the ui's SBOM lacks the document its image ships"; }

step "a re-run sets the search extension's input, then clears it"
pw=$(grep '^ADMIN_PASSWORD=' "$D/credentials.txt") key=$(sed -n 's/^ADMIN_API_KEY=//p' "$D/credentials.txt")
[[ -n $key ]] || fail "the hook returned no ADMIN_API_KEY"
# The api's own liveness stands in for a search service: what is proven is that the input reaches it.
"${CTL[@]}" --dir "$D" --no-input --set SEARCH_URL=http://api:9090 >"$WORK/search-on.log" 2>&1 || { cat "$WORK/search-on.log"; fail "re-run --set SEARCH_URL=http://api:9090"; }
grep -q 'changing SEARCH_URL: "" → http://api:9090' "$WORK/search-on.log" || { cat "$WORK/search-on.log"; fail "the re-run did not log the change"; }
grep -q 'tip: the extension atlas-search' "$WORK/search-on.log" && { cat "$WORK/search-on.log"; fail "a tip for the search extension while SEARCH_URL is set"; }
[[ $(status search) == True ]] || { stack_logs >&2; fail "the api does not reach SEARCH_URL after it was set"; }
"${CTL[@]}" --dir "$D" --no-input --set SEARCH_URL= >"$WORK/search-off.log" 2>&1 || { cat "$WORK/search-off.log"; fail "re-run --set SEARCH_URL="; }
[[ $(status search) == False ]] || fail "the api still reaches a search service after SEARCH_URL was cleared"
grep -q 'tip: the extension atlas-search' "$WORK/search-off.log" || { cat "$WORK/search-off.log"; fail "no tip once SEARCH_URL is cleared"; }
[[ $(grep '^ADMIN_PASSWORD=' "$D/credentials.txt") == "$pw" ]] || fail "a re-run minted a new administrator password"
[[ $(sed -n 's/^ADMIN_API_KEY=//p' "$D/credentials.txt") == "$key" ]] || fail "a re-run minted a new API key: what the hook returned was not handed back"
atlas_running "$V1" 1

step "kit create: asked --name, given by flags; the kit taken by --kit reaches the api; kit check; the search input cleared again"
printf 'SITE_SEARCH_TOKEN: the-token\n' >"$WORK/kit-answers.yaml"
"${CTL[@]}" kit create search-client --dir "$D" --name site-2 --set SITE_SEARCH_URL=http://api:9090 --answers "$WORK/kit-answers.yaml" -o "$WORK/search.kit" >"$WORK/kit.log" 2>&1 || { cat "$WORK/kit.log"; fail "kit create"; }
sed -n 's/^code  //p' "$WORK/kit.log" >"$WORK/search.code"
"${CTL[@]}" --dir "$D" --no-input --kit "$WORK/search.kit" --kit-code-file "$WORK/search.code" >"$WORK/kit-on.log" 2>&1 || { cat "$WORK/kit-on.log"; fail "--kit"; }
grep -q 'changing SEARCH_URL: "" → http://api:9090' "$WORK/kit-on.log" || { cat "$WORK/kit-on.log"; fail "the kit's change was not logged"; }
[[ $(status search) == True ]] || { stack_logs >&2; fail "the api does not reach SEARCH_URL from the kit"; }
"${CTL[@]}" kit check search-client site-2 --dir "$D" | drained -q 'proven$' || fail "kit check of a site"
rc=0; "${CTL[@]}" kit check search-client site-unknown --dir "$D" >/dev/null 2>&1 || rc=$?
[[ $rc == 2 ]] || fail "kit check of an unknown site exited $rc, not 2"
"${CTL[@]}" --dir "$D" --no-input --set SEARCH_URL= >"$WORK/kit-off.log" 2>&1 || { cat "$WORK/kit-off.log"; fail "re-run --set SEARCH_URL="; }
atlas_running "$V1" 1

step "the L4 routes: the echo service over TCP and UDP on 17007, published beside the front, then on one address; the echo-tls route through the front in the clear on the loopback address alone (loopback mode); an optional service its input turns on"
# echo_l4 tcp|udp [port]: what the echo service sends back for "ping" (TCP: prefixed by its endpoint).
echo_l4() {
	python3 -c '
import socket, sys
proto = sys.argv[1]
s = socket.socket(socket.AF_INET, socket.SOCK_STREAM if proto == "tcp" else socket.SOCK_DGRAM)
s.settimeout(10)
s.connect(("127.0.0.1", int(sys.argv[2])))
s.sendall(b"ping\n" if proto == "tcp" else b"ping")
print(s.recv(256).decode().strip())' "$1" "${2:-17007}"
}
[[ $(echo_l4 tcp) == "localhost:17007 ping" ]] || { stack_logs >&2; fail "the echo service over TCP (STOWAGE_L4_ECHO handed to it)"; }
[[ $(echo_l4 udp) == "ping" ]] || fail "the echo service over UDP"
# ECHO_BIND publishes the TCP route on that host address alone; empty, on every address again.
echo_ports() { docker port "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=echo)" 17007/tcp | sort | tr '\n' ' '; }
[[ $(echo_ports) == *0.0.0.0:17007* ]] || fail "the TCP echo is published on $(echo_ports), not every address"
"${CTL[@]}" --dir "$D" --no-input --set ECHO_BIND=127.0.0.1 >"$WORK/bind.log" 2>&1 || { cat "$WORK/bind.log"; fail "re-run --set ECHO_BIND=127.0.0.1"; }
[[ $(echo_ports) == "127.0.0.1:17007 " ]] || fail "the TCP echo is published on $(echo_ports), not 127.0.0.1 alone"
[[ $(echo_l4 tcp) == "localhost:17007 ping" ]] || fail "the echo service bound to 127.0.0.1 does not answer"
"${CTL[@]}" --dir "$D" --no-input --set ECHO_BIND= >"$WORK/unbind.log" 2>&1 || { cat "$WORK/unbind.log"; fail "re-run --set ECHO_BIND="; }
[[ $(echo_ports) == *0.0.0.0:17007* ]] || fail "the TCP echo is published on $(echo_ports) once ECHO_BIND is empty"
grep -qxF "echo      tcp/17007 localhost:17007 · on every address, open to whoever reaches this host (ECHO_BIND gives it one address)" "$WORK/status.txt" &&
	grep -qxF 'echo-udp  udp/17007 · on every address, open to whoever reaches this host: ECHO_SOURCES'"'"'s sources hold once `at-stow tune --apply` consents' "$WORK/status.txt" ||
	{ cat "$WORK/status.txt"; fail "status does not list the L4 routes"; }
# In loopback mode the front passes the echo-tls route in the clear, on the loopback address alone:
# TLS is the proxy's in front of the install.
[[ $(echo_l4 tcp 17443) == "localhost:17007 ping" ]] || { stack_logs >&2; fail "the echo-tls route through the front in loopback mode"; }
tls_ports=$(docker port "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=stowage-front)" | awk -F' -> ' '$2 ~ /:17443$/ {print $2}' | sort | tr '\n' ' ')
[[ $tls_ports == "127.0.0.1:17443 " ]] || fail "the echo-tls route is published on $tls_ports, not 127.0.0.1 alone"
grep -qxF "echo-tls  tcp/17443 · on the loopback address alone, in the clear: TLS and the sources are the proxy's in front of this install" "$WORK/status.txt" ||
	{ cat "$WORK/status.txt"; fail "status does not say the echo-tls route is in the clear on the loopback address"; }
relay() { docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=relay; }
[[ -z $(relay) ]] || fail "the relay runs while RELAY_SOURCE is empty"
"${CTL[@]}" --dir "$D" --no-input --set RELAY_SOURCE=sensors >"$WORK/relay-on.log" 2>&1 || { cat "$WORK/relay-on.log"; fail "re-run --set RELAY_SOURCE=sensors"; }
[[ -n $(relay) ]] || fail "the relay does not run once RELAY_SOURCE is set"
"${CTL[@]}" --dir "$D" --no-input --set RELAY_SOURCE= >"$WORK/relay-off.log" 2>&1 || { cat "$WORK/relay-off.log"; fail "re-run --set RELAY_SOURCE="; }
[[ -z $(relay) ]] || fail "the relay still runs once RELAY_SOURCE is cleared"

step "a key the app's users revoked: provision fails naming --set, which replaces it before the hook runs"
# key_status <key>: the status the api answers its key check with, through the api route.
key_status() { curl -s -o /dev/null -w '%{http_code}' --max-time 10 -H "Authorization: Bearer $1" "http://127.0.0.1:$API_PORT/api/v1/key"; }
[[ $(key_status "$key") == 200 ]] || fail "the api does not know the key the hook registered"
docker exec "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=postgres)" \
	psql -U atlas -d atlas -qc 'DELETE FROM api_keys' || fail "revoking the key"
if "${CTL[@]}" provision --dir "$D" >"$WORK/prov.log" 2>&1; then cat "$WORK/prov.log"; fail "provision passed with a revoked key"; fi
grep -qF 'provision --set ADMIN_API_KEY=` forgets it' "$WORK/prov.log" && grep -qF "at-stow provision --dir $D\` continues it, and with \`--set KEY=VALUE\` sets a value it returned or declares it returns (" "$WORK/prov.log" ||
	{ cat "$WORK/prov.log"; fail "the failure does not name provision --set"; }
"${CTL[@]}" provision --dir "$D" --set ADMIN_API_KEY= >"$WORK/prov-set.log" 2>&1 || { cat "$WORK/prov-set.log"; fail "provision --set ADMIN_API_KEY="; }
new=$(sed -n 's/^ADMIN_API_KEY=//p' "$D/credentials.txt")
[[ -n $new && $new != "$key" && $(key_status "$new") == 200 ]] || fail "provision --set ADMIN_API_KEY= did not mint and register another key"
! grep -qF "$new" "$WORK/prov-set.log" || fail "the hook's output reached the installer's log"
"${CTL[@]}" provision --dir "$D" >"$WORK/prov2.log" 2>&1 || { cat "$WORK/prov2.log"; fail "provision"; }
[[ $(sed -n 's/^ADMIN_API_KEY=//p' "$D/credentials.txt") == "$new" && $(status admins) == 1 ]] || fail "a provision run did not keep the key it was handed back"

step "a key the hook never returned (its record lost): provision --set gives it, as hooks.provision.returns declares it"
# db_keys: the API keys the api holds.
db_keys() { docker exec "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=postgres)" \
	psql -U atlas -d atlas -tAc 'SELECT count(*) FROM api_keys'; }
keys=$(db_keys)
sed -i '/^ADMIN_API_KEY=/d' "$D/provision.env"
! grep -q '^ADMIN_API_KEY=' "$D/provision.env" || fail "provision.env still holds ADMIN_API_KEY"
if "${CTL[@]}" provision --dir "$D" --set NOPE=x >"$WORK/prov-nope.log" 2>&1; then cat "$WORK/prov-nope.log"; fail "provision --set of an undeclared key passed"; fi
grep -qF 'NOPE is neither an input only the provision hook reads (ADMIN_EMAIL) nor a value it returned or declares it returns (ADMIN_API_KEY, ADMIN_LOGIN, ADMIN_PASSWORD)' "$WORK/prov-nope.log" ||
	{ cat "$WORK/prov-nope.log"; fail "the refusal does not name the declared key"; }
"${CTL[@]}" provision --dir "$D" --set "ADMIN_API_KEY=$new" >"$WORK/prov-given.log" 2>&1 || { cat "$WORK/prov-given.log"; fail "provision --set of a declared key the hook never returned"; }
grep -q "recorded ADMIN_API_KEY in $D/provision.env" "$WORK/prov-given.log" || { cat "$WORK/prov-given.log"; fail "provision --set did not record the declared key"; }
! grep -qF "$new" "$WORK/prov-given.log" || fail "the given key reached the installer's log"
[[ $(sed -n 's/^ADMIN_API_KEY=//p' "$D/credentials.txt") == "$new" && $(db_keys) == "$keys" ]] || fail "the hook did not keep the key it was given, or minted another"
"${CTL[@]}" provision --dir "$D" >"$WORK/prov3.log" 2>&1 || { cat "$WORK/prov3.log"; fail "provision"; }
[[ $(sed -n 's/^ADMIN_API_KEY=//p' "$D/credentials.txt") == "$new" && $(db_keys) == "$keys" ]] || fail "the next run was not handed the key given"

step "the front: forward auth on the api route, the ingest route's allowlist; an advanced input"
rerun() { "${CTL[@]}" --dir "$D" --no-input "$@" >"$WORK/rerun.log" 2>&1 || { cat "$WORK/rerun.log"; fail "re-run $*"; }; }
step "a file input: mounted empty, then the file given, recreating the service that mounts it, read by the provision hook; a bad one refused"
api_ca() { docker exec "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api)" cat /etc/atlas/upstream-ca.pem; }
ca=$(api_ca) && [[ -z $ca ]] || fail "the file input left empty was not an empty file"
openssl req -x509 -newkey ed25519 -nodes -subj /CN=atlas-upstream -keyout /dev/null -days 1 -out "$WORK/upstream-ca.pem" 2>/dev/null || fail "making a CA"
rerun --set-file API_CA_BUNDLE="$WORK/upstream-ca.pem"
[[ $(api_ca) == "$(cat "$WORK/upstream-ca.pem")" ]] || fail "the api does not see the file given"
grep -qF 'changing API_CA_BUNDLE: "" → sha256:' "$WORK/rerun.log" || { cat "$WORK/rerun.log"; fail "the change was not logged by its digest"; }
grep -qF 'certificates in /run/stowage/inputs/API_CA_BUNDLE: 1' "$WORK/rerun.log" || { cat "$WORK/rerun.log"; fail "the provision hook did not read the file given"; }
# The file input's file, and the two secrets delivered as files (as_file), in a directory only its
# owner reads.
[[ $(find "$D/.stowage-inputs" -type f -name 'API_CA_BUNDLE*' | wc -l) == 1 && $(find "$D/.stowage-inputs" -type f | wc -l) == 3 &&
	$(find "$D/.stowage-inputs" -type f -name 'ENCRYPTION_KEY-*' | wc -l) == 1 && $(find "$D/.stowage-inputs" -type f -name 'UPSTREAM_API_KEY-*' | wc -l) == 1 &&
	$(stat -c %a "$D/.stowage-inputs") == 700 ]] || { ls -la "$D/.stowage-inputs"; fail "the input files: the file input's one and the two secrets' files, in a directory only its owner reads"; }
echo 'not PEM' >"$WORK/bad.pem"
if "${CTL[@]}" --dir "$D" --no-input --set-file API_CA_BUNDLE="$WORK/bad.pem" >"$WORK/bad-pem.log" 2>&1; then cat "$WORK/bad-pem.log"; fail "a file that is not PEM passed"; fi
grep -q 'API_CA_BUNDLE: no PEM block' "$WORK/bad-pem.log" || { cat "$WORK/bad-pem.log"; fail "the refusal does not name the input"; }

whoami="http://127.0.0.1:$API_PORT/api/v1/whoami"
[[ $(curl -sf --max-time 10 "$whoami") == '{"user": ""}' ]] || fail "the api route asks an authentication service while AUTH_ADDRESS is empty"
rerun --set AUTH_ADDRESS=api:9090 --set AUTH_URI=/api/v1/auth
expect_code 401 --max-time 10 "$whoami"
expect_code 401 --max-time 10 -H 'X-Auth-Request-User: mallory' "$whoami"
got=$(curl -sf --max-time 10 -H 'X-Atlas-User: alice' -H 'X-Auth-Request-User: mallory' "$whoami") || fail "the authenticated request failed"
[[ $got == '{"user": "alice"}' ]] || fail "the api was given $got: the front must strip the client's identity header, then pass the authentication service's"
rerun --set AUTH_ADDRESS= --set AUTH_URI=
[[ $(curl -sf --max-time 10 "$whoami") == '{"user": ""}' ]] || fail "forward auth stayed on with AUTH_ADDRESS empty"
expect_code 200 --max-time 10 "http://127.0.0.1:$INGEST_PORT/health"
rerun --set INGEST_SOURCES=192.0.2.1/32
expect_code 403 --max-time 10 "http://127.0.0.1:$INGEST_PORT/health"
rerun --set INGEST_SOURCES=
expect_code 403 --max-time 10 "http://127.0.0.1:$INGEST_PORT/health"
rerun --set 'INGEST_SOURCES=0.0.0.0/0, ::/0'
expect_code 200 --max-time 10 "http://127.0.0.1:$INGEST_PORT/health"
log_level() { docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api)" | sed -n 's/^LOG_LEVEL=//p'; }
tunable() { local out; out=$("${CTL[@]}" status --dir "$D") || fail "status"; grep -qx "tunable   LOG_LEVEL=$1" <<<"$out"; }
tunable '(not set)' || fail "status does not show the advanced input at its default"
[[ $(log_level) == info ]] || fail "LOG_LEVEL is $(log_level), not the compose file's default"
rerun --set LOG_LEVEL=debug
[[ $(log_level) == debug ]] && tunable debug || fail "the advanced input was not set"
rerun --set LOG_LEVEL=
[[ $(log_level) == info ]] && ! grep -q '^LOG_LEVEL=' "$D/.env" || fail "the advanced input did not go back to its default"
atlas_running "$V1" 1

step "an api that declines the overlap (exit 75, under its restart policy) is removed and replaced stop-first; the next change overlaps"
# api_ids: the api's containers, running or not.
api_ids() { docker ps -aq --no-trunc --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api; }
before=$(api_ids)
rerun --set LOG_LEVEL=e2e-decline
grep -qF "services.api.update: its new container declined the overlap (exit status 75, update_decline_status), so this start replaces it stop-first" "$WORK/rerun.log" ||
	{ cat "$WORK/rerun.log"; fail "the start does not say the api declined the overlap"; }
! grep -qF "SIGUSR2 sent to the old one" "$WORK/rerun.log" || { cat "$WORK/rerun.log"; fail "the old api was told to go though the new one declined"; }
after=$(api_ids)
[[ -n $before && $after =~ ^[0-9a-f]{64}$ && $after != "$before" && $(log_level) == e2e-decline ]] ||
	fail "after the decline the api's containers are '$after' (before: '$before'), its LOG_LEVEL $(log_level): want one new container"
atlas_running "$V1" 1
rerun --set LOG_LEVEL=
grep -qF 'services.api: the new container is healthy, the old one stopped' "$WORK/rerun.log" || { cat "$WORK/rerun.log"; fail "the change after a decline did not overlap"; }
[[ $(api_ids) =~ ^[0-9a-f]{64}$ && $(log_level) == info ]] || fail "the api did not go back to its default LOG_LEVEL in one container"
atlas_running "$V1" 1

step "secrets rotate INTERNAL_SERVICE_SECRET: --stage, the swap, --finish"
secret() { sed -n "s/^$1='\(.*\)'\$/\1/p" "$D/.env"; }
event() { expect_code 201 --max-time 10 -X POST -H 'Content-Type: application/json' -d '{"kind": "rotation"}' "$@"; }
api_event() { event -H "Authorization: Bearer $1" "http://127.0.0.1:$API_PORT/api/v1/events"; }
rotate() { "${CTL[@]}" secrets rotate INTERNAL_SERVICE_SECRET --dir "$D" "$@" >"$WORK/rotate.log" 2>&1 || { cat "$WORK/rotate.log"; fail "secrets rotate $*"; }; }
old=$(secret INTERNAL_SERVICE_SECRET)
rotate --stage
next=$(secret INTERNAL_SERVICE_SECRET_NEXT)
[[ -n $next && $(secret INTERNAL_SERVICE_SECRET) == "$old" ]] || fail "--stage did not record a new value beside the old one"
api_event "$next"
event "http://127.0.0.1:$INGEST_PORT/events"
rotate
[[ $(secret INTERNAL_SERVICE_SECRET) == "$next" && $(secret INTERNAL_SERVICE_SECRET_PREVIOUS) == "$old" && -z $(secret INTERNAL_SERVICE_SECRET_NEXT) ]] ||
	fail "the swap did not make the new value current and keep the old one"
api_event "$old"
event "http://127.0.0.1:$INGEST_PORT/events"
# Events sealed before the swap still need the previous value: the finish check refuses, keeping it.
rc=0
"${CTL[@]}" secrets rotate INTERNAL_SERVICE_SECRET --dir "$D" --finish >"$WORK/rotate.log" 2>&1 || rc=$?
[[ $rc == 3 ]] && tail -n 1 "$WORK/rotate.log" | drained -E 'INTERNAL_SERVICE_SECRET_PREVIOUS is kept: its finish_check \(exit 1\) says it is still needed: [1-9][0-9]* events are still sealed with the previous value; ' ||
	{ cat "$WORK/rotate.log"; fail "--finish before the events are resealed: exit $rc, want 3 and the check's words"; }
[[ $(secret INTERNAL_SERVICE_SECRET_PREVIOUS) == "$old" ]] || fail "a refused --finish dropped the previous value"
expect_code 200 --max-time 10 -X POST -H "Authorization: Bearer $next" "http://127.0.0.1:$API_PORT/api/v1/reseal"
rotate --finish
[[ -z $(secret INTERNAL_SERVICE_SECRET_PREVIOUS) ]] || fail "--finish kept the previous value"
expect_code 401 --max-time 10 -X POST -H "Authorization: Bearer $old" "http://127.0.0.1:$API_PORT/api/v1/events"
event "http://127.0.0.1:$INGEST_PORT/events"
atlas_running "$V1" 1

step "secrets rotate SESSION_SECRET (replace: true): one pass, confirmed by --yes; refused without, and for the database's password"
old=$(secret SESSION_SECRET)
"${CTL[@]}" secrets rotate SESSION_SECRET --dir "$D" </dev/null >"$WORK/replace.log" 2>&1 && fail "a replace ran unconfirmed"
grep -q 'there is no terminal to answer: give --yes' "$WORK/replace.log" || { cat "$WORK/replace.log"; fail "the unconfirmed replace does not name --yes"; }
[[ $(secret SESSION_SECRET) == "$old" ]] || fail "the unconfirmed replace changed the value"
"${CTL[@]}" secrets rotate POSTGRES_PASSWORD --dir "$D" >"$WORK/replace.log" 2>&1 && fail "the database's password was replaced"
grep -q "POSTGRES_PASSWORD has neither rotation: true nor replace: true" "$WORK/replace.log" || { cat "$WORK/replace.log"; fail "the refusal does not say why"; }
"${CTL[@]}" secrets rotate SESSION_SECRET --yes --dir "$D" >"$WORK/replace.log" 2>&1 || { cat "$WORK/replace.log"; fail "secrets rotate SESSION_SECRET --yes"; }
new=$(secret SESSION_SECRET)
[[ ${#new} == 64 && $new != "$old" ]] || fail "the replace did not record a new value"
# The api, which reads it, was recreated with it (compared, never printed).
api=$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api)
docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$api" | drained -qxF "SESSION_SECRET=$new" ||
	fail "the api does not run with the new SESSION_SECRET"
! grep -q -- "$new" "$WORK/replace.log" || fail "the replace printed the value"
atlas_running "$V1" 1

step "secrets set OPS_PASSWORD: a chosen value from standard input, the login's hash made again"
hash_before=$(cat "$D/.stowage-front-logins")
printf 'a-chosen-password\n' | "${CTL[@]}" secrets set OPS_PASSWORD --dir "$D" >"$WORK/set.log" 2>&1 || { cat "$WORK/set.log"; fail "secrets set OPS_PASSWORD"; }
[[ $(secret OPS_PASSWORD) == a-chosen-password ]] || fail "secrets set did not record the value"
[[ $(cat "$D/.stowage-front-logins") != "$hash_before" ]] || fail "the login's hash was not made again for the new password"
! grep -q a-chosen-password "$WORK/set.log" || fail "secrets set printed the value"
printf 'x\n' | "${CTL[@]}" secrets set POSTGRES_PASSWORD --dir "$D" >"$WORK/set.log" 2>&1 && fail "a secret without settable was set"
grep -q 'settable: OPS_PASSWORD' "$WORK/set.log" || { cat "$WORK/set.log"; fail "the refusal does not name the settable secrets"; }
atlas_running "$V1" 1
EV=$(status events) # the events so far, which the upgrades keep

step "ship $V2 (a migration), upgrade --version $V2: the api start-first, no request lost"
full_release 2 002_event_source.sql "-- 002: where an event came from
ALTER TABLE events ADD COLUMN source text;"
# The api route asked every 0.1 s through the upgrade: its new container serves before the old one
# stops, which drains.
(while [[ ! -e $WORK/up2.done ]]; do
	curl -s -o /dev/null -w '%{http_code}\n' --max-time 5 "http://127.0.0.1:$API_PORT/health" >>"$WORK/poll2.log" || true
	sleep 0.1
done) &
poller=$!
up2=0
"${CTL[@]}" upgrade --version "$V2" --dir "$D" --no-input >"$WORK/up2.log" 2>&1 || up2=$?
touch "$WORK/up2.done"
wait "$poller"
((up2 == 0)) || { cat "$WORK/up2.log"; fail "upgrade to $V2"; }
atlas_running "$V2" 2
grep -q 'services.api: the new container is healthy, the old one stopped' "$WORK/up2.log" || { cat "$WORK/up2.log"; fail "the upgrade did not replace the api start-first"; }
grep -q 'services.api: the new container runs: SIGUSR2 sent to the old one (update_signal)' "$WORK/up2.log" || { cat "$WORK/up2.log"; fail "the upgrade did not send the old api its update_signal"; }
grep -q "services.api: the new container wrote /run/atlas/handoff/ready (update_ready)" "$WORK/up2.log" || { cat "$WORK/up2.log"; fail "the upgrade did not wait for the api's update_ready file"; }
lost=$(grep -cv '^200$' "$WORK/poll2.log" || true)
((lost == 0 && $(wc -l <"$WORK/poll2.log") > 10)) || fail "the api route failed $lost of $(wc -l <"$WORK/poll2.log") requests through the upgrade: $(sort "$WORK/poll2.log" | uniq -c | tr '\n' ' ')"
api=$(docker ps --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api --format '{{.ID}}')
[[ $(docker inspect --format '{{range .Mounts}}{{.Name}} {{.Destination}};{{end}}' "$api") == *"$(project)_stowage-update-api /run/atlas/handoff;"* ]] ||
	fail "the api does not mount its update_socket volume at /run/atlas/handoff"
# A start that changes nothing leaves it: the configuration's digest matches its container's.
"${CTL[@]}" --dir "$D" --no-input >"$WORK/rerun2.log" 2>&1 || { cat "$WORK/rerun2.log"; fail "re-run after the upgrade"; }
! grep -q 'services.api' "$WORK/rerun2.log" && [[ $(docker ps --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api --format '{{.ID}}') == "$api" ]] ||
	{ cat "$WORK/rerun2.log"; fail "a re-run that changes nothing replaced the api"; }
kept "$V2"
[[ $(status events) == "$EV" && $(status admins) == 1 ]] || fail "the upgrade lost data"
gzip -dc "$D"/snapshots/*.sql.gz >"$WORK/snapshot.sql" && grep -q 'PostgreSQL database dump' "$WORK/snapshot.sql" || fail "the upgrade took no pg_dump snapshot"

step "rollback to $V1 (allowed: its api reads the newer schema)"
"${CTL[@]}" rollback --dir "$D" >"$WORK/back1.log" 2>&1 || { cat "$WORK/back1.log"; fail "rollback"; }
grep -q "the database is at 2; $V1 reads past the newer migrations" "$WORK/back1.log" || { cat "$WORK/back1.log"; fail "the rollback did not check the schema"; }
atlas_running "$V1" 2
kept "$V1"

step "ship $V3, whose api ends as it starts: the upgrade fails quoting its last lines from Docker's log, the old api serves on; rollback"
cp "$P/server/atlas-server" "$WORK/atlas-server.good" && cp "$P/deploy/compose.yaml" "$WORK/compose.good" || fail "keep the example's files"
# It prints a secret of the install too, which the quoted lines must not show; without a restart
# policy its end is the container's.
python3 - "$P/server/atlas-server" "$P/deploy/compose.yaml" <<'PY' || fail "the api that ends"
import sys
server, compose = sys.argv[1:]
s = open(server).read()
old = '    if role == "api":\n'
assert s.count(old) == 1, old
s = s.replace(old, old + '''        log("e2e: the session secret is " + os.environ["SESSION_SECRET"])
        log("e2e: this release never serves")
        sys.exit(3)
''')
open(server, "w").write(s)
c = open(compose).read()
head, api = c.split("\n  api:\n")
api, rest = api.split("\n  ingest:\n")
assert api.count("    restart: unless-stopped\n") == 1, api
api = api.replace("    restart: unless-stopped\n", '    restart: "no"\n')
open(compose, "w").write(head + "\n  api:\n" + api + "\n  ingest:\n" + rest)
PY
full_release 3 003_never_run.sql "-- 003: this release's api never migrates
SELECT 1;"
before=$(api_ids)
if "${CTL[@]}" upgrade --version "$V3" --dir "$D" --no-input >"$WORK/up3-fail.log" 2>&1; then cat "$WORK/up3-fail.log"; fail "an upgrade whose api ends as it starts passed"; fi
grep -qE "services\.api: its new container did not become healthy beside the old one, which serves on: its new container /$(project)-api-[0-9]+ is exited \(exit code 3\); its last lines \(docker logs --tail 20\), the container removed:" "$WORK/up3-fail.log" &&
	grep -qxF '  | e2e: the session secret is <redacted>' "$WORK/up3-fail.log" && grep -qxF '  | e2e: this release never serves' "$WORK/up3-fail.log" ||
	{ cat "$WORK/up3-fail.log"; fail "the failure does not quote the new api's last lines, its secret hidden"; }
! grep -qF -- "$(secret SESSION_SECRET)" "$WORK/up3-fail.log" || fail "the failure shows the session secret"
[[ -n $before && $(api_ids) == "$before" ]] || fail "after the failed overlap the api's containers are '$(api_ids)', not the old one alone ('$before')"
atlas_running "$V1" 2
"${CTL[@]}" rollback --dir "$D" >"$WORK/back2.log" 2>&1 || { cat "$WORK/back2.log"; fail "rollback of the failed upgrade"; }
atlas_running "$V1" 2
kept "$V1"
[[ $(status events) == "$EV" ]] || fail "the failed upgrade lost data"
cp "$WORK/atlas-server.good" "$P/server/atlas-server" && cp "$WORK/compose.good" "$P/deploy/compose.yaml" && rm "$P/migrations/003_never_run.sql" || fail "the example's files back"

step "ship $V4 (a rollback barrier), upgrade, rollback is refused"
full_release 4 003_events_partitioned.sql "-- rollback barrier: events moved to a partitioned table
ALTER TABLE events RENAME TO events_legacy;
CREATE TABLE events (id bigserial, received timestamptz NOT NULL DEFAULT now(), body jsonb NOT NULL, source text) PARTITION BY RANGE (received);
CREATE TABLE events_all PARTITION OF events DEFAULT;
INSERT INTO events (received, body, source) SELECT received, body, source FROM events_legacy;
DROP TABLE events_legacy;"
"${CTL[@]}" upgrade --version "$V4" --dir "$D" --no-input >"$WORK/up4.log" 2>&1 || { cat "$WORK/up4.log"; fail "upgrade to $V4"; }
atlas_running "$V4" 3
[[ $(status events) == "$EV" ]] || fail "the barrier migration lost the events"
if "${CTL[@]}" rollback --dir "$D" >"$WORK/back4.log" 2>&1; then fail "rollback crossed a barrier"; fi
grep -q 'rollback barrier: events moved to a partitioned table' "$WORK/back4.log" && grep -q 'snapshots/' "$WORK/back4.log" ||
	{ cat "$WORK/back4.log"; fail "the refusal does not name the barrier and the snapshot"; }
atlas_running "$V4" 3
kept "$V4"

step "uninstall --data: the volume and the network of the relay, turned off since, go with the stack's; an external one and another project's stay"
PROJECT=$(project)
OTHERS=e2e-others-$RUN
CLEANUP+=('docker volume rm "$OTHERS" >/dev/null 2>&1 || true')
docker volume create --label "com.docker.compose.project=$PROJECT-other" "$OTHERS" >/dev/null || fail "another project's volume"
CLEANUP+=('docker volume rm "$SITE" >/dev/null 2>&1 || true')
docker volume create --label "com.docker.compose.project=$PROJECT" "$SITE" >/dev/null || fail "the external volume, labelled as an earlier release's"
docker volume ls --format '{{.Name}}' | drained -qx "${PROJECT}_relayed" || fail "the relay's volume is not there: its removal would prove nothing"
docker network ls --format '{{.Name}}' | drained -qx "${PROJECT}_relay" || fail "the relay's network is not there: its removal would prove nothing"
# A record without its Compose project is refused. The dry run alone: were it not refused, a run would
# take every unlabelled volume of this host for the stack's.
cp -p "$D/.env" "$WORK/env.whole"
sed -i '/^COMPOSE_PROJECT_NAME=/d' "$D/.env"
rc=0; "${CTL[@]}" uninstall --data --dry-run --dir "$D" >"$WORK/uninstall-unnamed.log" 2>&1 || rc=$?
cp -p "$WORK/env.whole" "$D/.env"; rm -f "$WORK/env.whole"
[[ $rc == 3 ]] && grep -qF "COMPOSE_PROJECT_NAME='$PROJECT'" "$WORK/uninstall-unnamed.log" || { cat "$WORK/uninstall-unnamed.log"; fail "uninstall without COMPOSE_PROJECT_NAME exited $rc, or does not give the line to put back"; }
"${CTL[@]}" uninstall --data --dry-run --dir "$D" >"$WORK/uninstall-dry.log" 2>&1 || { cat "$WORK/uninstall-dry.log"; fail "uninstall --data --dry-run"; }
grep -q "and delete its volumes (.*${PROJECT}_relayed" "$WORK/uninstall-dry.log" || { cat "$WORK/uninstall-dry.log"; fail "the dry run does not name the relay's volume"; }
"${CTL[@]}" uninstall --data --yes --dir "$D" >"$WORK/uninstall.log" 2>&1 || { cat "$WORK/uninstall.log"; fail "uninstall --data"; }
grep -q "deleting the volume ${PROJECT}_relayed, the stack's" "$WORK/uninstall.log" || { cat "$WORK/uninstall.log"; fail "uninstall does not name the relay's volume"; }
grep -qF "note: the volume $SITE stays" "$WORK/uninstall.log" || { cat "$WORK/uninstall.log"; fail "uninstall does not say the external volume stays"; }
docker volume rm "$SITE" >/dev/null || fail "uninstall --data deleted an external volume"
for kind in volume network; do
	left=$(docker "$kind" ls --filter "label=com.docker.compose.project=$PROJECT" --format '{{.Name}}') || fail "docker $kind ls"
	[[ -z $left ]] || fail "uninstall --data left the ${kind}s $left"
done
docker volume ls --format '{{.Name}}' | drained -qx "$OTHERS" || fail "uninstall --data deleted another project's volume"
[[ ! -e $D ]] || fail "uninstall --data left $D"

printf '\nPASS\n'
