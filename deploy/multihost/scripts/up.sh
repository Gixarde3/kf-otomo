#!/bin/sh
# Start this host's part of a split stack (design/48 §8, docs/guide/run-on-two-hosts.md). Run on the
# host itself, with OTOMO_HOST_ROLE and OTOMO_COMPOSE_FILES in its deploy/.env (bundle.sh writes them
# for the edge host and tells you the core host's).
#
#   OTOMO_PROFILE=<dev|staging|production> deploy/multihost/scripts/up.sh [up.sh options]
#
# On the core host this is deploy/scripts/up.sh, unchanged: it provisions the databases, generates
# the signing keys, migrates and starts everything, the hop included (compose.core.yaml keeps the
# edge host's services off). Start the core host first.
#
# On the edge host there is nothing to provision: no database, no key generated here. It checks the
# bundle is in place, builds this host's images from this checkout (as a host that builds from source
# does) and starts them: the edge, the gateways, the console, the Gameplay Proxy, the game servers
# when their profile is on, the local registry and the hop.

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$DEPLOY_DIR"
. ./scripts/lib.sh
select_profile

case $HOST_ROLE in
    core) exec sh ./scripts/up.sh "$@" ;;
    edge) ;;
    *) die "multihost up: deploy/.env sets no OTOMO_HOST_ROLE (core or edge); on a single host use deploy/scripts/up.sh" ;;
esac

for f in secrets/multihost/hop.json secrets/multihost/hop/edge.crt secrets/multihost/hop/edge.key secrets/multihost/hop/ca.crt; do
    [ -f "$f" ] || die "multihost up: $f is missing; push the bundle from the core host (deploy/multihost/scripts/bundle.sh --push)"
done
for f in $(sed -e 's/#.*//' -e '/^[[:space:]]*$/d' multihost/secrets.edge.list); do
    [ -f "secrets/$f" ] || echo "multihost up: secrets/$f is missing; the services that read it will not start" >&2
done
if command -v ip >/dev/null 2>&1; then
    wg_addr=$(sed -n 's/^OTOMO_WG_ADDRESS=//p' .env | tail -n 1 | tr -d '\r"')
    ip -4 addr show 2>/dev/null | grep -q "inet $wg_addr/" ||
        die "multihost up: no interface has $wg_addr (OTOMO_WG_ADDRESS); bring the WireGuard link up first (wg-quick up wg-otomo)"
fi

$COMPOSE up -d registry
$COMPOSE build
$COMPOSE up -d
$COMPOSE ps
