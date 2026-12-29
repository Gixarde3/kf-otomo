#!/bin/sh
# Prepare a region host (deploy/region/compose.yaml, docs/guide/add-a-region.md).
#
#   deploy/region/scripts/init-region.sh [--token-stdin]
#
# Idempotent, like deploy/scripts/generate-secrets.sh: it adds what is missing and never replaces a
# file that exists.
#
#   1. .env from .env.example, with a fresh REGION_POSTGRES_PASSWORD.
#   2. secrets/service_keys/: the Allocator's keys. The two the region's own callers use
#      (allocator_gameserver, allocator_proxy) belong to this host. The others are the control plane's
#      callers' keys; a random placeholder is written so the Allocator starts, and step 4 of the guide
#      replaces them with the control plane's copies.
#   3. secrets/allocator/: where `docker compose run --rm allocator genkey` writes the join-ticket key.
#   4. secrets/region/enrol.token: with --token-stdin, the one-time enrolment token read from standard
#      input (so it is in no shell history and no process list). The agent spends it on first start;
#      the file may be deleted after that.
#
# Run it as root (sudo) so the directories can be handed to the containers' uid, or follow the chown
# lines it prints.
set -eu

cd "$(dirname "$0")/.."

NONROOT_UID=65532
read_token=no
for arg in "$@"; do
    case "$arg" in
        --token-stdin) read_token=yes ;;
        *) echo "usage: $0 [--token-stdin]" >&2; exit 2 ;;
    esac
done

command -v openssl >/dev/null 2>&1 || { echo "init-region: openssl is required" >&2; exit 1; }

# --- 1. .env ------------------------------------------------------------------
if [ ! -f .env ]; then
    sed "s|^REGION_POSTGRES_PASSWORD=.*|REGION_POSTGRES_PASSWORD=$(openssl rand -hex 24)|" .env.example > .env
    chmod 600 .env
    echo "wrote deploy/region/.env (0600); set REGION_ID and REGION_PUBLIC_HOST in it."
elif ! grep -q '^REGION_POSTGRES_PASSWORD=..' .env; then
    sed "s|^REGION_POSTGRES_PASSWORD=.*|REGION_POSTGRES_PASSWORD=$(openssl rand -hex 24)|" .env > .env.tmp
    mv .env.tmp .env
    chmod 600 .env
    echo "deploy/region/.env had no database password; added one."
else
    echo "deploy/region/.env already exists; leaving it untouched."
fi

# --- 2. the Allocator's keys ---------------------------------------------------
mkdir -p secrets/service_keys && chmod 711 secrets secrets/service_keys 2>/dev/null || true
for name in allocator_gameserver allocator_proxy \
            allocator_session session_allocator allocator_matchmaker matchmaker_allocator allocator_dashboard allocator_patch; do
    f="secrets/service_keys/$name.key"
    if [ -e "$f" ]; then
        continue
    fi
    (umask 077 && openssl rand 32 | openssl base64 -A | tr '+/' '-_' | tr -d '=' > "$f")
    chmod 600 "$f"
    echo "wrote $f (0600)."
done

# --- 3. the join-ticket key's directory ------------------------------------------
mkdir -p secrets/allocator && chmod 711 secrets/allocator 2>/dev/null || true

# --- 4. the enrolment token -----------------------------------------------------
mkdir -p secrets/region && chmod 700 secrets/region 2>/dev/null || true
if [ "$read_token" = yes ]; then
    if [ -s secrets/region/enrol.token ]; then
        echo "secrets/region/enrol.token already exists; leaving it untouched (delete it to replace it)."
    else
        (umask 077 && tr -d ' \r\n' > secrets/region/enrol.token)
        case "$(head -c 14 secrets/region/enrol.token)" in
            otomo-enrol-1.) echo "wrote secrets/region/enrol.token (0600)." ;;
            *) rm -f secrets/region/enrol.token; echo "init-region: that is not an enrolment token (it starts with otomo-enrol-1.)" >&2; exit 1 ;;
        esac
    fi
fi

if [ "$(id -u)" -eq 0 ]; then
    chown -R "$NONROOT_UID:$NONROOT_UID" secrets/service_keys secrets/allocator secrets/region
    echo "chowned deploy/region/secrets/ to uid $NONROOT_UID."
else
    echo "init-region: let the containers (uid $NONROOT_UID) read their secrets:"
    echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $PWD/secrets/service_keys $PWD/secrets/allocator $PWD/secrets/region"
fi

echo
echo "next: docker compose run --rm allocator genkey   (once), then docker compose up -d"
