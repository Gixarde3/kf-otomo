#!/bin/sh
# Point-in-time restore support for the stack's `postgres` service (design/46 §4,
# docs/guide/point-in-time-restore.md). The nightly logical dumps of backup.sh restore to the
# moment of the dump; this keeps what a restore to any moment since the oldest base backup needs:
# a base backup (a copy of the data directory) and every WAL segment written after it.
#
#   deploy/scripts/pitr.sh prepare          give the archive volume to the postgres user; run once,
#                                           before setting POSTGRES_ARCHIVE_MODE=on
#   deploy/scripts/pitr.sh base-backup      take a base backup into the archive volume
#   deploy/scripts/pitr.sh prune [KEEP]     keep the newest KEEP base backups (default 2) and delete
#                                           the WAL segments only older ones needed
#   deploy/scripts/pitr.sh status           archiver counters, base backups, archive size
#
# Archiving itself is Postgres's: with POSTGRES_ARCHIVE_MODE=on in deploy/.env, compose.yaml's
# archive_command copies each finished segment into the postgres-wal-archive volume, mounted at
# /var/lib/postgresql/wal-archive. Run base-backup from cron (daily is plenty: a restore replays the
# WAL since the backup it starts from) and prune after it. The volume is on the same disk as the
# data, so copy it off the host as well (the guide's "Off the host" section): it is what survives
# when the data's disk does not.
set -eu

cd "$(dirname -- "$0")/.."
. scripts/lib.sh

ARCHIVE=/var/lib/postgresql/wal-archive
SUPERUSER=$(sed -n 's/^POSTGRES_SUPERUSER=//p' .env | tail -n 1)
SUPERUSER=${SUPERUSER:-otomo}

pg() { $COMPOSE exec -T -u postgres postgres "$@"; }

case "${1:-}" in
prepare)
    $COMPOSE exec -T -u root postgres sh -c "mkdir -p $ARCHIVE/base && chown -R postgres:postgres $ARCHIVE && chmod 700 $ARCHIVE"
    echo "pitr: $ARCHIVE belongs to postgres. Set POSTGRES_ARCHIVE_MODE=on in deploy/.env and run up.sh (Postgres restarts once)."
    ;;
base-backup)
    mode=$(pg psql -X -A -t -U "$SUPERUSER" -d postgres -c "SHOW archive_mode")
    [ "$mode" = on ] || die "archive_mode is $mode; set POSTGRES_ARCHIVE_MODE=on and run up.sh first (a base backup without the archive restores only to itself)"
    name=$(date -u +%Y%m%dT%H%M%SZ)
    # Tar format, compressed, with the WAL it needs to be consistent on its own (-X fetch), so the
    # backup restores even if the archive is damaged, just not past its own end.
    pg pg_basebackup -U "$SUPERUSER" -D "$ARCHIVE/base/$name" -F tar -z -X fetch -c fast --label "otomo-$name"
    echo "pitr: base backup $ARCHIVE/base/$name"
    ;;
prune)
    keep=${2:-2}
    case "$keep" in '' | *[!0-9]* | 0) die "prune: KEEP must be a positive number" ;; esac
    # Each base backup records the first WAL segment it needs in backup_label (inside base.tar.gz);
    # every segment before the oldest kept backup's is unreachable and is removed by pg_archivecleanup.
    pg sh -eu -c '
        cd '"$ARCHIVE"'/base
        backups=$(ls -1d */ 2>/dev/null | sed "s:/\$::" | sort)
        count=$(printf "%s\n" "$backups" | grep -c . || true)
        [ "$count" -gt '"$keep"' ] || { echo "pitr: $count base backup(s), nothing to prune"; exit 0; }
        drop=$(printf "%s\n" "$backups" | head -n $((count - '"$keep"')))
        oldest=$(printf "%s\n" "$backups" | tail -n '"$keep"' | head -n 1)
        first=$(tar -xzOf "$oldest/base.tar.gz" backup_label | sed -n "s/^START WAL LOCATION: .* (file \(.*\))\$/\1/p")
        [ -n "$first" ] || { echo "pitr: cannot read the start segment of $oldest; nothing pruned" >&2; exit 1; }
        for b in $drop; do rm -rf "./$b"; echo "pitr: removed base backup $b"; done
        pg_archivecleanup '"$ARCHIVE"' "$first"
        echo "pitr: removed WAL before $first, which $oldest starts from"
    '
    ;;
status)
    pg psql -X -U "$SUPERUSER" -d postgres -c "SELECT archived_count, last_archived_wal, last_archived_time, failed_count, last_failed_wal FROM pg_stat_archiver"
    pg sh -c "ls -1 $ARCHIVE/base 2>/dev/null | sed 's/^/base backup: /'; du -sh $ARCHIVE"
    ;;
*)
    sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'
    exit 2
    ;;
esac
