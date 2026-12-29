#!/bin/sh
# Enrol this stack, as a member control plane, with a console in another jurisdiction
# (design/48-console-federation-and-multi-host.md §4.2, docs/guide/federate-deployments.md).
#
#   deploy/federation/enrol-member.sh <token file>
#
# The token is the one-time federation token (otomo-federate-1.…) an admin of the console minted for
# this stack's jurisdiction. This script:
#
#   1. creates deploy/secrets/federation/member and .../mint (0700);
#   2. writes the mint key admin-auth and gateway_dev share, once (0600, never overwritten);
#   3. runs `fleet federate` from the fleet image: it checks the console's CA against the pin in the
#      token before sending the token, and writes server.key (0600), server.crt, console-ca.crt and
#      console.json into deploy/secrets/federation/member;
#   4. deletes the token file, which is spent either way.
#
# Then add federation/compose.member.yaml to OTOMO_COMPOSE_FILES, set GATEWAY_DEV_FEDERATION_BIND in
# deploy/.env, and recreate admin-auth and gateway_dev (deploy/scripts/up.sh). Run it again with a new
# token to renew the listener certificate before it expires (the console's view warns 14 days ahead).

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR"

[ $# -eq 1 ] && [ -f "$1" ] || { echo "usage: enrol-member.sh <token file>" >&2; exit 2; }
token_file=$1
[ -f .env ] || { echo "enrol-member: deploy/.env is missing" >&2; exit 1; }

NONROOT_UID=65532
jurisdiction=$(sed -n 's/^FLEET_JURISDICTION=//p' .env | tail -n 1 | tr -d '\r"')
[ -n "$jurisdiction" ] || { echo "enrol-member: set FLEET_JURISDICTION in deploy/.env to this stack's jurisdiction id first" >&2; exit 1; }
FLEET_IMAGE=${FLEET_IMAGE:-127.0.0.1:5000/otomo-fleet:$(sed -n 's/^FLEET_IMAGE_TAG=//p' .env | tail -n 1 | tr -d '\r"')}
case $FLEET_IMAGE in *:) FLEET_IMAGE=${FLEET_IMAGE}dev ;; esac
docker image inspect "$FLEET_IMAGE" >/dev/null 2>&1 || { echo "enrol-member: the fleet image $FLEET_IMAGE is not on this host; build it (docker compose build fleet) or set FLEET_IMAGE" >&2; exit 1; }

umask 077
mkdir -p secrets/federation/member secrets/federation/mint
chmod 700 secrets/federation secrets/federation/member secrets/federation/mint
if [ ! -s secrets/federation/mint/mint.key ]; then
    openssl rand -hex 32 > secrets/federation/mint/mint.key
    echo "wrote deploy/secrets/federation/mint/mint.key (0600)"
fi
chmod 600 secrets/federation/mint/mint.key

cp "$token_file" secrets/federation/member/.token
trap 'rm -f secrets/federation/member/.token' EXIT
docker run --rm --user "$(id -u):$(id -g)" -v "$DEPLOY_DIR/secrets/federation/member:/out" "$FLEET_IMAGE" \
    federate -token-file /out/.token -dir /out -member "$jurisdiction"
rm -f "$token_file"

if [ "$(id -u)" = 0 ]; then
    chown -R "$NONROOT_UID:$NONROOT_UID" secrets/federation/member secrets/federation/mint
else
    echo "enrol-member: let admin-auth and gateway_dev (uid $NONROOT_UID) read their files:"
    echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $DEPLOY_DIR/secrets/federation/member $DEPLOY_DIR/secrets/federation/mint"
fi
