#!/usr/bin/env bash
# The failover drill's core, against throwaway local clusters (docs/guide/postgres-high-availability.md,
# design/46 §4): a primary, a streaming replica built from it with pg_basebackup, the primary lost,
# the replica promoted. Patroni does the promotion itself in the `postgres-ha` profile; this proves
# the Postgres mechanics it relies on, with nothing but the binaries. No Docker, nothing shared.
#
#   deploy/scripts/test-replica-promote.sh [PG_BIN] [PORT] [WORKDIR]
#     PG_BIN   the directory holding initdb, pg_ctl, psql, pg_basebackup (default: from PATH)
#     PORT     the first of two free ports (default 55520); the replica uses PORT+1
#     WORKDIR  an empty or missing directory it may delete (default: a mktemp directory)
#
# It checks that the replica streams (a row written on the primary is readable on the replica, and
# the replica refuses writes), that synchronous commit waits for it, that after the primary dies the
# promoted replica has every committed row and takes writes, and how long the promotion took.
set -euo pipefail

PG_BIN=${1:-}
PORT=${2:-55520}
WORK=${3:-$(mktemp -d)}
bin() { if [ -n "$PG_BIN" ]; then echo "$PG_BIN/$1"; else echo "$1"; fi; }
REPLICA_PORT=$((PORT + 1))
PRIMARY="$WORK/primary"
REPLICA="$WORK/replica"

cleanup() {
    "$(bin pg_ctl)" -D "$REPLICA" -m immediate stop >/dev/null 2>&1 || true
    "$(bin pg_ctl)" -D "$PRIMARY" -m immediate stop >/dev/null 2>&1 || true
    rm -rf "${WORK:?}"
}
trap cleanup EXIT

fail() {
    echo "test-replica-promote: FAIL: $*" >&2
    for log in "$WORK/primary.log" "$WORK/replica.log"; do
        [ -f "$log" ] && { echo "--- $log" >&2; tail -n 15 "$log" >&2; }
    done
    exit 1
}
sql() { "$(bin psql)" -X -q -A -t -h 127.0.0.1 -p "$1" -U drill -d postgres -v ON_ERROR_STOP=1 -c "$2"; }
now_ms() { date +%s%3N; }

mkdir -p "$WORK"
"$(bin initdb)" -D "$PRIMARY" -U drill -A trust -E UTF8 --locale=C >/dev/null
cat >>"$PRIMARY/postgresql.conf" <<CONF
listen_addresses = '127.0.0.1'
port = $PORT
wal_level = replica
max_wal_senders = 5
max_replication_slots = 5
hot_standby = on
wal_log_hints = on
CONF
echo "host replication drill 127.0.0.1/32 trust" >>"$PRIMARY/pg_hba.conf"
"$(bin pg_ctl)" -D "$PRIMARY" -l "$WORK/primary.log" -w start >/dev/null || fail "the primary did not start"

sql "$PORT" "CREATE TABLE ledger (id int PRIMARY KEY, note text)"
sql "$PORT" "INSERT INTO ledger SELECT g, 'before the replica' FROM generate_series(1, 100) g"
sql "$PORT" "SELECT pg_create_physical_replication_slot('replica_b')" >/dev/null

# The replica: a base backup that writes its own standby.signal and primary_conninfo (-R), on the
# slot so the primary keeps every segment the replica has not received.
"$(bin pg_basebackup)" -h 127.0.0.1 -p "$PORT" -U drill -D "$REPLICA" -X stream -R -S replica_b -c fast >/dev/null
sed -i "s/^port = $PORT$/port = $REPLICA_PORT/" "$REPLICA/postgresql.conf"
echo "primary_slot_name = 'replica_b'" >>"$REPLICA/postgresql.conf"
echo "cluster_name = 'replica_b'" >>"$REPLICA/postgresql.conf"
"$(bin pg_ctl)" -D "$REPLICA" -l "$WORK/replica.log" -w start >/dev/null || fail "the replica did not start"

[ "$(sql "$REPLICA_PORT" "SELECT pg_is_in_recovery()")" = t ] || fail "the replica is not in recovery"
for _ in $(seq 1 60); do
    [ "$(sql "$PORT" "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'")" = 1 ] && break
    sleep 0.5
done
[ "$(sql "$PORT" "SELECT count(*) FROM pg_stat_replication WHERE state = 'streaming'")" = 1 ] || fail "the replica never started streaming"

# Synchronous commit: with the replica named, a commit returns only once the replica has it.
sql "$PORT" "ALTER SYSTEM SET synchronous_standby_names = 'replica_b'"
sql "$PORT" "SELECT pg_reload_conf()" >/dev/null
sleep 1
[ "$(sql "$PORT" "SELECT sync_state FROM pg_stat_replication")" = sync ] || fail "the replica is not synchronous"
sql "$PORT" "INSERT INTO ledger SELECT g, 'streamed, synchronous' FROM generate_series(101, 200) g"
[ "$(sql "$REPLICA_PORT" "SELECT count(*) FROM ledger")" = 200 ] || fail "a synchronously committed row is not on the replica"
if sql "$REPLICA_PORT" "INSERT INTO ledger VALUES (0, 'on the replica')" 2>/dev/null; then
    fail "the replica accepted a write"
fi
echo "test-replica-promote: replica streaming, synchronous, read-only, 200 rows"

# The primary is lost: an immediate stop, as a crash or a lost zone would be.
"$(bin pg_ctl)" -D "$PRIMARY" -m immediate stop >/dev/null
start=$(now_ms)
"$(bin pg_ctl)" -D "$REPLICA" -w promote >/dev/null || fail "promote failed"
for _ in $(seq 1 60); do
    [ "$(sql "$REPLICA_PORT" "SELECT pg_is_in_recovery()")" = f ] && break
    sleep 0.2
done
took=$(($(now_ms) - start))
[ "$(sql "$REPLICA_PORT" "SELECT pg_is_in_recovery()")" = f ] || fail "the replica did not leave recovery"
[ "$(sql "$REPLICA_PORT" "SELECT count(*) FROM ledger")" = 200 ] || fail "the promoted replica lost committed rows"
# The base backup predates the primary's ALTER SYSTEM, so the promoted node does not wait for a
# synchronous standby it no longer has (Patroni manages synchronous_standby_names itself).
sql "$REPLICA_PORT" "INSERT INTO ledger VALUES (201, 'written on the promoted replica')" || fail "the promoted replica refused a write"
timeline=$(sql "$REPLICA_PORT" "SELECT timeline_id FROM pg_control_checkpoint()")
echo "test-replica-promote: ok: promoted in ${took} ms on timeline $timeline with all 200 committed rows, and it takes writes"
