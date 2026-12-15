# The database: PostgreSQL 18 as upstream ships it. Its gosu (the entrypoint's user switch) is
# built with an old Go release on purpose, and links none of the vulnerable code the findings of
# that release's standard library name: the release's VEX says so, and the audit gate counts none
# of them.
FROM postgres:18-alpine@sha256:160c9d77c84f677c94b26bd4756374f9e5a482a2d225b727776e4d8ad864bf58
