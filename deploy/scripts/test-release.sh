#!/bin/sh
# Tests for release.sh, rollback.sh, smoke-release.sh and release-lib.sh.
#
# No Docker, no network, no Postgres: `docker` and `curl` are FAKES on PATH that log every call to
# a file and answer from small state files, in a sandbox copy of deploy/ and the migrations. What
# that proves is the ORDER and the DECISIONS (migrate before up, readiness aborts, auto-rollback,
# refusal on a breaking migration, what the record says). What it cannot prove is that the real
# Compose, goose and Postgres behave as the fakes say; that is the staging run in ROLLBACK.md.
#
# Usage: sh deploy/scripts/test-release.sh

set -u

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
DEPLOY_DIR=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
REPO_DIR=$(CDPATH= cd -- "$DEPLOY_DIR/.." && pwd)

BASE=$(mktemp -d "${TMPDIR:-/tmp}/release-test.XXXXXX")
trap 'rm -rf "$BASE"' EXIT INT TERM
failures=0
fail() { echo "  FAIL: $1" >&2; failures=$((failures + 1)); }
pass() { echo "  ok: $1"; }
ok_if() { # label cmd...
    _l=$1
    shift
    if "$@"; then pass "$_l"; else fail "$_l"; fi
}
ls_q() { ls "$@" >/dev/null 2>&1; }
has() { grep -q -- "$2" "$1"; }                       # file pattern
lineno() { grep -n -- "$2" "$1" | head -n 1 | cut -d: -f1; }   # file pattern

# --- fakes -------------------------------------------------------------------------
FAKEBIN=$BASE/bin
mkdir -p "$FAKEBIN"
cat >"$FAKEBIN/sleep" <<'EOF'
#!/bin/sh
exit 0
EOF
cat >"$FAKEBIN/docker" <<'EOF'
#!/bin/sh
# FAKE docker. State in $F. Logs "docker ..." per call.
echo "docker $*" >>"$F/calls"
tagof() { # ref -> tag
    case $1 in sha256:img_*) echo "${1#sha256:img_}" ;; *:*) echo "${1##*:}" ;; *) echo "$1" ;; esac
}
hash() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }
if [ "$1" = compose ]; then
    shift
    while [ $# -gt 0 ]; do case $1 in --env-file | -f) shift 2 ;; *) break ;; esac; done
    sub=$1
    shift
    case $sub in
        ps)
            for last; do :; done
            case $last in
                postgres) [ -z "${FAKE_NO_POSTGRES:-}" ] && echo cid_postgres ;;
                -q | ps) ;;
                *) [ -f "$F/running_$last" ] && echo "cid_$last" ;;
            esac
            exit 0 ;;
        build | push) [ -z "${FAKE_FAIL_BUILD:-}" ] || exit 1; echo "$sub $*" >>"$F/calls"; exit 0 ;;
        run)
            for last; do :; done
            echo "MIGRATE $last" >>"$F/calls"
            [ -z "${FAKE_FAIL_MIGRATE:-}" ] || { echo "goose: boom" >&2; exit 1; }
            db=${last%-migrate}; db=$(echo "$db" | tr - _)
            [ -f "$F/migrate_to_$db" ] && cp "$F/migrate_to_$db" "$F/ver_$db"
            exit 0 ;;
        up)
            for last; do :; done
            [ -z "${FAKE_FAIL_UP:-}" ] || exit 1
            var=OTOMO_$(echo "$last" | tr 'a-z-' 'A-Z_')_TAG
            eval "t=\${$var:-}"
            [ -n "$t" ] || t=$(sed -n "s/^$var=//p" .env | tail -n 1)
            echo "$t" >"$F/running_$last"
            echo "UP $last $t" >>"$F/calls"
            exit 0 ;;
        stop) for last; do :; done; echo "STOP $last" >>"$F/calls"; rm -f "$F/running_$last"; exit 0 ;;
        exec)
            cmd=$*
            db=$(echo "$cmd" | sed -n 's/.* -d \([a-z_]*\).*/\1/p' | head -n 1)
            case $cmd in
                *to_regclass*) if [ -n "${FAKE_NO_GOOSE_TABLE:-}" ]; then echo f; else echo t; fi ;;
                *MAX\(version_id\)*) [ -z "${FAKE_PSQL_FAIL:-}" ] || exit 1; cat "$F/ver_$db" ;;
                *pg_dump*) if [ -n "${FAKE_FAIL_DUMP:-}" ]; then echo "pg_dump: error"; else echo "PGDMP fake dump of $db"; fi ;;
                *pg_restore*) cat >/dev/null; echo "RESTORE $db" >>"$F/calls"
                    [ -f "$F/restore_to_$db" ] && cp "$F/restore_to_$db" "$F/ver_$db" ;;
            esac
            exit 0 ;;
    esac
    exit 0
fi
case $1 in
    pull) [ -z "${FAKE_PULL_FAIL:-}" ] || exit 1; exit 0 ;;
    image)
        [ -z "${FAKE_NO_DIGEST:-}" ] || exit 1
        ref=$(for a; do :; done; echo "$a")
        case $* in
            *RepoDigests*) echo "127.0.0.1:5000/x@sha256:$(hash "$(tagof "$ref")")${FAKE_DIGEST_SALT:-}" ;;
            *) echo "sha256:id-$(tagof "$ref")" ;;
        esac
        exit 0 ;;
    inspect)
        cid=$(for a; do :; done; echo "$a")
        svc=${cid#cid_}
        [ -f "$F/running_$svc" ] || exit 1
        echo "sha256:img_$(cat "$F/running_$svc")"
        exit 0 ;;
    run)
        cmd=$*
        # The probe is `wget -q -S -O - 'http://<host>:<port><path>'` (lib.sh http_get).
        path=$(echo "$cmd" | sed -n "s|.*http://[^/]*\(/[^' ]*\).*|\1|p")
        host=$(echo "$cmd" | sed -n "s|.*http://\([^:/]*\):.*|\1|p")
        if [ "$path" = /metrics ]; then
            printf 'HTTP/1.0 200 OK\r\n\r\n# HELP allocator_servers x\r\nallocator_servers{state="free"} %s\r\nallocator_servers{state="busy"} 0\r\n' "$(cat "$F/free_servers" 2>/dev/null || echo 2)"
            exit 0
        fi
        run=$(cat "$F/running_$host" 2>/dev/null || true)
        if [ -f "$F/notready_$host" ] || { [ -n "${FAKE_BAD_READY_TAG:-}" ] && [ "$run" = "${FAKE_BAD_READY_TAG:-}" ]; }; then
            printf 'HTTP/1.0 503 Service Unavailable\r\n\r\n'
        else
            printf 'HTTP/1.0 200 OK\r\n\r\n'
        fi
        exit 0 ;;
esac
exit 0
EOF
cat >"$FAKEBIN/curl" <<'EOF'
#!/bin/sh
# FAKE curl for the player edge. Logs "METHOD PATH".
out= method=GET url= data=
while [ $# -gt 0 ]; do
    case $1 in
        -o) out=$2; shift 2 ;;
        -X) method=$2; shift 2 ;;
        --data) data=$2; shift 2 ;;
        -H) case $2 in @*) ;; *) echo "$2" >>"$F/curl_headers" ;; esac; shift 2 ;;
        -w | --connect-timeout | --max-time) shift 2 ;;
        -*) shift ;;
        *) url=$1; shift ;;
    esac
done
path=$(printf '%s' "$url" | sed 's|^[a-z]*://[^/]*||')
echo "$method $path" >>"$F/curl_calls"
[ -z "$data" ] || echo "$method $path $data" >>"$F/curl_bodies"
code=200 body='{}'
case "$method $path" in
    "POST /auth/anonymous") body='{"access_token":"aaa.bbb.ccc","refresh_token":"r1","schema_version":1}' ;;
    "POST /api/player/session/me/init" | "GET /api/player/session/me") body='{"player_id":"p-1","display_name":"smoke"}' ;;
    "POST /api/player/session/party")
        # FAKE_STUCK_PARTY: the smoke player is already in a party (left by an aborted run) until
        # a leave is received, like the real Session answers 409 already_in_party.
        if [ -n "${FAKE_STUCK_PARTY:-}" ] && [ -f "$F/stuck_party" ]; then
            code=409 body='{"error":{"code":"already_in_party","message":"you are already in a party; leave it first"}}'
        else
            code=201 body='{"party_id":"party-1"}'
        fi ;;
    "POST /api/player/session/party/leave") rm -f "$F/stuck_party"; code=204 body= ;;
    "POST /api/player/match?"*) code=201 body='{"state":"queued","ticket_id":"q_1"}' ;;
    "DELETE /api/player/match?"*) body='{"cancelled":true}' ;;
    "POST /api/player/session/party/leave") code=204 body= ;;
    "GET /api/player/economy/wallet") body='{"balances":[]}' ;;
esac
if [ -n "${FAKE_BAD_SMOKE_TAG:-}" ]; then
    for r in "$F"/running_*; do
        [ -f "$r" ] && [ "$(cat "$r")" = "$FAKE_BAD_SMOKE_TAG" ] && [ "$path" = /api/player/economy/wallet ] && { code=500 body='{"error":{"code":"internal"}}'; }
    done
fi
[ -z "${FAKE_FAIL_PATH:-}" ] || case $path in *"$FAKE_FAIL_PATH"*) code=500 body='{"error":{"code":"boom"}}' ;; esac
# FAKE_TRANSIENT_PATH: the first FAKE_TRANSIENT_COUNT calls to that path answer 503 queue_unavailable
# (a dependant that has not finished reloading after a restart), then it behaves normally.
if [ -n "${FAKE_TRANSIENT_PATH:-}" ]; then
    case $path in *"$FAKE_TRANSIENT_PATH"*)
        _n=$(cat "$F/transient_n" 2>/dev/null || echo 0)
        if [ "$_n" -lt "${FAKE_TRANSIENT_COUNT:-2}" ]; then
            echo $((_n + 1)) >"$F/transient_n"
            code=503 body='{"error":{"code":"queue_unavailable","message":"no matchmaking rules are loaded yet; try again shortly"}}'
        fi ;;
    esac
fi
[ -z "$out" ] || printf '%s' "$body" >"$out"
printf '%s' "$code"
EOF
chmod +x "$FAKEBIN"/*

# --- sandbox -------------------------------------------------------------------------
# new_sandbox <name>: a repo-shaped tree with deploy/ (scripts, compose, profiles), the real
# migrations, a .env naming OLD tags, and fake state: auth runs "oldtag" at goose version 2, and
# the new auth image carries migration 3.
new_sandbox() {
    S=$BASE/$1
    mkdir -p "$S/deploy" "$S/services"
    cp -R "$DEPLOY_DIR/scripts" "$DEPLOY_DIR/profiles" "$DEPLOY_DIR/compose.yaml" "$S/deploy/"
    for d in "$REPO_DIR"/services/*/migrations; do
        n=$(basename "$(dirname "$d")")
        mkdir -p "$S/services/$n"
        cp -R "$d" "$S/services/$n/"
    done
    : >"$S/deploy/.env"
    for v in $(grep -o 'OTOMO_[A-Z0-9_]*_TAG' "$DEPLOY_DIR/compose.yaml" | sort -u); do echo "$v=oldtag" >>"$S/deploy/.env"; done
    F=$S/fake
    mkdir -p "$F"
    for svc in postgres auth session gateway matchmaker allocator economy gateway_dev; do echo oldtag >"$F/running_$svc"; done
    echo 2 >"$F/ver_auth"
    echo 3 >"$F/migrate_to_auth"
    echo 5 >"$F/ver_economy"
    export F
    # A clean slate for knobs.
    unset FAKE_NO_POSTGRES FAKE_FAIL_BUILD FAKE_FAIL_MIGRATE FAKE_FAIL_UP FAKE_NO_GOOSE_TABLE FAKE_PSQL_FAIL \
        FAKE_FAIL_DUMP FAKE_PULL_FAIL FAKE_NO_DIGEST FAKE_BAD_READY_TAG FAKE_BAD_SMOKE_TAG FAKE_FAIL_PATH FAKE_DIGEST_SALT
    export OTOMO_PROFILE=staging
    export OTOMO_RELEASE_RECORD=$S/deploy/releases.jsonl
    export OTOMO_RELEASE_DUMP_DIR=$S/deploy/release-dumps
    export RELEASE_READY_TRIES=2
    export OTOMO_ACTOR=tester
    export PATH="$FAKEBIN:$ORIG_PATH"
    cd "$S/deploy" || exit 1
}
ORIG_PATH=$PATH

# run <cmd...>: output in $S/out (stdout+stderr merged, order kept); exit code in $RC.
run() {
    "$@" >"$S/out" 2>&1
    RC=$?
}
record_line() { tail -n 1 "$OTOMO_RELEASE_RECORD"; }
rec() { rec_field_t "$(tail -n 1 "$OTOMO_RELEASE_RECORD")" "$1"; }
rec_field_t() { # line key; same contract as release-lib's rec_field
    printf '%s' "$1" | awk -v k="\"$2\":" '{ i = index($0, k); if (!i) exit; s = substr($0, i + length(k)); if (substr(s,1,1)=="\"") { s=substr(s,2); sub(/".*/,"",s) } else sub(/[,}].*/,"",s); print s }'
}
envtag() { sed -n 's/^OTOMO_AUTH_TAG=//p' "$S/deploy/.env"; }
digest_of() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }

REL="sh scripts/release.sh"
RB="sh scripts/rollback.sh"

echo "== service table and goose version (unit)"
new_sandbox unit
(
    DEPLOY_DIR=$S/deploy
    . ./scripts/lib.sh
    select_profile
    . ./scripts/release-lib.sh
    bad=0
    for s in $RELEASE_SERVICES; do
        svc_load "$s" || { echo "svc_load $s" >&2; bad=1; continue; }
        grep -q "$SVC_TAG_VAR" compose.yaml || { echo "$s: $SVC_TAG_VAR not in compose.yaml" >&2; bad=1; }
        grep -q "127.0.0.1:5000/$SVC_IMAGE:\${$SVC_TAG_VAR" compose.yaml || { echo "$s: image $SVC_IMAGE not in compose.yaml" >&2; bad=1; }
        if [ -n "$SVC_MIGRATE" ]; then
            grep -q "^  $SVC_MIGRATE:" compose.yaml || { echo "$s: $SVC_MIGRATE not in compose.yaml" >&2; bad=1; }
            [ -d "$S/services/$SVC_DB/migrations" ] || { echo "$s: services/$SVC_DB/migrations missing" >&2; bad=1; }
            awk -v m="  $SVC_MIGRATE:" '$0 == m {p=1; next} p && /^  [a-z]/ {exit} p' compose.yaml | grep -q "postgres://[a-z_]*:.*@\(postgres:5432\|\${OTOMO_PG_DIRECT_ADDR:-postgres:5432}\)/$SVC_DB\([?]\|\$\)" || { echo "$s: $SVC_MIGRATE does not migrate database $SVC_DB" >&2; bad=1; }
        fi
    done
    exit $bad
) && pass "every releasable service matches compose.yaml (tag var, image, migrate one-shot, database)" || fail "service table drifted from compose.yaml"
(
    DEPLOY_DIR=$S/deploy
    . ./scripts/lib.sh
    select_profile
    . ./scripts/release-lib.sh
    d=$(svc_dependants auth | tr '\n' ' ')
    case $d in *session*gateway* | *gateway*session*) exit 0 ;; esac
    echo "dependants of auth: $d" >&2
    exit 1
) && pass "svc_dependants auth lists session and gateway (parsed from compose.yaml)" || fail "svc_dependants auth"
(
    DEPLOY_DIR=$S/deploy
    . ./scripts/lib.sh
    select_profile
    . ./scripts/release-lib.sh
    svc_load economy
    [ "$(goose_version economy)" = 5 ] || { echo "got $(goose_version economy)" >&2; exit 1; }
    FAKE_NO_GOOSE_TABLE=1; export FAKE_NO_GOOSE_TABLE
    [ "$(goose_version economy)" = 0 ] || { echo "no table should be 0" >&2; exit 1; }
    unset FAKE_NO_GOOSE_TABLE
    FAKE_PSQL_FAIL=1; export FAKE_PSQL_FAIL
    if goose_version economy >/dev/null; then echo "psql failure must fail" >&2; exit 1; fi
    # The SQL asked for: highest applied version of the service's own database, no password.
    grep -qF -- '-d economy -Atc "SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied"' "$F/calls" || { echo "query not as expected" >&2; exit 1; }
    ! grep -qi 'password' "$F/calls" || { echo "password on a command line" >&2; exit 1; }
) && pass "goose_version: reads max applied version, 0 without the table, fails when psql fails, no password on argv" || fail "goose_version"
(
    DEPLOY_DIR=$S/deploy
    . ./scripts/lib.sh
    select_profile
    . ./scripts/release-lib.sh
    [ "$(migrations_between auth abc 1 | tr '\n' ' ')" = "2:backward 3:backward " ] || { migrations_between auth abc 1 >&2; exit 1; }
    sed -i '1s/.*/-- otomo:compat breaking/' "$S/services/auth/migrations/00003_hardening.sql"
    [ "$(migrations_between auth abc 2)" = "3:breaking" ] || exit 1
    sed -i '1s/.*/-- no header/' "$S/services/auth/migrations/00003_hardening.sql"
    [ "$(migrations_between auth abc 2)" = "3:unknown" ] || exit 1
) && pass "migrations_between reads backward / breaking / unknown from the header" || fail "migrations_between"

echo "== release: happy path"
new_sandbox happy
run $REL auth abc1234
ok_if "exit 0" [ "$RC" -eq 0 ]
ok_if "migrate ran" has "$F/calls" "MIGRATE auth-migrate"
ok_if "migrate runs before up" [ "$(lineno "$F/calls" 'MIGRATE auth-migrate')" -lt "$(lineno "$F/calls" 'UP auth abc1234')" ]
ok_if "pg_dump of auth taken before migrate" [ "$(lineno "$F/calls" 'pg_dump')" -lt "$(lineno "$F/calls" 'MIGRATE auth-migrate')" ]
ok_if "dump file written 0-header PGDMP" sh -c "ls '$S/deploy/release-dumps'/*-auth.dump >/dev/null && head -c 5 '$S/deploy/release-dumps'/*-auth.dump | grep -q PGDMP"
ok_if "readiness of auth and dependants was probed" has "$F/calls" "http://session:9090/readyz"
ok_if "smoke ran (login + wallet)" sh -c "grep -q 'POST /auth/anonymous' '$F/curl_calls' && grep -q 'GET /api/player/economy/wallet' '$F/curl_calls'"
ok_if ".env names the new tag" [ "$(envtag)" = abc1234 ]
ok_if "record status ok" [ "$(rec status)" = ok ]
ok_if "record has image digest" [ "$(rec image_digest)" = "sha256:$(digest_of abc1234)" ]
ok_if "record has previous tag and digest" [ "$(rec previous_tag)" = oldtag ] && [ "$(rec previous_digest)" = "sha256:$(digest_of oldtag)" ]
ok_if "record has migration version before/after" [ "$(rec migration_version_before)" = 2 ] && [ "$(rec migration_version_after)" = 3 ]
ok_if "record lists the migration applied with its compat" has "$OTOMO_RELEASE_RECORD" '"migrations_applied":\["3:backward"\]'
ok_if "record has profile, service, actor, id" [ "$(rec profile)" = staging ] && [ "$(rec service)" = auth ] && [ "$(rec actor)" = tester ]
ok_if "record has every step with seconds" sh -c "for s in preflight previous image plan dump migrate activate ready smoke; do grep -q \"\\\"name\\\":\\\"\$s\\\",\\\"status\\\":\\\"ok\\\",\\\"seconds\\\":[0-9]*\" '$OTOMO_RELEASE_RECORD' || exit 1; done"
ok_if "record holds no secret-looking value" sh -c "! grep -qiE 'password|secret|token\":\"aaa' '$OTOMO_RELEASE_RECORD'"
ok_if "record is one valid-looking JSON line" [ "$(wc -l <"$OTOMO_RELEASE_RECORD")" -eq 1 ]
run $REL auth def5678
ok_if "a second release appends, never rewrites" [ "$(wc -l <"$OTOMO_RELEASE_RECORD")" -eq 2 ]
ok_if "no dump when there is nothing pending" [ "$(ls "$S/deploy/release-dumps" | wc -l)" -eq 1 ]

echo "== release: service without a database (old CLI shape)"
new_sandbox gw
run $REL gateway 1234abc
ok_if "gateway release exits 0" [ "$RC" -eq 0 ]
ok_if "no migrate for a service without a database" sh -c "! grep -q MIGRATE '$F/calls'"
ok_if "gateway record has null versions" has "$OTOMO_RELEASE_RECORD" '"migration_version_before":null,"migration_version_after":null'

echo "== release: pre-flight refusals happen early"
new_sandbox early
# Point the profile file somewhere empty too: a host with /etc/otomo/profile (every real
# deploy host) would otherwise supply the profile and this check would test nothing.
( unset OTOMO_PROFILE; OTOMO_PROFILE_FILE="$S/no-such-profile"; export OTOMO_PROFILE_FILE
  run $REL auth abc1234; echo "$RC" >"$S/rc"; cp "$S/out" "$S/out.keep" )
ok_if "missing OTOMO_PROFILE fails" [ "$(cat "$S/rc")" -ne 0 ]
ok_if "...with the profile message" has "$S/out.keep" "OTOMO_PROFILE is not set"
ok_if "...before any docker call" [ ! -f "$F/calls" ]
run $REL auth latest
ok_if "tag 'latest' is refused (exit 2)" [ "$RC" -eq 2 ]
ok_if "...before any docker call" [ ! -f "$F/calls" ]
run $REL auth
ok_if "no tag and no git revision is refused" [ "$RC" -eq 2 ]
run $REL edge abc1234
ok_if "an unsupported service is refused" [ "$RC" -eq 2 ]
sed -i '/^OTOMO_AUTH_TAG=/d' .env
run $REL auth abc1234
ok_if "host .env missing a tag variable fails early" [ "$RC" -ne 0 ] && has "$S/out" "OTOMO_AUTH_TAG"
ok_if "...before any docker call" [ ! -f "$F/calls" ]
new_sandbox nopg
export FAKE_NO_POSTGRES=1
run $REL auth abc1234
ok_if "postgres down fails in preflight and writes a failed record" [ "$RC" -eq 1 ] && [ "$(rec status)" = failed ] && [ "$(rec failed_step)" = preflight ]
ok_if "...touching nothing" sh -c "! grep -qE 'UP |MIGRATE' '$F/calls'"

echo "== release: migration failure stops before the new code starts"
new_sandbox migfail
export FAKE_FAIL_MIGRATE=1
run $REL auth abc1234
ok_if "exit 1" [ "$RC" -eq 1 ]
ok_if "names the failed step" has "$S/out" "RELEASE FAILED at step 'migrate'"
ok_if "the new code was never started" sh -c "! grep -q 'UP auth' '$F/calls'"
ok_if ".env unchanged" [ "$(envtag)" = oldtag ]
ok_if "record failed at migrate, no rollback attempted" [ "$(rec status)" = failed ] && [ "$(rec failed_step)" = migrate ] && [ "$(rec auto_rollback)" = none ]
ok_if "the pre-release dump exists for the operator" ls_q "$S/deploy/release-dumps"/*-auth.dump
new_sandbox dumpfail
export FAKE_FAIL_DUMP=1
run $REL auth abc1234
ok_if "a failed dump aborts before migrate" [ "$RC" -eq 1 ] && [ "$(rec failed_step)" = dump ] && ! grep -q MIGRATE "$F/calls"

echo "== release: readiness failure aborts and rolls back"
new_sandbox ready
export FAKE_BAD_READY_TAG=abc1234
run $REL auth abc1234
ok_if "exit 1" [ "$RC" -eq 1 ]
ok_if "names the failed step" has "$S/out" "RELEASE FAILED at step 'ready'"
ok_if "smoke did not run for the broken release" sh -c "! grep -q 'POST /auth/anonymous' '$F/curl_calls' 2>/dev/null || [ \"\$(grep -c 'POST /auth/anonymous' '$F/curl_calls')\" -le 1 ]"
ok_if "auto-rollback brought up the previous tag" has "$F/calls" "UP auth oldtag"
ok_if ".env is back on the previous tag" [ "$(envtag)" = oldtag ]
ok_if "release record: status rolled_back, step ready, auto_rollback ok" has "$OTOMO_RELEASE_RECORD" '"status":"rolled_back","failed_step":"ready","auto_rollback":"ok"'
ok_if "a rollback record was written first and is ok" has "$OTOMO_RELEASE_RECORD" '"kind":"rollback".*"image_tag":"oldtag".*"status":"ok".*"trigger":"auto"'
ok_if "the rollback record points at the failed release" has "$OTOMO_RELEASE_RECORD" '"for_release":"[0-9TZ]*-auth-abc1234"'

echo "== release: --no-auto-rollback leaves the new code and says how to roll back"
new_sandbox noauto
export FAKE_BAD_READY_TAG=abc1234
run $REL auth abc1234 --no-auto-rollback
ok_if "exit 1" [ "$RC" -eq 1 ]
ok_if "no rollback happened" sh -c "! grep -q 'UP auth oldtag' '$F/calls'"
ok_if "record failed, auto_rollback disabled" [ "$(rec status)" = failed ] && [ "$(rec auto_rollback)" = disabled ]
ok_if "tells the operator the rollback command" has "$S/out" "rollback.sh --service auth --to oldtag"

echo "== release: smoke failure fails the release and writes a failed record"
new_sandbox smoke
export FAKE_BAD_SMOKE_TAG=abc1234
run $REL auth abc1234 --no-auto-rollback
ok_if "exit 1" [ "$RC" -eq 1 ]
ok_if "readiness had passed, smoke failed" has "$S/out" "RELEASE FAILED at step 'smoke'" && has "$S/out" "FAIL  economy: wallet read"
ok_if "record failed at smoke" [ "$(rec status)" = failed ] && [ "$(rec failed_step)" = smoke ]
ok_if "record still carries digest and migration versions" [ -n "$(rec image_digest)" ] && [ "$(rec migration_version_after)" = 3 ]
new_sandbox smoke2
export FAKE_BAD_SMOKE_TAG=abc1234
run $REL auth abc1234
ok_if "smoke failure with auto-rollback: rolled back to oldtag, smoke passes on it" [ "$RC" -eq 1 ] && [ "$(envtag)" = oldtag ] && has "$OTOMO_RELEASE_RECORD" '"kind":"rollback".*"status":"ok"'

echo "== release: breaking migration vetoes the automatic rollback"
new_sandbox brk
sed -i '1s/.*/-- otomo:compat breaking/' "$S/services/auth/migrations/00003_hardening.sql"
export FAKE_BAD_READY_TAG=abc1234
run $REL auth abc1234
ok_if "exit 1" [ "$RC" -eq 1 ]
ok_if "rollback refused, new code left running" has "$S/out" "auto-rollback REFUSED" && [ "$(envtag)" = abc1234 ] && ! grep -q 'UP auth oldtag' "$F/calls"
ok_if "release record: auto_rollback refused" has "$OTOMO_RELEASE_RECORD" '"auto_rollback":"refused"'
ok_if "refusal itself recorded" has "$OTOMO_RELEASE_RECORD" '"kind":"rollback".*"status":"refused"'
ok_if "the dump to restore from was taken" ls_q "$S/deploy/release-dumps"/*-auth.dump
ok_if "pre-release plan warned about it" has "$S/out" "breaking/unknown"

echo "== release: dirty tree refused when the image would be built"
new_sandbox dirty
( cd "$S" && git init -q . && git add -A && git -c user.name=t -c user.email=t@t commit -qm init ) >/dev/null 2>&1
sha=$(git -C "$S" rev-parse --short HEAD)
echo x >>"$S/services/auth/migrations/00001_init.sql"
export FAKE_PULL_FAIL=1
run $REL auth "$sha"
ok_if "uncommitted changes refuse a build" [ "$RC" -eq 1 ] && has "$S/out" "uncommitted"
ok_if "...recorded as failed at image" [ "$(rec failed_step)" = image ]
run $REL auth deadbee
ok_if "a hex tag that is not HEAD cannot be built here" [ "$RC" -eq 1 ] && has "$S/out" "not commit deadbee"
git -C "$S" checkout -q -- . && run $REL auth "$sha"
ok_if "a clean tree builds, pushes and releases" [ "$RC" -eq 0 ] && has "$F/calls" "build auth" && has "$F/calls" "push auth"

echo "== rollback: happy path by tag"
new_sandbox rb
run $REL auth abc1234
rm -f "$F/calls" "$F/curl_calls"
run $RB --service auth --to oldtag --target-version 2
ok_if "rollback by tag exits 0" [ "$RC" -eq 0 ]
ok_if "previous tag is up" has "$F/calls" "UP auth oldtag" && [ "$(envtag)" = oldtag ]
ok_if "readiness waited" has "$F/calls" "http://auth:9090/readyz"
ok_if "smoke ran after the rollback" has "$F/curl_calls" "GET /api/player/economy/wallet"
ok_if "rollback record ok with from/to" [ "$(rec kind)" = rollback ] && [ "$(rec status)" = ok ] && [ "$(rec image_tag)" = oldtag ] && [ "$(rec previous_tag)" = abc1234 ]
ok_if "the database was not touched" sh -c "! grep -qE 'RESTORE|STOP' '$F/calls'"

echo "== rollback: by release_id from the record"
new_sandbox rbid
run $REL auth abc1234
run $REL auth def5678
first=$(sed -n 1p "$OTOMO_RELEASE_RECORD" | awk -F'"release_id":"' '{split($2,a,"\""); print a[1]}')
rm -f "$F/calls"
run $RB --service auth --to "$first"
ok_if "rollback to release_id abc1234 succeeds (version from the record)" [ "$RC" -eq 0 ] && [ "$(envtag)" = abc1234 ]
ok_if "digest checked against the record" has "$S/out" "digest sha256:$(digest_of abc1234)"

echo "== rollback: refusals"
new_sandbox rbno
run $RB --service auth --to neverreleased
ok_if "a tag with no record and no --target-version is refused" [ "$RC" -eq 2 ] && has "$S/out" "target-version"
run $REL auth abc1234
sed -i '1s/.*/-- otomo:compat breaking/' "$S/services/auth/migrations/00003_hardening.sql"
# the pre-release record: oldtag ran at version 2
printf '%s\n' '{"kind":"release","release_id":"20260101T000000Z-auth-oldtag","time":"x","profile":"staging","service":"auth","git_sha":"","image_tag":"oldtag","image_digest":"sha256:'"$(digest_of oldtag)"'","previous_tag":"","previous_digest":"","migration_version_before":1,"migration_version_after":2,"migrations_applied":[],"dump_file":"","status":"ok","failed_step":"","auto_rollback":"none","trigger":"manual","for_release":"","actor":"t","steps":[]}' >>"$OTOMO_RELEASE_RECORD"
rm -f "$F/calls"
run $RB --service auth --to oldtag
ok_if "breaking migration since the target: exit 3" [ "$RC" -eq 3 ]
ok_if "message names the migration and the rule" has "$S/out" "ROLLBACK REFUSED" && has "$S/out" "3:breaking" && has "$S/out" "--data-restore"
ok_if "nothing was started, stopped or restored" sh -c "! grep -qE 'UP |STOP|RESTORE' '$F/calls'" && [ "$(envtag)" = abc1234 ]
ok_if "the refusal is on the record" [ "$(rec status)" = refused ]
run $RB --service auth --to oldtag --data-restore /nonexistent.dump
ok_if "--data-restore without --confirm-maintenance is refused" [ "$RC" -eq 1 ] && has "$S/out" "confirm-maintenance"
run $RB --service auth --to oldtag --data-restore /nonexistent.dump --confirm-maintenance
ok_if "--data-restore with a missing dump is refused" [ "$RC" -eq 1 ] && has "$S/out" "does not exist"
printf 'not a dump' >"$S/bad-auth.dump"
run $RB --service auth --to oldtag --data-restore "$S/bad-auth.dump" --confirm-maintenance
ok_if "--data-restore with a non-pg_dump file is refused" [ "$RC" -eq 1 ] && has "$S/out" "not a pg_dump"
printf 'PGDMP x' >"$S/wrongdb.dump"
run $RB --service auth --to oldtag --data-restore "$S/wrongdb.dump" --confirm-maintenance
ok_if "--data-restore of a dump not named for this database is refused" [ "$RC" -eq 1 ] && has "$S/out" "different database"
ok_if "no restore attempted by any refusal" sh -c "! grep -qE 'RESTORE|STOP' '$F/calls'"

echo "== rollback: breaking migration with the pre-release dump"
dump=$(ls "$S/deploy/release-dumps"/*-auth.dump | head -n 1)
echo 2 >"$F/restore_to_auth"
rm -f "$F/calls"
run $RB --service auth --to oldtag --data-restore "$dump" --confirm-maintenance
ok_if "restore path exits 0" [ "$RC" -eq 0 ]
ok_if "service stopped, restored, started on the old tag, in that order" [ "$(lineno "$F/calls" 'STOP auth')" -lt "$(lineno "$F/calls" 'RESTORE auth')" ] && [ "$(lineno "$F/calls" 'RESTORE auth')" -lt "$(lineno "$F/calls" 'UP auth oldtag')" ]
ok_if "record shows the dump and the schema back at 2" [ "$(rec dump_file)" = "$dump" ] && [ "$(rec migration_version_after)" = 2 ] && [ "$(rec status)" = ok ]
new_sandbox rbwrong
run $REL auth abc1234
sed -i '1s/.*/-- otomo:compat breaking/' "$S/services/auth/migrations/00003_hardening.sql"
dump=$(ls "$S/deploy/release-dumps"/*-auth.dump | head -n 1)
echo 3 >"$F/restore_to_auth"
run $RB --service auth --to oldtag --target-version 2 --data-restore "$dump" --confirm-maintenance
ok_if "a restore that lands on the wrong schema version fails and does not start the service" [ "$RC" -eq 1 ] && has "$S/out" "expected 2" && ! grep -q 'UP auth oldtag' "$F/calls"
new_sandbox rbpoint
run $REL auth abc1234
dump=$(ls "$S/deploy/release-dumps"/*-auth.dump | head -n 1)
run $RB --service auth --to oldtag --target-version 2 --data-restore "$dump" --confirm-maintenance
ok_if "--data-restore is refused when every migration is backward (no needless data loss)" [ "$RC" -eq 1 ] && has "$S/out" "a tag rollback is enough"

echo "== rollback: the tag must be the recorded bytes"
new_sandbox rbdig
run $REL auth abc1234
export FAKE_DIGEST_SALT=ff
run $RB --service auth --to oldtag --target-version 2 --target-digest "sha256:$(digest_of oldtag)"
ok_if "a re-pushed tag (digest differs) is refused" [ "$RC" -eq 1 ] && has "$S/out" "re-pushed" && ! grep -q 'UP auth oldtag' "$F/calls"

echo "== rollback: failure to serve is a failure"
new_sandbox rbfail
run $REL auth abc1234
touch "$F/notready_auth"
run $RB --service auth --to oldtag --target-version 2
ok_if "previous tag not ready: exit 1, record failed at ready" [ "$RC" -eq 1 ] && [ "$(rec status)" = failed ] && [ "$(rec failed_step)" = ready ]
new_sandbox rbsmoke
run $REL auth abc1234
export FAKE_FAIL_PATH=/api/player/economy/wallet
run $RB --service auth --to oldtag --target-version 2
ok_if "previous tag ready but smoke fails: exit 1, record failed at smoke" [ "$RC" -eq 1 ] && [ "$(rec failed_step)" = smoke ]

echo "== smoke-release.sh"
new_sandbox sm
SM="sh scripts/smoke-release.sh"
run $SM
ok_if "all checks pass" [ "$RC" -eq 0 ] && has "$S/out" "7 passed, 0 failed"
ok_if "each check prints PASS with a timing" [ "$(grep -c '^  PASS  .* ms)' "$S/out")" -eq 7 ]
ok_if "base URL comes from the profile" has "$S/out" "https://staging.example.com" && has "$F/curl_calls" "POST /auth/anonymous"
ok_if "party is left after the queue" [ "$(grep -n 'party/leave' "$F/curl_calls" | tail -n 1 | cut -d: -f1)" -gt "$(grep -n 'DELETE /api/player/match' "$F/curl_calls" | head -n 1 | cut -d: -f1)" ]
run $SM --base-url http://127.0.0.1:8080/
ok_if "--base-url overrides the profile" has "$S/out" "http://127.0.0.1:8080 "
echo 0 >"$F/free_servers"
run $SM
ok_if "no free game server is a hard failure, and stops there" [ "$RC" -eq 1 ] && has "$S/out" "0 free game server" && ! has "$F/curl_calls" "GET /api/player/economy/wallet"
run $SM --continue
ok_if "--continue runs the rest and still exits non-zero" [ "$RC" -eq 1 ] && has "$S/out" "6 passed, 1 failed"
run $SM --min-free-servers 0
ok_if "--min-free-servers 0 accepts an empty pool" [ "$RC" -eq 0 ]
echo 2 >"$F/free_servers"
rm -f "$F/curl_calls"
export FAKE_FAIL_PATH="/api/player/match?"
run $SM
ok_if "a failed enqueue fails the smoke" [ "$RC" -eq 1 ] && has "$S/out" "matchmaker: party, enqueue, cancel"
ok_if "...but the smoke player's party is still left" has "$F/curl_calls" "POST /api/player/session/party/leave"
unset FAKE_FAIL_PATH
rm -f "$F/curl_calls"
run $SM --no-enqueue
ok_if "--no-enqueue never enqueues" [ "$RC" -eq 0 ] && ! has "$F/curl_calls" "POST /api/player/match"
export FAKE_FAIL_PATH=/auth/anonymous
run $SM --continue
ok_if "login failure: dependent checks fail rather than pass" [ "$RC" -eq 1 ] && has "$S/out" "no token (login failed)"
unset FAKE_FAIL_PATH
run $SM --skip-internal
ok_if "--skip-internal says so" [ "$RC" -eq 0 ] && has "$S/out" "skipped (--skip-internal)"
# The optional service profiles: a host that runs only patching and sign-in skips the matchmaker,
# Allocator and economy checks and says so; one whose .env predates the profiles checks them all.
cp .env "$S/env.saved"
printf 'COMPOSE_PROFILES=edge\nOTOMO_OPTIONAL_SERVICES_CHOSEN=yes\n' >>.env
rm -f "$F/curl_calls"
run $SM
ok_if "optional profiles off: their checks are skipped and the smoke passes" [ "$RC" -eq 0 ] && has "$S/out" "2 passed, 0 failed" && has "$S/out" "SKIP  economy: wallet read" && ! has "$F/curl_calls" "GET /api/player/economy/wallet"
run $REL economy abc1234
ok_if "release.sh refuses a service whose profile is off" [ "$RC" -ne 0 ] && has "$S/out" "compose profile 'economy'"
cp "$S/env.saved" .env

echo "== smoke-release.sh settle window (dependants reload after a restart)"
export SMOKE_RETRY_SLEEP=0
export FAKE_TRANSIENT_PATH="/api/player/match?" FAKE_TRANSIENT_COUNT=2
rm -f "$F/transient_n"
run $SM --settle 30
ok_if "a transient 503 right after a restart is retried until it clears" [ "$RC" -eq 0 ] && has "$S/out" "passed on attempt 3 after settling"
rm -f "$F/transient_n"
run $SM --settle 0
ok_if "--settle 0 fails on the first transient 503" [ "$RC" -eq 1 ] && has "$S/out" "queue_unavailable"
export FAKE_TRANSIENT_COUNT=100000 SMOKE_RETRY_SLEEP=1
rm -f "$F/transient_n"
run $SM --settle 2
ok_if "a 503 that never clears still fails once the window is over" [ "$RC" -eq 1 ] && has "$S/out" "queue_unavailable"
unset FAKE_TRANSIENT_PATH FAKE_TRANSIENT_COUNT
export SMOKE_RETRY_SLEEP=0 FAKE_FAIL_PATH="/api/player/match?"
rm -f "$F/curl_calls"
run $SM --settle 30
ok_if "a non-transient failure (HTTP 500) is not retried" [ "$RC" -eq 1 ] && [ "$(grep -c 'POST /api/player/match?' "$F/curl_calls")" -eq 1 ]
unset FAKE_FAIL_PATH SMOKE_RETRY_SLEEP
run $SM --settle abc
ok_if "--settle must be a number" [ "$RC" -ne 0 ] && has "$S/out" "--settle must be a number"
echo "== smoke-release.sh client version (a gated environment answers 426 client_outdated without one)"
rm -f "$F/curl_headers"
run $SM
ok_if "by default no client-version header is sent" [ "$RC" -eq 0 ] && ! has "$F/curl_headers" "X-Otomo-Client-Version"
rm -f "$F/curl_headers"
export SMOKE_CLIENT_VERSION=1.2.3
run $SM
ok_if "SMOKE_CLIENT_VERSION adds the version and platform headers to every request" [ "$RC" -eq 0 ] && has "$F/curl_headers" "X-Otomo-Client-Version: 1.2.3" && has "$F/curl_headers" "X-Otomo-Platform: windows"
export SMOKE_CLIENT_VERSION=not-a-version
run $SM
ok_if "a malformed SMOKE_CLIENT_VERSION is refused before anything runs" [ "$RC" -ne 0 ] && has "$S/out" "must look like 1.2.3"
unset SMOKE_CLIENT_VERSION
rm -f "$F/curl_headers"
printf 'SMOKE_CLIENT_VERSION=9.8.7\nSMOKE_CLIENT_PLATFORM=linux\n' >"$S/deploy/smoke.env"
run $SM
ok_if "deploy/smoke.env can supply the client version and platform" [ "$RC" -eq 0 ] && has "$F/curl_headers" "X-Otomo-Client-Version: 9.8.7" && has "$F/curl_headers" "X-Otomo-Platform: linux"
rm -f "$S/deploy/smoke.env"

echo "== smoke-release.sh pool and lobby settings"
rm -f "$F/curl_bodies"
run $SM
ok_if "by default the enqueue carries the pool duo and empty settings" [ "$RC" -eq 0 ] && has "$F/curl_bodies" '"pool_id":"duo","settings":{}'
rm -f "$F/curl_bodies"
export SMOKE_MM_POOL=solo SMOKE_MM_SETTINGS='{"expedition":"expedition_1"}'
run $SM
ok_if "SMOKE_MM_POOL and SMOKE_MM_SETTINGS reach the enqueue body" [ "$RC" -eq 0 ] && has "$F/curl_bodies" '"pool_id":"solo","settings":{"expedition":"expedition_1"}'
unset SMOKE_MM_POOL SMOKE_MM_SETTINGS
rm -f "$F/curl_bodies"
printf 'SMOKE_MM_POOL=trio\nSMOKE_MM_SETTINGS={"expedition":"expedition_1"}\n' >"$S/deploy/smoke.env" 2>/dev/null || printf 'SMOKE_MM_POOL=trio\nSMOKE_MM_SETTINGS={"expedition":"expedition_1"}\n' >"$S/deploy/smoke.env"
run $SM
ok_if "deploy/smoke.env supplies the pool and settings when the environment does not" [ "$RC" -eq 0 ] && has "$F/curl_bodies" '"pool_id":"trio","settings":{"expedition":"expedition_1"}'
rm -f "$S/deploy/smoke.env" "$DEPLOY_DIR/smoke.env" 2>/dev/null
export FAKE_STUCK_PARTY=1
: >"$F/stuck_party"
rm -f "$F/curl_calls"
run $SM
ok_if "a party left behind by an aborted run no longer fails the smoke (409 already_in_party)" [ "$RC" -eq 0 ] && has "$S/out" "7 passed, 0 failed"
ok_if "...the check leaves any old party before creating its own" [ "$(grep -n 'party/leave' "$F/curl_calls" | head -n 1 | cut -d: -f1)" -lt "$(grep -n 'POST /api/player/session/party$' "$F/curl_calls" | head -n 1 | cut -d: -f1)" ]
unset FAKE_STUCK_PARTY

cd "$REPO_DIR" || exit 1
echo
if [ "$failures" -eq 0 ]; then echo "test-release: all passed"; else echo "test-release: $failures FAILED" >&2; exit 1; fi
