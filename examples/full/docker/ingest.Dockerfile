FROM python:3.13-alpine@sha256:8451adc2cf05f2fb0c76ef80e3a9f9b6866b1d20137f6d39e9dc955c41cb7f56
# The image runs Python's standard library alone: pip, and the packages it vendors, are removed.
RUN python -m pip uninstall -y -q pip && rm -rf /usr/local/lib/python3.13/ensurepip
COPY server/atlas-server /usr/local/bin/atlas-server
# A new named volume takes this directory's owner.
RUN mkdir -p /var/spool/atlas && chown 65532:65532 /var/spool/atlas
USER 65532
EXPOSE 8080
CMD ["atlas-server", "ingest"]
