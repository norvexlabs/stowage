# The vulnerability scanner a signing release carries, which `<short>-stow audit` runs: grype,
# built from its release's source with the Go toolchain and the modules raised past a published
# vulnerability, each pinned by version (the checksum database checks every module), as grype's
# own image is laid out (the static binary and the base's CA certificates, its working directory
# /tmp).
# `stowage ship` builds it for each signing project and publishes it next to the project's images;
# this file's bytes are its inputs. The base is pinned by digest. grype is cross-compiled on the
# publisher's own platform, and its version read from its build information, never run there.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS builder
ARG TARGETOS TARGETARCH
WORKDIR /build
RUN go mod init build \
 && go get github.com/anchore/grype/cmd/grype@v0.121.3 github.com/go-jose/go-jose/v4@v4.1.7 golang.org/x/net@v0.64.0 \
 && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags '-s -w -X main.version=0.121.3' -o /grype github.com/anchore/grype/cmd/grype \
 && go version -m /grype | awk '$1 == "mod" && $2 == "github.com/anchore/grype" && $3 == "v0.121.3" {ok = 1} END {exit !ok}'

FROM scratch AS image
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /grype /grype
WORKDIR /tmp
ENTRYPOINT ["/grype"]
