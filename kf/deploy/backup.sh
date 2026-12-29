#!/bin/sh
# One dated archive of everything otomo holds for Kick-Flight: every database, the published files, the replays,
# the keys and the settings of this machine.
# It contains secrets: mode 0600, and keep any copy private. Archives older than KEEP_DAYS (14) are deleted.
#
#   backup.sh [target directory, default /var/backups/kf-otomo]
set -eu
. "$(dirname -- "$0")/lib.sh"
dir=${1:-/var/backups/kf-otomo}; umask 077; mkdir -p "$dir"; work=$(mktemp -d); trap 'rm -rf "$work"' EXIT
docker exec otomo-postgres-1 pg_dumpall -U otomo --clean --if-exists > "$work/databases.sql"
tail -n 5 "$work/databases.sql" | grep -q 'dump complete' || die "the database dump is incomplete"
for v in blobs recordings; do
    docker run --rm -v "otomo_$v:/v:ro" --entrypoint tar valkey/valkey:8-alpine -C /v -cf - . > "$work/$v.tar"
done
cp "$ROOT/deploy/.env" "$work/deploy.env"; cp -a "$ROOT/deploy/secrets" "$ROOT/deploy/valkey/valkey.conf" "$work/"; cp "$ROOT/kf/VERSION" "$work/"
out=$dir/kf-otomo-$(date -u +%Y%m%dT%H%M%SZ).tar.gz
tar -C "$work" -czf "$out.part" . && mv "$out.part" "$out"
find "$dir" -maxdepth 1 -name 'kf-otomo-*.tar.gz' -mtime "+${KEEP_DAYS:-14}" -delete
echo "backup: $out ($(du -h "$out" | cut -f1))"
