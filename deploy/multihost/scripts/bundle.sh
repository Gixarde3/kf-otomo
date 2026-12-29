#!/bin/sh
# Make each host of a split stack its secrets, and only its own (design/48 §8.3,
# docs/guide/run-on-two-hosts.md). Run on the core host, after deploy/scripts/generate-secrets.sh and
# deploy/multihost/scripts/wireguard.sh.
#
#   deploy/multihost/scripts/bundle.sh [--hosts FILE] [--push]
#
# What it does:
#
#   1. The hop CA, once: deploy/secrets/multihost/hop-ca/{ca.key,ca.crt}. Its key never leaves the core
#      host. It is not the fleet CA: a region's or a member control plane's certificate must never open
#      a hop, nor a hop certificate the regional link.
#   2. One hop certificate per host (fleet hop-cert), naming the host and its WireGuard address, and its
#      hop configuration rendered from deploy/multihost/hop/<role>.json.in with the hosts' addresses.
#   3. The core host's own: installed in place, under deploy/secrets/multihost/.
#   4. The edge host's bundle, deploy/secrets/multihost/bundle/edge/, laid out as the edge host's
#      deploy/ directory: its hop credentials and configuration, its WireGuard configuration, the
#      secrets in deploy/multihost/secrets.edge.list and nothing else, and .env.edge, this host's .env
#      with every *_PASSWORD value replaced by a placeholder (Compose interpolates them; nothing on the
#      edge host uses them) and the edge host's role settings.
#
# --push copies the edge bundle to the edge host over SSH (the hosts file's ssh and dir columns):
# files land under <dir>/deploy with their modes; .env.edge becomes .env there unless one exists, in
# which case it is left beside it to merge by hand.
#
# The fleet image runs the certificate commands: build it first (`docker compose build hop` with this
# host's OTOMO_COMPOSE_FILES, or set FLEET_IMAGE). Re-running keeps the CA and re-issues the host
# certificates (a year's validity) and configurations.

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
cd "$DEPLOY_DIR"
. ./multihost/scripts/hosts-lib.sh

PUSH=0
while [ $# -gt 0 ]; do
    case $1 in
        --hosts) HOSTS_FILE=$2; shift ;;
        --push) PUSH=1 ;;
        -h | --help) sed -n '2,30p' "$0"; exit 0 ;;
        *) echo "bundle.sh: unknown argument '$1'" >&2; exit 2 ;;
    esac
    shift
done
hosts_check
[ -f .env ] || { echo "bundle.sh: deploy/.env is missing; run deploy/scripts/generate-secrets.sh on this (core) host first" >&2; exit 1; }
[ -s secrets/multihost/core/wg-otomo.conf ] || { echo "bundle.sh: run deploy/multihost/scripts/wireguard.sh first" >&2; exit 1; }

NONROOT_UID=65532
# The core-host services behind a compose profile of the same name that the edge host calls; check.py
# holds this list to compose.yaml and compose.edge.yaml.
HOP_OPTIONAL_SERVICES="economy chat matchmaker allocator telemetry fleet"
FLEET_IMAGE=${FLEET_IMAGE:-127.0.0.1:5000/otomo-fleet:$(sed -n 's/^FLEET_IMAGE_TAG=//p' .env | tail -n 1 | tr -d '\r"')}
case $FLEET_IMAGE in *:) FLEET_IMAGE=${FLEET_IMAGE}dev ;; esac
docker image inspect "$FLEET_IMAGE" >/dev/null 2>&1 || { echo "bundle.sh: the fleet image $FLEET_IMAGE is not on this host; build it (docker compose build hop) or set FLEET_IMAGE" >&2; exit 1; }

umask 077
OUT=secrets/multihost
mkdir -p "$OUT/hop-ca" "$OUT/hop" "$OUT/bundle"
chmod 700 "$OUT" "$OUT/hop-ca" "$OUT/hop" "$OUT/bundle"

# fleet <args>: the fleet binary, as this user, with secrets/multihost at /out.
fleet() {
    docker run --rm --user "$(id -u):$(id -g)" -v "$DEPLOY_DIR/$OUT:/out" "$FLEET_IMAGE" "$@"
}

if [ ! -s "$OUT/hop-ca/ca.key" ]; then
    fleet hop-ca -dir /out/hop-ca
fi
chmod 600 "$OUT/hop-ca/ca.key"

render() { # render <role> <dest>
    sed -e "s/@CORE_WG@/$(host_field core wg)/g" -e "s/@EDGE_WG@/$(host_field edge wg)/g" "multihost/hop/$1.json.in" > "$2"
}

for role in core edge; do
    rm -rf "${OUT:?}/issue-$role"
    fleet hop-cert -ca-dir /out/hop-ca -host "$role" -addr "$(host_field "$role" wg)" -out "/out/issue-$role"
done

# --- the core host: in place ------------------------------------------------------------------------
cp "$OUT/issue-core/core.key" "$OUT/issue-core/core.crt" "$OUT/issue-core/ca.crt" "$OUT/hop/"
chmod 600 "$OUT/hop/core.key"
render core "$OUT/hop.json"
chmod 644 "$OUT/hop.json" "$OUT/hop/core.crt" "$OUT/hop/ca.crt"
chmod 711 "$OUT/hop"
echo "installed this host's hop credentials and configuration in deploy/$OUT/"

# --- the edge host: a bundle ------------------------------------------------------------------------
B=$OUT/bundle/edge
rm -rf "${B:?}"
mkdir -p "$B/secrets/multihost/hop"
cp "$OUT/issue-edge/edge.key" "$OUT/issue-edge/edge.crt" "$OUT/issue-edge/ca.crt" "$B/secrets/multihost/hop/"
render edge "$B/secrets/multihost/hop.json"
cp "$OUT/edge/wg-otomo.conf" "$B/secrets/multihost/wg-otomo.conf"
chmod 600 "$B/secrets/multihost/hop/edge.key" "$B/secrets/multihost/wg-otomo.conf"
chmod 644 "$B/secrets/multihost/hop.json" "$B/secrets/multihost/hop/edge.crt" "$B/secrets/multihost/hop/ca.crt"
chmod 711 "$B/secrets/multihost/hop"
rm -rf "${OUT:?}/issue-core" "${OUT:?}/issue-edge"

missing=
for f in $(sed -e 's/#.*//' -e '/^[[:space:]]*$/d' multihost/secrets.edge.list); do
    if [ ! -f "secrets/$f" ]; then
        missing="$missing $f"
        continue
    fi
    mkdir -p "$B/secrets/$(dirname "$f")"
    cp -p "secrets/$f" "$B/secrets/$f"
done
[ -z "$missing" ] || echo "bundle.sh: not found on this host, so not in the bundle:$missing (start the core host once: auth exports the player key set)" >&2
[ ! -d "$B/secrets/service_keys" ] || chmod 711 "$B/secrets/service_keys"

# .env for the edge host: the same file with no password in it, and the edge host's role.
sed -e 's/^\([A-Z0-9_]*_PASSWORD\)=.*/\1=not-on-this-host/' \
    -e '/^OTOMO_HOST_ROLE=/d' -e '/^OTOMO_COMPOSE_FILES=/d' -e '/^OTOMO_WG_ADDRESS=/d' -e '/^OTOMO_HOP_ALIAS_/d' .env > "$B/.env.edge"
{
    echo
    echo "# This host's part of the split stack (deploy/multihost). Written by bundle.sh."
    echo "OTOMO_HOST_ROLE=edge"
    echo "OTOMO_COMPOSE_FILES=multihost/compose.edge.yaml"
    echo "OTOMO_WG_ADDRESS=$(host_field edge wg)"
    echo "# The hop carries an optional service's name only while its profile is on at the core host,"
    echo "# so a service that is off does not resolve here, as on one host (compose.edge.yaml)."
    profiles=",$(sed -n 's/^COMPOSE_PROFILES=//p' .env | tail -n 1 | tr -d '\r" '),"
    for svc in $HOP_OPTIONAL_SERVICES; do
        var=OTOMO_HOP_ALIAS_$(printf '%s' "$svc" | tr 'a-z-' 'A-Z_')
        case $profiles in
            *",$svc,"*) echo "$var=$svc" ;;
            *) echo "$var=$svc-not-deployed" ;;
        esac
    done
} >> "$B/.env.edge"
chmod 600 "$B/.env.edge"
echo "wrote the edge host's bundle in deploy/$B/"

if [ "$(id -u)" = 0 ]; then
    chown -R "$NONROOT_UID:$NONROOT_UID" "$OUT/hop" "$OUT/hop.json"
else
    echo "bundle.sh: let the hop container (uid $NONROOT_UID) read its credentials on this host:"
    echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $DEPLOY_DIR/$OUT/hop $DEPLOY_DIR/$OUT/hop.json"
fi

grep -q '^OTOMO_HOST_ROLE=core' .env || cat <<EOF

Add to this host's deploy/.env:
  OTOMO_HOST_ROLE=core
  OTOMO_COMPOSE_FILES=multihost/compose.core.yaml
  OTOMO_WG_ADDRESS=$(host_field core wg)
EOF

[ "$PUSH" -eq 1 ] || { echo; echo "Copy the bundle to the edge host with --push, or by hand."; exit 0; }

target=$(host_field edge ssh)
dir=$(host_field edge dir)
[ "$target" != - ] || { echo "bundle.sh: the hosts file gives the edge host no ssh target" >&2; exit 1; }
echo "pushing the bundle to $target:$dir/deploy"
# Only files, with their modes; the edge host's .env is never overwritten.
tar -C "$B" -cf - . | ssh "$target" "set -eu; umask 077; cd '$dir/deploy'; tar --no-same-owner -xpf -;
    if [ -f .env ]; then echo 'kept the existing deploy/.env; merge .env.edge into it'; else mv .env.edge .env; fi;
    if [ \"\$(id -u)\" = 0 ]; then chown -R $NONROOT_UID:$NONROOT_UID secrets/multihost/hop secrets/multihost/hop.json secrets/service_keys;
    else echo 'on the edge host, run: sudo chown -R $NONROOT_UID:$NONROOT_UID $dir/deploy/secrets/multihost/hop $dir/deploy/secrets/multihost/hop.json $dir/deploy/secrets/service_keys'; fi"
echo "pushed. On the edge host: install secrets/multihost/wg-otomo.conf (wireguard.sh says how), then deploy/multihost/scripts/up.sh"
