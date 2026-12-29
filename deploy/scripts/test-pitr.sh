#!/usr/bin/env bash
# Round-trip test of point-in-time restore (docs/guide/point-in-time-restore.md, design/46 §4),
# against throwaway Postgres clusters started from local binaries. No Docker, nothing shared:
# every cluster lives under WORKDIR and listens on loopback.
#
#   deploy/scripts/test-pitr.sh [PG_BIN] [PORT] [WORKDIR]
#     PG_BIN   the directory holding initdb, pg_ctl, psql, pg_basebackup (default: from PATH)
#     PORT     the first of two free ports (default 55510); the restore uses PORT+1
#     WORKDIR  an empty or missing directory it may delete (default: a mktemp directory)
#
# What it proves, in the order the guide's procedure runs:
#   1. a cluster with archive_mode=on copies every finished WAL segment to the archive;
#   2. a base backup taken with pg_basebackup, plus that archive, restores to a chosen time:
#      rows committed before the target are there, a DELETE committed after it is not;
#   3. the restored cluster promotes and takes writes.
# Exits non-zero on the first broken promise, and stops both clusters and deletes WORKDIR either way.
set -euo pipefail

PG_BIN=${1:-}
PORT=${2:-55510}
WORK=${3:-$(mktemp -d)}
bin() { if [ -n "$PG_BIN" ]; then echo "$PG_BIN/$1"; else echo "$1"; fi; }
RESTORE_PORT=$((PORT + 1))

windows=0
case "$(uname -s)" in MINGW* | MSYS* | CYGWIN*) windows=1 ;; esac

PRIMARY="$WORK/primary"
ARCHIVE="$WORK/archive"
BASE="$WORK/base"
RESTORED="$WORK/restored"

cleanup() {
    "$(bin pg_ctl)" -D "$RESTORED" -m immediate stop >/dev/null 2>&1 || true
    "$(bin pg_ctl)" -D "$PRIMARY" -m immediate stop >/dev/null 2>&1 || true
    rm -rf "${WORK:?}"
}
trap cleanup EXIT

fail() {
    echo "test-pitr: FAIL: $*" >&2
    for log in "$WORK/primary.log" "$WORK/restored.log"; do
        [ -f "$log" ] && { echo "--- $log" >&2; tail -n 15 "$log" >&2; }
    done
    exit 1
}
sql() { "$(bin psql)" -X -q -A -t -h 127.0.0.1 -p "$1" -U pitr -d postgres -v ON_ERROR_STOP=1 -c "$2"; }

mkdir -p "$ARCHIVE"
"$(bin initdb)" -D "$PRIMARY" -U pitr -A trust -E UTF8 --locale=C >/dev/null

# The archive_command the guide uses copies with `cp` and refuses to overwrite a segment; on Windows
# Postgres runs it through cmd.exe, so the same rule is written with `copy`.
if [ $windows = 1 ]; then
    # cmd's copy reads a source path only with backslashes, which postgresql.conf wants doubled.
    arch=$(cygpath -w "$ARCHIVE" | sed 's/\\/\\\\/g')
    archive_cmd="if not exist \"$arch\\\\%f\" copy \"%p\" \"$arch\\\\%f\""
    restore_cmd="copy \"$arch\\\\%f\" \"%p\""
else
    archive_cmd="test ! -f '$ARCHIVE/%f' && cp '%p' '$ARCHIVE/%f'"
    restore_cmd="cp '$ARCHIVE/%f' '%p'"
fi
cat >>"$PRIMARY/postgresql.conf" <<CONF
listen_addresses = '127.0.0.1'
port = $PORT
wal_level = replica
archive_mode = on
archive_command = '${archive_cmd//\'/\'\'}'
archive_timeout = 0
CONF
"$(bin pg_ctl)" -D "$PRIMARY" -l "$WORK/primary.log" -w start >/dev/null

sql "$PORT" "CREATE TABLE ledger (id int PRIMARY KEY, note text)"
sql "$PORT" "INSERT INTO ledger SELECT g, 'before the base backup' FROM generate_series(1, 100) g"

# 2. The base backup a restore starts from.
"$(bin pg_basebackup)" -h 127.0.0.1 -p "$PORT" -U pitr -D "$BASE" -X stream -c fast >/dev/null

sql "$PORT" "INSERT INTO ledger SELECT g, 'after the backup, before the target' FROM generate_series(101, 150) g"
sleep 1
target=$(sql "$PORT" "SELECT now()::text")
sleep 1
sql "$PORT" "DELETE FROM ledger WHERE id <= 120"
sql "$PORT" "INSERT INTO ledger VALUES (999, 'after the target')"
# Close the segment holding the DELETE, and wait for the archiver to copy it.
last=$(sql "$PORT" "SELECT pg_walfile_name(pg_switch_wal())")
for _ in $(seq 1 60); do
    done_wal=$(sql "$PORT" "SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver")
    [ "$done_wal" \> "$last" ] || [ "$done_wal" = "$last" ] && break
    sleep 0.5
done
[ "$done_wal" \> "$last" ] || [ "$done_wal" = "$last" ] || fail "segment $last was never archived (last archived: $done_wal)"
failed=$(sql "$PORT" "SELECT failed_count FROM pg_stat_archiver")
[ "$failed" = 0 ] || fail "the archiver reported $failed failed copies; see $WORK/primary.log"
echo "test-pitr: archived through $last; restoring to $target"

# The primary is lost.
"$(bin pg_ctl)" -D "$PRIMARY" -m immediate stop >/dev/null

# 3. The restore: the base backup, the archive, a target time.
cp -r "$BASE" "$RESTORED"
cat >>"$RESTORED/postgresql.conf" <<CONF
port = $RESTORE_PORT
archive_mode = off
restore_command = '${restore_cmd//\'/\'\'}'
recovery_target_time = '$target'
recovery_target_action = 'promote'
CONF
: >"$RESTORED/recovery.signal"
"$(bin pg_ctl)" -D "$RESTORED" -l "$WORK/restored.log" -w -t 120 start >/dev/null || fail "the restored cluster did not start"
for _ in $(seq 1 120); do
    [ "$(sql "$RESTORE_PORT" "SELECT pg_is_in_recovery()")" = f ] && break
    sleep 0.5
done
[ "$(sql "$RESTORE_PORT" "SELECT pg_is_in_recovery()")" = f ] || fail "the restored cluster never left recovery; see $WORK/restored.log"

rows=$(sql "$RESTORE_PORT" "SELECT count(*) FROM ledger")
[ "$rows" = 150 ] || fail "restored $rows rows, want 150 (the 100 in the backup and the 50 committed before the target)"
[ "$(sql "$RESTORE_PORT" "SELECT count(*) FROM ledger WHERE id = 999")" = 0 ] || fail "a row committed after the target was restored"
[ "$(sql "$RESTORE_PORT" "SELECT count(*) FROM ledger WHERE id <= 120")" = 120 ] || fail "the DELETE after the target was replayed"
sql "$RESTORE_PORT" "INSERT INTO ledger VALUES (1000, 'written after the restore')" || fail "the restored cluster refused a write"
echo "test-pitr: ok: restored to $target with 150 rows, the later DELETE undone, and the cluster takes writes"
