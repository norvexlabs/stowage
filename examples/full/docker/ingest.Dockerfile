FROM python:3.13-alpine@sha256:b47659d21a60135f52f162f9a9234784dcef99bdbaf6cd57c8486bfd0eddb29d
# The image runs Python's standard library alone: pip, and the packages it vendors, are removed.
RUN python -m pip uninstall -y -q pip && rm -rf /usr/local/lib/python3.13/ensurepip
COPY server/atlas-server /usr/local/bin/atlas-server
# A new named volume takes this directory's owner.
RUN mkdir -p /var/spool/atlas && chown 65532:65532 /var/spool/atlas
USER 65532
EXPOSE 8080
CMD ["atlas-server", "ingest"]
