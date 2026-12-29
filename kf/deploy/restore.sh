#!/bin/sh
# Puts a backup.sh archive back: databases, published files, replays, keys and settings. Everything otomo holds now is replaced.
#
#   restore.sh <archive> --yes
set -eu
. "$(dirname -- "$0")/lib.sh"
[ $# = 2 ] && [ "$2" = --yes ] && [ -f "$1" ] || { sed -n '2,4p' "$0"; exit 2; }
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT; tar -C "$work" -xzf "$1"
[ -s "$work/databases.sql" ] && [ -s "$work/deploy.env" ] && [ -d "$work/secrets" ] && [ -s "$work/blobs.tar" ] || die "$1 is not a backup.sh archive"
cd "$ROOT/deploy"
docker network inspect kf-otomo >/dev/null 2>&1 || docker network create kf-otomo >/dev/null
docker ps -aq --filter label=com.docker.compose.project=otomo | xargs -r docker rm -f >/dev/null
cp "$work/deploy.env" .env; rm -rf secrets; cp -a "$work/secrets" secrets; cp "$work/valkey.conf" valkey/valkey.conf
. ./scripts/lib.sh; select_profile
$COMPOSE up -d postgres; wait_healthy postgres 60
$COMPOSE create config patch >/dev/null 2>&1 # makes the two volumes
for v in blobs recordings; do
    docker run --rm -i -v "otomo_$v:/v" --entrypoint sh valkey/valkey:8-alpine -c 'find /v -mindepth 1 -delete; tar -C /v -xf -' < "$work/$v.tar"
done
docker exec -i otomo-postgres-1 psql -q -U otomo -d postgres < "$work/databases.sql" > "$work/log" 2>&1 || true
if grep ERROR "$work/log" | grep -vE 'role "[a-z_]+" (cannot be dropped|already exists)|current user cannot be dropped'; then die "the restore reported the errors above"; fi
echo "restored. Now run kf/deploy/up.sh, then kf/deploy/check.sh."
