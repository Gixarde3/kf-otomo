#!/bin/sh
# Publishes everything Kick-Flight reads from otomo as one release on the channel "live": the economy, the rules, the bots
# and the game's balance tables. The tables are the ones the running server uses now, read from its own files.
#
#   publish.sh <kick-flight app dir> <checkout of the new kick-flight version> [--dry-run]
#   publish.sh --economy [--dry-run]       only this repository's documents (economy, shop, draws, missions, rank, chat)
#   publish.sh --reference [--dry-run]     those and this repository's old copy of the tables, for a test machine
set -eu
. "$(dirname -- "$0")/lib.sh"
live=$ROOT/kf/live
if [ "${1:-}" = --reference ]; then
    shift; tables=$ROOT/kf/tenant/masters; bots=$ROOT/kf/tenant/documents
    echo "WARNING: publishing the repository's balance copy, not the live server's"
elif [ "${1:-}" = --economy ]; then
    shift; tables=; bots=
else
    [ $# -ge 2 ] || { sed -n '2,9p' "$0"; exit 2; }
    python3 "$ROOT/kf/tools/import_live_balance.py" --app-dir "$1" --checkout "$2" --out "$live"
    shift 2; tables=$live/masters; bots=$live/documents
fi
work=$(mktemp -d); trap 'rm -rf "$work"' EXIT; mkdir "$work/docs" "$work/schemas"
cp "$ROOT"/kf/tenant/namespaces/*.json "$work/docs/"
[ -z "$tables" ] || cp "$tables"/*.json "$bots"/*.json "$work/docs/"
cp "$ROOT"/kf/tenant/schemas/*.json "$ROOT"/kf/tenant/masters-schemas/*.json "$ROOT"/kf/tenant/documents-schemas/*.json "$work/schemas/"
python3 "$ROOT/kf/tools/publish_namespaces.py" --docs "$work/docs" --schemas "$work/schemas" --channel live \
    --message "Kick-Flight $(date -u +%Y-%m-%dT%H:%MZ)" --admin-base http://127.0.0.1:8090 --config-base http://127.0.0.1:8090 \
    --config-internal http://127.0.0.1:18093 --bundle-key-file "$SECRETS/service_keys/config_gameserver.key" \
    --password-file "$SECRETS/admin_auth/root_password" "$@"
