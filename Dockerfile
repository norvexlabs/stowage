# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
# Every build, test and check runs here: the host needs Docker and nothing else.
#   make check  → target checks   (gofmt, go vet, staticcheck, govulncheck, go test -race)
#   make build  → target bin      (static binaries exported to ./bin: stowage, which embeds the
#                                  stowage-install it ships for each platform installerbin.Platforms
#                                  names (cmd/platforms prints them), gzip-compressed
#                                  with its sha256 and size (internal/installerbin), the linux/amd64
#                                  stowage-install, the
#                                  installer's Docker smoke test, and self-audit, the release's
#                                  vulnerability gate)
#   make image  → target image    (distroless runtime image)
# Every image a build takes is pinned by digest. The Makefile reads the Go image's version and digest
# here, their one place; a digest decides the image whatever the tag says, so the version is checked.
ARG GO_VERSION=1.27.5
ARG GO_DIGEST=sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e

FROM golang:${GO_VERSION}-bookworm@${GO_DIGEST} AS base
ARG GO_VERSION
RUN v="$(go env GOVERSION)"; [ "$v" = "go${GO_VERSION}" ] || { echo "GO_DIGEST is the image of $v, not of go${GO_VERSION}: pin both together" >&2; exit 1; }
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-trimpath
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY . .

FROM base AS checks
# -race needs cgo; everything else builds static.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    unformatted="$(gofmt -l .)"; \
    if [ -n "$unformatted" ]; then echo "gofmt needed:"; echo "$unformatted"; exit 1; fi; \
    go vet ./...; \
    go vet -tags dockersmoke ./internal/install; \
    go tool staticcheck ./...; \
    go tool govulncheck ./...; \
    CGO_ENABLED=1 go test -race -count=1 ./...; \
    touch /checks.ok

FROM base AS build
ARG VERSION=dev
# Every binary is linked with -w (no DWARF) but not -s: the symbol table is what govulncheck tells
# the code a program links by, and a stripped one is judged affected by each vulnerability of its
# modules; `go tool nm` refuses a binary without one.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    set -eu; \
    mkdir -p /out/installers; \
    platforms=$(go run ./internal/installerbin/cmd/platforms); \
    test -n "$platforms"; \
    for platform in $platforms; do \
        os=${platform%/*}; arch=${platform#*/}; \
        GOOS=$os GOARCH=$arch go build -ldflags "-w -buildid= -X main.version=${VERSION}" -o /out/installers/stowage-install-$os-$arch ./cmd/stowage-install; \
        go tool nm /out/installers/stowage-install-$os-$arch > /dev/null; \
        gzip -9 -n -c /out/installers/stowage-install-$os-$arch > internal/installerbin/stowage-install-$os-$arch.gz; \
        sha256sum < /out/installers/stowage-install-$os-$arch | cut -d' ' -f1 > internal/installerbin/stowage-install-$os-$arch.sha256; \
        wc -c < /out/installers/stowage-install-$os-$arch > internal/installerbin/stowage-install-$os-$arch.size; \
    done; \
    cp /out/installers/stowage-install-linux-amd64 /out/stowage-install; \
    go build -tags stowage_installer -ldflags "-w -buildid= -X main.version=${VERSION}" -o /out/stowage ./cmd/stowage; \
    go tool nm /out/stowage > /dev/null; \
    go test -c -tags dockersmoke -o /out/install-smoke.test ./internal/install; \
    go build -o /out/self-audit ./test/selfaudit
# No binary leaves this file without green checks.
COPY --from=checks /checks.ok /out/.checks.ok

FROM scratch AS bin
COPY --from=build /out/stowage /out/stowage-install /out/install-smoke.test /out/self-audit /

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab AS image
COPY --from=build /out/stowage /usr/local/bin/stowage
ENTRYPOINT ["/usr/local/bin/stowage"]
