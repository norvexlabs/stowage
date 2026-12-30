#!/usr/bin/env bash
# End-to-end test of examples/stateless (lookup) on the Docker shape: a project without a
# database or a front, no image of its own built (pulled images: the server's and its GPU choice's), served by its L4 route alone, the real
# stowage and <short>-stow binaries, a real registry (zot) and the local Docker engine. Needs
# Docker and network access.
#
#   make e2e-stateless     (builds ./bin/stowage first)
#
# Walks: ship 1.0.0 → the bootstrap one-liner installs it, with no TLS mode asked → the health path
# and the L4 route serve, the volume was given the server's uid (the server writes into it), no
# front runs, the image of the GPU choice not taken never pulled → a re-run from inside the install
# changes an input its page is rendered from (an inline config: the server is made again), making
# no second install, and the generic installer re-runs it from there too → status lists the L4 route → --tls is refused → a backup of its volume alone
# (volumes-age-rclone: the archive and a manifest, no dump) to WebDAV, and a restore that brings the
# volume back → ship 1.0.1, `upgrade --version
# 1.0.1` (nothing dumped) → rollback (no schema check) → reset-db is refused: the release has no
# database → an install of 0.9.0, which the last release's stowage (built from its tag by that
# tree's own recipe, prev_stowage) shipped before 1.0.0, upgrades to 1.0.1 with this one's, and a rollback goes back to it with its own
# installer → 1.0.2 adds a front terminating the L4 route's TLS alone (no HTTP route, no portal),
# installed with --tls internal (no ALPN protocol selected; its domain names the front on the
# stack's network, on the route's port), then re-run with --tls byo, its CA
# published into a volume, then with --tls acme against an ACME server (Pebble, its DNS stub
# answering for the domain): the certificate issued and renewed for the L4 route alone (a site
# answering 404, its challenge on the front's HTTP port) → 1.0.3 adds an HTTP route on that
# domain, served over HTTPS with Pebble's certificate after the upgrade → a backup in acme mode holds
# the front's ACME state; the machine made again from it (--secrets) holds its front, no container,
# until the restore brings its account and certificates back.
set -euo pipefail
. "$(dirname "$0")/lib.sh"

D=$WORK/stowage-e2e-install
# The installer runs as an operator's would (OPERATOR).
CTL=("${OPERATOR[@]}" "$D/lookup-stow")
CLEANUP+=('remove_install')
page() { curl -sf --max-time 10 "http://127.0.0.1:$PORT/${1:-}"; }

step "start zot"
start_zot

# private: the example in $1 published to zot's notes/** repositories, read with the pull account
# (its public images become private ones there), its L4 route on $PORT.
private() {
	python3 - "$1/stowage.yaml" "$REG" "$PORT" <<'PY'
import sys
path, reg, port = sys.argv[1:]
s = open(path).read()
for old, new in [
    ("prefix: registry.example.com/acme", f"prefix: {reg}/notes"),
    ("pull: { provider: none }", "pull: { provider: token, user: pull, token_env: NOTES_PULL_TOKEN }"),
    ("port: 8090,", f"port: {port},"),
]:
    assert s.count(old) == 1, old
    s = s.replace(old, new)
open(path, "w").write(s)
PY
}
PORT=$(free_port)

step "the last release's stowage, built from its tag, ships 0.9.0"
# The previous release's stowage, built by its own tree's recipe (prev_stowage), and its example.
OLDSTOWAGE=$(prev_stowage)
OLDV=$(basename "$(dirname "$OLDSTOWAGE")")
OLDV=${OLDV#v}
P0=$WORK/lookup-$OLDV
mkdir -p "$P0"
git -C "$REPO" archive "v$OLDV" examples/stateless | tar -x --strip-components=2 -C "$P0" || fail "the example at v$OLDV"
private "$P0"
python3 - "$P0/CHANGELOG.md" <<'PY'
import re, sys
p = sys.argv[1]
s, n = re.subn(r"^## \[[^]]+\].*$", "## [0.9.0]", open(p).read(), count=1, flags=re.M)
assert n == 1, "no top entry in " + p
open(p, "w").write(s)
PY
S0=("$OLDSTOWAGE" -C "$P0")
"${S0[@]}" lock --update >/dev/null
"${S0[@]}" ship --channel stable >"$WORK/ship-0.9.0.out" 2>"$WORK/ship-0.9.0.log" || { cat "$WORK/ship-0.9.0.log"; fail "ship 0.9.0 with stowage $OLDV"; }
# The installer image as the ship names it, by digest.
INSTALLER0=$(sed -n 's/^Then: docker run --rm \([^ ]*\) > .*/\1/p' "$WORK/ship-0.9.0.out")
[[ -n $INSTALLER0 ]] || { cat "$WORK/ship-0.9.0.out"; fail "ship 0.9.0 names no installer image"; }

step "project, ship 1.0.0"
P=$WORK/lookup
cp -r "$REPO/examples/stateless" "$P"
private "$P"
S=("$STOWAGE" -C "$P")
"${S[@]}" lock --update >/dev/null # the example pins a stowage; publish with the one built
"${S[@]}" lint
"${S[@]}" ship --channel stable 2>"$WORK/ship-1.0.0.log" || { cat "$WORK/ship-1.0.0.log"; fail "ship 1.0.0"; }

step "install 1.0.0 with the bootstrap one-liner (no front)"
login_pull
docker run --rm --pull always "$REG/notes/lookup-installer:latest" >"$WORK/lookup.sh" || fail "docker run of the installer image"
unset DOCKER_CONFIG # the installer's environment never has it (OPERATOR)
(cd "$WORK" && "${OPERATOR[@]}" sh lookup.sh --no-input --dir "$D" --set GREETING=bonjour) \
	>"$WORK/install.log" 2>&1 || { cat "$WORK/install.log"; fail "install"; }
[[ $(page health) == ok ]] || { stack_logs >&2; fail "the health path does not answer"; }
[[ $(page) == bonjour ]] || fail "the route does not serve the input GREETING"
grep -q 'volume .*_state given to its uid' "$WORK/install.log" || { cat "$WORK/install.log"; fail "the install did not give the state volume its uid"; }
! grep -q 'TLS\|https://\|portal\|served' "$WORK/install.log" || { cat "$WORK/install.log"; fail "the install of a project without a front speaks of one"; }
[[ -z $(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=stowage-front) ]] ||
	fail "a front runs"
! grep -q '^STOWAGE_TLS_MODE=\|^STOWAGE_URL_' "$D/.env" || fail "the install recorded a TLS mode or a route URL"
! grep -qi 'database\|snapshot' "$WORK/install.log" || { cat "$WORK/install.log"; fail "the install of a release without a database names one"; }
# SERVER_DEVICE chose cpu (its default): the server's image alone is pulled and run, the GPU one
# recorded, never pulled, and no device asked.
gpu_ref=$(sed -n "s/^STOWAGE_IMAGE_SERVER_GPU='\(.*\)'$/\1/p" "$D/.env")
[[ -n $gpu_ref ]] || fail "the install does not record the GPU choice's image"
! docker image inspect "$gpu_ref" >/dev/null 2>&1 || fail "the install pulled the image of the choice not taken: $gpu_ref"
grep -qF 'image: ${STOWAGE_IMAGE_SERVER}' "$D/stowage-front.yaml" || { cat "$D/stowage-front.yaml"; fail "the override does not run the chosen image"; }
! grep -q nvidia "$D/stowage-front.yaml" || { cat "$D/stowage-front.yaml"; fail "the cpu choice asks for a GPU"; }

step "a re-run from inside the install changes an input its page is rendered from; status lists the L4 route; --tls is refused"
# The installed lookup-stow, without --dir, acts on its own install: no second one inside it.
(cd "$D" && "${OPERATOR[@]}" ./lookup-stow --no-input --set GREETING=salut) >"$WORK/rerun.log" 2>&1 || { cat "$WORK/rerun.log"; fail "re-run"; }
[[ ! -e $D/lookup ]] || fail "the re-run from inside the install made another one in $D/lookup"
# The generic installer run there, without --dir, acts on that install too.
(cd "$D" && "${OPERATOR[@]}" sh "$WORK/lookup.sh" --no-input) >"$WORK/nested.log" 2>&1 || { cat "$WORK/nested.log"; fail "the generic installer's re-run inside the install"; }
[[ ! -e $D/lookup ]] || fail "the generic installer run inside the install made another one in $D/lookup"
[[ $(page) == salut ]] || fail "the generic installer's re-run changed the recorded input"
grep -q 'changing GREETING: bonjour → salut' "$WORK/rerun.log" || { cat "$WORK/rerun.log"; fail "the re-run did not log the change"; }
! grep -q 'given to its uid' "$WORK/rerun.log" || { cat "$WORK/rerun.log"; fail "the re-run gave a volume it did not make a uid"; }
[[ $(page) == salut ]] || fail "the route does not serve the changed input: its server was not made again"
"${CTL[@]}" status --dir "$D" >"$WORK/status.txt" 2>&1 || { cat "$WORK/status.txt"; fail "status"; }
grep -q "lookup.*tcp.*$PORT" "$WORK/status.txt" || { cat "$WORK/status.txt"; fail "status does not list the L4 route"; }
if "${CTL[@]}" --dir "$D" --no-input --tls acme >"$WORK/tls.log" 2>&1; then cat "$WORK/tls.log"; fail "--tls was taken"; fi
grep -qF 'lookup has no front: --tls' "$WORK/tls.log" || { cat "$WORK/tls.log"; fail "the refusal of --tls does not say there is no front"; }

step "a backup of the volume alone (no database): config, run to WebDAV, list, restore"
start_dav
age_key
server() { docker ps --quiet --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=server; }
docker exec "$(server)" sh -c 'echo at-the-backup >/state/e2e.txt' || fail "a file to back up in the state volume"
"${CTL[@]}" backup config --dir "$D" --destination dav:backups --rclone-config "$DAV_CONF" --recipient "$AGE_RECIPIENT" >"$WORK/backup-config.txt" 2>&1 ||
	{ cat "$WORK/backup-config.txt"; fail "backup config"; }
"${CTL[@]}" backup run --dir "$D" >"$WORK/backup-run.txt" 2>&1 || { cat "$WORK/backup-run.txt"; fail "backup run"; }
! grep -qi 'dump\|database' "$WORK/backup-run.txt" || { cat "$WORK/backup-run.txt"; fail "the backup of a release without a database names one"; }
manifests=("$WORK"/dav/backups/lookup-volumes-*-1.0.0-r1.manifest.age)
[[ ${#manifests[@]} == 1 && -s ${manifests[0]} ]] || { ls -la "$WORK/dav/backups"; fail "no backup's manifest in the destination"; }
[[ -s ${manifests[0]%.manifest.age}.state.tar.age ]] || { ls -la "$WORK/dav/backups"; fail "no archive of the state volume beside the manifest"; }
"$BIN/age" -d -i "$AGE_KEY" "${manifests[0]}" | drained -qF '"project":"lookup","release":{"version":"1.0.0","revision":1},"volumes":["state"]' ||
	fail "the manifest does not decrypt with the key into the release and its volume"
"${CTL[@]}" backup list --dir "$D" >"$WORK/backup-list.txt" 2>&1 || { cat "$WORK/backup-list.txt"; fail "backup list"; }
grep -q "^${manifests[0]##*/} " "$WORK/backup-list.txt" && ! grep -q 'tar\.age' "$WORK/backup-list.txt" ||
	{ cat "$WORK/backup-list.txt"; fail "backup list does not show the backup by its manifest alone"; }
docker exec "$(server)" sh -c 'echo since >/state/e2e.txt && echo later >/state/later.txt' || fail "files after the backup"
"${CTL[@]}" restore "${manifests[0]##*/}" --dir "$D" --identity "$AGE_KEY" --yes >"$WORK/restore.txt" 2>&1 || { cat "$WORK/restore.txt"; fail "restore"; }
[[ $(docker exec "$(server)" sh -c 'cat /state/e2e.txt; stat -c %u /state/e2e.txt; test -e /state/later.txt || echo gone') == $'at-the-backup\n1000\ngone' ]] ||
	{ docker exec "$(server)" ls -lan /state; fail "the restore did not bring the state volume back as it was"; }
[[ $(page) == salut ]] || { stack_logs >&2; fail "the stack does not serve after the restore"; }
"${CTL[@]}" backup config --dir "$D" --remove >/dev/null 2>&1 || fail "backup config --remove"

step "ship 1.0.1, upgrade --version 1.0.1, rollback: no database to dump or check"
python3 - "$P/CHANGELOG.md" <<'PY'
import sys
p = sys.argv[1]
s = open(p).read()
s = s.replace("## [1.0.0]", "## [1.0.1]\n\n### Changed\n- Release 1.0.1.\n\n## [1.0.0]", 1)
open(p, "w").write(s)
PY
"${S[@]}" ship --channel stable 2>"$WORK/ship-1.0.1.log" || { cat "$WORK/ship-1.0.1.log"; fail "ship 1.0.1"; }
[[ $(page version) == 1.0.0 ]] || fail "the install does not run 1.0.0"
"${CTL[@]}" upgrade --version 1.0.1 --dir "$D" --no-input >"$WORK/upgrade.log" 2>&1 || { cat "$WORK/upgrade.log"; fail "upgrade --version 1.0.1"; }
[[ $(page version) == 1.0.1 && $(page) == salut ]] || { stack_logs >&2; fail "the upgrade does not run 1.0.1 with the recorded input"; }
! grep -qi 'database\|snapshot\|schema' "$WORK/upgrade.log" || { cat "$WORK/upgrade.log"; fail "the upgrade of a release without a database names one"; }
[[ ! -d $D/snapshots ]] || fail "the upgrade dumped something"
"${CTL[@]}" rollback --dir "$D" >"$WORK/rollback.log" 2>&1 || { cat "$WORK/rollback.log"; fail "rollback"; }
[[ $(page version) == 1.0.0 && $(page) == salut ]] || { stack_logs >&2; fail "the rollback does not run 1.0.0 with the recorded input"; }
! grep -qi 'schema\|unchecked' "$WORK/rollback.log" || { cat "$WORK/rollback.log"; fail "the rollback of a release without a database checked a schema"; }

step "reset-db is refused: the release has no database"
if "${CTL[@]}" reset-db --dir "$D" --yes >"$WORK/reset.log" 2>&1; then cat "$WORK/reset.log"; fail "reset-db passed"; fi
grep -qF 'lookup 1.0.0 has no database: reset-db has nothing to reset' "$WORK/reset.log" || { cat "$WORK/reset.log"; fail "reset-db's refusal does not say the release has no database"; }
[[ $(page) == salut ]] || fail "the refused reset-db changed the stack"

step "an install by stowage $OLDV upgrades with this one's, and goes back by its own installer"
remove_install
D=$WORK/stowage-e2e-install-$OLDV # removed at exit in its turn
CTL=("${OPERATOR[@]}" "$D/lookup-stow")
login_pull
docker run --rm --pull always "$INSTALLER0" >"$WORK/lookup-0.9.0.sh" || fail "docker run of the 0.9.0 installer image"
unset DOCKER_CONFIG # the installer's environment never has it (OPERATOR)
(cd "$WORK" && "${OPERATOR[@]}" sh lookup-0.9.0.sh --no-input --dir "$D" --set GREETING=hola) \
	>"$WORK/install-0.9.0.log" 2>&1 || { cat "$WORK/install-0.9.0.log"; fail "install 0.9.0"; }
[[ $(page version) == 0.9.0 && $(page) == hola ]] || { stack_logs >&2; fail "the install does not run 0.9.0"; }
cp "$D/lookup-stow" "$WORK/lookup-stow-0.9.0"
"${CTL[@]}" upgrade --version 1.0.1 --dir "$D" --no-input >"$WORK/upgrade-0.9.0.log" 2>&1 || { cat "$WORK/upgrade-0.9.0.log"; fail "upgrade from 0.9.0 to 1.0.1"; }
[[ $(page version) == 1.0.1 && $(page) == hola ]] || { stack_logs >&2; fail "the upgrade from 0.9.0 does not run 1.0.1 with the recorded input"; }
"${CTL[@]}" rollback --dir "$D" >"$WORK/rollback-0.9.0.log" 2>&1 || { cat "$WORK/rollback-0.9.0.log"; fail "rollback to 0.9.0"; }
[[ $(page version) == 0.9.0 && $(page) == hola ]] || { stack_logs >&2; fail "the rollback does not run 0.9.0 with the recorded input"; }
grep -qF "starting lookup 0.9.0 (revision 1) with its own installer: $D/lookup-stow --dir $D --no-input --no-provision" "$WORK/rollback-0.9.0.log" ||
	{ cat "$WORK/rollback-0.9.0.log"; fail "the rollback did not start 0.9.0 with its own installer"; }
cmp -s "$D/lookup-stow" "$WORK/lookup-stow-0.9.0" || fail "the install does not keep 0.9.0's installer, which stowage $OLDV built"


step "a front terminating TLS for the L4 route alone (no HTTP route, no portal): internal, then byo, its CA published"
remove_install
D=$WORK/stowage-e2e-install-tls # removed at exit in its turn
CTL=("${OPERATOR[@]}" "$D/lookup-stow")
python3 - "$P/stowage.yaml" "$P/deploy/compose.yaml" "$P/CHANGELOG.md" <<'PY2'
import sys
spec, compose, changelog = sys.argv[1:]
for path, edits in [
    (spec, [
        ("upstream: server:8080 }", "upstream: server:8080, tls: { domain_input: LOOKUP_DOMAIN } }"),
        ("\nhealth:\n", "\nfront:\n  tls_modes: [internal, byo, acme, dns-cloudflare]\n  publish_ca: { volume: ca }\n\nhealth:\n"),
    ]),
    (compose, [
        ("      - state:/state\n", "      - state:/state\n      - ca:/ca:ro\n"),
        ("  state: {}\n", "  state: {}\n  ca: {}\n"),
    ]),
    (changelog, [("## [1.0.1]", "## [1.0.2]\n\n### Changed\n- The front terminates the route's TLS.\n\n## [1.0.1]")]),
]:
    s = open(path).read()
    for old, new in edits:
        assert s.count(old) == 1, old
        s = s.replace(old, new)
    open(path, "w").write(s)
PY2
"${S[@]}" lint || fail "an L4 route's TLS as the front's only work is refused"
"${S[@]}" ship --channel stable 2>"$WORK/ship-1.0.2.log" || { cat "$WORK/ship-1.0.2.log"; fail "ship 1.0.2"; }
login_pull
docker run --rm --pull always "$REG/notes/lookup-installer:latest" >"$WORK/lookup-tls.sh" || fail "docker run of the 1.0.2 installer image"
unset DOCKER_CONFIG # the installer's environment never has it (OPERATOR)
# Three distinct ports: free_port never hands out one this run holds.
HTTP_PORT=$(free_port)
HTTPS_PORT=$(free_port)
(cd "$WORK" && "${OPERATOR[@]}" sh lookup-tls.sh --no-input --dir "$D" --set GREETING=secure --tls internal \
	--domains lookup=lookup.test --http-port "$HTTP_PORT" --https-port "$HTTPS_PORT") >"$WORK/install-tls.log" 2>&1 ||
	{ cat "$WORK/install-tls.log"; fail "install 1.0.2 with --tls internal"; }
# Hints (tuning, timers) may follow the line.
grep -qx "lookup 1.0.2 is running" "$WORK/install-tls.log" || { cat "$WORK/install-tls.log"; fail "the install without a portal does not end as a project without a front does"; }
grep -q "L4 route lookup: tcp/$PORT .*lookup.test" "$WORK/install-tls.log" || { cat "$WORK/install-tls.log"; fail "the install does not name the L4 route and its domain"; }
# tls_get CA: the page through the front's TLS on the L4 port, trusting CA alone. curl offers h2:
# the front selects no ALPN protocol, so it speaks HTTP/1.1, as the upstream does.
tls_get() { curl -sf --max-time 10 --cacert "$1" --resolve "lookup.test:$PORT:127.0.0.1" "https://lookup.test:$PORT/"; }
# tls_why CA: what curl saw, for a failure.
tls_why() { curl -sv --max-time 10 --cacert "$1" --resolve "lookup.test:$PORT:127.0.0.1" "https://lookup.test:$PORT/" 2>&1 | tail -20 >&2 || true; }
published_ca() { docker exec "$(server)" cat /ca/ca.crt; }
for _ in $(seq 30); do published_ca >"$WORK/internal-ca.crt" 2>/dev/null && break; sleep 1; done
[[ -s $WORK/internal-ca.crt ]] || { stack_logs >&2; fail "the front did not publish its local CA into the ca volume"; }
[[ $(tls_get "$WORK/internal-ca.crt") == secure ]] || { stack_logs >&2; tls_why "$WORK/internal-ca.crt"; fail "the L4 route does not serve over the front's TLS, chained to the published local CA"; }
! curl -sf --max-time 5 "http://127.0.0.1:$PORT/" >/dev/null || fail "the L4 route answers in the clear"
# A handshake completed and verified, with no protocol selected (a refused one prints no verify code).
alpn=$(timeout 10 openssl s_client -connect "127.0.0.1:$PORT" -servername lookup.test -CAfile "$WORK/internal-ca.crt" -alpn h2,http/1.1 </dev/null 2>&1) || true
grep -q '^No ALPN negotiated' <<<"$alpn" && grep -q 'Verify return code: 0 (ok)' <<<"$alpn" ||
	{ echo "$alpn" >&2; fail "the front's handshake on the L4 route failed, or selected an ALPN protocol for a route declaring none"; }
# On the stack's network the domain names the front, which serves the route there on the port a
# client dials: the server resolves it to the front's own address, where that port answers.
front_ip=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' \
	"$(docker ps --quiet --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=stowage-front)")
[[ -n $front_ip ]] || fail "the front's address on the stack's network"
docker exec "$(server)" nslookup lookup.test 2>&1 | drained -qF "$front_ip" || fail "lookup.test does not name the front ($front_ip) on the stack's network"
[[ $(curl -sf --max-time 10 --cacert "$WORK/internal-ca.crt" --resolve "lookup.test:$PORT:$front_ip" "https://lookup.test:$PORT/") == secure ]] ||
	{ stack_logs >&2; fail "the front does not serve the L4 route on its port $PORT on the stack's network"; }
# byo: a CA of the test's own and its certificate for the domain.
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 2 -subj /CN=lookup-e2e-ca \
	-keyout "$WORK/byo-ca.key" -out "$WORK/byo-ca.crt" 2>/dev/null || fail "a byo CA"
openssl req -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -subj /CN=lookup.test -keyout "$WORK/byo.key" -out "$WORK/byo.csr" 2>/dev/null &&
	openssl x509 -req -in "$WORK/byo.csr" -CA "$WORK/byo-ca.crt" -CAkey "$WORK/byo-ca.key" -days 2 \
		-extfile <(printf 'subjectAltName=DNS:lookup.test') -out "$WORK/byo.crt" 2>/dev/null || fail "a byo certificate"
"${CTL[@]}" --dir "$D" --no-input --tls byo --cert "$WORK/byo.crt" --key "$WORK/byo.key" --ca "$WORK/byo-ca.crt" >"$WORK/rerun-byo.log" 2>&1 ||
	{ cat "$WORK/rerun-byo.log"; fail "re-run with --tls byo"; }
grep -qx "lookup 1.0.2 is running" "$WORK/rerun-byo.log" || { cat "$WORK/rerun-byo.log"; fail "the byo re-run does not end as a project without a front does"; }
[[ $(tls_get "$WORK/byo-ca.crt") == secure ]] || { stack_logs >&2; tls_why "$WORK/byo-ca.crt"; fail "the L4 route does not serve the byo certificate"; }
# The front copies its CA in the background once Caddy runs: the internal root may still be there.
for _ in $(seq 30); do cmp -s <(published_ca 2>/dev/null) "$WORK/byo-ca.crt" && break; sleep 1; done
cmp -s <(published_ca) "$WORK/byo-ca.crt" || fail "the front did not publish the byo CA"

step "acme against an ACME server (Pebble): the L4 route's certificate issued and renewed, then an HTTP route's"
# Pebble and its DNS stub on a network of their own; Pebble joins the stack's network too, as
# pebble, where the front reaches its directory. The stub answers every name with the stack
# network's gateway, where the host publishes the front's HTTP port, which Pebble's HTTP-01
# validation dials (httpPort; tlsPort the HTTPS one). Its certificates last 90 seconds, so Caddy's
# renewal comes within the run.
ACME_NET=stowage-e2e-$RUN
STACK_NET=$(project)_default
GATEWAY=$(docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' "$STACK_NET") || fail "the stack's network $STACK_NET"
# Removed before the stack is: a network an endpoint holds is not removed.
CLEANUP=("docker rm -f $ZOT_NAME-pebble $ZOT_NAME-challtestsrv >/dev/null 2>&1; docker network rm $ACME_NET >/dev/null 2>&1" "${CLEANUP[@]}")
docker network create "$ACME_NET" >/dev/null
docker run -d --name "$ZOT_NAME-challtestsrv" --network "$ACME_NET" --network-alias challtestsrv "$CHALLTESTSRV" \
	-defaultIPv4 "$GATEWAY" -defaultIPv6 "" -http01 "" -https01 "" -tlsalpn01 "" -doh "" >/dev/null || fail "start pebble-challtestsrv"
cat >"$WORK/pebble.json" <<EOF
{"pebble": {"listenAddress": "0.0.0.0:14000", "managementListenAddress": "0.0.0.0:15000",
  "certificate": "test/certs/localhost/cert.pem", "privateKey": "test/certs/localhost/key.pem",
  "httpPort": $HTTP_PORT, "tlsPort": $HTTPS_PORT, "ocspResponderURL": "", "externalAccountBindingRequired": false,
  "profiles": {"default": {"description": "short-lived", "validityPeriod": 90}}}}
EOF
docker run -d --name "$ZOT_NAME-pebble" --network "$ACME_NET" -p 127.0.0.1::15000 -e PEBBLE_VA_NOSLEEP=1 -e PEBBLE_WFE_NONCEREJECT=0 \
	-v "$WORK/pebble.json:/pebble.json:ro" "$PEBBLE" -config /pebble.json -dnsserver challtestsrv:8053 >/dev/null || fail "start pebble"
docker network connect --alias pebble "$STACK_NET" "$ZOT_NAME-pebble" || fail "pebble on the stack's network"
docker cp "$ZOT_NAME-pebble:/test/certs/pebble.minica.pem" "$WORK/pebble-directory-root.pem" >/dev/null || fail "pebble's directory root"
MGMT=$(published_port "$ZOT_NAME-pebble" 15000)
"${CTL[@]}" --dir "$D" --no-input --tls acme --acme-ca https://pebble:14000/dir --acme-ca-root "$WORK/pebble-directory-root.pem" >"$WORK/rerun-acme.log" 2>&1 ||
	{ cat "$WORK/rerun-acme.log"; fail "re-run with --tls acme --acme-ca"; }
grep -qxF "STOWAGE_ACME_CA='https://pebble:14000/dir'" "$D/.env" || fail ".env does not record the ACME CA"
cmp -s "$D/stowage-front-acme-ca/root.pem" "$WORK/pebble-directory-root.pem" || fail "the install does not hold the ACME CA's root"
# The root of the chains Pebble issues (made at its start): what a client trusts.
for _ in $(seq 30); do curl -sfk --max-time 5 "https://127.0.0.1:$MGMT/roots/0" >"$WORK/pebble-root.pem" && break; sleep 1; done
grep -q 'BEGIN CERTIFICATE' "$WORK/pebble-root.pem" || fail "pebble's issuing root"
# serial: the serial of the certificate the front serves for lookup.test on the L4 route, verified
# against Pebble's issuing root; empty while it serves none that verifies.
serial() {
	local out
	out=$(timeout 10 openssl s_client -connect "127.0.0.1:$PORT" -servername lookup.test -CAfile "$WORK/pebble-root.pem" </dev/null 2>/dev/null) || true
	{ grep -q 'Verify return code: 0 (ok)' <<<"$out" && openssl x509 -noout -serial <<<"$out"; } || true
}
for _ in $(seq 90); do [[ $(tls_get "$WORK/pebble-root.pem" 2>/dev/null) == secure ]] && break; sleep 1; done
[[ $(tls_get "$WORK/pebble-root.pem") == secure ]] || { stack_logs >&2; docker logs "$ZOT_NAME-pebble" 2>&1 | tail -30 >&2; tls_why "$WORK/pebble-root.pem"; fail "the L4 route does not serve a certificate Pebble issued for its domain"; }
FIRST=$(serial)
[[ -n $FIRST ]] || fail "no serial read from the front's certificate"
# Renewed by Caddy once in its renewal window (the last third of its life): the front started
# again past that point renews it as it loads it (its maintenance loop checks every 10 minutes).
END=$(timeout 10 openssl s_client -connect "127.0.0.1:$PORT" -servername lookup.test </dev/null 2>/dev/null | openssl x509 -noout -enddate | cut -d= -f2)
WAIT=$(($(date -d "$END" +%s) - $(date +%s) - 25))
((WAIT > 0)) && sleep "$WAIT"
docker restart "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=stowage-front)" >/dev/null || fail "restart the front"
for _ in $(seq 60); do
	now=$(serial)
	[[ -n $now && $now != "$FIRST" ]] && break
	sleep 1
done
[[ -n $now && $now != "$FIRST" ]] || { stack_logs >&2; fail "the front did not renew its certificate ($FIRST, now ${now:-none})"; }
# 1.0.3 adds an HTTP route on the same domain: the upgrade keeps the ACME CA, and the route is
# served over HTTPS with Pebble's certificate.
python3 - "$P/stowage.yaml" "$P/CHANGELOG.md" <<'PY3'
import sys
spec, changelog = sys.argv[1:]
for path, old, new in [
    (spec, "  tls_modes: [internal, byo, acme, dns-cloudflare]\n", "  tls_modes: [internal, byo, acme, dns-cloudflare]\n  routes:\n    - { name: web, domain_input: LOOKUP_DOMAIN, upstream: server:8080 }\n  portal: web\n"),
    (changelog, "## [1.0.2]", "## [1.0.3]\n\n### Changed\n- The front serves the page over HTTPS too.\n\n## [1.0.2]"),
]:
    s = open(path).read()
    assert s.count(old) == 1, old
    open(path, "w").write(s.replace(old, new))
PY3
"${S[@]}" lint || fail "lint of 1.0.3"
"${S[@]}" ship --channel stable 2>"$WORK/ship-1.0.3.log" || { cat "$WORK/ship-1.0.3.log"; fail "ship 1.0.3"; }
"${CTL[@]}" upgrade --version 1.0.3 --dir "$D" --no-input >"$WORK/upgrade-acme.log" 2>&1 || { cat "$WORK/upgrade-acme.log"; fail "upgrade to 1.0.3 in acme mode"; }
grep -qxF "STOWAGE_ACME_CA='https://pebble:14000/dir'" "$D/.env" || fail "the upgrade did not keep the ACME CA"
for _ in $(seq 60); do [[ $(curl -sf --max-time 10 --cacert "$WORK/pebble-root.pem" --resolve "lookup.test:$HTTPS_PORT:127.0.0.1" "https://lookup.test:$HTTPS_PORT/") == secure ]] && break; sleep 1; done
[[ $(curl -sf --max-time 10 --cacert "$WORK/pebble-root.pem" --resolve "lookup.test:$HTTPS_PORT:127.0.0.1" "https://lookup.test:$HTTPS_PORT/") == secure ]] ||
	{ stack_logs >&2; fail "the HTTP route does not serve over HTTPS with Pebble's certificate"; }
[[ $(tls_get "$WORK/pebble-root.pem") == secure ]] || fail "the L4 route no longer serves after the HTTP route came"

step "a machine made again in acme mode: the backup holds the front's ACME state; the new install's front waits, and the restore brings its account and certificates back"
# front_files: the sha256 of each file under the front's acme/ (its ACME account) of the current
# install, and the list of its certificates' files, read from its data volume.
front_files() {
	local v
	v=$(docker volume ls -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.volume=stowage-front-data)
	[[ -n $v ]] || return 1
	docker run --rm -v "$v:/v:ro" "$HTPASSWD" sh -c 'cd /v/caddy && find acme -type f -name "*.key" -exec sha256sum {} + | sort && find certificates -type f | sort'
}
"${CTL[@]}" backup config --dir "$D" --destination dav:backups --rclone-config "$DAV_CONF" --recipient "$AGE_RECIPIENT" >/dev/null 2>&1 || fail "backup config in acme mode"
"${CTL[@]}" backup run --dir "$D" >"$WORK/acme-run.txt" 2>&1 || { cat "$WORK/acme-run.txt"; fail "backup run in acme mode"; }
fronts=("$WORK"/dav/backups/lookup-volumes-*-1.0.3-r1.stowage-front-data.tar.age)
[[ -s ${fronts[-1]} ]] || { ls "$WORK/dav/backups" >&2; fail "the backup holds no archive of the front's ACME state"; }
manifests=("$WORK"/dav/backups/lookup-volumes-*-1.0.3-r1.manifest.age)
last=${manifests[-1]##*/}
front_files >"$WORK/front-before.txt" && grep -q '^certificates/.*lookup\.test' "$WORK/front-before.txt" && grep -q ' acme/.*\.key$' "$WORK/front-before.txt" ||
	{ cat "$WORK/front-before.txt" >&2; fail "the front's volume holds no ACME account key or certificate for lookup.test"; }
"${CTL[@]}" secrets export --dir "$D" --recipient "$AGE_RECIPIENT" --output "$WORK/acme-secrets.age" >/dev/null 2>&1 || fail "secrets export in acme mode"
"$BIN/age" -d -i "$AGE_KEY" -o "$WORK/acme-secrets.yaml" "$WORK/acme-secrets.age" || fail "the secrets export does not decrypt"
cp "$D/lookup-stow" "$WORK/lookup-stow-again" || fail "keep the installer"
# The old machine is gone; the new one takes its ports. Pebble leaves its network first.
docker network disconnect "$STACK_NET" "$ZOT_NAME-pebble" >/dev/null || fail "pebble off the old stack's network"
remove_install
D=$WORK/stowage-e2e-install-again # removed at exit in its turn
CTL=("${OPERATOR[@]}" "$D/lookup-stow")
"${OPERATOR[@]}" "$WORK/lookup-stow-again" --no-input --dir "$D" --set GREETING=secure --tls acme --acme-ca https://pebble:14000/dir --acme-ca-root "$WORK/pebble-directory-root.pem" \
	--domains lookup=lookup.test --http-port "$HTTP_PORT" --https-port "$HTTPS_PORT" --secrets "$WORK/acme-secrets.yaml" >"$WORK/acme-again.log" 2>&1 ||
	{ cat "$WORK/acme-again.log"; fail "install --secrets in acme mode"; }
"${CTL[@]}" status --dir "$D" --json >"$WORK/acme-again.json" 2>/dev/null || fail "status of the install made again"
jq -e '.restore_awaited == true and .front_waits == true' "$WORK/acme-again.json" >/dev/null || { cat "$WORK/acme-again.json"; fail "the install made again in acme mode does not hold its front"; }
[[ -z $(docker ps -aq --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=stowage-front) ]] ||
	fail "the front of the install made again has a container before the restore: it may ask its CA"
"${CTL[@]}" status --dir "$D" >"$WORK/acme-again-status.txt" 2>&1 || true
grep -q 'the front waits for the restore' "$WORK/acme-again-status.txt" || { cat "$WORK/acme-again-status.txt"; fail "status does not say the front waits"; }
"${CTL[@]}" backup config --dir "$D" --destination dav:backups --rclone-config "$DAV_CONF" --recipient "$AGE_RECIPIENT" >/dev/null 2>&1 || fail "backup config on the install made again"
"${CTL[@]}" restore "$last" --dir "$D" --identity "$AGE_KEY" --yes >"$WORK/acme-restore.txt" 2>&1 || { cat "$WORK/acme-restore.txt"; fail "restore on the install made again"; }
front_files >"$WORK/front-after.txt" || fail "the restored install's front has no volume"
# The account key is the old one's (a renewal keeps it); every certificate file is back.
diff <(grep ' acme/' "$WORK/front-before.txt") <(grep ' acme/' "$WORK/front-after.txt") >&2 || fail "the restore did not bring the front's ACME account back"
while read -r f; do grep -qxF "$f" "$WORK/front-after.txt" || fail "the restore did not bring $f back"; done < <(grep '^certificates/' "$WORK/front-before.txt")
jq -e '(.front_waits // false) == false' <("${CTL[@]}" status --dir "$D" --json 2>/dev/null) >/dev/null || fail "the front still waits after the restore"
[[ -n $(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=stowage-front) ]] || fail "the front does not run after the restore"
"${CTL[@]}" backup config --dir "$D" --remove >/dev/null 2>&1 || fail "backup config --remove"

echo PASS
