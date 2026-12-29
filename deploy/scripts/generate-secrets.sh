#!/bin/sh
# COM-9: generate everything this deployment needs to hold a secret, on the host,
# once, before the first `up`.
#
# What it creates:
#
#   deploy/.env                  a copy of .env.example with every password
#                                filled in. Never overwrites an existing file;
#                                an existing one that predates a role gets that
#                                role's password appended/filled in (so far
#                                ADMIN_AUTH_RW_PASSWORD and
#                                POSTGRES_EXPORTER_PASSWORD).
#   deploy/valkey/valkey.conf    rendered from the tracked .example by
#                                substituting the Valkey password.
#   deploy/secrets/              the directory the auth signing key will be
#                                written into (by `up.sh`, which is where it
#                                gets generated - see that script for why it
#                                cannot be done here).
#   deploy/secrets/jwks/         the directory auth exports the player JWKS into
#                                (0755); gateway and session mount it read-only.
#   deploy/secrets/admin_auth/   the directory admin-auth's signing key, TOTP
#                                sealing key and root password live in. `up.sh`
#                                generates the two keys against the running
#                                database; this script creates the directory and
#                                the 0600 root password.
#
# What it does NOT create: the auth signing key, the device pepper, or admin-auth's
# two keys.
# services/auth/auth.go:254 and services/admin_auth/admin_auth.go:254 have
# genkey refuse to overwrite an existing file AND insert the public half as a
# signing_key row, and `serve` then refuses to start unless that row is active.
# So the keys can only be produced by the binary against a running database,
# which is a step up.sh performs after Postgres is up.
#
# Safe to re-run. Other than filling in a missing role password
# (ADMIN_AUTH_RW_PASSWORD, POSTGRES_EXPORTER_PASSWORD), an existing .env is left
# exactly as it is, so re-running cannot change a password a running database has
# already been provisioned with.

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
ENV_FILE="$DEPLOY_DIR/.env"
ENV_TEMPLATE="$DEPLOY_DIR/.env.example"
VALKEY_TEMPLATE="$DEPLOY_DIR/valkey/valkey.conf.example"
VALKEY_CONF="$DEPLOY_DIR/valkey/valkey.conf"
SECRETS_DIR="$DEPLOY_DIR/secrets"
ADMIN_SECRETS_DIR="$SECRETS_DIR/admin_auth"
ROOT_PASSWORD_FILE="$ADMIN_SECRETS_DIR/root_password"

# The uid the admin-auth image runs as (gcr.io/distroless/static-debian12:nonroot).
# The directory it generates its keys in has to be owned by this uid, because the
# image has no shell with which to chown.
NONROOT_UID=65532

# Everything this script creates is a secret or a directory secrets go in, so the
# default is 0600/0700 and anything looser is set explicitly below.
umask 077

# 24 bytes of hex: 192 bits, and hex rather than base64 on purpose. These values
# are interpolated into a DSN, a libpq-style env var and a Valkey config file, and
# hex needs no escaping in any of them, in SQL, or in sed.
hex() { openssl rand -hex 24; }

read_env_value() {
    # Reads one key out of .env rather than sourcing the file: sourcing would run
    # whatever a hand-edit put there, and this script needs exactly one value.
    sed -n "s/^$1=//p" "$ENV_FILE" | tail -n 1
}

if [ -f "$ENV_FILE" ]; then
    # A host provisioned before a role existed has no password for it. Fill each
    # missing one in, without touching any other value, so `up.sh` and
    # provision-upgrade.sh can converge the new role. Roles added over time:
    # ADMIN_AUTH_RW_PASSWORD, then POSTGRES_EXPORTER_PASSWORD, then
    # added ALLOCATOR_RW_PASSWORD, then OPS_RW_PASSWORD, then ECONOMY_RW_PASSWORD, then
    # MATCHMAKER_RW_PASSWORD, then CHAT_RW_PASSWORD.
    changed=0
    # Economy, chat, the matchmaker and the Allocator became compose profiles
    # (docs/architecture/optional-services.md). An .env from before that ran all four, and names
    # none of them: add the four to COMPOSE_PROFILES once, keeping whatever it already lists, so
    # the same services keep running. OTOMO_OPTIONAL_SERVICES_CHOSEN records that this was done
    # (a fresh .env carries it from .env.example), so a later choice to drop one is respected.
    if ! grep -q '^OTOMO_OPTIONAL_SERVICES_CHOSEN=' "$ENV_FILE"; then
        profiles=$(read_env_value COMPOSE_PROFILES | tr -d ' \r')
        for p in allocator matchmaker chat economy; do
            case ",$profiles," in
                *",$p,"*) ;;
                *) profiles=$p${profiles:+,$profiles} ;;
            esac
        done
        if grep -q '^COMPOSE_PROFILES=' "$ENV_FILE"; then
            sed "s|^COMPOSE_PROFILES=.*|COMPOSE_PROFILES=$profiles|" "$ENV_FILE" > "$ENV_FILE.tmp"
            # Written back into the same file, not moved over it: this script runs under sudo,
            # and a moved file would belong to root, leaving .env unreadable to the deploy user.
            cat "$ENV_FILE.tmp" > "$ENV_FILE" && rm -f "$ENV_FILE.tmp"
        else
            printf '\nCOMPOSE_PROFILES=%s\n' "$profiles" >> "$ENV_FILE"
        fi
        printf '\nOTOMO_OPTIONAL_SERVICES_CHOSEN=yes\n' >> "$ENV_FILE"
        changed=1
        echo "deploy/.env predates the optional service profiles; COMPOSE_PROFILES is now $profiles (the same services as before)."
    fi
    # The optional telemetry service's role (compose profile `telemetry`). Only a host that has switched
    # the profile on gets one: a host that never does is not touched.
    telemetry_key=
    case ",$(read_env_value COMPOSE_PROFILES)," in
        *,telemetry,*) telemetry_key=TELEMETRY_RW_PASSWORD ;;
    esac
    # The same for the optional fleet service (compose profile `fleet`).
    fleet_key=
    case ",$(read_env_value COMPOSE_PROFILES)," in
        *,fleet,*) fleet_key=FLEET_RW_PASSWORD ;;
    esac
    # The optional AI egress service's role (compose profile `ai`), on the same terms.
    ai_key=
    case ",$(read_env_value COMPOSE_PROFILES)," in
        *,ai,*) ai_key=AI_EGRESS_RW_PASSWORD ;;
    esac
    # The optional data-tier profiles (design/46) get theirs the same way: the pooler's lookup
    # role, and the Patroni cluster's replication role.
    pooler_key=
    case ",$(read_env_value COMPOSE_PROFILES)," in
        *,pooler,*) pooler_key=PGBOUNCER_AUTH_PASSWORD ;;
    esac
    ha_key=
    case ",$(read_env_value COMPOSE_PROFILES)," in
        *,postgres-ha,*) ha_key=POSTGRES_REPLICATION_PASSWORD ;;
    esac
    # Every image tag compose.yaml names must be set (select_profile refuses a gap). A release
    # that adds a service adds its OTOMO_*_TAG to .env.example; copy any this .env lacks, with
    # the example's value, so an existing host does not stop at its next release.
    if [ -f "$ENV_TEMPLATE" ]; then
        for key in $(sed -n 's/^\(OTOMO_[A-Z0-9_]*_TAG\)=.*/\1/p' "$ENV_TEMPLATE"); do
            grep -q "^$key=." "$ENV_FILE" && continue
            value=$(sed -n "s/^$key=//p" "$ENV_TEMPLATE" | tail -n 1)
            if grep -q "^$key=" "$ENV_FILE"; then
                sed "s|^$key=.*|$key=$value|" "$ENV_FILE" > "$ENV_FILE.tmp"
                cat "$ENV_FILE.tmp" > "$ENV_FILE" && rm -f "$ENV_FILE.tmp"
            else
                printf '\n%s=%s\n' "$key" "$value" >> "$ENV_FILE"
            fi
            changed=1
            echo "deploy/.env already exists; added $key=$value from .env.example."
        done
    fi
    for key in ADMIN_AUTH_RW_PASSWORD POSTGRES_EXPORTER_PASSWORD ALLOCATOR_RW_PASSWORD OPS_RW_PASSWORD ECONOMY_RW_PASSWORD MATCHMAKER_RW_PASSWORD CHAT_RW_PASSWORD $telemetry_key $fleet_key $ai_key $pooler_key $ha_key; do
        if [ -n "$(read_env_value "$key")" ]; then
            continue
        fi
        value=$(hex)
        if grep -q "^$key=" "$ENV_FILE"; then
            sed "s|^$key=.*|$key=$value|" "$ENV_FILE" > "$ENV_FILE.tmp"
            cat "$ENV_FILE.tmp" > "$ENV_FILE" && rm -f "$ENV_FILE.tmp"
        else
            printf '\n%s=%s\n' "$key" "$value" >> "$ENV_FILE"
        fi
        changed=1
        echo "deploy/.env already exists; added a fresh $key (0600)."
    done
    if [ "$changed" -eq 0 ]; then
        echo "deploy/.env already exists; leaving it untouched."
    else
        chmod 600 "$ENV_FILE"
    fi
else
    if [ ! -f "$ENV_TEMPLATE" ]; then
        echo "generate-secrets: $ENV_TEMPLATE is missing" >&2
        exit 1
    fi

    superuser_password=$(hex)
    auth_rw_password=$(hex)
    config_rw_password=$(hex)
    session_rw_password=$(hex)
    patch_ro_password=$(hex)
    patch_rw_password=$(hex)
    admin_auth_rw_password=$(hex)
    allocator_rw_password=$(hex)
    ops_rw_password=$(hex)
    economy_rw_password=$(hex)
    matchmaker_rw_password=$(hex)
    chat_rw_password=$(hex)
    telemetry_rw_password=$(hex)
    fleet_rw_password=$(hex)
    ai_egress_rw_password=$(hex)
    pgbouncer_auth_password=$(hex)
    postgres_replication_password=$(hex)
    postgres_exporter_password=$(hex)
    valkey_password=$(hex)

    sed \
        -e "s|^POSTGRES_SUPERUSER_PASSWORD=.*|POSTGRES_SUPERUSER_PASSWORD=$superuser_password|" \
        -e "s|^AUTH_RW_PASSWORD=.*|AUTH_RW_PASSWORD=$auth_rw_password|" \
        -e "s|^CONFIG_RW_PASSWORD=.*|CONFIG_RW_PASSWORD=$config_rw_password|" \
        -e "s|^SESSION_RW_PASSWORD=.*|SESSION_RW_PASSWORD=$session_rw_password|" \
        -e "s|^PATCH_RO_PASSWORD=.*|PATCH_RO_PASSWORD=$patch_ro_password|" \
        -e "s|^PATCH_RW_PASSWORD=.*|PATCH_RW_PASSWORD=$patch_rw_password|" \
        -e "s|^ADMIN_AUTH_RW_PASSWORD=.*|ADMIN_AUTH_RW_PASSWORD=$admin_auth_rw_password|" \
        -e "s|^ALLOCATOR_RW_PASSWORD=.*|ALLOCATOR_RW_PASSWORD=$allocator_rw_password|" \
        -e "s|^OPS_RW_PASSWORD=.*|OPS_RW_PASSWORD=$ops_rw_password|" \
        -e "s|^ECONOMY_RW_PASSWORD=.*|ECONOMY_RW_PASSWORD=$economy_rw_password|" \
        -e "s|^MATCHMAKER_RW_PASSWORD=.*|MATCHMAKER_RW_PASSWORD=$matchmaker_rw_password|" \
        -e "s|^CHAT_RW_PASSWORD=.*|CHAT_RW_PASSWORD=$chat_rw_password|" \
        -e "s|^TELEMETRY_RW_PASSWORD=.*|TELEMETRY_RW_PASSWORD=$telemetry_rw_password|" \
        -e "s|^FLEET_RW_PASSWORD=.*|FLEET_RW_PASSWORD=$fleet_rw_password|" \
        -e "s|^AI_EGRESS_RW_PASSWORD=.*|AI_EGRESS_RW_PASSWORD=$ai_egress_rw_password|" \
        -e "s|^PGBOUNCER_AUTH_PASSWORD=.*|PGBOUNCER_AUTH_PASSWORD=$pgbouncer_auth_password|" \
        -e "s|^POSTGRES_REPLICATION_PASSWORD=.*|POSTGRES_REPLICATION_PASSWORD=$postgres_replication_password|" \
        -e "s|^POSTGRES_EXPORTER_PASSWORD=.*|POSTGRES_EXPORTER_PASSWORD=$postgres_exporter_password|" \
        -e "s|^VALKEY_PASSWORD=.*|VALKEY_PASSWORD=$valkey_password|" \
        "$ENV_TEMPLATE" > "$ENV_FILE"
    chmod 600 "$ENV_FILE"
    echo "wrote deploy/.env with fresh passwords (0600)."
fi

valkey_password=$(read_env_value VALKEY_PASSWORD)
if [ -z "$valkey_password" ]; then
    echo "generate-secrets: VALKEY_PASSWORD is empty in $ENV_FILE" >&2
    exit 1
fi

if [ ! -f "$VALKEY_TEMPLATE" ]; then
    echo "generate-secrets: $VALKEY_TEMPLATE is missing" >&2
    exit 1
fi

# Rendered from .env on every run, but only written when it actually changes, so a
# re-run does not touch the file's mtime. Note that a change here does not reach a
# running container until valkey is restarted:
#   docker compose -f deploy/compose.yaml restart valkey
valkey_tmp="$VALKEY_CONF.tmp"
sed "s|__VALKEY_PASSWORD__|$valkey_password|g" "$VALKEY_TEMPLATE" > "$valkey_tmp"
if [ -f "$VALKEY_CONF" ] && cmp -s "$valkey_tmp" "$VALKEY_CONF"; then
    rm -f "$valkey_tmp"
    echo "deploy/valkey/valkey.conf is already current."
else
    mv "$valkey_tmp" "$VALKEY_CONF"
    # 0644, not 0600, and this is a real concession rather than an oversight: the
    # Valkey image runs as its own non-root user, so a file owned by the deploying
    # account with 0600 is a file Valkey cannot read, and the container exits on a
    # config it cannot open. On a single-administrator host the exposure is the same
    # password that already sits in .env at 0600. On a host with other users, tighten
    # it to the image's own uid:
    #   sudo chown "$(docker run --rm valkey/valkey:8-alpine id -u)" deploy/valkey/valkey.conf
    chmod 644 "$VALKEY_CONF"
    echo "rendered deploy/valkey/valkey.conf."
fi

install -d "$SECRETS_DIR"
# 1777, and the sticky bit is the point: the auth signing key is written by the
# container (uid 65532, the distroless nonroot user), the image has no shell to
# chown with, and a 0700 directory owned by the deploying account is one that uid
# cannot create a file in. Sticky means only the owner of the key file can replace
# or delete it, and the file itself is 0600 - so this directory is writable and
# not readable by others, which is what the key generation needs and no more.
#
# The consequence, worth knowing before you need it: reading the key from this
# host requires sudo, because it is owned by 65532.
#   sudo cat deploy/secrets/auth_signing_key.pem
chmod 1777 "$SECRETS_DIR"
echo "prepared deploy/secrets/ (1777, sticky)."

# --- admin-auth secrets -----------------------------------------------------
#
# The directory is 0711, not 1777 like its parent, and owned by the distroless
# nonroot uid (65532). admin-auth's signing key and TOTP sealing key are generated
# by `up.sh` through that image, whose shell-less filesystem cannot chown anything;
# the root password file is 0600 and read by `bootstrap-root` as the same uid.
# 0711 rather than 0700: nobody else can list the directory or read a file in it
# (every file is 0600), but the deploying account can still test whether a known
# file exists, which is how up.sh decides whether to generate a key. With 0700
# those tests fail once the directory belongs to 65532, and a re-run of up.sh
# would try to regenerate keys that genkey refuses to overwrite.
if [ ! -d "$ADMIN_SECRETS_DIR" ]; then
    install -d -m 711 "$ADMIN_SECRETS_DIR"
fi
# Re-runs may find the directory already owned by uid 65532 (after the sudo chown
# below), in which case this account cannot chmod it; up.sh checks the mode.
chmod 711 "$ADMIN_SECRETS_DIR" 2>/dev/null || true

if [ -f "$ROOT_PASSWORD_FILE" ]; then
    echo "deploy/secrets/admin_auth/root_password already exists; leaving it untouched."
else
    # 32 characters, URL-safe: base64 then strip everything outside A-Za-z0-9.
    # 48 random bytes yield 64 base64 characters, so 32 survive the filter.
    openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c 32 > "$ROOT_PASSWORD_FILE"
    chmod 600 "$ROOT_PASSWORD_FILE"
    echo "wrote deploy/secrets/admin_auth/root_password (0600)."
fi

# --- internal service keys ---------------------------------------
#
# One static key per internal caller (decision D4, design/14-launch-handoff.md §4.1):
# the key a caller presents is what identifies its role, so each file is used by
# exactly one caller and checked by exactly one callee. 32 random bytes,
# base64url. Same ownership model as admin_auth/: a 0711 directory and 0600 files
# owned by the distroless nonroot uid, because the services read them as that uid.
# Never regenerated: rotating a key means deleting its file on purpose, then
# restarting both sides. The ops_* keys are the three enforcers' keys for the ops
# snapshot, patch_ops is the key ops presents to Patch's internal listener
# (design/25-ops-gates.md), and config_gameserver is the key a game server
# presents to Config's internal listener to read a release bundle.
# (design/25-ops-gates.md), and the ops_admin_* keys are the staff role
# ladder ops's admin API admits (viewer < live_ops < admin). gateway_dev presents
# one of those three on a caller's behalf, so no operator's browser ever holds it
# (OG-2, OG-10). The five *_matchmaker/matchmaker_* keys are the matchmaker's
# (design/19-milestone-2-plan.md): session_matchmaker, allocator_matchmaker and
# patch_matchmaker are presented by the matchmaker, matchmaker_allocator is the
# Allocator's key for registering a match, and matchmaker_gameserver is a game server's
# key for reporting that the match ended — two roles, two keys, because the caller that
# names the roster must not be the caller that declares the match over (T1).
# economy_gameserver is the key the
# game server presents to economy's internal listener for a match reward,
# economy_matchmaker is the one the matchmaker presents to the same listener once a
# match ends (design/24-economy-and-session-behaviours.md, decisions T1 and T2), and
# economy_session is the one Session presents to read a catalogue entry and whether a
# player holds it, for a display slot.
# config_service is the key an otomo service (the economy) presents to Config's
# internal listener to read the server-audience rules it enforces.
# chat_adapter is the key the adapters present to chat, and it is the only one chat admits:
# an adapter holds a client's socket, so it is the process that knows which player a message
# is from. session_chat, economy_chat, matchmaker_chat and patch_chat are the keys chat
# presents: to Session's party roster, to Economy's item ownership read, to the Matchmaker's
# match roster and to Patch's manifest. Each is a separate key per caller pair, so a chat
# deployment that leaked one could not read another service's answers, and so an operator
# can rotate one without touching the others.
# allocator_dashboard is the key the staff Dashboard presents to the Allocator to read which release each
# game server reports; the Allocator admits it on that one read.
# allocator_patch and matchmaker_patch are the keys Patch presents to the Allocator (who hosted a
# peer-hosted match) and to the Matchmaker (who was in it) before it accepts a host's replay
# upload; patch_auth is the key Auth presents to Patch's account-erasure hook. Each admits one
# read or one erase and nothing else.
# session_economy is the key the economy presents to Session's per-player read, to ask whether
# a player exists before it records a reward for them. Session admits it on that one route.
# auth_session is the key Session presents to Auth's internal listener to read a player's
# linked accounts for the staff player page (design/21 §9); Auth admits it on that one read.
SERVICE_KEYS_DIR="$SECRETS_DIR/service_keys"
if [ ! -d "$SERVICE_KEYS_DIR" ]; then
    install -d -m 711 "$SERVICE_KEYS_DIR"
fi
chmod 711 "$SERVICE_KEYS_DIR" 2>/dev/null || true
for name in allocator_session allocator_gameserver allocator_proxy allocator_dashboard session_allocator patch_session patch_gameserver ops_gateway ops_auth ops_session patch_ops economy_gameserver config_gameserver ops_admin_viewer ops_admin_live_ops ops_admin_admin session_matchmaker allocator_matchmaker matchmaker_allocator matchmaker_gameserver patch_matchmaker economy_matchmaker economy_session config_service chat_adapter session_chat economy_chat matchmaker_chat patch_chat session_economy allocator_patch matchmaker_patch patch_auth auth_session chat_session matchmaker_session telemetry_session ai_chat; do
    key_file="$SERVICE_KEYS_DIR/$name.key"
    if [ -e "$key_file" ]; then
        echo "deploy/secrets/service_keys/$name.key already exists; leaving it untouched."
        continue
    fi
    if ! (umask 077 && openssl rand 32 | openssl base64 -A | tr '+/' '-_' | tr -d '=' > "$key_file"); then
        echo "generate-secrets: cannot write $key_file; if the directory already belongs to uid $NONROOT_UID, re-run with sudo" >&2
        exit 1
    fi
    chmod 600 "$key_file"
    echo "wrote deploy/secrets/service_keys/$name.key (0600)."
done

# --- telemetry (optional profile) --------------------------------------------
#
# Only when COMPOSE_PROFILES in .env names `telemetry`. The HMAC key is what the telemetry service
# stores a player id under (HMAC-SHA256, truncated), so a database dump alone names nobody. 32 random
# bytes as hex, never regenerated: replacing it makes every value stored so far unlinkable to the
# players it came from, which is a legitimate way to erase them and a bad way to find out. Same
# ownership model as service_keys/: a 0711 directory and a 0600 file owned by the distroless nonroot uid.
TELEMETRY_SECRETS_DIR="$SECRETS_DIR/telemetry"
TELEMETRY_ON=no
case ",$(read_env_value COMPOSE_PROFILES)," in
    *,telemetry,*) TELEMETRY_ON=yes ;;
esac
if [ "$TELEMETRY_ON" = yes ]; then
    if [ ! -d "$TELEMETRY_SECRETS_DIR" ]; then
        install -d -m 711 "$TELEMETRY_SECRETS_DIR"
    fi
    chmod 711 "$TELEMETRY_SECRETS_DIR" 2>/dev/null || true
    if [ -e "$TELEMETRY_SECRETS_DIR/hmac.key" ]; then
        echo "deploy/secrets/telemetry/hmac.key already exists; leaving it untouched."
    else
        if ! (umask 077 && openssl rand -hex 32 > "$TELEMETRY_SECRETS_DIR/hmac.key"); then
            echo "generate-secrets: cannot write $TELEMETRY_SECRETS_DIR/hmac.key; if the directory already belongs to uid $NONROOT_UID, re-run with sudo" >&2
            exit 1
        fi
        chmod 600 "$TELEMETRY_SECRETS_DIR/hmac.key"
        echo "wrote deploy/secrets/telemetry/hmac.key (0600)."
    fi
fi

# --- AI egress (optional profile) ---------------------------------------------
#
# Only when COMPOSE_PROFILES in .env names `ai` (design/45-ai-features.md). The provider keys cannot be
# invented here, so each is created empty, 0600, and never touched again: deployment.key pays for
# player-facing features (chat translation), team.key for staff features (localization drafts). An
# empty file is "no key"; the AI egress service is the only container that mounts this directory.
AI_SECRETS_DIR="$SECRETS_DIR/ai"
AI_ON=no
case ",$(read_env_value COMPOSE_PROFILES)," in
    *,ai,*) AI_ON=yes ;;
esac
if [ "$AI_ON" = yes ]; then
    if [ ! -d "$AI_SECRETS_DIR" ]; then
        install -d -m 711 "$AI_SECRETS_DIR"
    fi
    chmod 711 "$AI_SECRETS_DIR" 2>/dev/null || true
    for name in deployment.key team.key; do
        if [ -e "$AI_SECRETS_DIR/$name" ]; then
            echo "deploy/secrets/ai/$name already exists; leaving it untouched."
            continue
        fi
        if ! (umask 077 && : > "$AI_SECRETS_DIR/$name"); then
            echo "generate-secrets: cannot create $AI_SECRETS_DIR/$name" >&2
            exit 1
        fi
        chmod 600 "$AI_SECRETS_DIR/$name"
        echo "created deploy/secrets/ai/$name (empty, 0600): paste a provider key in to use it."
    done
fi

# --- fleet (optional profile) ------------------------------------------------
#
# Only when COMPOSE_PROFILES in .env names `fleet` (design/40, docs/guide/add-a-region.md). The fleet CA
# signs every region's certificate: an ECDSA P-256 key (PKCS#8, 0600) and a self-signed CA certificate
# valid for ten years, never regenerated: a new CA would refuse every region enrolled under the old one
# until each is enrolled again. Back it up with the rest of deploy/secrets. Same ownership model as
# telemetry/: a 0711 directory and a 0600 key owned by the distroless nonroot uid.
FLEET_SECRETS_DIR="$SECRETS_DIR/fleet"
FLEET_ON=no
case ",$(read_env_value COMPOSE_PROFILES)," in
    *,fleet,*) FLEET_ON=yes ;;
esac
if [ "$FLEET_ON" = yes ]; then
    if [ ! -d "$FLEET_SECRETS_DIR" ]; then
        install -d -m 711 "$FLEET_SECRETS_DIR"
    fi
    chmod 711 "$FLEET_SECRETS_DIR" 2>/dev/null || true
    if [ -e "$FLEET_SECRETS_DIR/ca.key" ] || [ -e "$FLEET_SECRETS_DIR/ca.crt" ]; then
        echo "deploy/secrets/fleet/ already holds a CA; leaving it untouched."
    else
        fleet_jurisdiction=$(read_env_value FLEET_JURISDICTION)
        if ! (umask 077 && openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes \
                -keyout "$FLEET_SECRETS_DIR/ca.key" -out "$FLEET_SECRETS_DIR/ca.crt" -days 3650 \
                -subj "/CN=otomo fleet CA ${fleet_jurisdiction:-default}" \
                -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
                -addext "keyUsage=critical,keyCertSign,cRLSign,digitalSignature" >/dev/null 2>&1); then
            rm -f "$FLEET_SECRETS_DIR/ca.key" "$FLEET_SECRETS_DIR/ca.crt"
            echo "generate-secrets: cannot create the fleet CA in $FLEET_SECRETS_DIR (needs OpenSSL 1.1.1 or later); if the directory already belongs to uid $NONROOT_UID, re-run with sudo" >&2
            exit 1
        fi
        chmod 600 "$FLEET_SECRETS_DIR/ca.key"
        chmod 644 "$FLEET_SECRETS_DIR/ca.crt"
        echo "wrote the fleet CA: deploy/secrets/fleet/ca.key (0600) and ca.crt."
    fi
fi

# The player JWKS export (design/07-auth-techspec.md). auth writes
# player_jwks.json here as the nonroot uid, and gateway and session read it from a
# read-only mount, so the directory is 0755 and owned like the auth signing key:
# by the container uid, which is the only writer. It must exist before
# `compose up`, or Docker creates it root-owned and auth cannot write the file.
JWKS_DIR="$SECRETS_DIR/jwks"
if [ ! -d "$JWKS_DIR" ]; then
    install -d -m 755 "$JWKS_DIR"
fi
chmod 755 "$JWKS_DIR" 2>/dev/null || true

# CDN credentials for Patch (docs/guide/cdn.md): cdn_access_key and cdn_secret_key, one value
# per file, put here by the operator and readable by the container uid. The directory is
# created now so Docker never creates it root-owned at `compose up`; with no CDN configured
# it stays empty and unused.
CDN_SECRETS_DIR="$SECRETS_DIR/cdn"
if [ ! -d "$CDN_SECRETS_DIR" ]; then
    install -d -m 750 "$CDN_SECRETS_DIR"
fi

# The Allocator's join-ticket signing key is written by `allocator genkey` in its
# container (up.sh), so its directory gets the admin_auth/ treatment: 0711, owned
# by the nonroot uid.
ALLOCATOR_SECRETS_DIR="$SECRETS_DIR/allocator"
if [ ! -d "$ALLOCATOR_SECRETS_DIR" ]; then
    install -d -m 711 "$ALLOCATOR_SECRETS_DIR"
fi
chmod 711 "$ALLOCATOR_SECRETS_DIR" 2>/dev/null || true

# Third-party sign-in (design/21-sign-in-and-linking.md §11). This script cannot
# invent a Steamworks publisher Web API key, a Google client secret or a Discord client
# secret, so it creates each file empty, 0600, and
# never touches it again, filled or not: an operator pastes the key in, and auth treats
# an empty or missing file as "Steam is not configured" (its routes answer 503
# provider_not_configured; readiness is unaffected). Once the file is owned by the
# nonroot uid below, write it with sudo:
#   printf '%s' '<publisher key>' | sudo tee deploy/secrets/auth_steam_webapi.key >/dev/null
# and set AUTH_STEAM_APP_ID in deploy/.env.
PROVIDER_SECRET_FILES="auth_steam_webapi.key auth_google_client.secret auth_oauth_discord.secret"
for name in $PROVIDER_SECRET_FILES; do
    secret_file="$SECRETS_DIR/$name"
    if [ -e "$secret_file" ]; then
        echo "deploy/secrets/$name already exists; leaving it untouched."
        continue
    fi
    if ! (umask 077 && : > "$secret_file"); then
        echo "generate-secrets: cannot create $secret_file" >&2
        exit 1
    fi
    chmod 600 "$secret_file"
    echo "created deploy/secrets/$name (empty, 0600): paste the key in to turn that sign-in on."
done

# Alertmanager reads its Discord webhook URL from this directory (docs/guide/alerts.md).
# The directory is only created here, empty: with no discord_webhook file inside, the
# alertmanager service keeps alerts in its own UI and sends nothing. The image runs as
# uid 65534 (nobody), so the file is installed for that uid when a channel is connected.
ALERTMANAGER_SECRETS_DIR="$SECRETS_DIR/alertmanager"
if [ ! -d "$ALERTMANAGER_SECRETS_DIR" ]; then
    install -d -m 755 "$ALERTMANAGER_SECRETS_DIR"
fi

# give the container's uid ownership it needs to write the keys, or say exactly
# what the operator has to run when this script is not root. Reading root_password
# then requires sudo, which is the D6 shape: admins read it over SSH.
if [ "$(id -u)" -eq 0 ]; then
    chown "$NONROOT_UID:$NONROOT_UID" "$ADMIN_SECRETS_DIR" "$ROOT_PASSWORD_FILE"
    echo "chowned deploy/secrets/admin_auth/ to uid $NONROOT_UID."
    chown -R "$NONROOT_UID:$NONROOT_UID" "$SERVICE_KEYS_DIR" "$ALLOCATOR_SECRETS_DIR" "$JWKS_DIR" "$CDN_SECRETS_DIR"
    echo "chowned deploy/secrets/service_keys/ to uid $NONROOT_UID."
    for name in $PROVIDER_SECRET_FILES; do
        chown "$NONROOT_UID:$NONROOT_UID" "$SECRETS_DIR/$name"
    done
    echo "chowned the sign-in provider secret files to uid $NONROOT_UID."
    if [ "$TELEMETRY_ON" = yes ]; then
        chown -R "$NONROOT_UID:$NONROOT_UID" "$TELEMETRY_SECRETS_DIR"
        echo "chowned deploy/secrets/telemetry/ to uid $NONROOT_UID."
    fi
    if [ "$AI_ON" = yes ]; then
        chown -R "$NONROOT_UID:$NONROOT_UID" "$AI_SECRETS_DIR"
        echo "chowned deploy/secrets/ai/ to uid $NONROOT_UID."
    fi
    if [ "$FLEET_ON" = yes ]; then
        chown -R "$NONROOT_UID:$NONROOT_UID" "$FLEET_SECRETS_DIR"
        echo "chowned deploy/secrets/fleet/ to uid $NONROOT_UID."
    fi
else
    echo "generate-secrets: allow the admin-auth container (uid $NONROOT_UID) to use deploy/secrets/admin_auth/:"
    echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $DEPLOY_DIR/secrets/admin_auth"
    echo "generate-secrets: and the internal services (uid $NONROOT_UID) to read deploy/secrets/service_keys/:"
    echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $DEPLOY_DIR/secrets/service_keys $DEPLOY_DIR/secrets/allocator $DEPLOY_DIR/secrets/jwks $DEPLOY_DIR/secrets/cdn"
    echo "generate-secrets: and auth (uid $NONROOT_UID) to read the sign-in provider secrets, once you have pasted them in:"
    for name in $PROVIDER_SECRET_FILES; do
        echo "  sudo chown $NONROOT_UID:$NONROOT_UID $DEPLOY_DIR/secrets/$name"
    done
    if [ "$TELEMETRY_ON" = yes ]; then
        echo "generate-secrets: and the telemetry service (uid $NONROOT_UID) to read its HMAC key:"
        echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $TELEMETRY_SECRETS_DIR"
    fi
    if [ "$AI_ON" = yes ]; then
        echo "generate-secrets: and the AI egress service (uid $NONROOT_UID) to read its provider keys:"
        echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $AI_SECRETS_DIR"
    fi
    if [ "$FLEET_ON" = yes ]; then
        echo "generate-secrets: and the fleet service (uid $NONROOT_UID) to read its CA key:"
        echo "  sudo chown -R $NONROOT_UID:$NONROOT_UID $FLEET_SECRETS_DIR"
    fi
fi

echo
echo "next: deploy/scripts/up.sh"
