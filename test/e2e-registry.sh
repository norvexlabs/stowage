#!/usr/bin/env bash
# End-to-end test of the publisher against a real registry: zot with htpasswd accounts and
# per-repository access control (the reference setup of docs/DESIGN.md § 5.2), and real image
# builds with the local Docker engine. Needs Docker and network access (base images).
#
#   make e2e        (builds ./bin/stowage first)
#
# Walks examples/minimal, signed with a cosign key, through: ship a mutable channel twice (the
# second run changes nothing), verify (and refuse a key the release was not signed with), promote
# to the immutable channel, the bootstrap one-liner on the installer image :latest, the access
# rules (anonymous refused, the pull account reads but cannot write), a refused rewrite under an
# immutable tag, yank, releases, resolve, prune. The Helm chart is pulled with the pull account and
# rendered by helm, its images by digest. The front is built from Stowage's recipe and published with
# the images. It also checks zot's API keys work with htpasswd logins
# alone.
set -euo pipefail

# A small multi-platform image stands in for the example's postgres: mirroring copies every platform.
PINNED=busybox:1.37@sha256:5b0da975d434fb4475a57a353c505122dffbe8b066b7414a3a4391e20bc41028
# The publisher's suite builds the recipes as a release does by default: fresh, never from the
# cache (the other suites take them from it for the day; see lib.sh).
export STOWAGE_RECIPE_CACHE=fresh
. "$(dirname "$0")/lib.sh"

step "start zot, which takes OCI manifests alone (no docker2s2): every image Stowage publishes is one"
ZOT_COMPAT='' start_zot
CLEANUP+=('remove_registry_images') # the installer and front images the suite pulls
grep -q '"compat": \[\]' "$WORK/zot/config.json" || fail "zot takes Docker manifests"

step "project"
new_project "$PINNED"

step "ship beta (builds)"
"${S[@]}" ship --channel beta >"$WORK/ship1.out" 2>"$WORK/ship1.log" || { cat "$WORK/ship1.log"; fail "ship"; }
grep -q 'image api: build' "$WORK/ship1.log" || fail "api was not built"
grep -q 'image postgres: mirror' "$WORK/ship1.log" || fail "postgres was not mirrored"
grep -q 'image front: build' "$WORK/ship1.log" || fail "the front was not built"
grep -q 'installer: push' "$WORK/ship1.log" || fail "the installer was not pushed"
grep -q 'chart: tag .* → charts/notes-beta:0.1.0' "$WORK/ship1.log" || fail "the chart was not pushed"
[[ $(grep -c '^signed ' "$WORK/ship1.log") == 14 ]] || { cat "$WORK/ship1.log"; fail "want 14 signatures (3 images, the front, the backup runner, the volume helper, the scanner, the chart, the installer's index and its 4 images, the release manifest)"; }
grep -q 'image audit: build' "$WORK/ship1.log" || fail "the scanner was not built"
[[ $(grep -c '^attested the SBOM of ' "$WORK/ship1.log") == 12 ]] || { cat "$WORK/ship1.log"; fail "want 12 SBOMs (the 7 images, the installer's 4 images, its index carrying its linux/amd64 image's)"; }

step "ship beta again (nothing changes)"
"${S[@]}" ship --channel beta 2>"$WORK/ship2.log" || { cat "$WORK/ship2.log"; fail "ship"; }
cat "$WORK/ship2.log"
! grep -qE 'image [a-z]+: (build|mirror|tag )|installer[: ]|chart: |published \(seq|^signed |^attested ' "$WORK/ship2.log" || fail "a second ship wrote something"
grep -q 'release beta-1.0.0 unchanged' "$WORK/ship2.log" || fail "release not reported unchanged"

step "no pull account, and the registry refuses anonymous reads: ship stops before it builds"
if "${S[@]}" --test-pull none ship --channel beta 2>"$WORK/private.log"; then fail "ship published what an install cannot read"; fi
grep -q "every install reads $REG/notes anonymously, and .*$REG/notes/notes-api.* refuse an anonymous read" "$WORK/private.log" ||
	{ cat "$WORK/private.log"; fail "the refusal does not name the private repositories"; }
! grep -qE 'image [a-z]+: (build|mirror)' "$WORK/private.log" || fail "ship built before it refused"

step "audit: every SBOM attested by the release key, scanned (the database given), and checked by hand with cosign"
grype_db
env -u STOWAGE_PUSH_TOKEN "${S[@]}" audit --channel beta --db "$GRYPE_DB" --json >"$WORK/audit.json" 2>"$WORK/audit.log" ||
	{ cat "$WORK/audit.log" "$WORK/audit.json"; fail "audit"; }
[[ $(jq '.subjects | length' "$WORK/audit.json") == 11 && $(jq '[.subjects[] | select(.error)] | length' "$WORK/audit.json") == 0 ]] ||
	{ cat "$WORK/audit.json"; fail "not every artifact was audited"; }
[[ $(jq -c '[.subjects[] | select(.name == "installer") | .platform]' "$WORK/audit.json") == '[null,"linux/arm64","darwin/amd64","darwin/arm64"]' ]] ||
	{ cat "$WORK/audit.json"; fail "the installer's images are not each audited"; }
[[ $(jq -r '.subjects[] | select(.name == "postgres") | .findings | type' "$WORK/audit.json") == array ]] && jq -e '.db_built | type == "string"' "$WORK/audit.json" >/dev/null ||
	fail "the audit's report lacks the scan"
api=$(jq -r '.subjects[] | select(.name == "api") | .digest' "$WORK/audit.json")
# cosign reads with the pull account, from a Docker config of its own under $WORK.
mkdir -p "$WORK/pull-config"
printf '{"auths":{"%s":{"auth":"%s"}}}\n' "$REG" "$(printf 'pull:%s' "$PULL_TOKEN" | base64 -w0)" >"$WORK/pull-config/config.json"
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE_COSIGN" verify-attestation --key "$P/keys/release.pub" --signature-digest-algorithm sha384 --type spdxjson --insecure-ignore-tlog=true --allow-http-registry "$REG/notes/notes-api@$api" 2>"$WORK/verify-attestation.log" |
	jq -r .payload | base64 -d | jq -e '.predicateType == "https://spdx.dev/Document" and (.predicate.spdxVersion | startswith("SPDX-"))' >/dev/null ||
	{ tail -5 "$WORK/verify-attestation.log"; fail "cosign verify-attestation does not read the api's SBOM"; }
# The check ship printed, run as given (but for the plain-HTTP registry): the P-384 key's hash named.
hint=$(sed -n 's/^Check the installer: cosign //p' "$WORK/ship1.out")
[[ $hint == "verify --key $P/keys/release.pub --signature-digest-algorithm sha384 --insecure-ignore-tlog=true $REG/notes/notes-installer@sha256:"* ]] ||
	{ cat "$WORK/ship1.out"; fail "ship's installer check does not name the P-384 key's hash"; }
read -ra hint <<<"$hint"
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE_COSIGN" "${hint[@]}" --allow-http-registry >/dev/null 2>"$WORK/verify-hint.log" ||
	{ tail -5 "$WORK/verify-hint.log"; fail "ship's installer check fails as printed"; }
# Negative control: the api's SBOM deleted (its signature kept), the audit names it not audited;
# promote, below, makes it again.
att=""
for ref in $(curl -sf -u "publisher:$STOWAGE_PUSH_TOKEN" "http://$REG/v2/notes/notes-api/referrers/$api" | jq -r '.manifests[].digest'); do
	layer=$(curl -sf -u "publisher:$STOWAGE_PUSH_TOKEN" -H 'Accept: application/vnd.oci.image.manifest.v1+json' "http://$REG/v2/notes/notes-api/manifests/$ref" | jq -r '.layers[0].digest // empty' 2>/dev/null) || continue
	pt=$(curl -sfL -u "publisher:$STOWAGE_PUSH_TOKEN" "http://$REG/v2/notes/notes-api/blobs/$layer" | jq -r '.dsseEnvelope.payload // empty | @base64d | fromjson | .predicateType' 2>/dev/null || true)
	[[ $pt == https://spdx.dev/Document ]] && att=$ref
done
[[ -n $att ]] || fail "the api's SBOM attestation is not among its referrers"
curl -sf -u "publisher:$STOWAGE_PUSH_TOKEN" -X DELETE "http://$REG/v2/notes/notes-api/manifests/$att" || fail "deleting the api's SBOM"
if env -u STOWAGE_PUSH_TOKEN "${S[@]}" audit --channel beta --db "$GRYPE_DB" >"$WORK/audit-lost.txt" 2>"$WORK/audit-lost.log"; then fail "audit passed with the api's SBOM gone"; fi
grep -q 'audit: not audited: api$' "$WORK/audit-lost.log" && grep -q '^  api: not audited: .*no https://spdx.dev/Document attestation by a trusted key' "$WORK/audit-lost.txt" &&
	grep -Eq '^([0-9]+ findings? and )?1 artifact not audited needs? your attention\.$' "$WORK/audit-lost.txt" ||
	{ cat "$WORK/audit-lost.txt" "$WORK/audit-lost.log"; fail "the audit does not name the api's SBOM gone"; }

step "verify, promote, verify"
# Read-only: with the pull account only (zot grants it read, nothing else).
env -u STOWAGE_PUSH_TOKEN "${S[@]}" verify --channel beta
# Negative control: the same release against a key it was not signed with.
cp "$P/keys/release.pub" "$WORK/release.pub.saved"
cp "$WORK/other/other.pub" "$P/keys/release.pub"
if env -u STOWAGE_PUSH_TOKEN "${S[@]}" verify --channel beta 2>"$WORK/badkey.log"; then fail "verify accepted a release signed with another key"; fi
grep -q 'no signature by a trusted key' "$WORK/badkey.log" || { cat "$WORK/badkey.log"; fail "wrong-key refusal"; }
cp "$WORK/release.pub.saved" "$P/keys/release.pub"
"${S[@]}" promote 1.0.0 --from beta --to stable 2>"$WORK/promote.log" || { cat "$WORK/promote.log"; fail "promote"; }
grep -q "^attested the SBOM of $REG/notes/notes-api@$api" "$WORK/promote.log" || { cat "$WORK/promote.log"; fail "promote did not make the api's lost SBOM again"; }
! grep -qE 'image [a-z]+: (build|mirror)' "$WORK/promote.log" || fail "promote rebuilt or re-mirrored"
"${S[@]}" verify --channel stable
grep -q 'installer :latest → 1.0.0' "$WORK/promote.log" || { cat "$WORK/promote.log"; fail "the installer :latest did not move with stable"; }

step "resolve: a version to its installer's digest, signature checked, from the registry alone"
want=$(env -u STOWAGE_PUSH_TOKEN "${S[@]}" verify 1.0.0 --channel stable --json | jq -r '.manifest.artifacts.installer')
[[ $want == sha256:* ]] || fail "verify --json names no installer"
keyid=sha256:$(openssl pkey -pubin -in "$P/keys/release.pub" -outform DER | sha256sum | cut -d' ' -f1)
# No -C: run from $WORK, no project read.
(cd "$WORK" && DOCKER_CONFIG=$WORK/pull-config "$STOWAGE" resolve "$REG/notes/notes-installer" 1.0.0 --channel stable \
	--key "$P/keys/release.pub" --json) >"$WORK/resolve.json" 2>"$WORK/resolve.log" || { cat "$WORK/resolve.log"; fail "resolve"; }
jq -e --arg i "$REG/notes/notes-installer@$want" --arg k "$keyid" \
	'.format == 2 and .name == "notes" and .release == {version: "1.0.0", revision: 1} and .channel == "stable"
	 and .installer == $i and .signed_by == $k and .yanked == false and (.stowage_version | length > 0)' \
	"$WORK/resolve.json" >/dev/null || { cat "$WORK/resolve.json"; fail "resolve's object"; }
# Of two keys, the one that signed is named.
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE" resolve "$REG/notes/notes-installer" 1.0.0 --channel stable \
	--key "$WORK/other/other.pub" --key "$P/keys/release.pub" --json | jq -e --arg k "$keyid" '.signed_by == $k' >/dev/null ||
	fail "resolve with two keys does not name the one that signed"
# Another key alone: refused, exit 3.
set +e
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE" resolve "$REG/notes/notes-installer" 1.0.0 --channel stable \
	--key "$WORK/other/other.pub" --json >"$WORK/resolve-other.json" 2>"$WORK/resolve-other.log"
rc=$?
set -e
[[ $rc == 3 && ! -s $WORK/resolve-other.json ]] && grep -q 'is not signed by a key given (--key)' "$WORK/resolve-other.log" ||
	{ cat "$WORK/resolve-other.log"; fail "resolve with another key: exit $rc, not a refusal"; }
# On beta and stable, without --channel: refused, naming both.
set +e
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE" resolve "$REG/notes/notes-installer" 1.0.0 --key "$P/keys/release.pub" 2>"$WORK/resolve-two.log" >/dev/null
rc=$?
set -e
[[ $rc == 3 ]] && grep -q 'add --channel, one of beta, stable' "$WORK/resolve-two.log" ||
	{ cat "$WORK/resolve-two.log"; fail "resolve of a version on two channels: exit $rc"; }

step "bootstrap one-liner (the installer image prints the script; the script runs the installer)"
login_pull
docker run --rm --pull always "$REG/notes/notes-installer:latest" >"$WORK/notes.sh" || fail "docker run of the installer image"
head -1 "$WORK/notes.sh" | drained -q '^#!/bin/sh' || fail "the installer image did not print a script"
(cd "$WORK" && sh notes.sh --help) >"$WORK/help.txt" || { cat "$WORK/help.txt"; fail "the script did not run the installer"; }
grep -q 'Install and manage notes 1.0.0 with Docker' "$WORK/help.txt" || { cat "$WORK/help.txt"; fail "installer help"; }
compgen -G "$WORK/.notes-stow.*" >/dev/null && fail "the script left its extracted installer behind"

step "the installer image: an index of one image per platform, each one file, signed and attested on its own"
INDEX_ACCEPT='Accept: application/vnd.oci.image.index.v1+json'
curl -sf -u "pull:$PULL_TOKEN" -H "$INDEX_ACCEPT" "http://$REG/v2/notes/notes-installer/manifests/1.0.0" >"$WORK/installer-index.json" || fail "reading the installer index"
jq -e '.mediaType == "application/vnd.oci.image.index.v1+json" and [.manifests[] | .platform.os + "/" + .platform.architecture] == ["linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64"]' "$WORK/installer-index.json" >/dev/null ||
	{ cat "$WORK/installer-index.json"; fail "the installer is not an index of linux/amd64, linux/arm64, darwin/amd64, darwin/arm64"; }
mac=$(jq -r '.manifests[3].digest' "$WORK/installer-index.json")
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE_COSIGN" verify --key "$P/keys/release.pub" --signature-digest-algorithm sha384 --insecure-ignore-tlog=true --allow-http-registry "$REG/notes/notes-installer@$mac" >/dev/null 2>"$WORK/verify-mac.log" ||
	{ tail -5 "$WORK/verify-mac.log"; fail "the darwin/arm64 installer image is not signed on its own"; }
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE_COSIGN" verify-attestation --key "$P/keys/release.pub" --signature-digest-algorithm sha384 --type spdxjson --insecure-ignore-tlog=true --allow-http-registry "$REG/notes/notes-installer@$mac" 2>"$WORK/verify-mac-att.log" |
	jq -r .payload | base64 -d | jq -e '.predicate.spdxVersion | startswith("SPDX-")' >/dev/null ||
	{ tail -5 "$WORK/verify-mac-att.log"; fail "the darwin/arm64 installer image carries no SBOM of its own"; }
curl -sf -u "pull:$PULL_TOKEN" -H 'Accept: application/vnd.oci.image.manifest.v1+json' "http://$REG/v2/notes/notes-installer/manifests/$mac" >"$WORK/installer-mac.json" || fail "reading the darwin/arm64 installer image"
[[ $(jq '.layers | length' "$WORK/installer-mac.json") == 1 ]] || { cat "$WORK/installer-mac.json"; fail "the darwin/arm64 installer image is not one layer"; }
curl -sfL -u "pull:$PULL_TOKEN" "http://$REG/v2/notes/notes-installer/blobs/$(jq -r '.layers[0].digest' "$WORK/installer-mac.json")" >"$WORK/installer-mac.tgz" || fail "reading its layer"
[[ $(tar -tzf "$WORK/installer-mac.tgz") == notes-stow ]] || { tar -tvzf "$WORK/installer-mac.tgz"; fail "the darwin/arm64 installer layer is not one file, notes-stow"; }
tar -xzOf "$WORK/installer-mac.tgz" notes-stow >"$WORK/notes-stow-mac" || fail "extracting notes-stow from the darwin/arm64 layer"
[[ $(od -An -tx1 -N4 "$WORK/notes-stow-mac" | tr -d ' \n') == cffaedfe ]] || fail "the darwin/arm64 notes-stow is no 64-bit Mach-O"
[[ $(tail -c 16 "$WORK/notes-stow-mac") == STOWAGE-PAYLOAD1 ]] || fail "the darwin/arm64 notes-stow carries no payload"
# The front shipped is the pinned Caddy, with the Cloudflare DNS plugin and the layer4 app (an L4
# route's TLS).
docker run --rm --pull always "$REG/notes/notes-front:1.0.0" sh -c 'caddy version; caddy list-modules' >"$WORK/front.txt" 2>&1 || { cat "$WORK/front.txt"; fail "docker run of the front"; }
grep -q '^v2\.11\.9 ' "$WORK/front.txt" && grep -qx 'dns.providers.cloudflare' "$WORK/front.txt" && grep -qx 'layer4.handlers.tls' "$WORK/front.txt" &&
	grep -qx 'layer4.matchers.remote_ip' "$WORK/front.txt" && grep -qx 'layer4.handlers.proxy' "$WORK/front.txt" &&
	grep -qx 'layer4.handlers.close' "$WORK/front.txt" ||
	{ cat "$WORK/front.txt"; fail "the front is not Caddy 2.11.9 with the Cloudflare plugin and the layer4 app"; }

step "the chart: pulled with the pull account, rendered by helm with the release's images by digest"
mkdir -p "$WORK/chart"
helm pull "oci://$REG/notes/charts/notes-stable" --version 0.1.0 --plain-http --registry-config "$DOCKER_CONFIG/config.json" -d "$WORK/chart" >/dev/null || fail "helm pull of the stable chart"
tgz=$(compgen -G "$WORK/chart/*.tgz") || fail "helm pull wrote no archive"
helm show chart "$tgz" >"$WORK/chart.txt"
grep -qx 'name: notes' "$WORK/chart.txt" && grep -qx 'appVersion: 1.0.0' "$WORK/chart.txt" && grep -qx 'version: 0.1.0' "$WORK/chart.txt" || { cat "$WORK/chart.txt"; fail "chart metadata"; }
helm template notes "$tgz" >"$WORK/rendered.yaml" || fail "helm template"
web=$(digest_of notes/notes-web:1.0.0)
[[ -n $web ]] || fail "no digest for notes-web:1.0.0"
grep -q "image: $REG/notes/notes-web@$web\$" "$WORK/rendered.yaml" || { cat "$WORK/rendered.yaml"; fail "the rendered chart does not run notes-web@$web"; }
unset DOCKER_CONFIG

step "access rules"
ACCEPT='Accept: application/vnd.oci.image.manifest.v1+json'
expect_code 401 -H "$ACCEPT" "http://$REG/v2/notes/notes-api/manifests/1.0.0"
expect_code 200 -u "pull:$PULL_TOKEN" -H "$ACCEPT" "http://$REG/v2/notes/notes-api/manifests/1.0.0"
expect_code 401 -H "$ACCEPT" "http://$REG/v2/notes/charts/notes-stable/manifests/0.1.0"
expect_code 403 -u "pull:$PULL_TOKEN" -X POST "http://$REG/v2/notes/notes-api/blobs/uploads/"
expect_code 403 -u "pull:$PULL_TOKEN" -X DELETE "http://$REG/v2/notes/notes-api/manifests/1.0.0"

step "an immutable tag refuses new inputs"
echo '<!-- changed -->' >>"$P/web/index.html"
if "${S[@]}" ship --channel stable 2>"$WORK/refused.log"; then fail "stable accepted new inputs under 1.0.0"; fi
grep -q -- '--revision 2' "$WORK/refused.log" || { cat "$WORK/refused.log"; fail "refusal does not name --revision 2"; }

step "yank"
"${S[@]}" yank 1.0.0 --channel stable --reason "e2e" 2>"$WORK/yank.log" || { cat "$WORK/yank.log"; fail "yank"; }
grep -q '^signed .*notes-release@' "$WORK/yank.log" || { cat "$WORK/yank.log"; fail "the yanked manifest was not signed"; }
set +e
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE" resolve "$REG/notes/notes-installer" 1.0.0 --channel stable \
	--key "$P/keys/release.pub" --json >"$WORK/resolve-yanked.json" 2>"$WORK/resolve-yanked.log"
rc=$?
set -e
[[ $rc == 3 && ! -s $WORK/resolve-yanked.json ]] && grep -q 'is yanked on stable: e2e' "$WORK/resolve-yanked.log" ||
	{ cat "$WORK/resolve-yanked.log"; fail "resolve of a yanked release: exit $rc, not a refusal"; }
DOCKER_CONFIG=$WORK/pull-config "$STOWAGE" resolve "$REG/notes/notes-installer" 1.0.0 --channel stable \
	--key "$P/keys/release.pub" --allow-yanked --json | jq -e '.yanked == true' >/dev/null ||
	fail "resolve --allow-yanked does not resolve the yanked release"
env -u STOWAGE_PUSH_TOKEN "${S[@]}" verify 1.0.0 --channel stable >/dev/null
if "${S[@]}" verify --channel stable 2>/dev/null; then fail "stable still has a pointer after yanking its only release"; fi
expect_code 404 -u "pull:$PULL_TOKEN" -H "$INDEX_ACCEPT" "http://$REG/v2/notes/notes-installer/manifests/latest"
"${S[@]}" releases | tee "$WORK/releases.txt"
grep -qE '^stable +1\.0\.0 .* e2e$' "$WORK/releases.txt" || fail "yank not listed"

step "prune beta (tag deletion keeps the stable tag on the same digest)"
[[ $("${S[@]}" prune --channel beta 1.0.0) == beta-1.0.0 ]] || fail "prune output"
expect_code 404 -u "pull:$PULL_TOKEN" -H "$ACCEPT" "http://$REG/v2/notes/notes-api/manifests/beta-1.0.0"
expect_code 404 -u "pull:$PULL_TOKEN" -H "$INDEX_ACCEPT" "http://$REG/v2/notes/notes-installer/manifests/beta-1.0.0"
expect_code 404 -u "pull:$PULL_TOKEN" -H "$ACCEPT" "http://$REG/v2/notes/notes-front/manifests/beta-1.0.0"
expect_code 404 -u "pull:$PULL_TOKEN" -H "$ACCEPT" "http://$REG/v2/notes/charts/notes-beta/manifests/0.1.0"
expect_code 200 -u "pull:$PULL_TOKEN" -H "$ACCEPT" "http://$REG/v2/notes/notes-api/manifests/1.0.0"

step "zot API keys with htpasswd logins (docs/DESIGN.md § 5.2 relies on it)"
resp=$(curl -s -u "publisher:$STOWAGE_PUSH_TOKEN" -H 'Content-Type: application/json' \
	-d '{"label":"e2e","scopes":["notes/**"]}' "http://$REG/zot/auth/apikey" || true)
key=$(printf '%s' "$resp" | python3 -c 'import json,sys
try: print(json.load(sys.stdin).get("apiKey",""))
except Exception: print("")')
if [[ -n $key ]] && [[ $(curl -s -o /dev/null -w '%{http_code}' -u "publisher:$key" "http://$REG/v2/notes/notes-api/tags/list") == 200 ]]; then
	echo "zot API keys: work with htpasswd logins (no OpenID needed)"
else
	fail "zot API keys: not usable with htpasswd alone ($resp)"
fi

step "the audit gate: a finding the policy refuses stops the ship before stable moves; an override publishes it, recorded"
# Every finding counts (no fix included): the gate refuses whatever grype's database holds today.
# The spec names a signing key of its own (lint reads the spec; the run is signed with --test-key,
# which a test release refuses to be the project's).
cp "$WORK/other/other.key" "$WORK/other/other.pub" "$P/keys/"
printf 'signing: [{ provider: cosign-key, keys: [keys/other.key], public_keys: [keys/other.pub] }]\naudit: { fail_on: negligible, fixable_only: false }\n' >>"$P/stowage.yaml"
if "${S[@]}" ship --channel stable --revision 2 --audit-db "$GRYPE_DB" 2>"$WORK/gate.log"; then fail "ship published past the audit gate"; fi
grep -q 'no channel moves to it: fix them and ship again' "$WORK/gate.log" || { tail -20 "$WORK/gate.log"; fail "the gate's refusal"; }
grep -q "^  the project's: fixable " "$WORK/gate.log" && grep -q "^  Stowage's: fixable " "$WORK/gate.log" || { tail -20 "$WORK/gate.log"; fail "the refused findings are not printed by owner"; }
if env -u STOWAGE_PUSH_TOKEN "${S[@]}" verify --channel stable 2>/dev/null; then fail "stable points at a release the gate refused"; fi
STOWAGE_AUDIT_DB=$GRYPE_DB "${S[@]}" ship --channel stable --revision 2 --audit-override "e2e: accepted" 2>"$WORK/gate-override.log" >/dev/null ||
	{ tail -20 "$WORK/gate-override.log"; fail "ship with --audit-override"; }
grep -q 'published past its gate' "$WORK/gate-override.log" || { tail -20 "$WORK/gate-override.log"; fail "the override is not logged"; }
env -u STOWAGE_PUSH_TOKEN "${S[@]}" verify --channel stable >"$WORK/gate-verify.txt" || { cat "$WORK/gate-verify.txt"; fail "verify after the override"; }
grep -qx 'published past its audit gate: e2e: accepted' "$WORK/gate-verify.txt" || { cat "$WORK/gate-verify.txt"; fail "the override is not recorded on the release"; }

step "the gate record: a release carries the gate it passed, which both audits read (--fail-on gate)"
# Revision 1 was published before the project declared audit: it records no gate, and --fail-on
# gate is refused (exit 3) before any scan.
set +e
env -u STOWAGE_PUSH_TOKEN "${S[@]}" audit 1.0.0 --channel stable --revision 1 --db "$GRYPE_DB" --fail-on gate >"$WORK/gate-r1.txt" 2>"$WORK/gate-r1.log"
rc=$?
set -e
[[ $rc == 3 ]] && grep -q 'records no audit gate' "$WORK/gate-r1.log" && grep -q 'to go on: give a severity instead: --fail-on high' "$WORK/gate-r1.log" && [[ ! -s $WORK/gate-r1.txt ]] ||
	{ cat "$WORK/gate-r1.txt" "$WORK/gate-r1.log"; fail "--fail-on gate on a release with no record: exit $rc"; }
# Revision 2, published past its gate, records the override: --fail-on gate fails, and says so
# (--all: every finding, then the totals).
if env -u STOWAGE_PUSH_TOKEN "${S[@]}" audit 1.0.0 --channel stable --revision 2 --db "$GRYPE_DB" --fail-on gate --all >"$WORK/gate-r2.txt" 2>"$WORK/gate-r2.log"; then
	fail "--fail-on gate passed a release published past its gate"
fi
grep -qx "the release's audit gate, run now (--fail-on gate): refuses negligible, low, medium, high or critical findings; published past it: e2e: accepted; fails (exit 1)" "$WORK/gate-r2.txt" &&
	grep -Eq '^[0-9]+ artifacts, vulnerabilities: ' "$WORK/gate-r2.txt" ||
	{ cat "$WORK/gate-r2.txt" "$WORK/gate-r2.log"; fail "the audit --all does not print the recorded gate and every finding"; }
# An allowance for each finding the gate refused (a disk's are its bundle's, under os), until a
# month from now: revision 3 passes its gate under them, and records them.
env -u STOWAGE_PUSH_TOKEN "${S[@]}" audit 1.0.0 --channel stable --revision 2 --db "$GRYPE_DB" --json >"$WORK/gate-r2.json" 2>>"$WORK/gate-r2.log" ||
	{ cat "$WORK/gate-r2.log"; fail "audit --json of revision 2"; }
jq -r --arg until "$(date -u -d '+30 days' +%F)" '[.subjects[] | (if (.name | startswith("disk-")) then "os" else .name end) as $a
	| .findings[] | select(.severity != "unknown" and .vex.status != "not_affected") | {id, a: $a, package, path: (.path // "")}] | unique | .[]
	| "- { id: \(.id | @json), artifact: \(.a | @json), package: \(.package | @json)\(if .path == "" then "" else ", path: \(.path | @json)" end), reason: \"e2e: the gate record\", expires: \($until) }"' \
	"$WORK/gate-r2.json" >"$P/audit-allow.yaml"
[[ -s $P/audit-allow.yaml ]] || { cat "$WORK/gate-r2.json"; fail "revision 2 refused no finding to accept"; }
sed -i 's/^audit: { fail_on: negligible, fixable_only: false }$/audit: { fail_on: negligible, fixable_only: false, allow: audit-allow.yaml }/' "$P/stowage.yaml"
grep -q 'allow: audit-allow.yaml }$' "$P/stowage.yaml" || fail "the spec does not name the allow file"
"${S[@]}" ship --channel stable --revision 3 --audit-db "$GRYPE_DB" 2>"$WORK/gate-r3.log" >/dev/null || { tail -30 "$WORK/gate-r3.log"; fail "ship of revision 3 under the allowances"; }
grep -q "attested the audit gate's record of" "$WORK/gate-r3.log" || { tail -20 "$WORK/gate-r3.log"; fail "the gate record is not attested"; }
env -u STOWAGE_PUSH_TOKEN "${S[@]}" audit --channel stable --db "$GRYPE_DB" --fail-on gate --json >"$WORK/gate-r3.json" 2>"$WORK/gate-r3a.log" ||
	{ cat "$WORK/gate-r3a.log"; jq -c '.subjects[].findings[] | select(.accepted == null)' "$WORK/gate-r3.json"; fail "--fail-on gate on the release that passed its gate"; }
jq -e '.revision == 3 and .gate.fail_on == "negligible" and .gate.fixable_only == false and .gate.override == null
	and ([.subjects[].findings[] | select(.accepted.reason == "e2e: the gate record")] | length > 0)' "$WORK/gate-r3.json" >/dev/null ||
	{ cat "$WORK/gate-r3.json"; fail "the audit does not mark the findings the gate accepted"; }
# The release's own installer (linux/amd64, out of its index) reads the same record.
tag=$(jq -r .tag "$WORK/gate-r3.json")
curl -sf -u "pull:$PULL_TOKEN" -H "$INDEX_ACCEPT" "http://$REG/v2/notes/notes-installer/manifests/$tag" >"$WORK/gate-index.json" || fail "reading the installer index of $tag"
curl -sf -u "pull:$PULL_TOKEN" -H 'Accept: application/vnd.oci.image.manifest.v1+json' "http://$REG/v2/notes/notes-installer/manifests/$(jq -r '.manifests[0].digest' "$WORK/gate-index.json")" >"$WORK/gate-amd.json" ||
	fail "reading the linux/amd64 installer image"
curl -sfL -u "pull:$PULL_TOKEN" "http://$REG/v2/notes/notes-installer/blobs/$(jq -r '.layers[0].digest' "$WORK/gate-amd.json")" >"$WORK/gate-amd.tgz" || fail "reading its layer"
tar -xzOf "$WORK/gate-amd.tgz" notes-stow >"$WORK/gate-stow" || fail "extracting the linux/amd64 notes-stow"
chmod +x "$WORK/gate-stow"
mkdir -p "$WORK/gate-op"
scanner_fresh "$REG/notes"
(cd "$WORK/gate-op" && "$WORK/gate-stow" audit --db "$GRYPE_DB" --fail-on gate --json) >"$WORK/gate-stow.json" 2>"$WORK/gate-stow.log" ||
	{ cat "$WORK/gate-stow.log"; fail "the release's installer: --fail-on gate"; }
jq -e '.revision == 3 and .gate.fail_on == "negligible" and ([.subjects[].findings[] | select(.accepted)] | length > 0)' "$WORK/gate-stow.json" >/dev/null ||
	{ cat "$WORK/gate-stow.json"; fail "the release's installer does not mark the findings the gate accepted"; }

printf '\nPASS\n'
