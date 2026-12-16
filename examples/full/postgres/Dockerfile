# The database: PostgreSQL 18 as upstream ships it. Its gosu (the entrypoint's user switch) is
# built with an old Go release on purpose, and links none of the vulnerable code the findings of
# that release's standard library name: the release's VEX says so, and the audit gate counts none
# of them.
FROM postgres:18-alpine@sha256:5a7b763f3942d5a6fb42d1d966db8b86de69dfb6ebe7a95670231bc110622a9d
