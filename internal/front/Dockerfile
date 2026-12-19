# The front every Docker install runs: Caddy with the Cloudflare DNS plugin, which the
# dns-cloudflare TLS mode needs, and the layer4 app (caddy-l4, by its tagged release, which has
# none for each Caddy release: one built against a Caddy no newer than this), which terminates TLS
# on an L4 route. `stowage ship` builds it for each project, for linux/amd64, and publishes it next
# to the project's images; this file's bytes are its inputs. Every base is pinned by digest, and
# Caddy, the plugins and the modules raised past a published vulnerability by version.
# Never Caddy 2.11.6: it cuts the response to any request that carries a body at 60 s.
# Caddy is cross-compiled on the publisher's own platform, never under emulation.
FROM --platform=$BUILDPLATFORM caddy:2.11.9-builder@sha256:409a9e515de42fb07fda78ac23b0c37f75d6a039858c399cad3de5c1c97eeeeb AS builder
ARG TARGETOS TARGETARCH
# The builder's tag names no Go: its Go is checked, the one the other recipes' bases name.
RUN go version | awk '$3 != "go1.27.5" { print "the Caddy builder has " $3 ", not go1.27.5: pin a builder digest built with it"; bad = 1 } END { exit bad }'
# Built with xcaddy's default flags but -s, which strips the symbol table govulncheck tells the
# code Caddy links by (a stripped binary is judged affected by every vulnerability of its modules);
# its tags are kept, checked below.
RUN XCADDY_GO_BUILD_FLAGS="-ldflags '-w' -trimpath -tags nobadger,nomysql,nopgx" GOOS=$TARGETOS GOARCH=$TARGETARCH xcaddy build v2.11.9 --with github.com/caddy-dns/cloudflare@v0.2.4 --with github.com/mholt/caddy-l4@v0.1.2 \
      --replace golang.org/x/net=golang.org/x/net@v0.65.0 --replace github.com/go-jose/go-jose/v4=github.com/go-jose/go-jose/v4@v4.1.7 \
      --replace github.com/klauspost/compress=github.com/klauspost/compress@v1.20.2 --replace github.com/go-chi/chi/v5=github.com/go-chi/chi/v5@v5.5.0 \
      --replace go.opentelemetry.io/otel/sdk/log=go.opentelemetry.io/otel/sdk/log@v1.47.0
RUN go tool nm /usr/bin/caddy > /dev/null || { echo "caddy has no symbol table: govulncheck cannot judge it" >&2; exit 1; }; \
    go version -m /usr/bin/caddy | grep -q -- '-tags=nobadger,nomysql,nopgx' || { echo "caddy is built without xcaddy's tags (nobadger,nomysql,nopgx)" >&2; exit 1; }
# A --replace raises a module past what Caddy requires, never lowers it: one Caddy now requires at
# or past its version is dropped, as it holds Caddy back (go version -m: a `dep` line's version is
# what the build asked for, the `=>` line under it the replacement's).
RUN go version -m /usr/bin/caddy | awk 'function n(v, i) { sub(/^v/, "", v); split(v, p, /[.+-]/); return p[i] + 0 } \
      function ge(a, b,  i) { for (i = 1; i <= 3; i++) if (n(a, i) != n(b, i)) return n(a, i) > n(b, i); return 1 } \
      $1 == "dep" { m = $2; v = $3; next } \
      $1 == "=>" && $2 == m && ge(v, $3) { print "Caddy requires " m " " v ": drop the --replace of " m " (" $3 ")"; bad = 1 } \
      END { exit bad }'

# Caddy's image less what the front never runs (curl and its libraries, the capability tools: the
# front runs as its own user with no capability, and binds 80 and 443 as its network namespace lets
# any user), zlib past CVE-2026-4738, OpenSSL (libssl3, libcrypto3) past CVE-2026-107496, -88823,
# -95691, -95692, -107493, -107494, -121482, -124709 and -84786, and BusyBox (busybox,
# busybox-binsh, ssl_client) past CVE-2026-140044, CVE-2026-38753, CVE-2026-38754,
# CVE-2026-38755, CVE-2026-124747 and CVE-2025-60876, which the pinned base does not carry. Its data and
# configuration directories are that user's (65532, the installer's FrontUID), so a volume made
# on them is too; the binary carries no file capability.
FROM caddy:2.11.9-alpine@sha256:003a97808e781aa9f7e75cc2f43d34d461099031faf5e20faefb9f61126836f0 AS image
COPY --from=builder /usr/bin/caddy /usr/bin/caddy
# No file capability on the binary (the base sets cap_net_bind_service, which the bounding set of a
# front with every capability dropped cannot grant, so the kernel would refuse its exec): taken off
# and checked with the base's own tools, before they go.
RUN setcap -r /usr/bin/caddy 2>/dev/null || true; caps="$(getcap /usr/bin/caddy)" && [ -z "$caps" ] && \
    apk del --no-cache curl libcap libcap-utils && apk add --no-cache 'zlib>=1.4' 'libssl3>=3.5.10-r0' 'libcrypto3>=3.5.10-r0' 'busybox>=1.37.0-r35' 'busybox-binsh>=1.37.0-r35' 'ssl_client>=1.37.0-r35'
RUN mkdir -p /data /config && chown -R 65532:65532 /data /config
RUN caddy version | grep -q '^v2\.11\.9 ' && caddy list-modules | grep -qx 'dns.providers.cloudflare' && \
    caddy list-modules | grep -qx 'layer4.handlers.tls' && caddy list-modules | grep -qx 'layer4.matchers.remote_ip' && ! command -v curl
