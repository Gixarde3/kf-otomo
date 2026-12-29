#!/bin/sh
# Non-destructive smoke for a release or a rollback: login, match, economy read.
#
#   OTOMO_PROFILE=staging deploy/scripts/smoke-release.sh [--base-url URL] [--continue]
#                         [--min-free-servers N] [--no-enqueue] [--skip-internal]
#
# What it does, as ONE reserved smoke player (SMOKE_DEVICE_ID, a fixed valid device id: the same
# device always logs in to the same account, so repeated runs create nothing new):
#
#   login        POST /auth/anonymous -> tokens
#   me           POST /api/player/session/me/init, then GET /me (token accepted by gateway + Session)
#   matchmaker   /readyz on the matchmaker (:9090, internal); the player creates a party of one,
#                enqueues one ticket in the pool SMOKE_MM_POOL (default duo), cancels it, and leaves
#                the party. The party is left even when a check fails.
#   allocator    allocator_servers{state="free"} >= --min-free-servers (default 1 when the `gameservers`
#                profile is enabled, else 0), read from the
#                allocator's /metrics (:9090, internal)
#   economy      GET /api/player/economy/wallet for the smoke player
#
# It never writes anything but that player's profile, one party and one queue entry that it removes.
# Caveat, deliberately accepted: for the second or two between enqueue and cancel the entry is a real
# one in the pool; another party queueing at that instant could be paired with it. Pass --no-enqueue
# (or set SMOKE_ENQUEUE=0) on a profile where that is not acceptable; the matchmaker /readyz and the
# party are still checked.
#
# Reachability: login, me, match and economy go through the public edge, base URL from the selected
# profile's OTOMO_PUBLIC_BASE_URL (override: --base-url or SMOKE_BASE_URL; on the host,
# http://127.0.0.1:8080 reaches the gateway directly). The matchmaker readiness and the allocator
# free-server count are not published by any edge route, so they are read from inside otomo-net with
# the same throwaway probe container lib.sh uses (needs docker). --skip-internal drops those two
# checks (and says so); a run that skipped them is not a release gate.
#
# Output: one PASS/FAIL line per check with its duration. Exit 0 only if every check passed. It
# stops at the first failure unless --continue.

set -u

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR" || exit 2
. ./scripts/lib.sh
select_profile

BASE_URL=${SMOKE_BASE_URL:-}
CONTINUE=0
# A dedicated game-server pool exists only when the host enables the `gameservers` compose profile.
# Without it every match is peer-hosted (P2P_ENABLED) and there are no free servers to count, so
# insisting on one fails every release and its rollback. SMOKE_MIN_FREE_SERVERS or
# --min-free-servers still wins.
if [ -n "${SMOKE_MIN_FREE_SERVERS:-}" ]; then
    MIN_FREE=$SMOKE_MIN_FREE_SERVERS
else
    case ",$(sed -n 's/^COMPOSE_PROFILES=//p' .env 2>/dev/null | tr -d '\r')," in
        *,gameservers,*) MIN_FREE=1 ;;
        *) MIN_FREE=0 ;;
    esac
fi
ENQUEUE=${SMOKE_ENQUEUE:-1}
# How long a check may keep retrying while it fails with a TRANSIENT signal (503/502/504, no
# response, "queue_unavailable"). Right after a service restarts, its dependants (the matchmaker
# reloads its rules from Patch/Config on a poll) need a moment; a gate that fails on the first
# hiccup would fail every release and then fail its own rollback. Any other failure is final at
# once. 0 turns retrying off.
SETTLE=${SMOKE_SETTLE_SECONDS:-180}
SKIP_INTERNAL=0
while [ $# -gt 0 ]; do
    case $1 in
        --settle) SETTLE=${2:-}; shift 2 ;;
        --base-url) BASE_URL=${2:-}; shift 2 ;;
        --continue) CONTINUE=1; shift ;;
        --min-free-servers) MIN_FREE=${2:-}; shift 2 ;;
        --no-enqueue) ENQUEUE=0; shift ;;
        --skip-internal) SKIP_INTERNAL=1; shift ;;
        *) echo "smoke-release: unknown argument '$1'" >&2; exit 2 ;;
    esac
done
[ -n "$BASE_URL" ] || BASE_URL=$(sed -n 's/^OTOMO_PUBLIC_BASE_URL=//p' "$PROFILE_RENDER_DIR/profile.env" | tail -n 1)
[ -n "$BASE_URL" ] || die "smoke-release: no base URL (profile has no OTOMO_PUBLIC_BASE_URL; pass --base-url)"
BASE_URL=${BASE_URL%/}
case $MIN_FREE in '' | *[!0-9]*) die "smoke-release: --min-free-servers must be a number" ;; esac
case $SETTLE in '' | *[!0-9]*) die "smoke-release: --settle must be a number of seconds" ;; esac
command -v curl >/dev/null 2>&1 || die "smoke-release: curl is not on PATH"

# 43 base64url characters, 36 distinct, none repeated more than twice: passes auth's device_id
# admission (services/auth/internal/identity/deviceid.go). Reserved: never used by a client.
DEVICE_ID=${SMOKE_DEVICE_ID:-ReleaseSmokeGate0123456789abcdefghijklmnopq}
# The pool to queue in and the lobby settings that pool accepts. Both depend on the game's
# matchmaking.rules, so they come from the environment or from deploy/smoke.env (one KEY=VALUE per
# line, read here and NOT by compose, whose .env quoting would mangle JSON). A pool with a lobby section
# needs its settings, e.g. {"expedition":"expedition_1"}; with no settings the matchmaker answers 409 no_pool_for_settings.
_smoke_env() { [ -f "$DEPLOY_DIR/smoke.env" ] && sed -n "s/^$1=//p" "$DEPLOY_DIR/smoke.env" | tail -n 1 | tr -d '\r'; }
MM_POOL=${SMOKE_MM_POOL:-$(_smoke_env SMOKE_MM_POOL)}
MM_POOL=${MM_POOL:-duo}
MM_SETTINGS=${SMOKE_MM_SETTINGS:-$(_smoke_env SMOKE_MM_SETTINGS)}
MM_SETTINGS=${MM_SETTINGS:-"{}"}
# An environment that enforces a minimum client version (GATE_ENFORCE_CLIENT_VERSION=enforce, the live
# game) answers every unversioned request with 426 client_outdated, so the smoke has to present a
# version like a real client does. Set SMOKE_CLIENT_VERSION (MAJOR.MINOR.PATCH, at or above the
# channel's minimum) in the environment or deploy/smoke.env; unset sends no header, which is what an
# environment without a gate expects. SMOKE_CLIENT_PLATFORM is windows unless set.
CLIENT_VERSION=${SMOKE_CLIENT_VERSION:-$(_smoke_env SMOKE_CLIENT_VERSION)}
CLIENT_PLATFORM=${SMOKE_CLIENT_PLATFORM:-$(_smoke_env SMOKE_CLIENT_PLATFORM)}
CLIENT_PLATFORM=${CLIENT_PLATFORM:-windows}
case $CLIENT_VERSION in '' | [0-9]*.[0-9]*.[0-9]*) ;; *) die "smoke-release: SMOKE_CLIENT_VERSION must look like 1.2.3" ;; esac

TMP=$(mktemp -d)
trap 'exit 1' INT TERM

passed=0
failed=0
ACCESS= PARTY= STATUS=

now_ms() {
    _n=$(date +%s%N 2>/dev/null || true)
    case $_n in '' | *[!0-9]*) echo $(($(date +%s) * 1000)) ;; *) echo $((_n / 1000000)) ;; esac
}

# call <method> <path> [json body]: sets STATUS; body in $TMP/body. The token, when there is one,
# goes in a header file so it is never in the process list.
call() {
    _m=$1 _p=$2 _b=${3:-}
    set -- -sS --connect-timeout 5 --max-time 20 -o "$TMP/body" -w '%{http_code}' -X "$_m"
    if [ -n "$CLIENT_VERSION" ]; then
        set -- "$@" -H "X-Otomo-Client-Version: $CLIENT_VERSION" -H "X-Otomo-Platform: $CLIENT_PLATFORM"
    fi
    if [ -n "$ACCESS" ]; then
        printf 'Authorization: Bearer %s\n' "$ACCESS" >"$TMP/auth"
        set -- "$@" -H "@$TMP/auth"
    fi
    [ -n "$_b" ] && set -- "$@" -H 'Content-Type: application/json' --data "$_b"
    : >"$TMP/body"
    STATUS=$(curl "$@" "$BASE_URL$_p" 2>"$TMP/curl.err") || STATUS=000
}

# field <name>: first string/number value of a key in the last body (the bodies are flat enough).
field() {
    sed -n "s/.*\"$1\":[ ]*\"\{0,1\}\([^\",}]*\)\"\{0,1\}.*/\1/p" "$TMP/body" | head -n 1
}

# check <name> <function>: run, time, print, count. A function prints its failure reason on stdout.
check() {
    _name=$1
    _t0=$(now_ms)
    _tries=1
    while :; do
        "$2" >"$TMP/why" 2>&1 && _rc=0 || _rc=1
        _why=$(cat "$TMP/why")
        [ "$_rc" -eq 0 ] && break
        # Only transient-looking failures are retried, and only inside the settle window.
        case $_why in
            *"HTTP 503"* | *"HTTP 502"* | *"HTTP 504"* | *"503 Service"* | *"502 Bad"* | *"504 Gateway"* | *"no response"* | *queue_unavailable* | *"Connection refused"*) ;;
            *) break ;;
        esac
        [ $(($(now_ms) - _t0)) -lt $((SETTLE * 1000)) ] || break
        _tries=$((_tries + 1))
        sleep "${SMOKE_RETRY_SLEEP:-3}"
    done
    _ms=$(($(now_ms) - _t0))
    if [ "$_rc" -eq 0 ]; then
        passed=$((passed + 1))
        echo "  PASS  $_name (${_ms} ms)"
        [ "$_tries" -le 1 ] || echo "        note: passed on attempt $_tries after settling (window ${SETTLE} s)"
        [ -z "$_why" ] || echo "        note: $_why"
    else
        failed=$((failed + 1))
        echo "  FAIL  $_name (${_ms} ms): $_why" >&2
        [ "$CONTINUE" -eq 1 ] || { summary; exit 1; }
    fi
}

summary() {
    echo "smoke-release: $passed passed, $failed failed (base $BASE_URL, profile $OTOMO_PROFILE)"
}

want() { # status-wanted...: succeeds when STATUS is one of them
    for _s in "$@"; do [ "$STATUS" = "$_s" ] && return 0; done
    echo "HTTP $STATUS, want $* ($(head -c 200 "$TMP/body" 2>/dev/null | tr '\n' ' '))"
    return 1
}

c_login() {
    ACCESS=
    call POST /auth/anonymous "{\"device_id\":\"$DEVICE_ID\"}"
    want 200 || return 1
    ACCESS=$(field access_token)
    [ -n "$ACCESS" ] || { echo "200 but no access_token"; return 1; }
}
c_me() {
    [ -n "$ACCESS" ] || { echo "no token (login failed)"; return 1; }
    call POST /api/player/session/me/init
    want 200 || return 1
    call GET /api/player/session/me
    want 200 || return 1
    [ -n "$(field player_id)" ] || { echo "/me has no player_id"; return 1; }
}
c_mm_ready() {
    [ "$SKIP_INTERNAL" -eq 0 ] || { echo "skipped (--skip-internal)" >&2; return 0; }
    _l=$(http_status matchmaker 9090 /readyz || true)
    case $_l in *" 2"*) ;; *) echo "matchmaker /readyz -> ${_l:-no response}"; return 1 ;; esac
}
c_mm_queue() {
    [ -n "$ACCESS" ] || { echo "no token (login failed)"; return 1; }
    # Start from nothing. The reserved smoke player may still be in a party left by an aborted
    # earlier run, or by an earlier attempt of this very check while it settles; creating a second
    # one would fail with 409 already_in_party. The leave's own status is deliberately ignored.
    call POST /api/player/session/party/leave
    PARTY=
    call POST /api/player/session/party
    want 201 200 || return 1
    PARTY=$(field party_id)
    [ -n "$PARTY" ] || { echo "no party_id"; return 1; }
    if [ "$ENQUEUE" -eq 1 ]; then
        call POST "/api/player/match?party_id=$PARTY" "{\"pool_id\":\"$MM_POOL\",\"settings\":$MM_SETTINGS}"
        want 201 200 || return 1
        [ -n "$(field ticket_id)" ] || { echo "queued without ticket_id"; return 1; }
        call DELETE "/api/player/match?party_id=$PARTY"
        want 200 || return 1
    else
        echo "enqueue skipped (--no-enqueue)" >&2
    fi
}
c_party_leave() {
    [ -n "$PARTY" ] || return 0
    call POST /api/player/session/party/leave
    PARTY=
    want 204 200
}
c_alloc_free() {
    [ "$SKIP_INTERNAL" -eq 0 ] || { echo "skipped (--skip-internal)" >&2; return 0; }
    _free=$(http_get allocator 9090 /metrics 2>/dev/null | tr -d '\r' | sed -n 's/^allocator_servers{state="free"} *\([0-9][0-9]*\).*/\1/p' | head -n 1)
    [ -n "$_free" ] || { echo "no allocator_servers{state=\"free\"} sample"; return 1; }
    [ "$_free" -ge "$MIN_FREE" ] || { echo "$_free free game server(s), need >= $MIN_FREE"; return 1; }
}
c_wallet() {
    [ -n "$ACCESS" ] || { echo "no token (login failed)"; return 1; }
    call GET /api/player/economy/wallet
    want 200 || return 1
    case $(head -c 1 "$TMP/body") in '{' | '[') ;; *) echo "wallet body is not JSON"; return 1 ;; esac
}

# The party is left whatever happens, so a failed enqueue does not strand a party for the smoke
# player (it would make the next run's POST /party answer 409).
cleanup_party() {
    if [ -n "$PARTY" ] && [ -n "$ACCESS" ]; then
        call POST /api/player/session/party/leave
        PARTY=
    fi
}
trap 'cleanup_party; rm -rf "$TMP"' EXIT

echo "== smoke-release against $BASE_URL (profile $OTOMO_PROFILE)"
check "login: anonymous session" c_login
check "me: init + GET /me" c_me
# The matchmaker, Allocator and economy checks need their compose profile (docs/architecture/
# optional-services.md). A host that has switched one off says so here instead of failing on it.
skipped() { echo "  SKIP  $1 (compose profile '$2' is off in deploy/.env)"; }
if compose_profile_on matchmaker; then
    check "matchmaker: /readyz" c_mm_ready
    check "matchmaker: party, enqueue, cancel" c_mm_queue
    check "matchmaker: leave party" c_party_leave
else
    skipped "matchmaker: readiness, party, enqueue" matchmaker
fi
if compose_profile_on allocator; then
    check "allocator: free game servers >= $MIN_FREE" c_alloc_free
else
    skipped "allocator: free game servers" allocator
fi
if compose_profile_on economy; then
    check "economy: wallet read" c_wallet
else
    skipped "economy: wallet read" economy
fi
summary
[ "$failed" -eq 0 ]
