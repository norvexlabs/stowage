# qemu-img, which converts the raw disk into the other formats, and sgdisk, which moves a grown
# disk's backup GPT to its end.
FROM debian:13-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
RUN apt-get update \
    && apt-get install -y --no-install-recommends qemu-utils gdisk \
    && rm -rf /var/lib/apt/lists/*
