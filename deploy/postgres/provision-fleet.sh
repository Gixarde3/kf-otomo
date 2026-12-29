#!/bin/sh
# Provision the fleet service's role and database (profile `fleet`, design/40).
#
# The fleet service is optional, like telemetry, so it is provisioned the same way and for the same reason:
# a one-shot container (compose.yaml, fleet-provision) rather than the postgres container's init script,
# whose environment would otherwise change on every existing host. It connects as the superuser and does
# the same three idempotent things:
#   1. create the role if it is missing and converge its password to the one in .env;
#   2. create the database, owned by that role, if it is missing;
#   3. let only that role connect to it (CONNECT is revoked from PUBLIC), and let it create tables in
#      its own schema (Postgres 15+ no longer grants that to PUBLIC).
#
# Running it twice changes nothing except a password that .env has since changed. It reads the superuser
# connection from the standard PG* variables (PGHOST, PGUSER, PGPASSWORD) and the role's password from
# FLEET_RW_PASSWORD. The password is generated as hex by generate-secrets.sh, so the quoting below is
# belt and braces, not a requirement.

set -eu

if [ -z "${FLEET_RW_PASSWORD:-}" ]; then
    echo "provision-fleet: FLEET_RW_PASSWORD is empty in deploy/.env; run deploy/scripts/generate-secrets.sh" >&2
    exit 1
fi

psql_super() {
    psql -X -v ON_ERROR_STOP=1 --dbname postgres "$@"
}

psql_super --set=role=fleet_rw --set=password="$FLEET_RW_PASSWORD" <<-'SQL'
	SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', :'role', :'password')
	WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = :'role')
	\gexec
	SELECT format('ALTER ROLE %I LOGIN PASSWORD %L', :'role', :'password')
	WHERE EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = :'role')
	\gexec
	SQL

psql_super --set=db=fleet --set=owner=fleet_rw <<-'SQL'
	SELECT format('CREATE DATABASE %I OWNER %I', :'db', :'owner')
	WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_database WHERE datname = :'db')
	\gexec
	SQL

psql_super <<-'SQL'
	REVOKE CONNECT ON DATABASE fleet FROM PUBLIC;
	GRANT CONNECT ON DATABASE fleet TO fleet_rw;
	SQL

psql -X -v ON_ERROR_STOP=1 --dbname fleet -c 'GRANT ALL ON SCHEMA public TO fleet_rw;'

echo "otomo: provisioned role fleet_rw and database fleet"
