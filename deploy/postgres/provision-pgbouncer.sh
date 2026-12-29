#!/bin/sh
# Provision what the connection pooler needs in Postgres (profile `pooler`, design/46 §2).
#
# Like provision-telemetry.sh, this runs as a one-shot container rather than from
# postgres/init/01-provision.sh, so that hosts which never turn the pooler on keep an unchanged
# postgres container. It connects as the superuser (PG* variables) and, idempotently:
#
#   1. creates the pgbouncer_auth role, or converges its password to PGBOUNCER_AUTH_PASSWORD;
#   2. creates pgbouncer.get_auth(), the lookup PgBouncer's auth_query calls: a SECURITY DEFINER
#      function that returns one role's SCRAM secret, refusing superusers and pgbouncer_auth itself,
#      so that pgbouncer_auth can read a service role's secret and nothing else;
#   3. lets pgbouncer_auth connect to the `postgres` database and run that function, and nothing else.
#
# PgBouncer only ever learns the secret of a role a client is logging in as, and the services'
# roles are the ones 01-provision.sh creates.

set -eu

if [ -z "${PGBOUNCER_AUTH_PASSWORD:-}" ]; then
    echo "provision-pgbouncer: PGBOUNCER_AUTH_PASSWORD is empty in deploy/.env; run deploy/scripts/generate-secrets.sh" >&2
    exit 1
fi

psql -X -v ON_ERROR_STOP=1 --dbname postgres --set=password="$PGBOUNCER_AUTH_PASSWORD" <<-'SQL'
	SELECT format('CREATE ROLE pgbouncer_auth LOGIN PASSWORD %L', :'password')
	WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'pgbouncer_auth')
	\gexec
	SELECT format('ALTER ROLE pgbouncer_auth LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', :'password')
	\gexec
	CREATE SCHEMA IF NOT EXISTS pgbouncer;
	CREATE OR REPLACE FUNCTION pgbouncer.get_auth(p_usename text)
	RETURNS TABLE (usename name, passwd text)
	LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog AS $fn$
	    SELECT s.usename, s.passwd FROM pg_catalog.pg_shadow s
	    WHERE s.usename = p_usename AND NOT s.usesuper AND s.usename <> 'pgbouncer_auth'
	$fn$;
	REVOKE ALL ON FUNCTION pgbouncer.get_auth(text) FROM PUBLIC;
	GRANT USAGE ON SCHEMA pgbouncer TO pgbouncer_auth;
	GRANT EXECUTE ON FUNCTION pgbouncer.get_auth(text) TO pgbouncer_auth;
	GRANT CONNECT ON DATABASE postgres TO pgbouncer_auth;
	SQL

echo "provision-pgbouncer: pgbouncer_auth and pgbouncer.get_auth() are in place"
