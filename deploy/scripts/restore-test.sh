#!/bin/sh
# Scheduled restore test: fetch the newest backup archive, restore it into scratch databases,
# run the verification and integrity queries, drop the scratch databases, and record the result
# for Prometheus. Run weekly by deploy/systemd/otomo-restore-test.timer on a RESTORE-TEST HOST
# (see below); by hand it is the same command. A backup nobody has restored is a hope, not a
# backup: this turns "the drill passed in October" into a number that alerts when it goes stale.
#
# Usage:
#   deploy/scripts/restore-test.sh [--keep] [--source SRC] [--key FILE]
#
#   --keep        leave the scratch databases in place afterwards (to look at a failure).
#   --source SRC  where the archives are; overrides OTOMO_RESTORE_TEST_SOURCE:
#                   dir:<path>               a directory of archives: the host's own
#                                            ~/otomo-backups/daily, a mounted offsite
#                                            dataset, or a test directory
#                   rclone:<remote>:<path>   the backup's rclone offsite target, read with
#                                            rclone lsf / copyto (a read-only key is enough)
#   --key FILE    the private key the archives can be decrypted with; overrides
#                 OTOMO_RESTORE_TEST_KEY_FILE.
#
# Settings (environment, or /etc/otomo-restore-test.conf for the systemd unit):
#   OTOMO_RESTORE_TEST_SOURCE         required (or --source)
#   OTOMO_RESTORE_TEST_KEY_FILE       required (or --key)
#   OTOMO_RESTORE_TEST_PREFIX         scratch database prefix, default rtest_
#   OTOMO_RESTORE_TEST_MAX_AGE_HOURS  the newest archive must be younger than this, default 26
#                                     (the backup schedule's own staleness threshold). An old
#                                     archive that restores fine still fails the test: the
#                                     recovery point it proves is too far back.
#   OTOMO_RESTORE_TEST_ALLOW_EMPTY    1 = an empty player/session/match table is SKIP, not FAIL
#                                     (a brand-new environment)
#   OTOMO_RESTORE_TEST_STATUS_DIR     node_exporter textfile directory for otomo_restore_test.prom
#   OTOMO_PROFILE                     as for restore.sh (read from /etc/otomo/profile when unset).
#                                     restore.sh refuses to run under production, so this test
#                                     never runs on a production host.
#   PGHOST/PGPORT/PGUSER/PGPASSWORD or RESTORE_PG_CONTAINER, RESTORE_PG_USER: the scratch
#                                     Postgres, exactly as restore.sh takes them.
#
# The restore-test host holds a key that decrypts every archive, so it is trusted like the
# offline key itself: a machine nobody else logs into, not a production or game-server host.
# The cheapest safe arrangement is a SECOND age recipient: generate a drill key pair on that host
# (backup-keygen.sh), append its public line to the backup hosts' deploy/secrets/backup.age.pub
# (age encrypts to every line), and the offline key stays offline. The drill key can be revoked
# by removing its line; archives made before that stay readable to it until they expire.
# deploy/docs/RESTORE-RUNBOOK.md "Scheduled restore test" has the setup.
#
# What it checks, in order (any failure stops the run, exits non-zero and is recorded):
#   1. the newest archive exists and is younger than OTOMO_RESTORE_TEST_MAX_AGE_HOURS;
#   2. its sidecar, decryption, inner SHA256SUMS and every dump (restore.sh);
#   3. every database restores (restore.sh --target scratch);
#   4. verify-restore.sh: core tables, the newest player, login session and match;
#   5. integrity queries here: every table of every restored database can be read in full (and
#      the migration each is at is reported), and the economy ledger reconciles (every cached balance
#      equals the sum of its journal entries, the invariant economy's reconciler watches live).
# The scratch databases are dropped on success and on failure (unless --keep).

set -eu
umask 077

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

keep=0
source_spec=${OTOMO_RESTORE_TEST_SOURCE:-}
key=${OTOMO_RESTORE_TEST_KEY_FILE:-}
while [ $# -gt 0 ]; do
    case $1 in
        --keep) keep=1; shift ;;
        --source) source_spec=${2:-}; shift 2 ;;
        --key) key=${2:-}; shift 2 ;;
        -h | --help) sed -n '2,/^set -eu/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
        *) echo "restore-test.sh: unknown argument '$1'" >&2; exit 2 ;;
    esac
done

prefix=${OTOMO_RESTORE_TEST_PREFIX:-rtest_}
max_age_h=${OTOMO_RESTORE_TEST_MAX_AGE_HOURS:-26}
status_dir=${OTOMO_RESTORE_TEST_STATUS_DIR:-}
DOCKER=${DOCKER:-docker}
PGU=${RESTORE_PG_USER:-${PGUSER:-otomo}}
CONTAINER=${RESTORE_PG_CONTAINER:-}

t0=$(date +%s)
archive_age=-1
TMP=

# --- status file (same contract as backup-lib.sh: atomic, nothing secret) ----

status_write() { # status_write <ok|fail> <reason>
    [ -n "$status_dir" ] || return 0
    mkdir -p "$status_dir" 2>/dev/null || { echo "restore-test status: cannot create $status_dir" >&2; return 0; }
    f="$status_dir/otomo_restore_test.prom"
    now=$(date +%s)
    last_ok=0
    if [ -f "$f" ]; then
        last_ok=$(sed -n 's/^otomo_restore_test_last_success_timestamp_seconds \([0-9]*\).*/\1/p' "$f" | head -n 1)
        last_ok=${last_ok:-0}
    fi
    if [ "$1" = ok ]; then last_ok=$now; run_ok=1; else run_ok=0; fi
    tmpf="$status_dir/.otomo_restore_test.prom.$$"
    {
        echo "# HELP otomo_restore_test_last_success_timestamp_seconds Unix time of the last restore test that passed."
        echo "# TYPE otomo_restore_test_last_success_timestamp_seconds gauge"
        echo "otomo_restore_test_last_success_timestamp_seconds $last_ok"
        echo "# HELP otomo_restore_test_last_run_timestamp_seconds Unix time of the last restore test attempt."
        echo "# TYPE otomo_restore_test_last_run_timestamp_seconds gauge"
        echo "otomo_restore_test_last_run_timestamp_seconds $now"
        echo "# HELP otomo_restore_test_last_run_success 1 if the last restore test passed, 0 if it failed."
        echo "# TYPE otomo_restore_test_last_run_success gauge"
        echo "otomo_restore_test_last_run_success $run_ok"
        echo "# HELP otomo_restore_test_duration_seconds Wall time of the last attempt: fetch, decrypt, restore and verify (the measured database part of the recovery time)."
        echo "# TYPE otomo_restore_test_duration_seconds gauge"
        echo "otomo_restore_test_duration_seconds $((now - t0))"
        echo "# HELP otomo_restore_test_archive_age_seconds Age of the archive the last attempt restored when it ran (the recovery point it proved); -1 if none was found."
        echo "# TYPE otomo_restore_test_archive_age_seconds gauge"
        echo "otomo_restore_test_archive_age_seconds $archive_age"
    } > "$tmpf" 2>/dev/null && chmod 644 "$tmpf" && mv -f "$tmpf" "$f" || {
        rm -f "$tmpf"
        echo "restore-test status: cannot write $f" >&2
        return 0
    }
    if [ "$1" = ok ]; then
        rm -f "$status_dir/restore-test-last-failure.txt"
    else
        printf '%s %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$2" > "$status_dir/restore-test-last-failure.txt" 2>/dev/null \
            && chmod 644 "$status_dir/restore-test-last-failure.txt" || true
    fi
}

# psqla <psql args>: the answer without carriage returns; non-zero when psql fails (not
# hidden behind a pipe).
psqla() {
    if [ -n "$CONTAINER" ]; then
        $DOCKER exec -i "$CONTAINER" psql -X -q -At -v ON_ERROR_STOP=1 -U "$PGU" "$@" > "$TMP/q.$$" 2>"$TMP/qerr.$$" || return 1
    else
        psql -X -q -At -v ON_ERROR_STOP=1 -U "$PGU" "$@" > "$TMP/q.$$" 2>"$TMP/qerr.$$" || return 1
    fi
    tr -d '\r' < "$TMP/q.$$"
}

drop_scratch() {
    [ "$keep" = 1 ] && { echo "--keep: scratch databases ${prefix}* left in place"; return 0; }
    for d in $(psqla -d postgres -c "select datname from pg_database where starts_with(datname, '$prefix')" 2>/dev/null || true); do
        psqla -d postgres -c "drop database if exists \"$d\" with (force)" >/dev/null 2>&1 \
            || echo "restore-test: could not drop $d" >&2
    done
}

failed() {
    msg="otomo-restore-test FAILED: $1"
    echo "$msg" >&2
    command -v logger >/dev/null 2>&1 && logger -t otomo-restore-test -p daemon.crit -- "$msg" 2>/dev/null || true
    status_write fail "$1"
    exit 1
}

LOCK=${OTOMO_RESTORE_TEST_LOCK:-${TMPDIR:-/tmp}/otomo-restore-test.lock}
locked=0
cleanup() {
    rc=$?
    trap - EXIT
    if [ -n "$TMP" ]; then
        drop_scratch
        rm -rf "$TMP"
    fi
    [ "$locked" = 0 ] || rmdir "$LOCK" 2>/dev/null || true
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

# --- settings ----------------------------------------------------------------

[ -n "$source_spec" ] || failed "OTOMO_RESTORE_TEST_SOURCE (or --source) is not set: dir:<path> or rclone:<remote>:<path>"
[ -n "$key" ] || failed "OTOMO_RESTORE_TEST_KEY_FILE (or --key) is not set"
[ -f "$key" ] || failed "key file not found: $key"
case $prefix in '' | *[!a-z0-9_]*) failed "OTOMO_RESTORE_TEST_PREFIX must be lower-case letters, digits and _" ;; esac
[ "$prefix" != restore_ ] || failed "OTOMO_RESTORE_TEST_PREFIX must not be restore_ (the drill's own prefix)"
case $max_age_h in '' | *[!0-9]*) failed "OTOMO_RESTORE_TEST_MAX_AGE_HOURS must be a whole number of hours" ;; esac

# One run at a time: a second one would drop the first one's databases. A lock older than a
# day belongs to a run that was killed.
if ! mkdir "$LOCK" 2>/dev/null; then
    if [ -n "$(find "$LOCK" -maxdepth 0 -mmin +1440 2>/dev/null)" ] && rmdir "$LOCK" 2>/dev/null && mkdir "$LOCK" 2>/dev/null; then
        :
    else
        failed "another restore test is running ($LOCK)"
    fi
fi
locked=1

TMP=$(mktemp -d "${TMPDIR:-/tmp}/otomo-restore-test.XXXXXX")
chmod 700 "$TMP"

# --- 1. fetch the newest archive -------------------------------------------

newest_name() { # stdin: names; stdout: the newest archive name (never a sidecar)
    grep -E '^otomo-backup-[0-9]{8}T[0-9]{6}Z[^/]*\.tar\.gz(\.age|\.gpg|\.enc)?$' | LC_ALL=C sort | tail -n 1
}

case $source_spec in
    dir:*)
        sdir=${source_spec#dir:}
        [ -d "$sdir" ] || failed "source directory does not exist: $sdir"
        name=$(ls -1 "$sdir" | newest_name || true)
        [ -n "$name" ] || failed "no otomo-backup-* archive in $sdir"
        cp "$sdir/$name" "$TMP/$name"
        [ ! -f "$sdir/$name.sha256" ] || cp "$sdir/$name.sha256" "$TMP/$name.sha256"
        ;;
    rclone:*)
        remote=${source_spec#rclone:}
        case $remote in *[!A-Za-z0-9_./:-]*) failed "the rclone source may only contain A-Za-z0-9_./:-" ;; esac
        command -v rclone >/dev/null 2>&1 || failed "rclone is not installed"
        name=$(rclone lsf "$remote" 2>"$TMP/err" | newest_name || true)
        [ -n "$name" ] || failed "no otomo-backup-* archive at $remote: $(head -c 200 "$TMP/err")"
        rclone copyto "$remote/$name" "$TMP/$name" 2>"$TMP/err" || failed "rclone could not fetch $name: $(head -c 200 "$TMP/err")"
        rclone copyto "$remote/$name.sha256" "$TMP/$name.sha256" 2>/dev/null || rm -f "$TMP/$name.sha256"
        ;;
    *) failed "OTOMO_RESTORE_TEST_SOURCE must be dir:<path> or rclone:<remote>:<path>" ;;
esac
[ -f "$TMP/$name.sha256" ] || failed "$name has no .sha256 sidecar at the source (backup.sh always writes one)"

stamp=$(printf '%s' "$name" | sed -n 's/^otomo-backup-\([0-9]\{8\}\)T\([0-9]\{2\}\)\([0-9]\{2\}\)\([0-9]\{2\}\)Z.*/\1 \2:\3:\4/p')
created=$(date -u -d "$(printf '%s' "$stamp" | sed 's/^\(....\)\(..\)\(..\)/\1-\2-\3/')" +%s 2>/dev/null) \
    || failed "cannot read the time in the archive name $name"
archive_age=$(( $(date +%s) - created ))
echo "archive: $name ($((archive_age / 3600))h $((archive_age % 3600 / 60))m old) from ${source_spec%%:*}"
[ "$archive_age" -le $((max_age_h * 3600)) ] \
    || failed "the newest archive, $name, is older than ${max_age_h}h: backups have stopped reaching ${source_spec%%:*}"

# --- 2-4. restore.sh: integrity of the file, restore, verify-restore.sh ------

set -- "$TMP/$name" --target scratch --prefix "$prefix" --replace --key "$key"
[ "${OTOMO_RESTORE_TEST_ALLOW_EMPTY:-0}" != 1 ] || set -- "$@" --allow-empty
if ! sh "$SCRIPT_DIR/restore.sh" "$@" > "$TMP/restore.out" 2>&1; then
    sed 's/^/  | /' "$TMP/restore.out" >&2
    failed "restore.sh failed for $name: $(grep -E 'restore.sh:|FAIL' "$TMP/restore.out" | head -n 1)"
fi
sed 's/^/  | /' "$TMP/restore.out"
rm -f "$TMP/$name"
dbs=$(sed -n 's/^dumps: *\(.*\) (target scratch.*/\1/p' "$TMP/restore.out" | head -n 1)
[ -n "$dbs" ] || failed "could not read the restored database list from restore.sh's output"

# --- 5. integrity queries ----------------------------------------------------

echo
echo "integrity:"
bad=0
for n in $dbs; do
    db=$prefix$n
    # Every table read in full: a dump that restored but left a table unreadable fails here.
    tables=$(psqla -d "$db" -c "select format('%I.%I', schemaname, tablename) from pg_tables where schemaname not in ('pg_catalog', 'information_schema') order by 1") \
        || { echo "  FAIL  $n: cannot list tables"; bad=1; continue; }
    rows=0
    ntab=0
    for t in $tables; do
        c=$(psqla -d "$db" -c "select count(*) from $t") || { echo "  FAIL  $n: cannot read $t"; bad=1; continue; }
        rows=$((rows + c))
        ntab=$((ntab + 1))
    done
    # The migration a service database is at, for the record (the postgres maintenance
    # database, which the backup also holds, has none).
    ver=$(psqla -d "$db" -c "select 'migration ' || coalesce(max(version_id), 0) from goose_db_version where is_applied" 2>/dev/null) \
        || ver="no migration table"
    echo "  PASS  $n: $ntab tables read, $rows rows, $ver"
done
case " $dbs " in
    *" economy "*)
        imb=$(psqla -d "${prefix}economy" -c "
            select count(*) from (
              select a.id
              from ledger_account a
              left join ledger_balance b on b.account_id = a.id
              left join ledger_entry e on e.account_id = a.id
              group by a.id, b.account_id, b.balance
              having b.account_id is null or b.balance <> coalesce(sum(e.delta), 0)
            ) x") || imb=error
        if [ "$imb" = 0 ]; then
            echo "  PASS  economy: every cached balance equals the sum of its ledger entries"
        else
            echo "  FAIL  economy: $imb account(s) whose cached balance does not match the journal"
            bad=1
        fi
        ;;
esac
[ "$bad" = 0 ] || failed "integrity queries failed on the restore of $name"

status_write ok ""
echo
echo "RESTORE TEST: PASS ($name, $(( $(date +%s) - t0 ))s)"
