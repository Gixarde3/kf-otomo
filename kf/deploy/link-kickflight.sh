#!/bin/sh
# Gives Kick-Flight what it needs to talk to otomo: five service keys in <app dir>/.local/otomo-keys and two lines in
# <app dir>/.env. The running server does not read either until the new version is deployed.
#
#   link-kickflight.sh <kick-flight app dir>
set -eu
. "$(dirname -- "$0")/lib.sh"
app=${1:?usage: link-kickflight.sh <kick-flight app dir>}
[ -f "$app/.env" ] && [ -d "$app/.local" ] || die "$app is not Kick-Flight's app directory (no .env or .local)"
owner=$(stat -c '%u:%g' "$app/.env"); keys=$app/.local/otomo-keys
mkdir -p "$keys"; chmod 700 "$keys"
for k in config_gameserver economy_gameserver session_matchmaker chat_adapter patch_gameserver; do
    [ -s "$SECRETS/service_keys/$k.key" ] || die "otomo has no $k.key; run kf/deploy/up.sh first"
    install -m 600 "$SECRETS/service_keys/$k.key" "$keys/$k.key"
done
chown -R "$owner" "$keys"
cp -p "$app/.env" "$app/.env.before-otomo-$(date -u +%Y%m%d%H%M%S)"
[ -n "$(get_env "$app/.env" KF_OTOMO_TOKEN_SECRET)" ] || set_env "$app/.env" KF_OTOMO_TOKEN_SECRET "$(openssl rand -hex 32)"
set_env "$app/.env" KF_OTOMO_KEYS_DIR "$keys"
echo "linked: 5 keys in $keys, KF_OTOMO_TOKEN_SECRET and KF_OTOMO_KEYS_DIR in $app/.env"
