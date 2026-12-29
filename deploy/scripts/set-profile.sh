#!/bin/sh
# Persist this host's build profile, once, for callers that have no interactive environment: the
# otomo-backup systemd timer, deploy hooks and cron. lib.sh select_profile reads the file when
# OTOMO_PROFILE is not set in the environment.
#
# Usage: sudo deploy/scripts/set-profile.sh <dev|staging|production>
#
# Validates the name with profile.sh first, so a typo cannot be persisted. There is no default
# and nothing here guesses: the operator names the environment of this host.
# OTOMO_PROFILE_FILE overrides the destination (default /etc/otomo/profile; tests).

set -eu

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
dest=${OTOMO_PROFILE_FILE:-/etc/otomo/profile}
name=${1:-}
[ -n "$name" ] || {
    echo "usage: set-profile.sh <dev|staging|production>" >&2
    exit 2
}
sh "$SCRIPT_DIR/profile.sh" "$name" || exit 1
mkdir -p "$(dirname -- "$dest")"
printf 'OTOMO_PROFILE=%s\n' "$name" > "$dest"
chmod 644 "$dest"
echo "set-profile: $dest now says OTOMO_PROFILE=$name"
