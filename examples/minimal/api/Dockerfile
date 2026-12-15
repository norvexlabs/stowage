FROM python:3.13-alpine@sha256:b47659d21a60135f52f162f9a9234784dcef99bdbaf6cd57c8486bfd0eddb29d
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
