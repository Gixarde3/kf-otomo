#!/bin/sh
# Validate a build profile and render what the build consumes from it.
#
# Usage:
#   deploy/scripts/profile.sh <dev|staging|production> [outdir]
#
# Without outdir the profile is only validated. With outdir, two files are written
# there (the directory is created):
#
#   profile.env   the compose-consumable fragment: every profile key, KEY=value.
#                 Pass it to Compose as a second --env-file AFTER deploy/.env
#                 (lib.sh does this); it carries no secret.
#   env.json      the adminui runtime configuration (services/adminui/src/api/env.ts).
#                 Its `environment` is the adminui vocabulary: production is "live".
#
# There is no default profile and no inheritance: the name is required, the file
# must exist and every key must be present, non-empty and known. Any violation exits
# non-zero with a message on stderr and writes nothing. The profile is parsed, never
# sourced, so a profile cannot run code.
#
# Where the profiles are read from, the first that applies:
#
#   $OTOMO_PROFILES_DIR      when set (tests, or a host keeping its profiles elsewhere);
#   internal/profiles/       at the top of the checkout, when that directory exists: a
#                            private fork's real hosts, kept out of what it publishes;
#   deploy/profiles/         the shipped profiles, whose hosts are examples.
#
# A directory is used whole: it must hold all three profiles.

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
if [ -n "${OTOMO_PROFILES_DIR:-}" ]; then
    PROFILES_DIR=$OTOMO_PROFILES_DIR
    PROFILES_LABEL=$OTOMO_PROFILES_DIR
elif [ -d "$SCRIPT_DIR/../../internal/profiles" ]; then
    PROFILES_DIR=$SCRIPT_DIR/../../internal/profiles
    PROFILES_LABEL=internal/profiles
else
    PROFILES_DIR=$SCRIPT_DIR/../profiles
    PROFILES_LABEL=deploy/profiles
fi

REQUIRED_KEYS="OTOMO_ENVIRONMENT OTOMO_PUBLIC_HOST OTOMO_PUBLIC_BASE_URL OTOMO_PLAYER_CHANNEL OTOMO_CONFIG_CHANNEL OTOMO_REGISTRY OTOMO_FORBIDDEN_HOSTS"

bad() {
    echo "profile: $*" >&2
    exit 1
}

name=${1:-}
outdir=${2:-}
if [ -z "$name" ]; then
    echo "usage: profile.sh <dev|staging|production> [outdir]" >&2
    exit 2
fi
case $name in
    dev | staging | production) ;;
    *) bad "invalid profile name '$name' (expected dev, staging or production)" ;;
esac

file="$PROFILES_DIR/$name.env"
[ -f "$file" ] || bad "profile file $file does not exist"

is_required() {
    for k in $REQUIRED_KEYS; do
        [ "$k" = "$1" ] && return 0
    done
    return 1
}

CR=$(printf '\r')

# Values are held in variables named P_<KEY>. Only names from REQUIRED_KEYS reach eval.
seen=
lineno=0
while IFS= read -r line || [ -n "$line" ]; do
    lineno=$((lineno + 1))
    line=${line%"$CR"}
    case $line in
        '' | '#'*) continue ;;
    esac
    case $line in
        *=*) ;;
        *) bad "$file:$lineno: not a KEY=value line" ;;
    esac
    key=${line%%=*}
    value=${line#*=}
    is_required "$key" || bad "$file:$lineno: unknown key '$key'"
    case " $seen " in
        *" $key "*) bad "$file:$lineno: duplicate key $key" ;;
    esac
    # No whitespace, quotes, $ or backticks: the value is used verbatim by Compose,
    # in JSON and in a shell variable, and none of those may disagree about it.
    case $value in
        *[!A-Za-z0-9._:/,@-]*) bad "$file:$lineno: $key has a character outside [A-Za-z0-9._:/,@-]" ;;
    esac
    seen="$seen $key"
    eval "P_$key=\$value"
done < "$file"

for k in $REQUIRED_KEYS; do
    case " $seen " in
        *" $k "*) ;;
        *) bad "$file: required key $k is missing" ;;
    esac
    eval "v=\$P_$k"
    [ -n "$v" ] || bad "$file: required key $k is empty"
done

[ "$P_OTOMO_ENVIRONMENT" = "$name" ] || bad "$file: OTOMO_ENVIRONMENT is '$P_OTOMO_ENVIRONMENT' but the profile is '$name'"
case $P_OTOMO_PLAYER_CHANNEL in dev | staging | live) ;; *) bad "$file: OTOMO_PLAYER_CHANNEL must be dev, staging or live" ;; esac
case $P_OTOMO_CONFIG_CHANNEL in dev | staging | live) ;; *) bad "$file: OTOMO_CONFIG_CHANNEL must be dev, staging or live" ;; esac
case $P_OTOMO_PUBLIC_HOST in
    *[!A-Za-z0-9.-]* | .* | *. | -*) bad "$file: OTOMO_PUBLIC_HOST '$P_OTOMO_PUBLIC_HOST' is not a bare hostname" ;;
esac
case $P_OTOMO_PUBLIC_BASE_URL in
    "http://$P_OTOMO_PUBLIC_HOST" | "https://$P_OTOMO_PUBLIC_HOST" | "http://$P_OTOMO_PUBLIC_HOST:"[0-9]* | "https://$P_OTOMO_PUBLIC_HOST:"[0-9]*) ;;
    *) bad "$file: OTOMO_PUBLIC_BASE_URL '$P_OTOMO_PUBLIC_BASE_URL' is not http(s)://$P_OTOMO_PUBLIC_HOST[:port]" ;;
esac
if [ "$name" != dev ]; then
    case $P_OTOMO_PUBLIC_BASE_URL in https://*) ;; *) bad "$file: a non-dev profile must use https" ;; esac
fi
# The forbidden list is what profile-guard.sh enforces; a profile forbidding its own host
# would make every artifact of it fail.
old_ifs=$IFS
IFS=,
for h in $P_OTOMO_FORBIDDEN_HOSTS; do
    [ -n "$h" ] || bad "$file: OTOMO_FORBIDDEN_HOSTS has an empty entry"
    [ "$h" != "$P_OTOMO_PUBLIC_HOST" ] || bad "$file: OTOMO_FORBIDDEN_HOSTS contains this profile's own OTOMO_PUBLIC_HOST"
done
IFS=$old_ifs

case $name in
    production) admin_env=live ;;
    *) admin_env=$name ;;
esac

if [ -z "$outdir" ]; then
    echo "profile: $name ok"
    exit 0
fi

mkdir -p "$outdir"
{
    echo "# Rendered from $PROFILES_LABEL/$name.env by deploy/scripts/profile.sh. Do not edit."
    for k in $REQUIRED_KEYS; do
        eval "printf '%s=%s\\n' \"\$k\" \"\$P_$k\""
    done
} > "$outdir/profile.env"

# The auth paths are the ones services/adminui/public/env.json ships; they are the same in
# every environment. apiBaseUrl is empty: gateway_dev serves the SPA and the API on one origin.
cat > "$outdir/env.json" <<JSON
{
  "apiBaseUrl": "",
  "appTitle": "Otomo Admin",
  "environment": "$admin_env",
  "auth": {
    "loginPath": "/admin-auth/login",
    "mePath": "/admin-auth/me",
    "refreshPath": "/admin-auth/refresh",
    "logoutPath": "/admin-auth/logout",
    "mfaPath": "/admin-auth/mfa/verify",
    "onboardLookupPath": "/admin-auth/onboard/lookup",
    "onboardRedeemPath": "/admin-auth/onboard",
    "mfaEnrollPath": "/admin-auth/mfa/enroll",
    "mfaConfirmPath": "/admin-auth/mfa/confirm"
  }
}
JSON
echo "profile: $name rendered to $outdir"
