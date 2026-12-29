#!/bin/sh
# The matchmaker stack test (03-matchmaker §9, §12): Session, the Allocator, the
# Matchmaker and the Gateway built from the working tree and run as processes, with stand-ins for
# what is not under test, then four phases against them:
#
#   1. contract  smoke/match.hurl through the Gateway: queue, cancel, match, reconnect, end.
#   2. crash     kill -9 the Matchmaker after the Allocator reserved a server and before the
#                match was written; after a restart nothing is left holding a server, the
#                reservation is released by the repair pass, and the parties are matched again.
#   3. restart   kill the Matchmaker during a live match, end the match while it is down, and
#                restart it: the queue and the match survive, and the end reaches the parties.
#   4. load      load/queue.js: CLIENTS clients queue one lane at once; every one is placed, and
#                the p95 wait is recorded. Then the §12 invariants are checked in the databases:
#                no party in two live entries, no player in two active matches, no match with
#                two allocations, no live allocation without an active match.
#
# Stand-ins: session/smoke/keygen signs player tokens and serves the JWKS; smoketool serves
# matchmaking.rules as Patch would, runs a fleet of game servers that register, heartbeat and end
# their matches, and sits in front of the Allocator so phase 2 can hold a reservation's answer.
# Nothing goes through the Gameplay Proxy: the descriptor is checked, the UDP join is not.
#
# It runs inside ci/compose.yaml's go container (ci/scripts/smoke.sh matchmaker), which provides
# MATCHMAKER_SMOKE_POSTGRES and MATCHMAKER_SMOKE_VALKEY. Hurl and k6 are fetched at pinned
# versions: Hurl's release tarball checked against its SHA-256, k6 built with `go install`, which
# the module checksum database verifies. CLIENTS sets the load. The default, 100, is what the
# Jenkins Smoke stage runs: the test container peaks near 630 MiB at 500 clients, and that agent
# shares a 3.8 GB host with the deploy stack. The GitHub workflow runs the spec's 500.
set -u

: "${MATCHMAKER_SMOKE_POSTGRES:?set it to a Postgres URL whose user may create databases, e.g. postgres://ci:ci@postgres:5432}"
: "${MATCHMAKER_SMOKE_VALKEY:?set it to a Valkey URL without a database number, e.g. valkey://default:ci@valkey:6379}"
CLIENTS=${CLIENTS:-100}
# More servers than the load can fill, so the recorded wait is the matchmaker's and not
# a queue for capacity. FLEET below CLIENTS/2 measures the latter instead.
FLEET=${FLEET:-260}

HURL_VERSION=6.1.1
HURL_SHA256=5fc63f64997f393f21dfd8e856f6d5668046904148c8edbebbc264298597f987
K6_VERSION=v1.0.0

HERE=$(cd "$(dirname "$0")" && pwd)
SVC=$(cd "$HERE/.." && pwd)
ROOT=$(cd "$SVC/../.." && pwd)
TMP=$(mktemp -d)
BIN="$TMP/bin"
KEYS="$TMP/keys"
LOGS="$TMP/logs"
TOOLS=${TOOLS_DIR:-/root/.cache/otomo-tools}
mkdir -p "$BIN" "$KEYS" "$LOGS" "$TOOLS"

JWKS=127.0.0.1:18099
PATCH=127.0.0.1:18200
FLEET_CTL=127.0.0.1:18210
SESSION_PUB=127.0.0.1:18080 SESSION_INT=127.0.0.1:18081 SESSION_MET=127.0.0.1:19080
ALLOC=127.0.0.1:18300 ALLOC_MET=127.0.0.1:19300
PROXY=127.0.0.1:18310
MM_PUB=127.0.0.1:18400 MM_INT=127.0.0.1:18401 MM_MET=127.0.0.1:19400
GW=127.0.0.1:18500 GW_MET=127.0.0.1:19500

PG=${MATCHMAKER_SMOKE_POSTGRES%/}
VK=${MATCHMAKER_SMOKE_VALKEY%/}
MM_DB="$PG/mm_stack?sslmode=disable"
ALLOC_DB="$PG/allocator_stack?sslmode=disable"
SESSION_DB="$PG/session_stack?sslmode=disable"

pass=0
fail=0
ok()  { echo "ok   - $1"; pass=$((pass + 1)); }
bad() { echo "FAIL - $1"; fail=$((fail + 1)); }
check() { if [ "$2" = "$3" ]; then ok "$1 ($3)"; else bad "$1: want $2, got $3"; fi; }

PIDS=""
cleanup() {
	for pid in $PIDS $(cat "$TMP/mm.pid" 2>/dev/null); do kill "$pid" 2>/dev/null; done
	wait 2>/dev/null
	# CI's Postgres is a 192 MB tmpfs shared with every suite: give the space back.
	[ -x "$BIN/smoketool" ] && "$BIN/smoketool" dropdb "$PG/postgres?sslmode=disable" mm_stack allocator_stack session_stack 2>/dev/null
	if [ "$fail" -ne 0 ]; then
		for f in "$LOGS"/*.log; do echo "--- $(basename "$f") (last 25 lines)"; tail -25 "$f"; done
	fi
	rm -rf "$TMP"
}
trap cleanup EXIT INT TERM

# wait_for <label> <url> [tries]: a GET that answers 200 within the tries, 0.2 s apart.
wait_for() {
	_n=${3:-150}
	while [ "$_n" -gt 0 ]; do
		[ "$(curl -s -o /dev/null -w '%{http_code}' "$2")" = 200 ] && { ok "$1 is up"; return 0; }
		_n=$((_n - 1))
		sleep 0.2
	done
	bad "$1 did not answer 200 at $2"
	return 1
}

# key <name>: a service key as deploy/scripts/generate-secrets.sh writes one.
key() { openssl rand 32 | openssl base64 -A | tr '+/' '-_' | tr -d '=' >"$KEYS/$1.key"; }

# player <state-file> <token> <party>: the party's state as GET /api/player/match answers it.
state() {
	curl -s -H "Authorization: Bearer $1" "http://$GW/api/player/match?party_id=$2" |
		sed -n 's/.*"state":"\([a-z_]*\)".*/\1/p'
}

# until_state <label> <token> <party> <state> [tries]: polls until the party reads that state.
until_state() {
	_n=${5:-120}
	while [ "$_n" -gt 0 ]; do
		[ "$(state "$2" "$3")" = "$4" ] && { ok "$1"; return 0; }
		_n=$((_n - 1))
		sleep 0.25
	done
	bad "$1: the party still reads $(state "$2" "$3"), want $4"
	return 1
}

# new_party <token>: a profile and a fresh party for that player; prints the party id.
new_party() {
	curl -s -o /dev/null -X POST -H "Authorization: Bearer $1" "http://$GW/api/player/session/me/init"
	curl -s -X POST -H "Authorization: Bearer $1" "http://$GW/api/player/session/party" |
		sed -n 's/.*"party_id":"\([0-9a-f-]*\)".*/\1/p'
}

# queue <token> <party>: queues the party in the duo pool; prints the status code.
queue() {
	curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $1" \
		-H 'Content-Type: application/json' -d '{"pool_id":"duo","settings":{}}' \
		"http://$GW/api/player/match?party_id=$2"
}

token() { "$BIN/keygen" token "$TMP" player "$(cat /proc/sys/kernel/random/uuid)"; }

start_matchmaker() {
	MATCHMAKER_DATABASE_URL="$MM_DB" \
	MATCHMAKER_VALKEY_URL="$VK/5" \
	MATCHMAKER_LISTEN_ADDR="$MM_PUB" MATCHMAKER_INTERNAL_ADDR="$MM_INT" MATCHMAKER_METRICS_ADDR="$MM_MET" \
	MATCHMAKER_CALLBACK_KEY_PATH="$KEYS/matchmaker_allocator.key" \
	MATCHMAKER_GAMESERVER_KEY_PATH="$KEYS/matchmaker_gameserver.key" \
	MATCHMAKER_CHAT_KEY_PATH="$KEYS/matchmaker_chat.key" \
	MATCHMAKER_ECONOMY_URL=http://127.0.0.1:1 MATCHMAKER_ECONOMY_KEY_FILE="$KEYS/economy_matchmaker.key" \
	MATCHMAKER_ALLOCATOR_URL="http://$PROXY" MATCHMAKER_ALLOCATOR_KEY_FILE="$KEYS/allocator_matchmaker.key" \
	MATCHMAKER_SESSION_URL="http://$SESSION_INT" MATCHMAKER_SESSION_KEY_FILE="$KEYS/session_matchmaker.key" \
	MATCHMAKER_PATCH_URL="http://$PATCH" MATCHMAKER_PATCH_KEY_FILE="$KEYS/patch_matchmaker.key" \
	MATCHMAKER_RULES_POLL_INTERVAL=2s \
	MATCHMAKER_PLAYER_JWKS_URL="http://$JWKS/player.jwks.json" \
	MATCHMAKER_PLAYER_ISSUER=https://auth.otomo.internal MATCHMAKER_PLAYER_AUDIENCE=otomo:player \
	MATCHMAKER_FORMATION_CLAIM_TTL=5s MATCHMAKER_REPAIR_INTERVAL=2s MATCHMAKER_REPAIR_MIN_AGE=3s \
	MATCHMAKER_DB_MAX_CONNS=20 \
		"$BIN/matchmaker" serve >>"$LOGS/matchmaker.log" 2>&1 &
	echo $! >"$TMP/mm.pid"
}

echo "=== tools ==="
HURL_DIR="$TOOLS/hurl-$HURL_VERSION"
if [ ! -x "$HURL_DIR/bin/hurl" ]; then
	_tgz="$TMP/hurl.tgz"
	curl -fsSL -o "$_tgz" "https://github.com/Orange-OpenSource/hurl/releases/download/$HURL_VERSION/hurl-$HURL_VERSION-x86_64-unknown-linux-gnu.tar.gz" || { echo "cannot fetch hurl" >&2; exit 1; }
	echo "$HURL_SHA256  $_tgz" | sha256sum -c - >/dev/null || { echo "hurl $HURL_VERSION does not match its pinned SHA-256" >&2; exit 1; }
	mkdir -p "$HURL_DIR" && tar -xzf "$_tgz" -C "$HURL_DIR" --strip-components=1
fi
# Hurl links libxml2, which the Go image does not carry.
if ! "$HURL_DIR/bin/hurl" --version >/dev/null 2>&1; then
	(apt-get update -qq && apt-get install -y -qq --no-install-recommends libxml2) >"$LOGS/apt.log" 2>&1 || { echo "cannot install libxml2 for hurl" >&2; exit 1; }
fi
HURL="$HURL_DIR/bin/hurl"
K6="$TOOLS/k6-$K6_VERSION"
if [ ! -x "$K6" ]; then
	(cd "$TMP" && GOBIN="$TMP/k6bin" GOFLAGS= GOWORK=off go install "go.k6.io/k6@$K6_VERSION") >"$LOGS/k6-build.log" 2>&1 || { tail -20 "$LOGS/k6-build.log"; echo "cannot build k6" >&2; exit 1; }
	mv "$TMP/k6bin/k6" "$K6"
fi
echo "$("$HURL" --version | head -1); $("$K6" version | head -1)"

echo "=== build ==="
(cd "$ROOT/services/session" && go build -o "$BIN/session" . && go build -o "$BIN/keygen" ./smoke/keygen) &&
	(cd "$ROOT/services/allocator" && go build -o "$BIN/allocator" .) &&
	(cd "$ROOT/services/gateway" && go build -o "$BIN/gateway" .) &&
	(cd "$SVC" && go build -o "$BIN/matchmaker" . && go build -o "$BIN/smoketool" ./smoke/smoketool) ||
	{ echo "the build failed" >&2; exit 1; }
ok "session, allocator, gateway, matchmaker and the stand-ins built"

echo "=== keys, databases, stand-ins ==="
for k in allocator_matchmaker matchmaker_allocator session_matchmaker allocator_session allocator_gameserver \
	session_allocator allocator_proxy allocator_dashboard matchmaker_gameserver matchmaker_chat economy_matchmaker patch_matchmaker; do
	key "$k"
done
"$BIN/allocator" genkey -out "$KEYS/allocator_signing.pem" >"$LOGS/genkey.log" 2>&1 || { bad "allocator genkey"; exit 1; }
"$BIN/keygen" init "$TMP" >/dev/null || { bad "keygen init"; exit 1; }
"$BIN/smoketool" mkdb "$PG/postgres?sslmode=disable" mm_stack allocator_stack session_stack || { bad "create the databases"; exit 1; }
SESSION_DATABASE_URL="$SESSION_DB" "$BIN/session" migrate >"$LOGS/migrate-session.log" 2>&1 &&
	ALLOCATOR_DATABASE_URL="$ALLOC_DB" "$BIN/allocator" migrate >"$LOGS/migrate-allocator.log" 2>&1 &&
	MATCHMAKER_DATABASE_URL="$MM_DB" "$BIN/matchmaker" migrate >"$LOGS/migrate-matchmaker.log" 2>&1 ||
	{ bad "migrate"; exit 1; }
ok "three fresh databases, migrated"

"$BIN/keygen" serve "$TMP" "$JWKS" >"$LOGS/jwks.log" 2>&1 &
PIDS="$PIDS $!"
"$BIN/smoketool" patch "$PATCH" "$HERE/rules.json" >"$LOGS/patch.log" 2>&1 &
PIDS="$PIDS $!"
wait_for "the JWKS stand-in" "http://$JWKS/player.jwks.json" || exit 1

echo "=== services ==="
SESSION_DATABASE_URL="$SESSION_DB" SESSION_VALKEY_URL="$VK/4" \
SESSION_LISTEN_ADDR="$SESSION_PUB" SESSION_INTERNAL_ADDR="$SESSION_INT" SESSION_METRICS_ADDR="$SESSION_MET" \
SESSION_MATCHMAKER_KEY_PATH="$KEYS/session_matchmaker.key" \
SESSION_PLAYER_JWKS_URL="http://$JWKS/player.jwks.json" \
SESSION_PLAYER_ISSUER=https://auth.otomo.internal SESSION_PLAYER_AUDIENCE=otomo:player \
SESSION_STAFF_JWKS_URL="http://$JWKS/staff.jwks.json" \
SESSION_STAFF_ISSUER=https://php-admin.otomo.internal SESSION_STAFF_AUDIENCE=otomo:staff \
	"$BIN/session" serve >"$LOGS/session.log" 2>&1 &
PIDS="$PIDS $!"

ALLOCATOR_DATABASE_URL="$ALLOC_DB" ALLOCATOR_DB_MAX_CONNS=20 \
ALLOCATOR_LISTEN_ADDR="$ALLOC" ALLOCATOR_METRICS_ADDR="$ALLOC_MET" \
ALLOCATOR_SIGNING_KEY_PATH="$KEYS/allocator_signing.pem" \
ALLOCATOR_SESSION_KEY_PATH="$KEYS/allocator_session.key" \
ALLOCATOR_GAMESERVER_KEY_PATH="$KEYS/allocator_gameserver.key" \
ALLOCATOR_CALLBACK_KEY_PATH="$KEYS/session_allocator.key" \
ALLOCATOR_PROXY_KEY_PATH="$KEYS/allocator_proxy.key" \
ALLOCATOR_MATCHMAKER_KEY_PATH="$KEYS/allocator_matchmaker.key" \
ALLOCATOR_DASHBOARD_KEY_PATH="$KEYS/allocator_dashboard.key" \
ALLOCATOR_MATCHMAKER_CALLBACK_KEY_PATH="$KEYS/matchmaker_allocator.key" \
ALLOCATOR_SESSION_URL="http://$SESSION_INT" ALLOCATOR_MATCHMAKER_URL="http://$MM_INT" \
ALLOCATOR_PUBLIC_ADDRESS=127.0.0.1 ALLOCATOR_PUBLIC_PORT=27000 \
	"$BIN/allocator" serve >"$LOGS/allocator.log" 2>&1 &
PIDS="$PIDS $!"

"$BIN/smoketool" proxy "$PROXY" "http://$ALLOC" "$TMP/held" >"$LOGS/proxy.log" 2>&1 &
PIDS="$PIDS $!"
start_matchmaker

GATEWAY_LISTEN_ADDR="$GW" GATEWAY_METRICS_ADDR="$GW_MET" \
GATEWAY_PLAYER_JWKS_URL="http://$JWKS/player.jwks.json" \
GATEWAY_PLAYER_ISSUER=https://auth.otomo.internal GATEWAY_PLAYER_AUDIENCE=otomo:player \
GATEWAY_STAFF_JWKS_URL="http://$JWKS/staff.jwks.json" \
GATEWAY_STAFF_ISSUER=https://php-admin.otomo.internal GATEWAY_STAFF_AUDIENCE=otomo:staff \
GATEWAY_UPSTREAM_SESSION_URL="http://$SESSION_PUB" GATEWAY_UPSTREAM_MATCHMAKER_URL="http://$MM_PUB" \
GATEWAY_UPSTREAM_AUTH_URL=http://127.0.0.1:1 GATEWAY_UPSTREAM_PATCH_URL=http://127.0.0.1:1 \
GATEWAY_UPSTREAM_ECONOMY_URL=http://127.0.0.1:1 GATEWAY_UPSTREAM_CHAT_URL=http://127.0.0.1:1 \
GATEWAY_UPSTREAM_ALLOCATOR_URL="http://$ALLOC" \
GATEWAY_RATE_LIMIT_RPS=100000 GATEWAY_RATE_LIMIT_BURST=100000 \
GATEWAY_MATCH_RATE_LIMIT_RPS=100000 GATEWAY_MATCH_RATE_LIMIT_BURST=100000 \
	"$BIN/gateway" >"$LOGS/gateway.log" 2>&1 &
PIDS="$PIDS $!"

wait_for "session" "http://$SESSION_MET/readyz" || exit 1
wait_for "allocator" "http://$ALLOC_MET/readyz" || exit 1
wait_for "matchmaker" "http://$MM_MET/readyz" || exit 1
wait_for "gateway" "http://$GW_MET/readyz" || exit 1

"$BIN/smoketool" fleet "$FLEET_CTL" "http://$ALLOC" "$KEYS/allocator_gameserver.key" "$FLEET" >"$LOGS/fleet.log" 2>&1 &
PIDS="$PIDS $!"
_n=100
until curl -s -o /dev/null -X POST "http://$FLEET_CTL/hold?d=0s" 2>/dev/null || [ "$_n" -eq 0 ]; do _n=$((_n - 1)); sleep 0.2; done
[ "$_n" -gt 0 ] && ok "$FLEET game servers registered" || { bad "the game-server fleet did not start"; exit 1; }
# The rules arrive on the loader's first poll; an enqueue before that is 503 queue_unavailable.
_n=50
until grep -q '"matchmaking rules loaded"' "$LOGS/matchmaker.log" || [ "$_n" -eq 0 ]; do _n=$((_n - 1)); sleep 0.2; done
[ "$_n" -gt 0 ] && ok "matchmaking.rules loaded from the Patch stand-in" || bad "matchmaking.rules never loaded"

echo "=== 1. contract (smoke/match.hurl) ==="
if "$HURL" --test --color \
	--variable gateway="http://$GW" --variable allocator="http://$ALLOC" \
	--variable mm_key="$(cat "$KEYS/allocator_matchmaker.key")" \
	--variable gs_key="$(cat "$KEYS/allocator_gameserver.key")" \
	--variable token_a="$(token)" --variable token_b="$(token)" \
	"$HERE/match.hurl" >"$LOGS/hurl.log" 2>&1; then
	ok "match.hurl: $(grep -c '^\(POST\|GET\|DELETE\) ' "$HERE/match.hurl") requests through the gateway"
else
	bad "match.hurl failed"
	cat "$LOGS/hurl.log"
fi

echo "=== 2. crash after the reservation, before the match is written ==="
TA=$(token) TB=$(token)
PA=$(new_party "$TA") PB=$(new_party "$TB")
rm -f "$TMP/held"
curl -s -o /dev/null -X POST "http://$PROXY/__delay?d=8s"
check "first party queued" 201 "$(queue "$TA" "$PA")"
check "second party queued" 201 "$(queue "$TB" "$PB")"
_n=100
until [ -s "$TMP/held" ] || [ "$_n" -eq 0 ]; do _n=$((_n - 1)); sleep 0.1; done
DEAD=$(cat "$TMP/held" 2>/dev/null)
if [ -n "$DEAD" ]; then
	ok "the Allocator reserved a server for match $DEAD and its answer is held"
	kill -9 "$(cat "$TMP/mm.pid")"
	wait "$(cat "$TMP/mm.pid")" 2>/dev/null
	ok "the matchmaker was killed with -9 before writing the match"
else
	bad "no reservation reached the proxy"
fi
curl -s -o /dev/null -X POST "http://$PROXY/__delay?d=0s"
_allocs() { curl -s -H "Authorization: Bearer $(cat "$KEYS/allocator_matchmaker.key")" "http://$ALLOC/internal/matches/$1"; }
case "$(_allocs "$DEAD")" in *'"status":"reserved"'*) ok "the dead formation's reservation is live at the Allocator" ;; *) bad "the dead formation's reservation is not live: $(_allocs "$DEAD")" ;; esac
start_matchmaker
wait_for "matchmaker after kill -9" "http://$MM_MET/readyz" || exit 1
# The claim (5 s) expires, the sweep returns the parties and records the match, the repair pass
# (2 s) releases the reservation, and formation places the parties in a new match.
until_state "the first party is matched again after the restart" "$TA" "$PA" in_match 160
until_state "the second party is matched again after the restart" "$TB" "$PB" in_match 40
_n=80
until _allocs "$DEAD" | grep -q '"end_reason":"released"' || [ "$_n" -eq 0 ]; do _n=$((_n - 1)); sleep 0.25; done
case "$(_allocs "$DEAD")" in
*'"status":"ended"'*'"end_reason":"released"'* | *'"end_reason":"released"'*'"status":"ended"'*) ok "the dead formation's server was released by the repair pass, not left to expire" ;;
*) bad "the dead formation's reservation was not released: $(_allocs "$DEAD")" ;;
esac
"$BIN/smoketool" invariants "$MM_DB" "$ALLOC_DB" >"$LOGS/invariants-crash.log" 2>&1 &&
	ok "no orphan and no double match after the crash" || { bad "invariants after the crash"; cat "$LOGS/invariants-crash.log"; }

echo "=== 3. restart during a live match ==="
TC=$(token)
PC=$(new_party "$TC")
check "a third party queues alone" 201 "$(queue "$TC" "$PC")"
LIVE=$(curl -s -H "Authorization: Bearer $TA" "http://$GW/api/player/match?party_id=$PA" | sed -n 's/.*"match_id":"\([0-9a-f-]*\)".*/\1/p')
kill -9 "$(cat "$TMP/mm.pid")"
wait "$(cat "$TMP/mm.pid")" 2>/dev/null
ok "the matchmaker was killed with -9 during match $LIVE"
# The game server ends the match while the matchmaker is down: the Allocator's callback fails
# and its outbox keeps it; the repair pass would find it too.
_held=$(_allocs "$LIVE")
_srv=$(echo "$_held" | sed -n 's/.*"server_id":"\([^"]*\)".*/\1/p')
_alloc=$(echo "$_held" | sed -n 's/.*"allocation_id":"\([0-9a-f-]*\)".*/\1/p')
check "the game server ends the match while the matchmaker is down" 204 "$(curl -s -o /dev/null -w '%{http_code}' -X POST \
	-H "Authorization: Bearer $(cat "$KEYS/allocator_gameserver.key")" -H 'Content-Type: application/json' \
	-d "{\"allocation_id\":\"$_alloc\"}" "http://$ALLOC/internal/servers/$_srv/ended")"
start_matchmaker
wait_for "matchmaker after the restart" "http://$MM_MET/readyz" || exit 1
check "the lone party is still queued after the restart" queued "$(state "$TC" "$PC")"
until_state "the ended match's first party reads idle" "$TA" "$PA" idle 160
until_state "the ended match's second party reads idle" "$TB" "$PB" idle 40
curl -s -o /dev/null -X DELETE -H "Authorization: Bearer $TC" "http://$GW/api/player/match?party_id=$PC"

echo "=== 4. load: $CLIENTS clients (load/queue.js) ==="
curl -s -o /dev/null -X POST "http://$FLEET_CTL/hold?d=3s"
_i=0
printf '[' >"$TMP/tokens.json"
while [ "$_i" -lt "$CLIENTS" ]; do
	[ "$_i" -gt 0 ] && printf ',' >>"$TMP/tokens.json"
	printf '"%s"' "$(token)" >>"$TMP/tokens.json"
	_i=$((_i + 1))
done
printf ']' >>"$TMP/tokens.json"
if "$K6" run --quiet --no-color -e GATEWAY="http://$GW" -e TOKENS="$TMP/tokens.json" -e CLIENTS="$CLIENTS" \
	-e SUMMARY="$TMP/queue-summary.txt" "$SVC/load/queue.js" >"$LOGS/k6.log" 2>&1; then
	ok "every one of $CLIENTS clients was placed"
else
	bad "load/queue.js failed its thresholds"
	tail -30 "$LOGS/k6.log"
fi
"$BIN/smoketool" invariants "$MM_DB" "$ALLOC_DB" >"$TMP/invariants.txt" 2>&1 &&
	ok "the §12 invariants hold after the load" || bad "an invariant does not hold after the load"

echo
echo "=== evidence ==="
cat "$TMP/queue-summary.txt" 2>/dev/null
cat "$TMP/invariants.txt" 2>/dev/null
echo "matches ended by the fleet     $(curl -s "http://$FLEET_CTL/ended")"
echo
echo "passed $pass, failed $fail"
[ "$fail" -eq 0 ]
