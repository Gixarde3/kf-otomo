#!/bin/sh
# Tests for the build profiles: deploy/profiles/*.env, deploy/scripts/profile.sh, the
# select_profile function in lib.sh, and the "no hidden defaults" rule in compose.yaml.
#
# No Docker, no Python: everything here is shell and grep against fixtures in a
# throwaway directory, so it runs on a laptop and in CI alike. What it cannot do is
# render compose.yaml; deploy/scripts/check-compose.sh does that (with Docker).
#
# Usage: sh deploy/scripts/test-profile.sh

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
DEPLOY_DIR=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
PROFILE="$SCRIPT_DIR/profile.sh"

BASE=$(mktemp -d "${TMPDIR:-/tmp}/profile-test.XXXXXX")
trap 'rm -rf "$BASE"' EXIT INT TERM

failures=0
fail() {
    echo "  FAIL: $1" >&2
    failures=$((failures + 1))
}
pass() {
    echo "  ok: $1"
}

# expect_fail <label> <message-fragment> <command...>: non-zero exit and the fragment on stderr.
expect_fail() {
    label=$1
    frag=$2
    shift 2
    if "$@" > "$BASE/out" 2> "$BASE/err"; then
        fail "$label: succeeded, want failure"
    elif ! grep -q -- "$frag" "$BASE/err"; then
        fail "$label: stderr lacks '$frag': $(cat "$BASE/err")"
    else
        pass "$label"
    fi
}

# A fixture profile directory with the three shipped profiles, to be broken one at a time.
fresh_profiles() {
    rm -rf "$BASE/p"
    mkdir -p "$BASE/p"
    cp "$DEPLOY_DIR"/profiles/*.env "$BASE/p/"
}
run_profile() {
    OTOMO_PROFILES_DIR="$BASE/p" sh "$PROFILE" "$@"
}

echo "== the shipped profiles"
# host_of / forb_of <profile> [dir]: a profile's host and forbidden list, from deploy/profiles
# unless another directory is named. Every fixture below starts from deploy/profiles, whose
# hosts are examples, so nothing here names a real deployment's host.
host_of() { sed -n 's/^OTOMO_PUBLIC_HOST=//p' "${2:-$DEPLOY_DIR/profiles}/$1.env"; }
forb_of() { sed -n 's/^OTOMO_FORBIDDEN_HOSTS=//p' "${2:-$DEPLOY_DIR/profiles}/$1.env"; }

# check_dir <dir> <label>: the checks every profile directory must pass. deploy/profiles always;
# a checkout's internal/profiles too when it has one, since profile.sh then prefers it.
check_dir() {
    d=$1
    l=$2
    for p in dev staging production; do
        if OTOMO_PROFILES_DIR=$d sh "$PROFILE" "$p" "$BASE/real-$l-$p" > /dev/null 2>&1; then pass "$l: $p validates and renders"; else fail "$l: $p does not validate"; fi
    done
    grep -q '"environment": "live"' "$BASE/real-$l-production/env.json" && pass "$l: production renders environment live" || fail "$l: production env.json is not live"
    grep -q '"environment": "staging"' "$BASE/real-$l-staging/env.json" && pass "$l: staging renders environment staging" || fail "$l: staging env.json is not staging"
    grep -q '"environment": "dev"' "$BASE/real-$l-dev/env.json" && pass "$l: dev renders environment dev" || fail "$l: dev env.json is not dev"
    grep -q '"apiBaseUrl": ""' "$BASE/real-$l-staging/env.json" && pass "$l: env.json apiBaseUrl is same-origin" || fail "$l: apiBaseUrl is not empty"
    grep -q "^OTOMO_PUBLIC_HOST=$(host_of staging "$d")\$" "$BASE/real-$l-staging/profile.env" && pass "$l: staging fragment carries its host" || fail "$l: staging fragment lacks its host"
    # The forbidden list legitimately names the other hosts in profile.env; env.json never may.
    grep -qF "$(host_of production "$d")" "$BASE/real-$l-staging/env.json" && fail "$l: staging env.json names production" || pass "$l: staging env.json never names production"
    grep -qF "$(host_of staging "$d")" "$BASE/real-$l-production/env.json" && fail "$l: production env.json names staging" || pass "$l: production env.json never names staging"

    # Secrets never belong in a profile.
    if grep -i -E 'password|secret|token|key' "$d"/*.env | grep -v '^[^:]*:#' > /dev/null; then
        fail "$l: a profile mentions password/secret/token/key outside a comment"
    else
        pass "$l: profiles hold no secrets"
    fi

    # Each profile forbids exactly the other real environments' hosts.
    [ "$(forb_of staging "$d")" = "$(host_of production "$d")" ] && pass "$l: staging forbids production's host" || fail "$l: staging forbidden list is not production's host"
    [ "$(forb_of production "$d")" = "$(host_of staging "$d")" ] && pass "$l: production forbids staging's host" || fail "$l: production forbidden list is not staging's host"
    [ "$(forb_of dev "$d")" = "$(host_of production "$d"),$(host_of staging "$d")" ] && pass "$l: dev forbids both" || fail "$l: dev forbidden list is not production,staging"

    # The guard matches hosts as substrings, so one environment's host must not contain another's.
    case $(host_of staging "$d") in *"$(host_of production "$d")"*) fail "$l: staging's host contains production's" ;; *) pass "$l: staging's host does not contain production's" ;; esac
    case $(host_of production "$d") in *"$(host_of staging "$d")"*) fail "$l: production's host contains staging's" ;; *) pass "$l: production's host does not contain staging's" ;; esac
}
check_dir "$DEPLOY_DIR/profiles" shipped
OVERRIDE="$DEPLOY_DIR/../internal/profiles"
if [ -d "$OVERRIDE" ]; then
    check_dir "$OVERRIDE" override
    sh "$PROFILE" staging "$BASE/default-staging" > /dev/null 2>&1 &&
        grep -q "^OTOMO_PUBLIC_HOST=$(host_of staging "$OVERRIDE")\$" "$BASE/default-staging/profile.env" &&
        pass "profile.sh prefers the checkout's own profiles" || fail "profile.sh did not read the checkout's own profiles"
fi

echo "== invalid invocations"
fresh_profiles
expect_fail "no name" "usage" run_profile
expect_fail "unknown name" "invalid profile name 'prod'" run_profile prod
expect_fail "path-like name" "invalid profile name" run_profile ../dev
expect_fail "empty name" "usage" run_profile ""
rm "$BASE/p/staging.env"
expect_fail "missing file" "does not exist" run_profile staging

echo "== broken profiles"
fresh_profiles
grep -v '^OTOMO_REGISTRY=' "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "missing key" "required key OTOMO_REGISTRY is missing" run_profile staging

fresh_profiles
sed 's/^OTOMO_PUBLIC_HOST=.*/OTOMO_PUBLIC_HOST=/' "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "empty key" "OTOMO_PUBLIC_HOST is empty" run_profile staging

fresh_profiles
echo "OTOMO_SURPRISE=1" >> "$BASE/p/staging.env"
expect_fail "unknown key" "unknown key 'OTOMO_SURPRISE'" run_profile staging

fresh_profiles
echo "OTOMO_PLAYER_CHANNEL=live" >> "$BASE/p/staging.env"
expect_fail "duplicate key" "duplicate key OTOMO_PLAYER_CHANNEL" run_profile staging

fresh_profiles
sed 's/^OTOMO_ENVIRONMENT=.*/OTOMO_ENVIRONMENT=production/' "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "environment differs from the profile name" "profile is 'staging'" run_profile staging

fresh_profiles
sed 's/^OTOMO_PLAYER_CHANNEL=.*/OTOMO_PLAYER_CHANNEL=prod/' "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "bad channel" "OTOMO_PLAYER_CHANNEL must be" run_profile staging

fresh_profiles
sed "s|^OTOMO_PUBLIC_BASE_URL=.*|OTOMO_PUBLIC_BASE_URL=https://$(host_of production)|" "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "base url for another host" "OTOMO_PUBLIC_BASE_URL" run_profile staging

fresh_profiles
sed "s|^OTOMO_PUBLIC_BASE_URL=.*|OTOMO_PUBLIC_BASE_URL=http://$(host_of staging)|" "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "plain http outside dev" "must use https" run_profile staging

fresh_profiles
sed "s/^OTOMO_FORBIDDEN_HOSTS=.*/OTOMO_FORBIDDEN_HOSTS=$(host_of staging)/" "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "forbids its own host" "own OTOMO_PUBLIC_HOST" run_profile staging

fresh_profiles
sed 's/^OTOMO_REGISTRY=.*/OTOMO_REGISTRY=$(touch pwned)/' "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "shell metacharacters in a value" "character outside" run_profile staging
[ ! -e pwned ] && [ ! -e "$BASE/pwned" ] && pass "a profile is parsed, never executed" || fail "a profile value was executed"

fresh_profiles
sed 's/^OTOMO_REGISTRY=.*/OTOMO_REGISTRY=a b/' "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
expect_fail "whitespace in a value" "character outside" run_profile staging

fresh_profiles
sed 's/$/\r/' "$BASE/p/production.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/production.env"
if run_profile production "$BASE/crlf" > /dev/null 2>&1 && ! grep -q "$(printf '\r')" "$BASE/crlf/profile.env"; then
    pass "CRLF profile is accepted and rendered with LF"
else
    fail "CRLF profile mishandled"
fi

fresh_profiles
sed 's/^OTOMO_PUBLIC_HOST=.*/OTOMO_PUBLIC_HOST=/' "$BASE/p/staging.env" > "$BASE/x" && mv "$BASE/x" "$BASE/p/staging.env"
rm -rf "$BASE/never"
run_profile staging "$BASE/never" > /dev/null 2>&1 || true
[ ! -e "$BASE/never" ] && pass "a failing profile writes nothing" || fail "a failing profile still wrote output"

echo "== select_profile (lib.sh)"
SB="$BASE/sandbox"
mkdir -p "$SB/scripts"
cp "$SCRIPT_DIR/lib.sh" "$SCRIPT_DIR/profile.sh" "$SB/scripts/"
cp -R "$DEPLOY_DIR/profiles" "$SB/profiles"
cp "$DEPLOY_DIR/compose.yaml" "$DEPLOY_DIR/.env.example" "$SB/"
cp "$SB/.env.example" "$SB/.env"

sel() { # sel <profile-or-empty>: run select_profile in the sandbox; print COMPOSE on success.
    (
        cd "$SB"
        if [ -n "$1" ]; then OTOMO_PROFILE=$1; export OTOMO_PROFILE; else unset OTOMO_PROFILE; fi
        . ./scripts/lib.sh
        select_profile
        echo "$COMPOSE"
    )
}

expect_fail "OTOMO_PROFILE unset has no default" "OTOMO_PROFILE is not set" sel ""
expect_fail "unknown OTOMO_PROFILE" "invalid profile name" sel qa
if out=$(sel staging 2>&1) && echo "$out" | grep -q -- '--env-file .rendered/profile.env' && [ -f "$SB/.rendered/env.json" ]; then
    pass "staging selected: fragment is a second --env-file, env.json rendered"
else
    fail "staging selection: $out"
fi
grep -q "^OTOMO_PUBLIC_HOST=$(host_of staging)\$" "$SB/.rendered/profile.env" && pass "the rendered fragment is the staging one" || fail "wrong fragment rendered"
sel production > /dev/null 2>&1 && grep -q '"environment": "live"' "$SB/.rendered/env.json" && pass "re-selecting production re-renders" || fail "production re-render"

cp "$SB/.env.example" "$SB/.env"
echo "OTOMO_PUBLIC_HOST=$(host_of production)" >> "$SB/.env"
expect_fail ".env cannot contradict the profile" "profile owns it" sel staging
cp "$SB/.env.example" "$SB/.env"
echo "OTOMO_PUBLIC_HOST=$(host_of staging)" >> "$SB/.env"
sel staging > /dev/null 2>&1 && pass ".env agreeing with the profile is tolerated" || fail ".env agreeing with the profile was refused"

cp "$SB/.env.example" "$SB/.env"
grep -v '^OTOMO_AUTH_TAG=' "$SB/.env.example" > "$SB/.env"
expect_fail "a missing image tag is named" "OTOMO_AUTH_TAG" sel dev
cp "$SB/.env.example" "$SB/.env"
sed 's/^OTOMO_AUTH_TAG=.*/OTOMO_AUTH_TAG=/' "$SB/.env.example" > "$SB/.env"
expect_fail "an empty image tag is refused" "OTOMO_AUTH_TAG" sel dev

echo "== persisted profile (timers, hooks, cron)"
PF="$BASE/profile-file"
selenv() { # selenv <file-content-or-NONE> [env profile]: select with OTOMO_PROFILE_FILE set
    (
        cd "$SB"
        if [ "$1" = NONE ]; then rm -f "$PF"; else printf '%s' "$1" > "$PF"; fi
        OTOMO_PROFILE_FILE=$PF
        export OTOMO_PROFILE_FILE
        if [ -n "${2:-}" ]; then OTOMO_PROFILE=$2; export OTOMO_PROFILE; else unset OTOMO_PROFILE; fi
        . ./scripts/lib.sh
        select_profile
        echo "$COMPOSE"
    )
}
cp "$SB/.env.example" "$SB/.env"
if selenv 'OTOMO_PROFILE=production
' > /dev/null 2>&1 && grep -q '"environment": "live"' "$SB/.rendered/env.json"; then
    pass "unset variable falls back to the persisted file (the backup timer case)"
else
    fail "the persisted profile file was not used"
fi
selenv 'OTOMO_PROFILE=production' staging > /dev/null 2>&1 && grep -q '"environment": "staging"' "$SB/.rendered/env.json" && pass "the environment variable wins over the file" || fail "the file overrode the variable"
selenv "$(printf 'OTOMO_PROFILE=staging\r\n')" > /dev/null 2>&1 && grep -q "^OTOMO_PUBLIC_HOST=$(host_of staging)\$" "$SB/.rendered/profile.env" && pass "a CRLF profile file is read" || fail "CRLF profile file mishandled"
expect_fail "no variable and no file: loud, actionable, no default" "/etc/otomo/profile\|$PF" selenv NONE
expect_fail "the message says how to fix it" "OTOMO_PROFILE=<name>" selenv NONE
expect_fail "an empty file names no profile" "does not name one" selenv ''
expect_fail "a file naming an unknown profile is refused" "invalid profile name" selenv 'OTOMO_PROFILE=prod
'
expect_fail "a file with another key names no profile" "does not name one" selenv 'SOMETHING=production
'

echo "== set-profile.sh"
rm -f "$PF"
if OTOMO_PROFILE_FILE=$PF sh "$SCRIPT_DIR/set-profile.sh" staging > /dev/null && [ "$(cat "$PF")" = "OTOMO_PROFILE=staging" ]; then pass "writes the one-line file"; else fail "set-profile did not write the file"; fi
rm -f "$PF"
OTOMO_PROFILE_FILE=$PF sh "$SCRIPT_DIR/set-profile.sh" prod > /dev/null 2>&1 && fail "set-profile accepted a bad name" || { [ ! -e "$PF" ] && pass "a bad name is refused and nothing is written"; }
expect_fail "set-profile needs a name" "usage" sh "$SCRIPT_DIR/set-profile.sh"
grep -q '/etc/otomo/profile' "$DEPLOY_DIR/systemd/otomo-backup.service" && pass "the backup unit documents the profile file" || fail "otomo-backup.service does not mention /etc/otomo/profile"

echo "== compose.yaml has no hidden defaults"
COMPOSE_YAML="$DEPLOY_DIR/compose.yaml"
if grep -n ':-local' "$COMPOSE_YAML" > "$BASE/hits"; then fail "compose.yaml still has a :-local fallback: $(head -n 3 "$BASE/hits")"; else pass "no :-local fallback"; fi
if grep -n -E '\$\{OTOMO_[A-Z0-9_]+_TAG(:-|-|\})' "$COMPOSE_YAML" > "$BASE/hits"; then fail "an OTOMO_*_TAG is not required: $(head -n 3 "$BASE/hits")"; else pass "every OTOMO_*_TAG is a required variable"; fi
for key in OTOMO_PUBLIC_HOST OTOMO_CONFIG_CHANNEL OTOMO_PUBLIC_BASE_URL OTOMO_ENVIRONMENT OTOMO_PLAYER_CHANNEL OTOMO_REGISTRY; do
    if grep -n -E "\\\$\{$key:?-" "$COMPOSE_YAML" > "$BASE/hits"; then fail "$key has a default in compose.yaml: $(head -n 1 "$BASE/hits")"; else pass "$key has no default in compose.yaml"; fi
done
for tag in $(grep -o '${OTOMO_[A-Z0-9_]*_TAG' "$COMPOSE_YAML" | sed 's/^..//' | sort -u); do
    grep -q "^$tag=." "$DEPLOY_DIR/.env.example" || fail ".env.example lacks $tag"
done
pass "every tag compose.yaml names is in .env.example"
if grep -q -E 'image:|_TAG' "$DEPLOY_DIR/compose.smoke.yaml"; then fail "compose.smoke.yaml touches images/tags"; else pass "compose.smoke.yaml neither builds nor tags (unaffected)"; fi
grep -q '\.rendered/env.json:/usr/share/nginx/html/admin/env.json:ro' "$COMPOSE_YAML" && pass "admin-ui gets the rendered env.json" || fail "admin-ui does not mount the rendered env.json"
grep -q '"environment"' "$DEPLOY_DIR/../services/adminui/public/env.json" && fail "adminui's committed env.json carries an environment" || pass "adminui's committed env.json carries no environment"

echo "== backup units: one profile file, backup settings apart"
for unit in otomo-backup.service otomo-backup-failed@.service; do
    u="$DEPLOY_DIR/systemd/$unit"
    conf=$(grep -n '^EnvironmentFile=-/etc/otomo-backup.conf$' "$u" | cut -d: -f1)
    prof=$(grep -n '^EnvironmentFile=-/etc/otomo/profile$' "$u" | cut -d: -f1)
    if [ -n "$conf" ] && [ -n "$prof" ] && [ "$prof" -gt "$conf" ]; then pass "$unit reads /etc/otomo-backup.conf, then /etc/otomo/profile"; else fail "$unit must read /etc/otomo-backup.conf and then /etc/otomo/profile"; fi
done
if grep -n '^#  *OTOMO_PROFILE=' "$DEPLOY_DIR/systemd/otomo-backup.service" > "$BASE/hits"; then fail "otomo-backup.service still documents OTOMO_PROFILE as a backup-config setting: $(head -n 1 "$BASE/hits")"; else pass "the backup config does not carry the profile"; fi
grep -q 'load_profile_name' "$SCRIPT_DIR/backup.sh" && pass "backup.sh reads the persisted profile before its own check" || fail "backup.sh checks OTOMO_PROFILE without the persisted profile file"
grep -q '/etc/otomo/profile' "$SCRIPT_DIR/restore.sh" && pass "restore.sh's guard reads the persisted profile" || fail "restore.sh ignores /etc/otomo/profile"

echo "== every script that runs Compose selects a profile"
for f in $(grep -rl --include='*.sh' -e 'scripts/lib.sh' -e '[$]COMPOSE' "$DEPLOY_DIR"); do
    # release-lib.sh is sourced only after its callers (release.sh, rollback.sh) ran
    # select_profile, and reads the rendered profile.env itself; test-release.sh calls
    # select_profile inside the subshells that source lib.sh.
    case $(basename "$f") in test-profile.sh | test-upgrade-order.sh | lib.sh | profile.sh | check-compose.sh | release-lib.sh | test-release.sh) continue ;; esac
    if grep -q -e 'scripts/lib.sh' -e '[$]COMPOSE' "$f"; then
        grep -q '^select_profile$' "$f" && pass "$(basename "$f") calls select_profile" || fail "$(basename "$f") sources lib.sh but never calls select_profile"
    fi
done
grep -q 'OTOMO_PROFILE' "$SCRIPT_DIR/check-compose.sh" && pass "check-compose.sh requires OTOMO_PROFILE" || fail "check-compose.sh ignores OTOMO_PROFILE"

echo
if [ "$failures" -ne 0 ]; then
    echo "test-profile: $failures FAILED" >&2
    exit 1
fi
echo "test-profile: all passed"
