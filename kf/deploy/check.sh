#!/bin/sh
# Is otomo ready for Kick-Flight? Changes nothing.   check.sh [kick-flight app dir]
set -eu
. "$(dirname -- "$0")/lib.sh"
until=$(($(date +%s) + 90)); bad=0; ok() { echo "  ok       $1"; }; fail() { echo "  PROBLEM  $1"; bad=1; }
for s in postgres valkey auth admin-auth config session economy chat patch ops gateway gateway_dev; do
    [ "$(docker inspect -f '{{.State.Running}}' "otomo-$s-1" 2>/dev/null)" = true ] || fail "$s is not running"
done
# One container on each network does all the asking, the way Kick-Flight's API will.
ask() { docker run --rm -i --network "$1" --entrypoint sh valkey/valkey:8-alpine -c "wget -q -S -O /dev/null $2 2>&1 | sed -n 's/.*HTTP[^ ]* \([0-9]*\).*/\1/p' | tail -n1"; }
for s in auth config session economy chat patch ops; do
    # Services that wait for the published rules look for them once a minute.
    c=; while c=$(ask otomo-net "http://$s:9090/readyz"); [ "$c" != 200 ] && [ "$(date +%s)" -lt "$until" ]; do sleep 5; done
    [ "$c" = 200 ] && ok "$s is ready" || fail "$s answers ${c:-nothing}"
done
started=$(docker inspect -f '{{.State.StartedAt}}' otomo-session-1)
while ! docker logs --since "$started" otomo-session-1 2>&1 | grep -q 'session.rank in force' && [ "$(date +%s)" -lt "$until" ]; do sleep 5; done
docker logs --since "$started" otomo-session-1 2>&1 | grep -q 'session.rank in force' && ok "ranks are loaded" || fail "ranks are not loaded; run kf/deploy/publish.sh"
for u in gateway:8080/healthz config:8081/ economy:8081/ session:8081/ chat:8081/ patch:8081/; do
    c=$(ask kf-otomo "http://otomo-$u"); [ -n "$c" ] && ok "otomo-${u%/*} answers on the kf-otomo network" || fail "otomo-${u%/*} cannot be reached on the kf-otomo network"
done
docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' otomo-auth-1 | grep -qx AUTH_CREATE_QUOTA_PER_IP_HOUR=0 \
    && ok "no limit on new accounts" || fail "new accounts are limited per hour; run kf/deploy/up.sh"
python3 - "$SECRETS/service_keys/config_gameserver.key" "$ROOT/kf/tenant" <<'P' || bad=1
import io,json,pathlib,sys,tarfile,urllib.request,urllib.error
key=open(sys.argv[1]).read().strip(); t=pathlib.Path(sys.argv[2])
want={p.stem for d in ("namespaces","documents","masters") for p in (t/d).glob("*.json")}
try: r=urllib.request.urlopen(urllib.request.Request("http://127.0.0.1:18093/internal/config/channels/live/bundle",headers={"Authorization":"Bearer "+key}),timeout=30)
except urllib.error.HTTPError as e: sys.exit(f"  PROBLEM  nothing is published yet (HTTP {e.code}); run kf/deploy/publish.sh")
have={e["namespace"] for e in json.load(tarfile.open(fileobj=io.BytesIO(r.read()),mode="r:gz").extractfile("manifest.json"))["entries"]}
if want-have: sys.exit("  PROBLEM  the release lacks "+", ".join(sorted(want-have)))
print(f"  ok       release {r.headers['X-Otomo-Release']} holds all {len(want)} documents")
P
docker logs otomo-economy-1 2>&1 | grep -E 'economy rules loaded|config refresh failed' | tail -n1 | grep -q loaded && ok "economy uses the published rules" || fail "economy has not loaded the published rules (wait a minute, then look at: docker logs otomo-economy-1)"
if [ -n "${1:-}" ]; then
    [ -n "$(get_env "$1/.env" KF_OTOMO_TOKEN_SECRET)" ] && [ -s "$(get_env "$1/.env" KF_OTOMO_KEYS_DIR)/config_gameserver.key" ] \
        && cmp -s "$(get_env "$1/.env" KF_OTOMO_KEYS_DIR)/config_gameserver.key" "$SECRETS/service_keys/config_gameserver.key" \
        && ok "Kick-Flight is linked" || fail "Kick-Flight is not linked; run kf/deploy/link-kickflight.sh $1"
fi
[ "$bad" = 0 ] && echo "OK: everything Kick-Flight needs is there" || { echo "Not ready."; exit 1; }
