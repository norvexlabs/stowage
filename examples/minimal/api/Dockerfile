FROM python:3.13-alpine@sha256:1e1f6334529d1fb26a2ef619d7cffb30a7c7d7cc1cc7338ebee283a58d1aeaca
# zlib past CVE-2026-4738, OpenSSL past CVE-2026-107496, -88823, -95691, -95692, -107493, -107494,
# -121482, -124709 and -84786, and BusyBox past CVE-2026-140044, which the pinned base does not
# carry.
RUN apk add --no-cache 'zlib>=1.4' 'libssl3>=3.5.10-r0' 'libcrypto3>=3.5.10-r0' 'busybox>=1.37.0-r32' 'busybox-binsh>=1.37.0-r32' 'ssl_client>=1.37.0-r32'
# The image runs Python's standard library alone: pip, and the packages it vendors, are removed.
RUN python -m pip uninstall -y -q pip && rm -rf /usr/local/lib/python3.13/ensurepip
ARG STOWAGE_PROJECT_VERSION=dev
ENV NOTES_VERSION=${STOWAGE_PROJECT_VERSION}
COPY notes-api /usr/local/bin/notes-api
COPY schema.json /usr/local/share/notes/schema.json
# A new named volume takes this directory's owner.
RUN mkdir -p /data/uploads && chown 1000:1000 /data/uploads
USER 1000
EXPOSE 8000
CMD ["notes-api", "serve"]
