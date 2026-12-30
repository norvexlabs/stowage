# The runner of the VM's backups: rclone, which uploads the encrypted dump the host daemon streams
# to it, lists the destination and prunes it, in a shell script. `stowage ship` builds it for each
# project with a pg-age-rclone backup and a kairos shape, publishes it next to the project's
# images, and the OS bundle preloads it; this file's bytes are its inputs. rclone is built from its
# release's source with the Go toolchain, its modules as the release pins them (the checksum
# database checks every module; a module raised past a published vulnerability is pinned here by
# version until a release carries it), onto Alpine as its pinned base is (its CA certificates; no
# FUSE: the runner mounts nothing), BusyBox (busybox, busybox-binsh, ssl_client) raised past
# CVE-2026-38753, CVE-2026-38755, CVE-2026-124747 and CVE-2025-60876, which the pinned base does not
# carry. Every base is pinned by digest.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:5f45016684b61f62471a0fb44e9f5db16a4583df2cd2897c8e601123415c124d AS builder
ARG TARGETOS TARGETARCH
WORKDIR /build
RUN go mod init build \
 && go get github.com/rclone/rclone@v1.76.1 golang.org/x/net@v0.65.0 \
 && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags '-w -X github.com/rclone/rclone/fs.Version=v1.76.1' -o /rclone github.com/rclone/rclone \
 && { go tool nm /rclone > /dev/null || { echo "rclone has no symbol table: govulncheck cannot judge it" >&2; exit 1; }; }

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS image
RUN apk add --no-cache 'busybox>=1.38.0-r13' 'busybox-binsh>=1.38.0-r13' 'ssl_client>=1.38.0-r13'
COPY --from=builder /rclone /usr/local/bin/rclone
ENV XDG_CONFIG_HOME=/config
WORKDIR /data
ENTRYPOINT ["rclone"]
RUN rclone version | grep -q '^rclone v1\.76\.1$'
