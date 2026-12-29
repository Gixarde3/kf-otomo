#!/bin/sh
# Patroni's post_bootstrap hook: runs once, on the node that initialises the cluster, before any
# replica is created. It runs the stack's own provisioning script (postgres/init/01-provision.sh,
# mounted at /docker-entrypoint-initdb.d), so an HA cluster gets the same roles, databases and
# grants as the single `postgres` service. That script reads the superuser's name from
# POSTGRES_USER and connects over the local socket, which pg_hba trusts.
set -eu
export POSTGRES_USER="${PATRONI_SUPERUSER_USERNAME:?}"
export PGHOST=/var/run/postgresql
exec sh /docker-entrypoint-initdb.d/01-provision.sh
