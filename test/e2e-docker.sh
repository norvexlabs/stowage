#!/usr/bin/env bash
# End-to-end test of the Docker shape: the real stowage and <short>-stow binaries, a real registry
# (zot, as in e2e-registry.sh) and the local Docker engine. Needs Docker and network access.
#
#   make e2e-docker        (builds ./bin/stowage first)
#
# Walks examples/minimal, with a real Postgres, through: ship 1.0.0 → the bootstrap one-liner
# installs it → a re-run changes nothing → `--given` replaces an input, a kit issued and taken by --kit too → backups to a WebDAV server through the release's
# runner (the dump and the uploads volume's archive), and a restore that brings both back → a backup pulled as
# a tool over SSH would (`backup run --output -` with no settings, given back with `restore --input -`;
# cut short, refused; without its record, proven by its seal; another install's, --unrecorded) and one kept on the host, exported, restored and removed (`backup remove`, one in the destination too) → a machine made again
# (secrets export, install --secrets awaiting its restore, restore proven by the seal and running the hook) → ship 2.0.0 (a migration) → `notes-stow upgrade --version
# 2.0.0` fetches its installer and upgrades → the dump it took is restored (`restore --input`) →
# rollback is allowed (1.0.0 reads the newer schema) →
# ship 3.0.0 (a migration that is a rollback barrier) → upgrade, its dump encrypted to the backup
# recipient → going back to 1.0.0 by upgrade
# is refused, and rollback is refused naming the snapshot, which the command it prints restores → `reset-db` wipes the data volumes and
# provisions again as first installed. The stand-in API keeps its migration
# number in its uploads volume (examples/minimal/api/notes-api). Then a site without internet:
# `notes-stow mirror export` writes 3.0.0 to one file, `mirror import` pushes it into a TLS mirror of
# its own CA that reads nothing anonymously, a second install pulls from the mirror with its own
# login (--registry, --registry-ca, --registry-login-file) and `upgrade --version` reads it, trusting the CA the install recorded. Along the way, the machine interface:
# `describe --json`; `status --json` before the install and after each change; `--json` on the
# install, upgrade, rollback and the mirror install's uninstall; the refusals exiting 3.
set -euo pipefail

# The amd64 image of the example's postgres: mirroring copies every platform of an index.
PG=postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d
. "$(dirname "$0")/lib.sh"

D=$WORK/stowage-e2e-install
# The kept installer runs as an operator's would, unpinned (BOOTSTRAP's environment): it never
# checks the channel's latest release, even when it carries an earlier one (a rollback's).
CTL=("${BOOTSTRAP[@]}" "$D/notes-stow")
CLEANUP+=('remove_install')

# release <version> <schema.json>: bump the example, ship it on stable.
release() {
	printf '%s\n' "$1" >"$P/VERSION"
	printf '### Changed\n- Release %s.\n' "$1" >"$P/changes/$1.md"
	printf '%s\n' "$2" >"$P/api/schema.json"
	"${S[@]}" ship --channel stable 2>"$WORK/ship-$1.log" || { cat "$WORK/ship-$1.log"; fail "ship $1"; }
}
no_next() { ! compgen -G "$D/.stowage-next-*" >/dev/null || fail "a fetched installer was left in $D"; }
# result <file> <done|nothing> [version]: the file, a run's standard output under --json, is one
# Result: format 1, that result, the release installed after it that version (none: absent).
result() {
	jq -se --arg r "$2" --arg v "${3:-}" 'length == 1 and (.[0] | .format == 2 and .result == $r and
		(if $v == "" then has("release") | not else .release.version == $v and .release.revision == 1 end))' "$1" >/dev/null ||
		{ cat "$1"; fail "$1 is not one Result: $2, release ${3:-none}"; }
}
# refused <file> <reason ERE>: the Result in the file is a refusal with that reason and a fix.
refused() {
	jq -e --arg re "$2" '.result == "nothing" and (.refused.reason | test($re)) and (.refused.fix | length > 0)' "$1" >/dev/null ||
		{ cat "$1"; fail "$1 is not a refusal matching $2, with a fix"; }
}
# status_json <file> <installed> <previous|null>: status --json of the install in $D, into the
# file: format 1, the releases installed and kept (each with its installer by digest), the inputs
# as keys alone, and no value of a recorded input or secret anywhere in it.
status_json() {
	"${CTL[@]}" status --dir "$D" --json >"$1" 2>"$1.log" || { cat "$1.log" "$1"; fail "status --json"; }
	local installer="^$REG/notes/notes-installer@sha256:[0-9a-f]{64}\$" k v
	jq -se --arg v "$2" --arg p "$3" --arg i "$installer" 'length == 1 and (.[0] | .format == 2 and .name == "notes" and
		.installed.version == $v and .installed.revision == 1 and (.installed.installer | test($i)) and
		(if $p == "null" then .previous == null else .previous.version == $p and .previous.revision == 1 and (.previous.installer | test($i)) end) and
		(.inputs | type == "array" and index("ADMIN_EMAIL") != null and index("E2E_TOKEN") != null and all(.[]; test("^[A-Z][A-Z0-9_]*$"))))' "$1" >/dev/null ||
		{ cat "$1"; fail "status --json does not show $2 installed, $3 kept, the inputs by key"; }
	for k in E2E_TOKEN SESSION_SECRET POSTGRES_PASSWORD ADMIN_EMAIL; do
		v=$(sed -n "s/^$k='\{0,1\}\([^']*\)'\{0,1\}\$/\1/p" "$D/.env")
		[[ -n $v ]] || fail "$D/.env records no $k: the search below would find nothing"
		! grep -qF -- "$v" "$1" "$1.log" || fail "status --json prints the value of $k"
	done
}

step "start zot"
start_zot

step "project, ship 1.0.0"
new_project "$PG"
# A secret input, given at the install: describe prints no default of it, status --json no value.
python3 - "$P/stowage.yaml" <<'PY'
import sys
path = sys.argv[1]
s = open(path).read()
old = '  - { key: ADMIN_EMAIL, prompt: "Administrator email", required: true }\n'
assert s.count(old) == 1, old
s = s.replace(old, old + '  - { key: E2E_TOKEN, prompt: "A token", secret: true, optional: true }\n')
open(path, "w").write(s)
PY
"${S[@]}" lint
"${S[@]}" ship --channel stable 2>"$WORK/ship-1.0.0.log" || { cat "$WORK/ship-1.0.0.log"; fail "ship 1.0.0"; }

step "install 1.0.0 with the bootstrap one-liner"
# Two free ports for the stack, picked just before they are bound.
APP_PORT=$(free_port)
API_PORT=$(free_port)
login_pull
docker run --rm --pull always "$REG/notes/notes-installer:latest" >"$WORK/notes.sh" || fail "docker run of the installer image"
unset DOCKER_CONFIG # for the next ships; the installer's environment never has it (OPERATOR)
# The machine interface before any install: describe reads the release the installer carries;
# status refuses a directory that holds no install (exit 3), its refusal one object on standard
# output, absent (no install there).
(cd "$WORK" && "${BOOTSTRAP[@]}" sh notes.sh describe --json) >"$WORK/describe.json" 2>"$WORK/describe.log" || { cat "$WORK/describe.log"; fail "describe --json"; }
jq -se 'length == 1 and (.[0] | .format == 2 and .name == "notes" and .short_name == "notes" and .release == {version: "1.0.0", revision: 1} and
	.channel == "stable" and .first_install_only == ["address", "registry", "registry_ca", "channel"] and
	(.inputs | map(.key) | index("ADMIN_EMAIL") != null and index("E2E_TOKEN") != null) and
	(.inputs[] | select(.key == "ADMIN_EMAIL") | .required and (.secret | not) and .default == "") and
	(.inputs[] | select(.key == "E2E_TOKEN") | .secret and .optional) and
	all(.inputs[]; if .secret then has("default") | not else has("default") end) and
	.handoffs == [{name: "second-site", for: "notes", instance: "", ask: [{key: "SITE_ADMIN", prompt: "The second site'"'"'s administrator", secret: false}], gives: ["ADMIN_EMAIL"], check: true}])' "$WORK/describe.json" >/dev/null ||
	{ cat "$WORK/describe.json"; fail "describe --json does not describe 1.0.0, its inputs (no secret's default), the first-install-only settings and the handoff"; }
rc=0; (cd "$WORK" && "${BOOTSTRAP[@]}" sh notes.sh status --dir "$D" --json) >"$WORK/status0.json" 2>"$WORK/status0.log" || rc=$?
[[ $rc == 3 ]] && grep -q 'holds no install' "$WORK/status0.log" && jq -se 'length == 1 and .[0].format == 2 and .[0].refused.absent == true and ((.[0].refused.reason + " " + (.[0].refused.fix // "")) | contains("holds no install"))' "$WORK/status0.json" >/dev/null ||
	{ cat "$WORK/status0.log" "$WORK/status0.json"; fail "status --json before the install exited $rc, not 3 with its refusal ('holds no install', absent) one object on standard output"; }
# The first install, under --json: its Result alone on standard output, its text on standard error.
TOKEN=$(token)
(cd "$WORK" && "${BOOTSTRAP[@]}" sh notes.sh --no-input --dir "$D" --ports "app=$APP_PORT,api=$API_PORT" --set ADMIN_EMAIL=admin@notes.test --set "E2E_TOKEN=$TOKEN" --json) \
	>"$WORK/install.json" 2>"$WORK/install.log" || { cat "$WORK/install.log" "$WORK/install.json"; fail "install --json"; }
result "$WORK/install.json" "done" 1.0.0
grep -q 'notes 1.0.0' "$WORK/install.log" || { cat "$WORK/install.log"; fail "the install's text did not go to standard error"; }
running 1.0.0 1
status_json "$WORK/status1.json" 1.0.0 null
kept 1.0.0
grep -q '^ADMIN_PASSWORD=' "$D/provision.env" || fail "the provision hook recorded no ADMIN_PASSWORD"

step "re-run changes nothing"
sum=$(sha256sum "$D/.env" "$D/compose.yaml")
"${CTL[@]}" --dir "$D" --no-input >"$WORK/rerun.log" 2>&1 || { cat "$WORK/rerun.log"; fail "re-run"; }
[[ $(sha256sum "$D/.env" "$D/compose.yaml") == "$sum" ]] || fail "a re-run changed .env or compose.yaml"
running 1.0.0 1

step "what an upstream reads of its client: X-Forwarded-For the client's address alone (a forged one replaced), -Proto and -Host the front's; over IPv4, then IPv6 (--ipv6)"
# The forged headers every request below sends; the API's /forwarded echoes the ones it receives.
FORGED=(-H 'X-Forwarded-For: 203.0.113.9' -H 'X-Forwarded-Proto: https' -H 'X-Forwarded-Host: forged.example')
# svc <service>: the stack's container of that service.
svc() { docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter "label=com.docker.compose.service=$1"; }
# addr <service> <IPAddress|GlobalIPv6Address>: that container's address on the stack's default network.
addr() { docker inspect -f "{{(index .NetworkSettings.Networks \"$(project)_default\").$2}}" "$(svc "$1")"; }
# net_ipv6: whether the stack's default network has IPv6 (true or false). An address read on a
# network without it is no empty string but Docker's rendering of none ("invalid IP").
net_ipv6() { docker network inspect -f '{{.EnableIPv6}}' "$(project)_default"; }
# forwarded_from_api <front address literal> <want>: the API's container, a client on the stack's
# network, asks the front's api route (the spec's second, so port 10001 in the front's container)
# for /forwarded with the forged headers; the API must see its own address alone, want.
forwarded_from_api() {
	docker exec "$(svc api)" python3 -c 'import sys, urllib.request
h = {"X-Forwarded-For": "203.0.113.9", "X-Forwarded-Proto": "https", "X-Forwarded-Host": "forged.example", "Host": "notes.test"}
print(urllib.request.urlopen(urllib.request.Request(sys.argv[1], headers=h), timeout=10).read().decode())' "http://$1:10001/forwarded" >"$WORK/forwarded.json" ||
		{ stack_logs >&2; fail "a request to the front at $1 from the stack's network"; }
	jq -e --arg a "$2" '. == {"X-Forwarded-For": [$a], "X-Forwarded-Proto": ["http"], "X-Forwarded-Host": ["notes.test"]}' "$WORK/forwarded.json" >/dev/null ||
		{ cat "$WORK/forwarded.json"; fail "through the front at $1 the upstream does not read its client's address $2 alone, or a forged X-Forwarded-Proto or -Host"; }
}
# From this host, through the published port: the front's client is whatever address Docker hands
# it, one address, never the forged one.
curl -sf --max-time 10 "${FORGED[@]}" "http://127.0.0.1:$API_PORT/forwarded" >"$WORK/forwarded-host.json" || fail "GET /forwarded through the api route"
jq -e '."X-Forwarded-For" as $f | ($f | length) == 1 and ($f[0] | test("^[0-9]+(\\.[0-9]+){3}$")) and $f[0] != "203.0.113.9" and
	."X-Forwarded-Proto" == ["http"] and ."X-Forwarded-Host" == ["127.0.0.1:'"$API_PORT"'"]' "$WORK/forwarded-host.json" >/dev/null ||
	{ cat "$WORK/forwarded-host.json"; fail "a forged X-Forwarded-* from this host reached the upstream, or X-Forwarded-For is not one address"; }
forwarded_from_api "$(addr stowage-front IPAddress)" "$(addr api IPAddress)"
[[ $(net_ipv6) == false ]] || fail "the stack's network has IPv6 before --ipv6"
# --ipv6 makes the stack's network again with IPv6: an IPv6 client is seen by its own address.
"${CTL[@]}" --dir "$D" --no-input --ipv6 >"$WORK/rerun-ipv6.log" 2>&1 || { cat "$WORK/rerun-ipv6.log"; fail "re-run --ipv6"; }
running 1.0.0 1
front6=$(addr stowage-front GlobalIPv6Address) api6=$(addr api GlobalIPv6Address)
[[ $(net_ipv6) == true && $front6 == *:* && $api6 == *:* ]] || fail "--ipv6 gave the front ($front6) or the API ($api6) no IPv6 address"
forwarded_from_api "[$front6]" "$api6"
forwarded_from_api "$(addr stowage-front IPAddress)" "$(addr api IPAddress)"
"${CTL[@]}" --dir "$D" --no-input --ipv6=false >"$WORK/rerun-ipv4.log" 2>&1 || { cat "$WORK/rerun-ipv4.log"; fail "re-run --ipv6=false"; }
running 1.0.0 1
[[ $(net_ipv6) == false ]] || { cat "$WORK/rerun-ipv4.log"; fail "--ipv6=false left the stack's network with IPv6"; }

step "--given on a re-run: an input replaced and logged, then given back"
given() {
	printf 'project: notes\ninputs: {ADMIN_EMAIL: %s}\n' "$1" | "${CTL[@]}" --dir "$D" --no-input --given - >"$WORK/given.log" 2>&1 || { cat "$WORK/given.log"; fail "--given $1"; }
}
given other@notes.test
grep -q "^ADMIN_EMAIL='other@notes.test'\$" "$D/.env" || fail "--given did not replace the recorded input"
grep -qF 'changing ADMIN_EMAIL: admin@notes.test → other@notes.test' "$WORK/given.log" || { cat "$WORK/given.log"; fail "the change was not logged"; }
given admin@notes.test
grep -q "^ADMIN_EMAIL='admin@notes.test'\$" "$D/.env" || fail "--given did not give the input back"
running 1.0.0 1

step "kit create: a kit for another install, taken by this one with --kit; kit check"
"${CTL[@]}" kit create second-site --dir "$D" --name site-2 --set SITE_ADMIN=second@notes.test -o "$WORK/site.kit" >"$WORK/kit.log" 2>&1 || { cat "$WORK/kit.log"; fail "kit create"; }
sed -n 's/^code  //p' "$WORK/kit.log" >"$WORK/site.code"
[[ -s $WORK/site.code ]] || { cat "$WORK/kit.log"; fail "kit create printed no code"; }
[[ $(stat -c %a "$WORK/site.kit") == 600 ]] || fail "the kit is not 0600"
head -1 "$WORK/site.kit" | drained -q 'BEGIN AGE ENCRYPTED FILE' || fail "the kit is not armored age"
! grep -qF second@notes.test "$WORK/site.kit" "$WORK/kit.log" || fail "a value in the clear"
"${CTL[@]}" kit create second-site --dir "$D" --name site-2 --set SITE_ADMIN=x -o "$WORK/site.kit" >"$WORK/kit2.log" 2>&1 && fail "kit create replaced a file"
grep -q 'never replaces a file' "$WORK/kit2.log" || { cat "$WORK/kit2.log"; fail "the refusal does not say why"; }
"${CTL[@]}" --dir "$D" --no-input --kit "$WORK/site.kit" >"$WORK/kit3.log" 2>&1 && fail "--kit with --no-input and no code"
grep -q 'nothing gives its code' "$WORK/kit3.log" || { cat "$WORK/kit3.log"; fail "the refusal does not name the code's sources"; }
"${CTL[@]}" --dir "$D" --no-input --kit "$WORK/site.kit" --kit-code-file "$WORK/site.code" >"$WORK/kit4.log" 2>&1 || { cat "$WORK/kit4.log"; fail "--kit on a re-run"; }
grep -q "^ADMIN_EMAIL='second@notes.test'\$" "$D/.env" || fail "--kit did not replace the recorded input"
grep -qF 'changing ADMIN_EMAIL: admin@notes.test → second@notes.test' "$WORK/kit4.log" || { cat "$WORK/kit4.log"; fail "the change was not logged"; }
! grep -qF "$(cat "$WORK/site.code")" "$WORK/kit4.log" || fail "the code reached the log"
"${CTL[@]}" upgrade --dir "$D" --kit "$WORK/site.kit" >"$WORK/kit5.log" 2>&1 && fail "upgrade took --kit"
grep -q -- '--kit: an upgrade takes none of it' "$WORK/kit5.log" || { cat "$WORK/kit5.log"; fail "the refusal does not name the re-run"; }
given admin@notes.test
"${CTL[@]}" kit check second-site site-2 --dir "$D" >"$WORK/kit-check.log" 2>&1 && grep -q 'proven$' "$WORK/kit-check.log" || { cat "$WORK/kit-check.log"; fail "kit check of a site"; }
rc=0; "${CTL[@]}" kit check second-site site-unknown --dir "$D" >"$WORK/kit-check.log" 2>&1 || rc=$?
[[ $rc == 2 ]] || { cat "$WORK/kit-check.log"; fail "kit check of an unknown site exited $rc, not 2"; }
rc=0; "${CTL[@]}" kit check second-site site-refused --dir "$D" >"$WORK/kit-check.log" 2>&1 || rc=$?
[[ $rc == 1 ]] || { cat "$WORK/kit-check.log"; fail "kit check of a refused site exited $rc, not 1"; }
# The machine form: the request read from a file (standard input is a program's), the kit and its
# code one JSON object on standard output, no file; the kit taken as a file one is.
printf '{"instance":"site-3","answers":{"SITE_ADMIN":"third@notes.test"},"expires":3600000000000}' >"$WORK/kit-req.json"
"${CTL[@]}" kit create second-site --dir "$D" --json --request "$WORK/kit-req.json" </dev/null >"$WORK/kit-json.out" 2>"$WORK/kit-json.log" || { cat "$WORK/kit-json.log"; fail "kit create --json"; }
jq -se 'length == 1 and (.[0] | (.kit | startswith("-----BEGIN AGE ENCRYPTED FILE-----")) and (.code | length > 0) and has("log"))' "$WORK/kit-json.out" >/dev/null || { cat "$WORK/kit-json.out"; fail "kit create --json did not answer one object with the kit, its code and the log"; }
[[ ! -e second-site-site-3.kit && ! -e $D/second-site-site-3.kit ]] || fail "kit create --json wrote a file"
! grep -qF third@notes.test "$WORK/kit-json.out" "$WORK/kit-json.log" || fail "a value in the clear"
jq -r .kit "$WORK/kit-json.out" >"$WORK/site3.kit"; jq -r .code "$WORK/kit-json.out" >"$WORK/site3.code"; chmod 600 "$WORK/site3.kit" "$WORK/site3.code"
"${CTL[@]}" --dir "$D" --no-input --kit "$WORK/site3.kit" --kit-code-file "$WORK/site3.code" >"$WORK/kit6.log" 2>&1 || { cat "$WORK/kit6.log"; fail "--kit of a kit made by --json"; }
grep -q "^ADMIN_EMAIL='third@notes.test'\$" "$D/.env" || fail "the kit made by --json did not give its input"
given admin@notes.test
running 1.0.0 1

step "audit on the Docker host: the release's SBOMs, scanned with its own scanner (the database given)"
grype_db
scanner_fresh "$REG/notes"
"${CTL[@]}" audit --dir "$D" --db "$GRYPE_DB" --json >"$WORK/audit.json" 2>"$WORK/audit.log" || { cat "$WORK/audit.log" "$WORK/audit.json"; fail "audit"; }
[[ $(jq -r .version "$WORK/audit.json") == 1.0.0 && $(jq '[.subjects[] | select(.error)] | length' "$WORK/audit.json") == 0 && $(jq '.subjects | length' "$WORK/audit.json") -ge 7 ]] ||
	{ cat "$WORK/audit.json"; fail "not every artifact of 1.0.0 was audited"; }
# --sarif: the same findings as SARIF 2.1.0, a result each, those not affected suppressed.
"${CTL[@]}" audit --dir "$D" --db "$GRYPE_DB" --sarif >"$WORK/audit.sarif" 2>"$WORK/audit-sarif.log" || { cat "$WORK/audit-sarif.log" "$WORK/audit.sarif"; fail "audit --sarif"; }
[[ $(jq -r '.version + " " + .runs[0].tool.driver.name' "$WORK/audit.sarif") == "2.1.0 stowage" &&
	$(jq '.runs[0].results | length' "$WORK/audit.sarif") == $(jq '[.subjects[].findings[]] | length' "$WORK/audit.json") &&
	$(jq '[.runs[0].results[] | select(.suppressions)] | length' "$WORK/audit.sarif") == $(jq '[.subjects[].findings[] | select(.vex.status == "not_affected" or .accepted)] | length' "$WORK/audit.json") ]] ||
	{ cat "$WORK/audit.sarif"; fail "audit --sarif: not the report's findings as SARIF 2.1.0"; }
"${CTL[@]}" audit --dir "$D" --db "$GRYPE_DB" >"$WORK/audit.txt" 2>&1 || { cat "$WORK/audit.txt"; fail "audit, printed"; }
grep -q '^notes 1.0.0 (revision 1, stable, ' "$WORK/audit.txt" && grep -Eq '^  [0-9]+ artifacts audited' "$WORK/audit.txt" &&
	grep -Eq '^(OK: nothing needs your attention\.|[0-9]+ findings? needs? your attention\.)$' "$WORK/audit.txt" || { cat "$WORK/audit.txt"; fail "the audit's report: its verdict first"; }
[[ -d $D/.stowage-grype/cache ]] || fail "the scanner's database is not kept in the install"
"${CTL[@]}" sbom export "$WORK/sbom" --dir "$D" >"$WORK/sbom.txt" 2>&1 || { cat "$WORK/sbom.txt"; fail "sbom export"; }
jq -e '.version == "1.0.0" and (.artifacts | length) >= 7 and all(.artifacts[]; .error == null and .vex_error == null)' "$WORK/sbom/index.json" >/dev/null &&
	jq -e '.spdxVersion' "$WORK/sbom/api.spdx.json" >/dev/null || { cat "$WORK/sbom/index.json"; fail "the exported SBOMs"; }
# Each VEX written beside its SBOM states, per Go package's purl, what grype and Trivy leave out.
for v in $(jq -r '.artifacts[] | .vex // empty' "$WORK/sbom/index.json"); do
	jq -e '.["@context"] == "https://openvex.dev/ns/v0.2.0" and (.statements | length) > 0 and
		all(.statements[]; .status == "not_affected" and .justification == "vulnerable_code_not_present" and (.products[0]["@id"] | startswith("pkg:golang/")))' \
		"$WORK/sbom/$v" >/dev/null || { cat "$WORK/sbom/$v"; fail "the exported VEX $v"; }
done
# grype (Stowage's pin), given an exported SBOM and its VEX, leaves out each Go finding the audit
# says is not affected in every program of the artifact; the install's database, imported above.
grype_img=$(sed -n 's/^\tGrype *= "\(.*\)"$/\1/p' "$REPO/internal/sbom/sbom.go")
[[ -n $grype_img ]] || fail "grype's pin is not in internal/sbom/sbom.go"
vexed=0
while IFS='|' read -r name plat file vex; do
	jq -r --arg n "$name" --arg p "$plat" '[.subjects[] | select(.name == $n and (.platform // "") == $p) | .findings[] | select(.type == "go-module")]
		| group_by(.id)[] | select(all(.[]; .vex.status == "not_affected")) | .[0].id' "$WORK/audit.json" >"$WORK/vex-want.txt"
	[[ -s $WORK/vex-want.txt ]] || continue
	[[ -n $vex ]] || { cat "$WORK/vex-want.txt"; fail "no VEX exported for $name, whose findings above are not affected"; }
	docker run --rm --user "$(id -u):$(id -g)" -e HOME=/db -e TMPDIR=/db/tmp -e GRYPE_DB_CACHE_DIR=/db/cache -e GRYPE_CHECK_FOR_APP_UPDATE=false \
		-e GRYPE_DB_AUTO_UPDATE=false -e GRYPE_DB_VALIDATE_AGE=false --mount "type=bind,src=$D/.stowage-grype,dst=/db" \
		--mount "type=bind,src=$WORK/sbom,dst=/in,readonly" "$grype_img" "sbom:/in/$file" --vex "/in/$vex" -o json >"$WORK/grype-vex.json" 2>"$WORK/grype-vex.log" ||
		{ cat "$WORK/grype-vex.log"; fail "grype --vex on $name"; }
	left=$(jq -r --rawfile w "$WORK/vex-want.txt" '($w | split("\n") | map(select(. != ""))) as $want
		| [.matches[] | .vulnerability.id | select(. as $id | $want | index($id))] | unique | join(" ")' "$WORK/grype-vex.json")
	[[ -z $left ]] || { cat "$WORK/sbom/$vex"; fail "grype --vex keeps $left in $name, which the audit says are not affected"; }
	vexed=$((vexed + 1))
done < <(jq -r '.artifacts[] | select(.file) | "\(.name)|\(.platform // "")|\(.file)|\(.vex // "")"' "$WORK/sbom/index.json")
echo "grype --vex left out the not-affected findings of $vexed artifact(s)"

step "the release's default profile: each container takes the host's own settings and open files"
"${CTL[@]}" status --dir "$D" >"$WORK/status.txt" 2>&1 && grep -qx 'tune      default (release)' "$WORK/status.txt" ||
	{ cat "$WORK/status.txt"; fail "status does not show the release's default profile"; }
api=$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=api)
# The range of local ports is not given: the container keeps the kernel's.
[[ $(docker inspect --format '{{index .HostConfig.Sysctls "net.core.somaxconn"}}' "$api") == "$(cat /proc/sys/net/core/somaxconn)" &&
	-z $(docker inspect --format '{{index .HostConfig.Sysctls "net.ipv4.ip_local_port_range"}}' "$api") ]] ||
	fail "the api container's settings are not the host's: $(docker inspect --format '{{json .HostConfig.Sysctls}}' "$api")"
# Its open files: fs.nr_open, bounded by the engine's own limit; the soft limit at most 65536.
read -r _ soft hard < <(docker inspect --format '{{range .HostConfig.Ulimits}}{{.Name}} {{.Soft}} {{.Hard}}{{println}}{{end}}' "$api" | grep '^nofile ') || true
[[ -n $hard ]] && ((hard > 1024 && hard <= $(cat /proc/sys/fs/nr_open) && soft == (hard < 65536 ? hard : 65536))) ||
	fail "the api container is given ${soft:-no} open files (hard ${hard:-none})"

step "backups on Docker: config, verify, run to WebDAV through the release's runner, list, status, restore"
start_dav
age_key
project=$(project)
pg() { docker ps --quiet --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=postgres; }
docker exec "$(pg)" psql -U notes -d notes -c 'CREATE TABLE e2e_backup (n int); INSERT INTO e2e_backup VALUES (1)' >/dev/null || fail "a table to back up"
api() { docker ps --quiet --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=api; }
docker exec "$(api)" sh -c 'echo at-the-backup >/data/uploads/e2e.txt' || fail "a file to back up in the uploads volume"
# The schedule is not tested here: the host's systemd is not this suite's (the units are unit-tested).
"${CTL[@]}" backup config --dir "$D" --destination dav:backups --rclone-config "$DAV_CONF" --recipient "$AGE_RECIPIENT" >"$WORK/dbackup-config.txt" 2>&1 ||
	{ cat "$WORK/dbackup-config.txt"; fail "backup config"; }
"${CTL[@]}" backup verify --dir "$D" >"$WORK/dbackup-verify.txt" 2>&1 || { cat "$WORK/dbackup-verify.txt"; fail "backup verify"; }
grep -q 'reachable and writable' "$WORK/dbackup-verify.txt" || { cat "$WORK/dbackup-verify.txt"; fail "backup verify did not reach the destination"; }
"${CTL[@]}" backup run --dir "$D" >"$WORK/dbackup-run.txt" 2>&1 || { cat "$WORK/dbackup-run.txt"; fail "backup run"; }
backups=("$WORK"/dav/backups/notes-full-*-1.0.0-r1.pgdump.age)
[[ ${#backups[@]} == 1 && -s ${backups[0]} ]] || { ls -la "$WORK/dav/backups"; fail "no backup in the destination"; }
check_backup "${backups[0]}" "$PG" e2e_backup
# The uploads volume's archive beside the dump (backup.volumes), encrypted too; backup list shows the dump alone.
archive=${backups[0]%.pgdump.age}.uploads.tar.age
# The listing is read whole before it is searched: grep -q ending at its match could stop tar
# with SIGPIPE, failing the pipeline under pipefail.
listing=$("$BIN/age" -d -i "$AGE_KEY" "$archive" | tar -t) || fail "$archive does not decrypt and list"
grep -qx './e2e.txt' <<<"$listing" || fail "$archive does not hold the uploads volume's file"
"${CTL[@]}" backup list --dir "$D" | drained -q "^${backups[0]##*/} " || fail "backup list does not show the backup"
"${CTL[@]}" backup list --dir "$D" | lacks -q 'tar\.age' || fail "backup list shows a volume's archive as a backup"
"${CTL[@]}" backup status --dir "$D" | drained -q "^last  .*${backups[0]##*/}" || fail "backup status does not show the backup"
docker exec "$(pg)" psql -U notes -d notes -c 'INSERT INTO e2e_backup VALUES (2)' >/dev/null || fail "a row after the backup"
docker exec "$(api)" sh -c 'echo since >/data/uploads/e2e.txt && echo later >/data/uploads/later.txt' || fail "files after the backup"
"${CTL[@]}" restore "${backups[0]##*/}" --dir "$D" --identity "$AGE_KEY" --yes >"$WORK/drestore.txt" 2>&1 || { cat "$WORK/drestore.txt"; fail "restore"; }
[[ $(docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT count(*) FROM e2e_backup') == 1 ]] || fail "the restore did not bring the backup's data back"
# The volume as it was at the backup, its file's owner kept; what came after is gone.
[[ $(docker exec "$(api)" sh -c 'cat /data/uploads/e2e.txt; stat -c %u /data/uploads/e2e.txt; test -e /data/uploads/later.txt || echo gone') == $'at-the-backup\n1000\ngone' ]] ||
	{ docker exec "$(api)" ls -lan /data/uploads; fail "the restore did not bring the uploads volume back as it was"; }
running 1.0.0 1
"${CTL[@]}" backup config --dir "$D" --remove >/dev/null 2>&1 || fail "backup config --remove"

step "backups pulled over SSH: run --output to standard output with no settings, restore --input from standard input, a truncated archive refused, backups kept on the host"
# No settings: the recipient is given; the archive alone on standard output, its name on standard error.
"${CTL[@]}" backup run --dir "$D" --output - --recipient "$AGE_RECIPIENT" --json >"$WORK/pull.tar" 2>"$WORK/pull.log" || { cat "$WORK/pull.log"; fail "backup run --output -"; }
jq -e --arg s "$(sha256sum "$WORK/pull.tar" | cut -d' ' -f1)" --argjson b "$(stat -c %s "$WORK/pull.tar")" \
	'.sha256 == $s and .bytes == $b and .release == {version: "1.0.0", revision: 1} and (.object | test("^notes-full-[0-9]{8}T[0-9]{6}Z-1\\.0\\.0-r1\\.pgdump\\.age$"))' \
	<<<"$(tail -n1 "$WORK/pull.log")" >/dev/null || { cat "$WORK/pull.log"; fail "backup run --output --json did not name the archive streamed out"; }
pulled=$(jq -r .object <<<"$(tail -n1 "$WORK/pull.log")")
tar -tf "$WORK/pull.tar" >"$WORK/pull.list" || fail "the archive streamed out is no tar"
[[ $(cat "$WORK/pull.list") == "${pulled%.pgdump.age}.seal.age"$'\n'"${pulled%.pgdump.age}.uploads.tar.age"$'\n'"$pulled" ]] || { cat "$WORK/pull.list"; fail "the archive does not hold the seal, the uploads volume's archive, then the dump"; }
rc=0; "${CTL[@]}" backup run --dir "$D" --output - >/dev/null 2>"$WORK/pull-none.log" || rc=$?
[[ $rc == 3 ]] && grep -q 'no recipient to encrypt the backup to' "$WORK/pull-none.log" || { cat "$WORK/pull-none.log"; fail "a backup streamed out without a recipient exited $rc, not refused"; }
docker exec "$(pg)" psql -U notes -d notes -c 'INSERT INTO e2e_backup VALUES (3)' >/dev/null || fail "a row after the backup streamed out"
# Given back on standard input: this install recorded it, so it restores as it is.
"${CTL[@]}" restore --dir "$D" --input - --identity "$AGE_KEY" --yes <"$WORK/pull.tar" >"$WORK/pull-restore.txt" 2>&1 || { cat "$WORK/pull-restore.txt"; fail "restore --input -"; }
[[ $(docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT count(*) FROM e2e_backup') == 1 ]] || fail "restore --input did not bring the backup's data back"
# Cut short, it restores nothing.
docker exec "$(pg)" psql -U notes -d notes -c 'INSERT INTO e2e_backup VALUES (4)' >/dev/null || fail "a row after the restore"
rc=0; head -c "$(($(stat -c %s "$WORK/pull.tar") / 2))" "$WORK/pull.tar" | "${CTL[@]}" restore --dir "$D" --input - --identity "$AGE_KEY" --yes >"$WORK/pull-cut.txt" 2>&1 || rc=$?
[[ $rc == 3 ]] && grep -q 'the archive: .*: nothing restored' "$WORK/pull-cut.txt" || { cat "$WORK/pull-cut.txt"; fail "a truncated archive exited $rc, not refused"; }
[[ $(docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT count(*) FROM e2e_backup') == 2 ]] || fail "a truncated archive changed the data"
# Without its record, its seal proves it under the install's backup key.
mv "$D/backup-digests.json" "$WORK/backup-digests.json" || fail "the backups' digests"
"${CTL[@]}" restore --dir "$D" --input "$WORK/pull.tar" --identity "$AGE_KEY" --yes >"$WORK/pull-sealed.txt" 2>&1 || { cat "$WORK/pull-sealed.txt"; fail "restore --input of a backup its seal proves"; }
grep -q 'is proven by its seal' "$WORK/pull-sealed.txt" || { cat "$WORK/pull-sealed.txt"; fail "the restore does not say the seal proved the backup"; }
[[ $(docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT count(*) FROM e2e_backup') == 1 ]] || fail "the restore its seal proved did not bring the backup's data back"
# Another install's (another backup key): --unrecorded alone restores it.
docker exec "$(pg)" psql -U notes -d notes -c 'INSERT INTO e2e_backup VALUES (4)' >/dev/null || fail "a row after the sealed restore"
cp "$D/.env" "$WORK/backup-key.env" || fail "keep the .env"
grep -q '^STOWAGE_BACKUP_KEY=' "$D/.env" || fail "the install has no backup key"
sed -i "s/^STOWAGE_BACKUP_KEY=.*/STOWAGE_BACKUP_KEY='$(printf '0%.0s' {1..64})'/" "$D/.env" || fail "another backup key"
rc=0; "${CTL[@]}" restore --dir "$D" --input "$WORK/pull.tar" --identity "$AGE_KEY" --yes >"$WORK/pull-unrec.txt" 2>&1 || rc=$?
[[ $rc != 0 ]] && grep -q 'this install recorded no digest of it' "$WORK/pull-unrec.txt" || { cat "$WORK/pull-unrec.txt"; fail "an archive this install has no record of was restored without --unrecorded"; }
"${CTL[@]}" restore --dir "$D" --input "$WORK/pull.tar" --identity "$AGE_KEY" --yes --unrecorded >"$WORK/pull-unrec.txt" 2>&1 || { cat "$WORK/pull-unrec.txt"; fail "restore --input --unrecorded"; }
cp "$WORK/backup-key.env" "$D/.env" || fail "the install's .env back"
mv "$WORK/backup-digests.json" "$D/backup-digests.json" || fail "the backups' digests back"
[[ $(docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT count(*) FROM e2e_backup') == 1 ]] || fail "restore --input --unrecorded did not bring the backup's data back"
# Kept on the host (no destination): listed as local, exported, restored.
"${CTL[@]}" backup config --dir "$D" --keep-local 1 --recipient "$AGE_RECIPIENT" >"$WORK/keep-config.txt" 2>&1 || { cat "$WORK/keep-config.txt"; fail "backup config --keep-local"; }
"${CTL[@]}" backup run --dir "$D" >"$WORK/keep-run.txt" 2>&1 || { cat "$WORK/keep-run.txt"; fail "backup run kept on the host"; }
kept=$("${CTL[@]}" backup list --dir "$D" | awk '/local: kept on the host/ {print $1}')
[[ $kept == notes-full-*-1.0.0-r1.pgdump.age && -f $D/backups/$kept && $(stat -c %a "$D/backups") == 700 ]] || { "${CTL[@]}" backup list --dir "$D"; ls -la "$D/backups"; fail "the backup kept on the host is not listed as local"; }
"${CTL[@]}" backup export "$kept" --dir "$D" -o "$WORK/kept.tar" >"$WORK/kept-export.txt" 2>&1 || { cat "$WORK/kept-export.txt"; fail "backup export"; }
[[ $(tar -tf "$WORK/kept.tar" | tail -n1) == "$kept" ]] || fail "backup export does not end with the dump"
docker exec "$(pg)" psql -U notes -d notes -c 'INSERT INTO e2e_backup VALUES (5)' >/dev/null || fail "a row after the kept backup"
"${CTL[@]}" restore "$kept" --dir "$D" --identity "$AGE_KEY" --yes >"$WORK/keep-restore.txt" 2>&1 || { cat "$WORK/keep-restore.txt"; fail "restore of a backup kept on the host"; }
[[ $(docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT count(*) FROM e2e_backup') == 1 ]] || fail "the restore of a backup kept on the host did not bring its data back"
# Removed: the only one left only with --last, its objects gone, and nothing of it found again.
rc=0; "${CTL[@]}" backup remove "$kept" --dir "$D" --yes >"$WORK/keep-remove.txt" 2>&1 || rc=$?
[[ $rc == 3 && -f $D/backups/$kept ]] && grep -q -- '--last removes it all the same' "$WORK/keep-remove.txt" || { cat "$WORK/keep-remove.txt"; fail "backup remove of the last backup was not refused ($rc)"; }
"${CTL[@]}" backup remove "$kept" --dir "$D" --last --dry-run >"$WORK/keep-remove.txt" 2>&1 && [[ -f $D/backups/$kept ]] && grep -q 'dry run: nothing removed' "$WORK/keep-remove.txt" || { cat "$WORK/keep-remove.txt"; fail "backup remove --dry-run"; }
"${CTL[@]}" backup remove "$kept" --dir "$D" --last --yes >"$WORK/keep-remove.txt" 2>&1 || { cat "$WORK/keep-remove.txt"; fail "backup remove of a backup kept on the host"; }
[[ -z $(find "$D/backups" -maxdepth 1 -name "${kept%.pgdump.age}.*") ]] || { ls -la "$D/backups"; fail "backup remove left an object of the backup kept on the host"; }
jq -r 'keys[]' "$D/backup-digests.json" | lacks -q "^local:${kept%.pgdump.age}\." || fail "backup remove left the backup's recorded digests"
rc=0; "${CTL[@]}" backup remove "$kept" --dir "$D" --yes >"$WORK/keep-remove.txt" 2>&1 || rc=$?
[[ $rc == 3 ]] && grep -q 'is not in ' "$WORK/keep-remove.txt" || { cat "$WORK/keep-remove.txt"; fail "backup remove of a backup removed was not refused ($rc)"; }
running 1.0.0 1

step "a machine made again: secrets export and a backup, a new install given --secrets awaits the restore, which loads it and runs the hook"
docker exec "$(pg)" psql -U notes -d notes -c 'INSERT INTO e2e_backup VALUES (6)' >/dev/null || fail "a row before the last backup"
"${CTL[@]}" backup config --dir "$D" --destination dav:backups --rclone-config "$DAV_CONF" --recipient "$AGE_RECIPIENT" >/dev/null 2>&1 || fail "backup config back to WebDAV"
"${CTL[@]}" backup run --dir "$D" >"$WORK/again-run.txt" 2>&1 || { cat "$WORK/again-run.txt"; fail "backup run before the machine is made again"; }
# The oldest one goes from the destination, dump, archives and seal; the one just taken stays.
backups=("$WORK"/dav/backups/notes-full-*-1.0.0-r1.pgdump.age)
old=${backups[0]##*/}
[[ ${#backups[@]} -ge 2 ]] || { ls -la "$WORK/dav/backups"; fail "want two backups in the destination"; }
"${CTL[@]}" backup remove "$old" --dir "$D" --yes --json >"$WORK/dav-remove.json" 2>"$WORK/dav-remove.log" || { cat "$WORK/dav-remove.log"; fail "backup remove from the destination"; }
jq -e --arg o "$old" '.object == $o and .removed and .recorded and (.last | not) and .where == "dav:backups" and .objects[0].name == $o and (.objects | length) >= 3' "$WORK/dav-remove.json" >/dev/null || { cat "$WORK/dav-remove.json"; fail "backup remove --json"; }
[[ -z $(find "$WORK/dav/backups" -name "${old%.pgdump.age}.*") && -f ${backups[-1]} ]] || { ls -la "$WORK/dav/backups"; fail "backup remove left an object in the destination, or took another backup"; }
backups=("$WORK"/dav/backups/notes-full-*-1.0.0-r1.pgdump.age)
last=${backups[-1]##*/}
"${CTL[@]}" secrets export --dir "$D" --recipient "$AGE_RECIPIENT" --output "$WORK/again-secrets.age" >/dev/null 2>&1 || fail "secrets export"
"$BIN/age" -d -i "$AGE_KEY" -o "$WORK/again-secrets.yaml" "$WORK/again-secrets.age" || fail "the secrets export does not decrypt"
D0=$D project0=$project
# The first install's own cleanup, spelled out: D names the new one until this step ends.
CLEANUP+=("D='$D0' remove_install" 'D=$WORK/stowage-e2e-again remove_install')
D=$WORK/stowage-e2e-again
"${OPERATOR[@]}" "$D0/notes-stow" --no-input --dir "$D" --ports "app=$(free_port),api=$(free_port)" --set ADMIN_EMAIL=admin@notes.test \
	--secrets "$WORK/again-secrets.yaml" >"$WORK/again-install.log" 2>&1 || { cat "$WORK/again-install.log"; fail "install --secrets"; }
project=$(project)
[[ -n $project && $project != "$project0" ]] || fail "the install made again shares the first one's compose project"
"${OPERATOR[@]}" "$D/notes-stow" status --dir "$D" --json >"$WORK/again-status.json" 2>/dev/null || fail "status of the install made again"
[[ $(jq .restore_awaited "$WORK/again-status.json") == true ]] || { cat "$WORK/again-status.json"; fail "the install given --secrets does not await its restore"; }
"${OPERATOR[@]}" "$D/notes-stow" backup config --dir "$D" --destination dav:backups --rclone-config "$DAV_CONF" --recipient "$AGE_RECIPIENT" >/dev/null 2>&1 ||
	fail "backup config on the install made again"
# Its records went with the old machine: the seal proves the backup under the key the export carried.
touch "$WORK/again-before-restore"
"${OPERATOR[@]}" "$D/notes-stow" restore "$last" --dir "$D" --identity "$AGE_KEY" --yes >"$WORK/again-restore.txt" 2>&1 ||
	{ cat "$WORK/again-restore.txt"; fail "restore on the install made again"; }
grep -q 'is proven by its seal' "$WORK/again-restore.txt" || { cat "$WORK/again-restore.txt"; fail "the install made again does not say the seal proved the backup"; }
[[ $(docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT count(*) FROM e2e_backup') == 2 ]] || fail "the restore did not bring the backup's data to the install made again"
"${OPERATOR[@]}" "$D/notes-stow" status --dir "$D" --json >"$WORK/again-status.json" 2>/dev/null || fail "status after the restore"
[[ $(jq '.restore_awaited // false' "$WORK/again-status.json") == false ]] || { cat "$WORK/again-status.json"; fail "the install still awaits a restore after it"; }
grep -q 'provisioning notes on the restored data' "$WORK/again-restore.txt" || { cat "$WORK/again-restore.txt"; fail "the restore did not run the provision hook"; }
old_pw=$(grep '^ADMIN_PASSWORD=.' "$D0/provision.env") || fail "the first install's hook recorded no ADMIN_PASSWORD"
[[ $(grep '^ADMIN_PASSWORD=' "$D/provision.env") == "$old_pw" ]] || fail "the hook did not keep the old install's values"
# The hook wrote what it returned after the restore: what --secrets wrote before is replaced.
[[ $D/provision.env -nt $WORK/again-before-restore ]] || fail "the hook did not write provision.env after the restore"
"${OPERATOR[@]}" "$D/notes-stow" uninstall --dir "$D" --data --yes >/dev/null 2>&1 || fail "uninstall of the install made again"
D=$D0 project=$project0
"${CTL[@]}" backup config --dir "$D" --remove >/dev/null 2>&1 || fail "backup config --remove"

# note [value]: sets the one row of a table of the database when given a value, and prints it.
note() {
	[[ -z ${1:-} ]] || docker exec "$(pg)" psql -U notes -d notes -qc 'CREATE TABLE IF NOT EXISTS e2e_dump (v text)' -c 'DELETE FROM e2e_dump' -c "INSERT INTO e2e_dump VALUES ('$1')" >/dev/null 2>&1 ||
		fail "setting the row to $1"
	docker exec "$(pg)" psql -U notes -d notes -tAc 'SELECT v FROM e2e_dump'
}
# all_up: every container of the stack runs, healthy where it has a healthcheck.
all_up() {
	local states
	states=$(docker ps -aq --filter "label=com.docker.compose.project=$(project)" | xargs docker inspect --format '{{.Name}} {{.State.Status}}{{if .State.Health}} {{.State.Health.Status}}{{end}}') || fail "the stack's containers do not read"
	[[ -n $states ]] && ! grep -qvE ' running( healthy)?$' <<<"$states" || { printf '%s\n' "$states" >&2; stack_logs >&2; fail "a container of the stack is down or not healthy"; }
}
# the_dump <suffix>: the one dump of that suffix in the install's snapshots/, its owner's alone.
the_dump() {
	local found=("$D"/snapshots/*"$1")
	[[ ${#found[@]} == 1 && -f ${found[0]} && $(stat -c %a "${found[0]}") == 600 ]] || { ls -la "$D/snapshots" >&2; fail "not one dump *$1, 0600"; }
	echo "${found[0]}"
}

step "ship 2.0.0, upgrade --version 2.0.0"
[[ $(note at-1.0.0) == at-1.0.0 ]] || fail "the row before the upgrade"
# 2.0.0's services all log to journald, with one tag: the front Stowage adds logs there with them.
python3 - "$P/deploy/compose.yaml" <<'PY'
import re, sys
path = sys.argv[1]
s = open(path).read()
s, n = re.subn(r'^(    image: \$\{STOWAGE_IMAGE_[A-Z_]+\}\n)', r'\1    logging: { driver: journald, options: { tag: "e2e-{{.Name}}" } }\n', s, flags=re.M)
assert n == len(re.findall(r'^  [a-z][a-z0-9-]*:$', s.split('\nvolumes:')[0], flags=re.M)), n
open(path, "w").write(s)
PY
release 2.0.0 '{"version": 2, "barriers": {}, "reads_newer": true}'
# The 1.0.0 bootstrap script, run again once 2.0.0 is the channel's latest, refuses (exit 1),
# naming the one-liner that fetches the current installer by the release's own tag; a command
# given --version runs it, as does one acting on the install (status), and a caller's
# STOWAGE_PINNED.
rc=0; (cd "$WORK" && "${BOOTSTRAP[@]}" sh notes.sh describe) >/dev/null 2>"$WORK/stale.log" || rc=$?
((rc == 1)) || { cat "$WORK/stale.log"; fail "the 1.0.0 bootstrap script ran with 2.0.0 the latest: exit $rc"; }
cat "$WORK/stale.log" | drained -F "the channel stable's latest release is 2.0.0 (revision 1): fetch its installer, \`docker run --rm --pull always $REG/notes/notes-installer:2.0.0 > notes.sh\`" >/dev/null ||
	{ cat "$WORK/stale.log"; fail "the stale installer's refusal names no one-liner"; }
(cd "$WORK" && "${BOOTSTRAP[@]}" sh notes.sh updates --version 2.0.0 --dir "$D" --json) >"$WORK/stale-version.json" 2>"$WORK/stale-version.log" ||
	{ cat "$WORK/stale-version.log"; fail "updates --version from the 1.0.0 bootstrap script"; }
(cd "$WORK" && "${BOOTSTRAP[@]}" sh notes.sh status --dir "$D") >/dev/null 2>"$WORK/stale-status.log" ||
	{ cat "$WORK/stale-status.log"; fail "status from the 1.0.0 bootstrap script, on the install it runs"; }
(cd "$WORK" && "${OPERATOR[@]}" sh notes.sh describe) >/dev/null 2>"$WORK/pinned.log" || { cat "$WORK/pinned.log"; fail "STOWAGE_PINNED did not run the 1.0.0 script"; }
"${CTL[@]}" upgrade --version 2.0.0 --dir "$D" --no-input --json >"$WORK/up2.json" 2>"$WORK/up2.log" || { cat "$WORK/up2.log" "$WORK/up2.json"; fail "upgrade --json to 2.0.0"; }
result "$WORK/up2.json" "done" 2.0.0
running 2.0.0 2
front_log() { docker inspect -f '{{.HostConfig.LogConfig.Type}} {{index .HostConfig.LogConfig.Config "tag"}}' "$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter "label=com.docker.compose.service=$1")"; }
[[ $(front_log stowage-front) == 'journald e2e-{{.Name}}' && $(front_log api) == 'journald e2e-{{.Name}}' ]] ||
	fail "the front logs with '$(front_log stowage-front)', the api with '$(front_log api)': not where the stack's services do"
front=$(docker ps -q --filter "label=com.docker.compose.project=$(project)" --filter label=com.docker.compose.service=stowage-front)
[[ -n $(docker logs "$front" 2>&1) ]] || fail "no line of the front read back through the journald driver"
kept 2.0.0
no_next
status_json "$WORK/status2.json" 2.0.0 1.0.0
ls "$D"/snapshots/*.sql.gz >/dev/null 2>&1 || fail "the upgrade took no snapshot"
gzip -dc "$D"/snapshots/*.sql.gz >"$WORK/snapshot.sql" && grep -q 'PostgreSQL database dump' "$WORK/snapshot.sql" || fail "the snapshot is not a pg_dump"
"${CTL[@]}" upgrade --version 2.0.0 --dir "$D" --json >"$WORK/again.json" 2>"$WORK/again.log" || { cat "$WORK/again.log"; fail "upgrade to the running release"; }
grep -q 'already runs' "$WORK/again.log" || { cat "$WORK/again.log"; fail "no note that 2.0.0 already runs"; }
result "$WORK/again.json" nothing 2.0.0

step "the dump the upgrade took, plain without a backup recipient, restored into the real Postgres: the database as 1.0.0 left it, the volumes as they are"
dump=$(the_dump .sql.gz)
grep -qF 'warning: the dump of the database is not encrypted: ' "$WORK/up2.log" || { cat "$WORK/up2.log"; fail "the upgrade does not warn that its dump is plain"; }
[[ $(note at-2.0.0) == at-2.0.0 ]] || fail "the row changed after the upgrade"
docker exec "$(api)" sh -c 'echo since-the-upgrade >/data/uploads/since.txt' || fail "a file in the uploads volume after the upgrade"
"${CTL[@]}" restore --input "$dump" --dir "$D" --yes >"$WORK/dump-restore.txt" 2>&1 || { cat "$WORK/dump-restore.txt"; fail "restore --input of the upgrade's dump"; }
grep -qF 'the dump holds the database alone: the volumes stay as they are' "$WORK/dump-restore.txt" || { cat "$WORK/dump-restore.txt"; fail "the restore does not say what the dump holds"; }
! grep -qF 'no digest recorded' "$WORK/dump-restore.txt" || { cat "$WORK/dump-restore.txt"; fail "the upgrade did not record its dump's digest"; }
row=$(note)
[[ $row == at-1.0.0 ]] || fail "after the restore of the dump the row is '$row', not at-1.0.0"
[[ $(docker exec "$(api)" cat /data/uploads/since.txt) == since-the-upgrade ]] || fail "the restore of the dump touched the uploads volume"
running 2.0.0 2
all_up

step "rollback to 1.0.0 (allowed: 1.0.0 reads the newer schema)"
"${CTL[@]}" rollback --dir "$D" --json >"$WORK/back1.json" 2>"$WORK/back1.log" || { cat "$WORK/back1.log" "$WORK/back1.json"; fail "rollback --json"; }
result "$WORK/back1.json" "done" 1.0.0
grep -q 'the database is at 2; 1.0.0 reads past the newer migrations' "$WORK/back1.log" || { cat "$WORK/back1.log"; fail "the rollback did not check the schema"; }
running 1.0.0 2
# 1.0.0's services set no logging: the front is made again on the daemon's default.
[[ $(front_log stowage-front) == "$(docker info --format '{{.LoggingDriver}}') " ]] || fail "back on 1.0.0, the front logs with '$(front_log stowage-front)', not the daemon's default"
kept 1.0.0
status_json "$WORK/status3.json" 1.0.0 null

step "ship 3.0.0 (a rollback barrier), upgrade --version 3.0.0, its dump encrypted to the backup recipient"
[[ $(note before-3.0.0) == before-3.0.0 ]] || fail "the row before the upgrade to 3.0.0"
"${CTL[@]}" backup config --dir "$D" --keep-local 1 --recipient "$AGE_RECIPIENT" >"$WORK/dump-config.txt" 2>&1 || { cat "$WORK/dump-config.txt"; fail "backup config before the upgrade to 3.0.0"; }
release 3.0.0 '{"version": 3, "barriers": {"3": "notes moved to a new table"}, "reads_newer": true}'
"${CTL[@]}" upgrade --version 3.0.0 --dir "$D" --no-input >"$WORK/up3.log" 2>&1 || { cat "$WORK/up3.log"; fail "upgrade to 3.0.0"; }
running 3.0.0 3
kept 3.0.0
no_next

step "going back is refused"
# Each a refusal: exit 3, and under --json a Result of nothing with its reason.
rc=0; "${CTL[@]}" upgrade --version 1.0.0 --dir "$D" --json >"$WORK/down.json" 2>"$WORK/down.log" || rc=$?
[[ $rc == 3 ]] || { cat "$WORK/down.log"; fail "upgrade --version 1.0.0 exited $rc, not 3 (refused)"; }
grep -q 'runs notes 3.0.0 (revision 1), after notes 1.0.0 (revision 1): .*rollback' "$WORK/down.log" || { cat "$WORK/down.log"; fail "the refusal does not name rollback"; }
result "$WORK/down.json" nothing 3.0.0
refused "$WORK/down.json" 'runs notes 3[.]0[.]0 [(]revision 1[)], after notes 1[.]0[.]0 [(]revision 1[)]'
rc=0; "${CTL[@]}" rollback --dir "$D" --json >"$WORK/back3.json" 2>"$WORK/back3.log" || rc=$?
[[ $rc == 3 ]] || { cat "$WORK/back3.log"; fail "rollback across a barrier exited $rc, not 3 (refused)"; }
grep -q 'notes moved to a new table' "$WORK/back3.log" && grep -q 'snapshots/' "$WORK/back3.log" ||
	{ cat "$WORK/back3.log"; fail "the refusal does not name the barrier and the snapshot"; }
result "$WORK/back3.json" nothing 3.0.0
jq -e '.refused.reason | test("notes moved to a new table")' "$WORK/back3.json" >/dev/null || { cat "$WORK/back3.json"; fail "the Result's reason does not name the barrier"; }
running 3.0.0 3
kept 3.0.0

step "the encrypted dump restored by the command the refused rollback prints"
dump=$(the_dump .sql.gz.age)
read -r head <"$dump" || fail "$dump does not read"
[[ $head == age-encryption.org/v1 ]] || fail "$dump is no age file"
grep -qF ', encrypted to 1 recipient(s)' "$WORK/up3.log" || { cat "$WORK/up3.log"; fail "the upgrade does not say its dump is encrypted"; }
[[ $(note at-3.0.0) == at-3.0.0 ]] || fail "the row changed after the upgrade to 3.0.0"
# As printed, FILE put in: the kept installer, the dump, the install's directory.
printed=$(sed -n 's/.*`\([^`]* restore --input [^`]* --identity FILE [^`]*\)`.*/\1/p' "$WORK/back3.log")
[[ $printed == "$D/notes-stow restore --input $dump --identity FILE --dir $D" ]] || { cat "$WORK/back3.log"; fail "the refused rollback prints '$printed', not the restore of $dump"; }
read -ra restore <<<"${printed/ FILE / $AGE_KEY }"
"${BOOTSTRAP[@]}" "${restore[@]}" --yes >"$WORK/dump-restore-age.txt" 2>&1 || { cat "$WORK/dump-restore-age.txt"; fail "restore --input of the encrypted dump"; }
row=$(note)
[[ $row == before-3.0.0 ]] || fail "after the restore of the encrypted dump the row is '$row', not before-3.0.0"
running 3.0.0 3
all_up
"${CTL[@]}" backup config --dir "$D" --remove >/dev/null 2>&1 || fail "backup config --remove after the encrypted dump"

step "reset-db: the data wiped, provisioned again as first installed"
project=$(project)
api() { docker ps --quiet --filter "label=com.docker.compose.project=$project" --filter label=com.docker.compose.service=api; }
docker exec "$(api)" touch /data/uploads/marker || fail "no marker written in the uploads volume"
pw=$(grep '^ADMIN_PASSWORD=' "$D/provision.env")
sum=$(sha256sum "$D/.env")
if "${CTL[@]}" reset-db --dir "$D" </dev/null >"$WORK/reset0.log" 2>&1; then fail "reset-db wiped without --yes"; fi
grep -q 'give --yes' "$WORK/reset0.log" || { cat "$WORK/reset0.log"; fail "the refusal does not name --yes"; }
"${CTL[@]}" reset-db --dir "$D" --yes >"$WORK/reset.log" 2>&1 || { cat "$WORK/reset.log"; fail "reset-db"; }
running 3.0.0 3
if docker exec "$(api)" test -e /data/uploads/marker; then fail "the uploads volume was not wiped"; fi
[[ $(grep '^ADMIN_PASSWORD=' "$D/provision.env") != "$pw" ]] || fail "the provision hook was given what it returned before the reset"
[[ $(sha256sum "$D/.env") == "$sum" ]] || fail "reset-db changed .env"

step "mirror: export 3.0.0, import it into a TLS mirror of its own CA"
MIRROR_SIGN_IN=1 # the mirror reads nothing anonymously: the site's install reads it with its own login
start_mirror
"${CTL[@]}" mirror export --output "$WORK/notes.oci.tar" >"$WORK/export.txt" 2>"$WORK/export.log" || { cat "$WORK/export.log"; fail "mirror export"; }
grep -q "^Exported notes 3.0.0 (revision 1, .*) to $WORK/notes.oci.tar" "$WORK/export.txt" || { cat "$WORK/export.txt"; fail "export did not report"; }
SITE=$MIRROR/site/notes
if env -i "PATH=$PATH" "HOME=$HOME" "DOCKER_CONFIG=$MIRROR_CONFIG" "$D/notes-stow" mirror import "$WORK/notes.oci.tar" --to "$SITE" >"$WORK/import0.log" 2>&1; then
	fail "imported into a mirror whose CA nothing trusts"
fi
env -i "PATH=$PATH" "HOME=$HOME" "DOCKER_CONFIG=$MIRROR_CONFIG" "$D/notes-stow" mirror import "$WORK/notes.oci.tar" --to "$SITE" --registry-ca "$MIRROR_CA" \
	>"$WORK/import.txt" 2>"$WORK/import.log" || { cat "$WORK/import.log"; fail "mirror import"; }
grep -q "^Imported $WORK/notes.oci.tar into $SITE" "$WORK/import.txt" || { cat "$WORK/import.txt"; fail "import did not report"; }
[[ $(mirror_referrers site/notes/notes-release stable) -ge 1 ]] || fail "the release's signature did not reach the mirror"
tag=$(sed -n 's/^Exported notes 3.0.0 (revision 1, \([^)]*\)).*/\1/p' "$WORK/export.txt")
[[ $(mirror_referrers site/notes/notes-api "$tag") -ge 1 ]] || fail "the api image's signature did not reach the mirror"

step "an install from the mirror with its own login; upgrade --version reads it with the recorded CA"
D1=$D D=$WORK/stowage-e2e-site APP1=$APP_PORT API1=$API_PORT
APP_PORT=$(free_port)
API_PORT=$(free_port)
CLEANUP+=('D=$WORK/stowage-e2e-site remove_install' "docker images --format '{{.Repository}}@{{.Digest}}' | grep -F '$SITE/' | xargs -r docker rmi >/dev/null 2>&1")
"${OPERATOR[@]}" "$D1/notes-stow" --no-input --dir "$D" --ports "app=$APP_PORT,api=$API_PORT" --set ADMIN_EMAIL=admin@notes.test \
	--registry "$SITE" --registry-ca "$MIRROR_CA" --registry-login-file "$MIRROR_VM_LOGIN" >"$WORK/install-site.log" 2>&1 || { cat "$WORK/install-site.log"; fail "install from the mirror"; }
running 3.0.0 3
# The login is recorded beside the install, its owner's alone, and shown by its host, never its secret.
[[ $(stat -c %a "$D.registry-login.json") == 600 ]] || fail "the install's login is not recorded 0600 beside it"
"${OPERATOR[@]}" "$D/notes-stow" status --dir "$D" >"$WORK/status-site.txt" 2>&1 || { cat "$WORK/status-site.txt"; fail "status of the mirror's install"; }
grep -qx "login     held for $MIRROR" "$WORK/status-site.txt" || { cat "$WORK/status-site.txt"; fail "status does not name the login held"; }
! grep -qF -- "$MIRROR_VM_TOKEN" "$WORK/install-site.log" "$WORK/status-site.txt" "$D/.env" || fail "the login's password was printed or recorded"
grep -qx "STOWAGE_REGISTRY='\{0,1\}$SITE'\{0,1\}" "$D/.env" || fail "the install does not record the mirror"
cmp -s "$D/registry-ca.pem" "$MIRROR_CA" || fail "the install does not keep the mirror's CA"
"${OPERATOR[@]}" "$D/notes-stow" upgrade --version 3.0.0 --dir "$D" >"$WORK/site-again.log" 2>&1 || { cat "$WORK/site-again.log"; fail "upgrade --version through the mirror"; }
grep -q 'already runs' "$WORK/site-again.log" || { cat "$WORK/site-again.log"; fail "upgrade --version did not read the mirror"; }
# The SBOMs and the scanner came through the mirror: the audit reads only the site (a scanner read
# from another registry is another local image, so it is pulled from the site).
scanner_fresh "$SITE"
"${OPERATOR[@]}" "$D/notes-stow" audit --dir "$D" --db "$GRYPE_DB" --json >"$WORK/audit-site.json" 2>"$WORK/audit-site.log" ||
	{ cat "$WORK/audit-site.log" "$WORK/audit-site.json"; fail "audit through the mirror"; }
[[ $(jq '[.subjects[] | select(.error)] | length' "$WORK/audit-site.json") == 0 ]] || { cat "$WORK/audit-site.json"; fail "an SBOM did not reach the mirror"; }
grep -q "pulling $SITE/notes-audit@" "$WORK/audit-site.log" || { cat "$WORK/audit-site.log"; fail "the scanner was not pulled from the mirror"; }

step "uninstall --json of the mirror's install: done, no release left"
project=$(project)
"${OPERATOR[@]}" "$D/notes-stow" uninstall --dir "$D" --data --yes --json >"$WORK/uninstall.json" 2>"$WORK/uninstall.log" ||
	{ cat "$WORK/uninstall.log" "$WORK/uninstall.json"; fail "uninstall --json"; }
result "$WORK/uninstall.json" "done"
[[ -z $(docker ps -aq --filter "label=com.docker.compose.project=$project") ]] || fail "uninstall left the stack's containers"
[[ ! -e $D.registry-login.json ]] || fail "uninstall --data left the install's login"
D=$D1 APP_PORT=$APP1 API_PORT=$API1

step "--offline from archives of the classic image store's format: images no registry digest names, under a registry that does not exist; another image under a tag is refused"
AWAY=stowage-e2e-$RUN.invalid/notes
CLEANUP+=("docker images --format '{{.Repository}}:{{.Tag}}' | grep -F '$AWAY/' | xargs -r docker rmi >/dev/null 2>&1")
loaded=0 renamed=0
while read -r ref; do
	k=${ref#"$REG/notes/"} k=${k%@*}
	docker tag "$ref" "$AWAY/$k:3.0.0"
	docker save --platform linux/amd64 -o "$WORK/$k.tar" "$AWAY/$k:3.0.0" || fail "docker save $k"
	docker rmi "$AWAY/$k:3.0.0" >/dev/null
	# What a classic store's save lacks: without them, the load makes a manifest of its own.
	tar --delete -f "$WORK/$k.tar" index.json oci-layout
	docker load -q -i "$WORK/$k.tar" >/dev/null || fail "docker load $k"
	rm "$WORK/$k.tar"
	loaded=$((loaded + 1))
	[[ $(docker image inspect -f '{{.Id}}' "$AWAY/$k:3.0.0") == "$(docker image inspect -f '{{.Id}}' "$ref")" ]] || renamed=$((renamed + 1))
done < <({
	sed -n "s/^STOWAGE_\(IMAGE_[A-Z_]*\|FRONT_IMAGE\|CHOWN_IMAGE\)='\{0,1\}\([^']*\)'\{0,1\}\$/\2/p" "$D/.env"
	# The backup runner, which .env does not record: the registry names it, as the engine lists one
	# name of an image that has several.
	echo "$REG/notes/notes-backup@$(digest_of notes/notes-backup:3.0.0)"
} | sort -u)
((loaded == 6)) || fail "$loaded images of the release archived, not 6: api, web, postgres, front, chown, backup"
# On a containerd store, every ID is new: without one, this step would prove nothing.
[[ $(docker info --format '{{.DriverStatus}}') != *io.containerd.snapshotter* ]] || ((renamed == loaded)) || fail "$renamed of $loaded loaded images have an ID of their own"
D=$WORK/stowage-e2e-away
CLEANUP+=('D=$WORK/stowage-e2e-away remove_install')
APP_PORT=$(free_port)
API_PORT=$(free_port)
away() { "${OPERATOR[@]}" "$D1/notes-stow" --no-input --offline --dir "$D" --ports "app=$APP_PORT,api=$API_PORT" --set ADMIN_EMAIL=admin@notes.test --registry "$AWAY" >"$WORK/away.log" 2>&1; }
docker tag "$AWAY/notes-api:3.0.0" "$AWAY/notes-api:kept"
docker tag "$AWAY/notes-web:3.0.0" "$AWAY/notes-api:3.0.0"
! away || fail "--offline took the web image under the api's tag"
grep -q "$AWAY/notes-api:3.0.0 is sha256:[0-9a-f]*, not the release's image" "$WORK/away.log" || { cat "$WORK/away.log"; fail "--offline refused for another reason"; }
[[ ! -e $D/.env ]] || fail "a refused --offline left an install"
docker tag "$AWAY/notes-api:kept" "$AWAY/notes-api:3.0.0"
away || { cat "$WORK/away.log"; fail "--offline from the archives"; }
running 3.0.0 3
"${OPERATOR[@]}" "$D/notes-stow" uninstall --dir "$D" --data --yes >"$WORK/away-down.log" 2>&1 || { cat "$WORK/away-down.log"; fail "uninstall of the offline install"; }
D=$D1 APP_PORT=$APP1 API_PORT=$API1

printf '\nPASS\n'
