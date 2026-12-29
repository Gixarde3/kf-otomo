#!/bin/sh
# Provision the AI egress service's role and database (profile `ai`, design/45).
#
# The other services' roles and databases come from postgres/init/01-provision.sh, which runs inside the
# postgres container. The AI egress service is optional, and changing the postgres container's environment to carry
# one more password would recreate that container on every existing host, whether or not the host turns
# AI features on. So this runs as its own one-shot container (compose.yaml, ai-provision), connects
# as the superuser and does the same three idempotent things:
#
#   1. create the role if it is missing and converge its password to the one in .env;
#   2. create the database, owned by that role, if it is missing;
#   3. let only that role connect to it (CONNECT is revoked from PUBLIC), and let it create tables in
#      its own schema (Postgres 15+ no longer grants that to PUBLIC).
#
# Running it twice changes nothing except a password that .env has since changed. It reads the superuser
# connection from the standard PG* variables (PGHOST, PGUSER, PGPASSWORD) and the role's password from
# AI_EGRESS_RW_PASSWORD. The password is generated as hex by generate-secrets.sh, so the quoting below is
# belt and braces, not a requirement.

set -eu

if [ -z "${AI_EGRESS_RW_PASSWORD:-}" ]; then
    echo "provision-ai: AI_EGRESS_RW_PASSWORD is empty in deploy/.env; run deploy/scripts/generate-secrets.sh" >&2
    exit 1
fi

psql_super() {
    psql -X -v ON_ERROR_STOP=1 --dbname postgres "$@"
}

psql_super --set=role=ai_egress_rw --set=password="$AI_EGRESS_RW_PASSWORD" <<-'SQL'
	SELECT format('CREATE ROLE %I LOGIN PASSWORD %L', :'role', :'password')
	WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = :'role')
	\gexec
	SELECT format('ALTER ROLE %I LOGIN PASSWORD %L', :'role', :'password')
	WHERE EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = :'role')
	\gexec
	SQL

psql_super --set=db=ai_egress --set=owner=ai_egress_rw <<-'SQL'
	SELECT format('CREATE DATABASE %I OWNER %I', :'db', :'owner')
	WHERE NOT EXISTS (SELECT 1 FROM pg_catalog.pg_database WHERE datname = :'db')
	\gexec
	SQL

psql_super <<-'SQL'
	REVOKE CONNECT ON DATABASE ai_egress FROM PUBLIC;
	GRANT CONNECT ON DATABASE ai_egress TO ai_egress_rw;
	SQL

psql -X -v ON_ERROR_STOP=1 --dbname ai_egress -c 'GRANT ALL ON SCHEMA public TO ai_egress_rw;'

echo "otomo: provisioned role ai_egress_rw and database ai_egress"
