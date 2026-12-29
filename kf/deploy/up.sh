#!/bin/sh
# Builds and starts otomo for Kick-Flight on this machine. Safe to run again; also how an update is installed.
# Does not touch Kick-Flight itself.
set -eu
. "$(dirname -- "$0")/lib.sh"
cd "$ROOT/deploy"
docker network inspect kf-otomo >/dev/null 2>&1 || docker network create kf-otomo >/dev/null
[ -f .env ] || ./scripts/generate-secrets.sh
version=kf-$(cat "$ROOT/kf/VERSION" | head -n1)
set_env .env OTOMO_OPTIONAL_SERVICES_CHOSEN yes
set_env .env OTOMO_COMPOSE_FILES compose.kf.yaml
set_env .env GATEWAY_BIND_ADDR 127.0.0.1
set_env .env GATEWAY_PORT 18091
set_env .env GATEWAY_DEV_PORT 8090
# All players share one address here, so the per-address limits have to fit everybody at once.
set_env .env GATEWAY_RATE_LIMIT_RPS 500
set_env .env GATEWAY_RATE_LIMIT_BURST 1000
set_env .env GATEWAY_LOGIN_RATE_LIMIT_RPS 50
set_env .env GATEWAY_LOGIN_RATE_LIMIT_BURST 100
set_env .env GATEWAY_MATCH_RATE_LIMIT_RPS 100
set_env .env GATEWAY_MATCH_RATE_LIMIT_BURST 400
for tag in $(sed -n 's/^\(OTOMO_[A-Z0-9_]*_TAG\)=.*/\1/p' .env.example); do set_env .env "$tag" "$version"; done
./scripts/generate-secrets.sh >/dev/null
for d in service_keys jwks admin_auth allocator; do [ ! -d "secrets/$d" ] || chown -R 65532:65532 "secrets/$d"; done
# Economy does not start without its rules, and the rules can only be published to a running otomo. So the first install
# starts everything else, publishes the documents of kf/tenant/namespaces, and then adds economy.
if ! docker volume inspect otomo_postgres-data >/dev/null 2>&1 || [ "$(get_env .env COMPOSE_PROFILES)" != economy,chat ]; then
    set_env .env COMPOSE_PROFILES chat
    ./scripts/up.sh
    sh "$ROOT/kf/deploy/publish.sh" --economy
    set_env .env COMPOSE_PROFILES economy,chat
fi
./scripts/up.sh
echo; echo "otomo $version is running. Next: kf/deploy/publish.sh (runbook, step 3)."
