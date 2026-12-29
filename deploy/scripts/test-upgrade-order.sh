#!/bin/sh
# Prove the upgrade order on a host whose postgres data directory already exists.
#
# The bug this covers: postgres/init/01-provision.sh runs only on a first start
# with an empty data directory, so a host provisioned before a role existed never
# gets that role, and the *-migrate one-shot that connects as it fails and takes
# `up.sh` down with it. `up.sh` therefore converges the roles before it runs any
# migration, and this script proves that order instead of reading it.
#
# What it does, in its own Compose project - never the real one:
#
#   1. builds a data directory with a provisioning script that predates the ops
#      role, which is the state of a host first started before that service existed;
#   2. restarts postgres on that directory and shows the migration failing, which is
#      the old order: step 3 straight on to the migrate one-shots;
#   3. runs scripts/provision-upgrade.sh, the step `up.sh` now performs between them;
#   4. shows the same migration succeeding afterwards;
#   5. checks that `up.sh` still has that step and still has it before the migrations.
#
# Step 5 reads `up.sh` rather than running it. `up.sh` also builds every image, needs
# a `.env` with the host's secrets and a `secrets/` tree owned by uid 65532, so a run
# of it here would be a deploy and not a test; everything the ordering actually does,
# steps 1-4 do for real.
#
# The "migrate" is psql applying services/ops/migrations/00001_init.sql as ops_rw: the
# role, the database and the DDL are the service's own, and the failure being
# reproduced is the connection as that role. The goose wrapper around the file is not
# what this test is about, and neither is building a distroless image.
#
# Needs docker with the compose plugin; the postgres:17 image is pulled when it is
# not local. Skips with a message when either is unavailable. Nothing here can touch
# a running stack: it uses its own project name and volume, and removes both on exit.
#
# Usage: deploy/scripts/test-upgrade-order.sh
#   TEST_UPGRADE_ORDER_DIR=/some/writable/dir  keeps the sandbox off /tmp, which is
#   what a Docker Desktop daemon that cannot see the WSL filesystem needs for the
#   bind mount of the init directory to be anything but empty.

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
DEPLOY_DIR=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
REPO_DIR=$(CDPATH= cd -- "$DEPLOY_DIR/.." && pwd)

PROVISION="$DEPLOY_DIR/postgres/init/01-provision.sh"
UPGRADE="$DEPLOY_DIR/scripts/provision-upgrade.sh"
LIB="$DEPLOY_DIR/scripts/lib.sh"
UP="$DEPLOY_DIR/scripts/up.sh"
OPS_MIGRATION="$REPO_DIR/services/ops/migrations/00001_init.sql"

PROJECT=otomo-upgrade-order-test
IMAGE=postgres:17
BASE=${TEST_UPGRADE_ORDER_DIR:-${TMPDIR:-/tmp}/$PROJECT}

if ! command -v docker >/dev/null 2>&1 || ! docker compose version >/dev/null 2>&1; then
    echo "test-upgrade-order: docker with the compose plugin is not on PATH; skipping."
    exit 0
fi
if ! docker info >/dev/null 2>&1; then
    echo "test-upgrade-order: the docker daemon is not reachable; skipping."
    exit 0
fi
if [ ! -f "$OPS_MIGRATION" ]; then
    echo "test-upgrade-order: $OPS_MIGRATION is missing; skipping."
    exit 0
fi
if ! docker image inspect "$IMAGE" >/dev/null 2>&1; then
    echo "test-upgrade-order: $IMAGE is not local; pulling it"
    if ! docker pull "$IMAGE" >/dev/null 2>&1; then
        echo "test-upgrade-order: cannot pull $IMAGE; skipping."
        exit 0
    fi
fi

# Its own Compose project, so the volume this creates is
# otomo-upgrade-order-test_postgres-data and not the real otomo_postgres-data. The
# name is exported rather than written into the generated compose file because
# scripts/provision-upgrade.sh is run as its own process and has to inherit it.
export COMPOSE_PROJECT_NAME=$PROJECT

# Every Compose call in this script runs in the sandbox, the way up.sh and
# provision-upgrade.sh run in deploy/.
compose() {
    (
        cd "$BASE"
        docker compose --env-file .env -f compose.yaml "$@"
    )
}

fail() {
    echo "test-upgrade-order: FAIL: $1" >&2
    exit 1
}

pass() {
    echo "  ok: $1"
}

cleanup() {
    if [ -d "$BASE" ]; then
        compose down -v --remove-orphans >/dev/null 2>&1 || true
    fi
    rm -rf "$BASE"
}
trap cleanup EXIT INT TERM

rm -rf "$BASE"
mkdir -p "$BASE/scripts" "$BASE/postgres/init" "$BASE/postgres/init-legacy"

# The sandbox is a copy of the two scripts under test and a compose file for one
# service. They are copied, never edited, so what runs is what ships; only DEPLOY_DIR
# differs, which is what puts provision-upgrade.sh inside the throwaway project.
cp "$LIB" "$BASE/scripts/lib.sh"
# lib.sh's select_profile (every script that runs Compose calls it) needs a profile: the
# sandbox gets the real profile.sh and the real dev profile, and selects dev.
cp "$DEPLOY_DIR/scripts/profile.sh" "$BASE/scripts/profile.sh"
cp -R "$DEPLOY_DIR/profiles" "$BASE/profiles"
export OTOMO_PROFILE=dev
cp "$UPGRADE" "$BASE/scripts/provision-upgrade.sh"
chmod 755 "$BASE/scripts/provision-upgrade.sh"
cp "$PROVISION" "$BASE/postgres/init/01-provision.sh"

# The data directory of a host first started before the ops and economy roles
# existed: the same script with every line that mentions either taken out. That is
# the honest shape of such a host - the entrypoint ran this file once, with whatever
# it said that day.
grep -v -E 'ops|economy' "$PROVISION" > "$BASE/postgres/init-legacy/01-provision.sh"
chmod 755 "$BASE/postgres/init-legacy/01-provision.sh"
if grep -q -E 'ops|economy' "$BASE/postgres/init-legacy/01-provision.sh"; then
    fail "the legacy provisioning script still mentions ops or economy"
fi
if ! grep -q 'provision_role ops_rw' "$PROVISION"; then
    fail "$PROVISION no longer provisions ops_rw; this test is out of date"
fi

# Dummy 48-hex passwords, the same shape generate-secrets.sh produces. Compose
# interpolates this file and provision-upgrade.sh reads it, exactly as on a host.
cat > "$BASE/.env" <<'EOF'
POSTGRES_SUPERUSER_PASSWORD=999999999999999999999999999999999999999999999999
AUTH_RW_PASSWORD=111111111111111111111111111111111111111111111111
CONFIG_RW_PASSWORD=222222222222222222222222222222222222222222222222
SESSION_RW_PASSWORD=333333333333333333333333333333333333333333333333
PATCH_RO_PASSWORD=444444444444444444444444444444444444444444444444
PATCH_RW_PASSWORD=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
ADMIN_AUTH_RW_PASSWORD=555555555555555555555555555555555555555555555555
POSTGRES_EXPORTER_PASSWORD=666666666666666666666666666666666666666666666666
ALLOCATOR_RW_PASSWORD=777777777777777777777777777777777777777777777777
OPS_RW_PASSWORD=888888888888888888888888888888888888888888888888
ECONOMY_RW_PASSWORD=999999999999999999999999999999999999999999999999
MATCHMAKER_RW_PASSWORD=999999999999999999999999999999999999999999999999
EOF

# The postgres service from deploy/compose.yaml, with the same image, the same
# environment, the same volume name and the same init mount, and nothing else. The
# healthcheck is the real one: pg_isready for the role the init script creates, which
# is what makes "healthy" and "provisioned" the same moment.
cat > "$BASE/compose.yaml" <<'EOF'
services:
  postgres:
    image: postgres:17
    environment:
      POSTGRES_USER: otomo
      POSTGRES_PASSWORD: ${POSTGRES_SUPERUSER_PASSWORD:?}
      POSTGRES_DB: postgres
      POSTGRES_INITDB_ARGS: --data-checksums
      AUTH_RW_PASSWORD: ${AUTH_RW_PASSWORD:?}
      CONFIG_RW_PASSWORD: ${CONFIG_RW_PASSWORD:?}
      SESSION_RW_PASSWORD: ${SESSION_RW_PASSWORD:?}
      PATCH_RO_PASSWORD: ${PATCH_RO_PASSWORD:?}
      PATCH_RW_PASSWORD: ${PATCH_RW_PASSWORD:?}
      ADMIN_AUTH_RW_PASSWORD: ${ADMIN_AUTH_RW_PASSWORD:?}
      ALLOCATOR_RW_PASSWORD: ${ALLOCATOR_RW_PASSWORD:?}
      OPS_RW_PASSWORD: ${OPS_RW_PASSWORD:?}
      ECONOMY_RW_PASSWORD: ${ECONOMY_RW_PASSWORD:?}
      MATCHMAKER_RW_PASSWORD: ${MATCHMAKER_RW_PASSWORD:?}
      POSTGRES_EXPORTER_PASSWORD: ${POSTGRES_EXPORTER_PASSWORD:?}
    volumes:
      - postgres-data:/var/lib/postgresql/data
      - ${INIT_DIR:?}:/docker-entrypoint-initdb.d:ro
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U auth_rw -d auth"]
      interval: 2s
      timeout: 5s
      retries: 30
      start_period: 10s
volumes:
  postgres-data:
EOF

# psql is not goose, and the migration file carries both halves: given the whole file
# it would run the Down statements at the end of it and leave an empty database
# behind. Only the Up section is applied, which is the part `ops migrate` runs on a
# host with an older schema.
OPS_UP_SQL="$BASE/ops-00001-up.sql"
sed '/^-- +goose Down$/,$d' "$OPS_MIGRATION" > "$OPS_UP_SQL"
grep -q 'CREATE TABLE ops_maintenance' "$OPS_UP_SQL" \
    || fail "$OPS_MIGRATION no longer has an Up section creating ops_maintenance"

# Superuser psql inside the container, over the local socket, the way the entrypoint
# and 01-provision.sh use it.
psql_super() {
    compose exec -T postgres psql -X -tA -U otomo -d postgres "$@" | tr -d '\r'
}

role_exists() {
    [ "$(psql_super -c "SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = '$1'")" = "1" ]
}

db_exists() {
    [ "$(psql_super -c "SELECT 1 FROM pg_catalog.pg_database WHERE datname = '$1'")" = "1" ]
}

# The connection `ops migrate` makes, and the schema it applies, made by psql. Its
# failure on a host without the role is the failure the deploy has: role "ops_rw"
# does not exist, or a password authentication failure for it.
#
# The file is copied in rather than piped: `compose exec -T` hands psql an immediate
# EOF instead of the host's stdin, and psql then connects, reads nothing and exits 0
# - a green line for a migration that never ran.
migrate_ops() {
    cid=$(compose ps -q postgres)
    docker cp "$OPS_UP_SQL" "$cid:/tmp/ops-00001-up.sql" >/dev/null
    compose exec -T postgres psql -X -v ON_ERROR_STOP=1 \
        "postgres://ops_rw:888888888888888888888888888888888888888888888888@127.0.0.1:5432/ops?sslmode=disable" \
        -f /tmp/ops-00001-up.sql
}

# --- 1. a data directory that predates the ops and economy roles ------------

echo "== existing data directory: provision once with the legacy script =="
export INIT_DIR="$BASE/postgres/init-legacy"
compose up -d --wait postgres >/dev/null
role_exists auth_rw || fail "the pre-ops script did not create auth_rw; the fixture is wrong"
if role_exists ops_rw; then
    fail "the pre-ops script created ops_rw; the fixture is wrong"
fi
if role_exists economy_rw; then
    fail "the pre-ops script created economy_rw; the fixture is wrong"
fi
pass "the data directory has the older roles and neither of the two new ones"

# The container goes, the volume stays: this is a host being upgraded, not a new one.
compose down >/dev/null 2>&1

echo "== restart on that data directory: the entrypoint does not re-run init =="
export INIT_DIR="$BASE/postgres/init"
compose up -d --wait postgres >/dev/null
if role_exists ops_rw; then
    fail "the entrypoint re-ran 01-provision.sh on a non-empty data directory"
fi
pass "postgres is healthy and ops_rw is still absent, as on a real existing host"

# --- 2. the old order: migrate straight after the infrastructure ------------

echo "== old order: migrate without converging =="
if migrate_ops > "$BASE/migrate-without-converge.log" 2>&1; then
    fail "the migration succeeded against a data directory with no ops role"
fi
sed 's/^/  | /' "$BASE/migrate-without-converge.log"
pass "the migration failed before convergence, which is the bug"

# --- 3. the step up.sh now runs between them --------------------------------

echo "== converge: deploy/scripts/provision-upgrade.sh =="
"$BASE/scripts/provision-upgrade.sh" || fail "provision-upgrade.sh failed"
role_exists ops_rw || fail "convergence did not create role ops_rw"
db_exists ops || fail "convergence did not create database ops"
role_exists economy_rw || fail "convergence did not create role economy_rw"
db_exists economy || fail "convergence did not create database economy"
pass "convergence created ops_rw and economy_rw, and the ops and economy databases"

# --- 4. the new order: the same migration, after convergence ----------------

echo "== new order: the same migration, after convergence =="
migrate_ops > "$BASE/migrate-after-converge.log" 2>&1 || {
    sed 's/^/  | /' "$BASE/migrate-after-converge.log"
    fail "the migration failed after convergence"
}
[ "$(compose exec -T postgres psql -X -tA "postgres://ops_rw:888888888888888888888888888888888888888888888888@127.0.0.1:5432/ops?sslmode=disable" -c 'SELECT count(*) FROM ops_maintenance')" = "1" ] \
    || fail "the migration did not leave the seeded maintenance row in ops"
pass "the migration succeeded and ops_rw owns a migrated ops database"

echo "== converge again: no-op =="
"$BASE/scripts/provision-upgrade.sh" > "$BASE/converge-again.log" 2>&1 \
    || fail "the second convergence run failed"
[ "$(psql_super -c "SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname = 'ops_rw'")" = "1" ] \
    || fail "the second convergence run duplicated role ops_rw"
[ "$(psql_super -c "SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname = 'economy_rw'")" = "1" ] \
    || fail "the second convergence run duplicated role economy_rw"
pass "the second run exited 0 and created nothing new"

# --- 5. up.sh still has the step, and before the migrations -----------------

echo "== up.sh still converges the roles before it migrates =="
volume_line=$(grep -n 'docker volume inspect' "$UP" | cut -d: -f1 | head -n 1)
postgres_volume_line=$(grep -n 'postgres_volume=' "$UP" | cut -d: -f1 | head -n 1)
converge_line=$(grep -n '^    \./scripts/provision-upgrade\.sh$' "$UP" | cut -d: -f1 | head -n 1)
migrate_line=$(grep -n -- '-migrate$' "$UP" | cut -d: -f1 | head -n 1)

[ -n "$postgres_volume_line" ] || fail "up.sh no longer derives the postgres-data volume name"
[ -n "$volume_line" ] || fail "up.sh no longer inspects the postgres-data volume"
[ -n "$converge_line" ] || fail "up.sh no longer calls scripts/provision-upgrade.sh"
[ -n "$migrate_line" ] || fail "up.sh no longer runs a *-migrate one-shot"
[ "$volume_line" -gt "$postgres_volume_line" ] \
    || fail "up.sh inspects the volume before naming it (line $volume_line vs $postgres_volume_line)"
[ "$converge_line" -gt "$volume_line" ] \
    || fail "up.sh converges before it has looked at the volume (line $converge_line vs $volume_line)"
[ "$converge_line" -lt "$migrate_line" ] \
    || fail "up.sh migrates before it converges the roles (line $converge_line vs $migrate_line)"
grep -qF 'postgres_has_data" = yes' "$UP" \
    || fail "up.sh calls provision-upgrade.sh unconditionally, not only on an existing data directory"
pass "up.sh: volume checked at line $volume_line, roles converged at $converge_line, first migration at $migrate_line"

echo "test-upgrade-order: PASS (existing host converges before it migrates)"
