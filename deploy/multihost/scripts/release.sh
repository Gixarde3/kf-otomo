#!/bin/sh
# Release one service of a split stack on the host that runs it (design/48 §8.4,
# docs/guide/run-on-two-hosts.md). Run on the core host.
#
#   OTOMO_PROFILE=<dev|staging|production> deploy/multihost/scripts/release.sh [--hosts FILE] <service> [release.sh arguments]
#
# deploy/scripts/release.sh releases one service on one host from that host's checkout; it is unchanged,
# and on a single host it is still the command to use. In a split stack each host runs it for its own
# services: this script picks the host from the service (the gateways, the console, the Gameplay Proxy
# and the game servers are the edge host's; everything else is the core host's), checks that host's
# checkout is at the same commit as this one (a release tag is a commit, and both hosts build from
# source), and runs deploy/scripts/release.sh there, over SSH for the edge host. Its output and exit
# status are release.sh's; the release record is written on the host that released.
#
# A service with a database is always the core host's: its migration runs against the core host's
# Postgres before the new code starts, exactly as on one host.

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$DEPLOY_DIR"
. ./multihost/scripts/hosts-lib.sh

if [ "${1:-}" = --hosts ]; then
    HOSTS_FILE=$2
    shift 2
fi
[ $# -ge 1 ] || { echo "usage: release.sh [--hosts FILE] <service> [release.sh arguments]" >&2; exit 2; }
hosts_check
[ -n "${OTOMO_PROFILE:-}" ] || { echo "multihost release: set OTOMO_PROFILE (dev, staging or production), as for deploy/scripts/release.sh" >&2; exit 2; }
case $OTOMO_PROFILE in dev | staging | production) ;; *) echo "multihost release: OTOMO_PROFILE '$OTOMO_PROFILE' is not dev, staging or production" >&2; exit 2 ;; esac

service=$1
role=$(service_role "$service")
target=$(host_field "$role" ssh)
dir=$(host_field "$role" dir)
here=$(git -C "$DEPLOY_DIR/.." rev-parse HEAD 2>/dev/null || echo unknown)

if [ "$target" = - ]; then
    echo "releasing $service on the $role host (this host)"
    exec env OTOMO_PROFILE="$OTOMO_PROFILE" sh ./scripts/release.sh "$@"
fi

there=$(ssh "$target" "git -C '$dir' rev-parse HEAD" 2>/dev/null || echo unknown)
if [ "$there" != "$here" ]; then
    echo "multihost release: the $role host's checkout ($dir) is at $there, this one at $here." >&2
    echo "Check out the same commit there first: a release tag names a commit, and each host builds its own images from its checkout." >&2
    exit 2
fi

# Quote every argument for the remote shell.
args=
for a in "$@"; do
    args="$args '$(printf '%s' "$a" | sed "s/'/'\\\\''/g")'"
done
echo "releasing $service on the $role host ($target)"
exec ssh -t "$target" "cd '$dir/deploy' && OTOMO_PROFILE='$OTOMO_PROFILE' sh ./scripts/release.sh$args"
