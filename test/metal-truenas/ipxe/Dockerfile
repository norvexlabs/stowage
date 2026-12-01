# The iPXE a netbooted machine of test/e2e-full-vm.sh boots, as a server's firmware or its
# provider runs one: iPXE 2.0.0 for UEFI, made into an ISO the machine's CD-ROM holds, with the
# run's chain script embedded and the run's CA its one trusted root: TRUST= trusts its
# fingerprint, CERT= embeds the certificate, which the server's chain (its leaf alone) leaves out.
# The image holds the source and a first build; a run links its own ISO. Test machinery only.
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
RUN apt-get update && apt-get install -y --no-install-recommends gcc libc6-dev make perl liblzma-dev mtools xorriso openssl isolinux syslinux-common \
    && rm -rf /var/lib/apt/lists/*
ADD --checksum=sha256:9ed6d029be901a0ccc87cb2e5f9c774620f30f84ebdd507c6dd3e1e6229b7bd5 https://github.com/ipxe/ipxe/archive/refs/tags/v2.0.0.tar.gz /ipxe.tar.gz
RUN tar xzf /ipxe.tar.gz -C / && mv /ipxe-2.0.0 /ipxe && rm /ipxe.tar.gz \
    && make -C /ipxe/src -j"$(nproc)" bin-x86_64-efi/ipxe.efi && chmod -R a+rwX /ipxe
WORKDIR /ipxe/src
# Run, as any user, with a directory holding chain.ipxe and ca.pem as /out: it writes /out/ipxe.iso.
CMD ["sh", "-c", "make -j\"$(nproc)\" bin-x86_64-efi/ipxe.iso EMBED=/out/chain.ipxe TRUST=/out/ca.pem CERT=/out/ca.pem && cp bin-x86_64-efi/ipxe.iso /out/ipxe.iso"]
