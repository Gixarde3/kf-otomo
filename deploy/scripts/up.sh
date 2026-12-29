#!/bin/sh
# COM-7: bring the stack up on a fresh host, and say what is actually up when it
# is done.
#
# `docker compose up -d` is the whole of it once two prerequisites exist that YAML
# cannot express: deploy/.env with real passwords, and the signing keys (the
# player's, plus admin-auth's signing key, TOTP sealing key and break-glass root).
# This script produces the first and generates the rest, then runs that command, so
# the acceptance criterion ("docker compose up brings up infrastructure cleanly on a
# fresh VM", design/00-common-stack.md:172) is one command on a machine that has Docker
# and nothing else.
#
# It is safe to re-run. Every step checks before it acts: an existing .env is left
# alone, migrations are idempotent, a key is only generated when there is not one,
# and bootstrap-root is idempotent by design.
#
# Two ways to get the images (docs/guide/install-a-release.md):
#   up.sh                      build every image from this checkout, as always
#   up.sh --version v1.2.3     install a release: fetch its images.lock, verify each image's
#                              signature with cosign, pull the pinned digests, never build them
#
# Options:
#   --version V     the release to install (or OTOMO_VERSION=V)
#   --lock SRC      the lock file to use instead of the release's: a path or an https URL
#                   (or OTOMO_IMAGES_LOCK=SRC). Implies installing; the version is then read from
#                   the file's `# version=` line when --version is not given.
#   --no-verify     install without checking signatures (prints a warning). Without it, a host
#                   without cosign refuses to install.
#   --dry-run       stop after deciding what to do: print the image variables and the Compose
#                   commands, run nothing that changes the host (no .env, no pull, no build).
#   OTOMO_RELEASE_REPO=owner/name   where releases and signatures come from (default
#                   otomo-live/otomo); OTOMO_COSIGN_IDENTITY overrides the signing identity.

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR"
. ./scripts/lib.sh
. ./scripts/images-lib.sh

usage() {
    echo "usage: deploy/scripts/up.sh [--version vX.Y.Z] [--lock FILE|URL] [--no-verify] [--dry-run]"
}

version=${OTOMO_VERSION:-}
lock_src=${OTOMO_IMAGES_LOCK:-}
verify=yes
dry_run=no
while [ $# -gt 0 ]; do
    case $1 in
        --version)
            [ $# -ge 2 ] || die "up: --version needs a value, e.g. --version v1.2.3"
            version=$2
            shift 2
            ;;
        --version=*) version=${1#--version=}; shift ;;
        --lock)
            [ $# -ge 2 ] || die "up: --lock needs a file or URL"
            lock_src=$2
            shift 2
            ;;
        --lock=*) lock_src=${1#--lock=}; shift ;;
        --no-verify) verify=no; shift ;;
        --dry-run) dry_run=yes; shift ;;
        -h | --help) usage; exit 0 ;;
        *) usage >&2; die "up: unknown argument: $1" ;;
    esac
done

install=no
if [ -n "$version" ] || [ -n "$lock_src" ]; then
    install=yes
fi
if [ -n "$version" ] && ! images_valid_version "$version"; then
    die "up: --version must look like v1.2.3 (got '$version')"
fi

command -v docker >/dev/null 2>&1 || die "up: docker is not on PATH"
docker compose version >/dev/null 2>&1 || die "up: the docker compose plugin is not available"

# --- 1. secrets -------------------------------------------------------------

if [ ! -f .env ]; then
    [ "$dry_run" = no ] || die "up: --dry-run: there is no deploy/.env yet, and a dry run does not generate one; run deploy/scripts/generate-secrets.sh first"
    echo "no deploy/.env yet; generating one"
    ./scripts/generate-secrets.sh
fi

# Economy, chat, the matchmaker and the Allocator are compose profiles (docs/architecture/
# optional-services.md). An .env written before they were names none of them, and Compose would
# quietly leave all four out; generate-secrets.sh adds them once, so nothing that runs changes.
grep -q '^OTOMO_OPTIONAL_SERVICES_CHOSEN=' .env \
    || die "up: deploy/.env predates the optional service profiles (economy, chat, matchmaker, allocator); run deploy/scripts/generate-secrets.sh, which adds all four to COMPOSE_PROFILES so the same services keep running"

profile_on() { compose_profile_on "$1"; }

select_profile

# --- 1a. which images -------------------------------------------------------

# Without --version this decides nothing: step 2 builds everything, exactly as before. With it,
# the release's lock sets one OTOMO_IMAGE_* per published image (compose.yaml falls back to the
# local build tag for any it does not set), and the rendered config says, per service in the
# active profiles, whether it is pulled or still built here.
if [ "$install" = yes ]; then
    lock_file=$PROFILE_RENDER_DIR/images.lock
    [ -n "$lock_src" ] || lock_src=$(images_lock_url "$version")
    echo
    echo "installing ${version:-the images in $lock_src}"
    echo "  lock    $lock_src"
    images_fetch_lock "$lock_src" "$lock_file"
    lock_version=$(images_lock_version "$lock_file")
    if [ -z "$version" ]; then
        version=$lock_version
    elif [ -n "$lock_version" ] && [ "$lock_version" != "$version" ]; then
        die "up: the lock file is for $lock_version, not $version"
    fi
    images_load_lock "$lock_file" compose.yaml

    # The compose.yaml, scripts and migrations order are this checkout's, so they should be
    # the release's too. Said, not enforced: a hotfix checkout on top of a tag is legitimate.
    if command -v git >/dev/null 2>&1 && [ -n "$version" ]; then
        head_tag=$(git -C .. describe --tags --exact-match HEAD 2>/dev/null || true)
        if [ "$head_tag" != "$version" ]; then
            echo "  warning this checkout is ${head_tag:-not at a release tag}, not $version; run 'git checkout $version' first unless that is deliberate" >&2
        fi
    fi

    if [ "$verify" = no ]; then
        echo "  WARNING --no-verify: the image signatures are NOT checked; you are trusting the lock file and the registry" >&2
    else
        command -v cosign >/dev/null 2>&1 \
            || die "up: cosign is not installed, so the images' signatures cannot be checked. Install it (https://docs.sigstore.dev/cosign/system_config/installation/) or pass --no-verify to install without checking."
        identity=${OTOMO_COSIGN_IDENTITY:-}
        if [ -z "$identity" ]; then
            [ -n "$version" ] || die "up: the lock file names no version, so the signing identity is unknown; pass --version or set OTOMO_COSIGN_IDENTITY"
            identity="https://github.com/$IMAGES_RELEASE_REPO/.github/workflows/images.yml@refs/tags/$version"
        fi
        echo
        echo "verifying $IMAGES_COUNT image signatures (signed by $identity)"
        images_verify "$identity"
    fi

    # Rendered into a variable, not a file: the rendering carries .env's passwords.
    rendered=$($COMPOSE config)
    plan=$(printf '%s\n' "$rendered" | images_plan)
    unset rendered
    pull_services=$(printf '%s\n' "$plan" | images_list pull)
    build_services=$(printf '%s\n' "$plan" | images_list build)
fi

if [ "$dry_run" = yes ]; then
    echo
    echo "dry run: nothing was changed. The image steps would be:"
    if [ "$install" = yes ]; then
        echo "  $COMPOSE pull $pull_services"
        [ -z "$build_services" ] || echo "  $COMPOSE build $build_services"
        echo "then infrastructure, migrations and keys as usual, then:"
        echo "  $COMPOSE up -d --no-build"
    else
        echo "  $COMPOSE build"
        echo "then infrastructure, migrations and keys as usual, then:"
        echo "  $COMPOSE up -d"
    fi
    exit 0
fi
[ -f valkey/valkey.conf ] || die "up: deploy/valkey/valkey.conf is missing; run deploy/scripts/generate-secrets.sh"
[ -d secrets ] || die "up: deploy/secrets/ is missing; run deploy/scripts/generate-secrets.sh"
[ -d secrets/admin_auth ] || die "up: deploy/secrets/admin_auth/ is missing; run deploy/scripts/generate-secrets.sh"
# The keys are written by the admin-auth container as the distroless nonroot uid,
# so the directory must belong to it. Catch the skipped `sudo chown` here, with the
# exact command, instead of letting genkey fail with a bare "permission denied".
admin_secrets_owner=$(stat -c '%u' secrets/admin_auth 2>/dev/null || echo unknown)
if [ "$admin_secrets_owner" != 65532 ]; then
    die "up: deploy/secrets/admin_auth/ must be owned by uid 65532 (the admin-auth container user); run:
  sudo chown -R 65532:65532 $PWD/secrets/admin_auth"
fi
# And traversable (0711): the key checks below test for files by name, which fails
# silently in a 0700 directory this account does not own, and would make a re-run
# try to regenerate keys that genkey refuses to overwrite.
admin_secrets_mode=$(stat -c '%a' secrets/admin_auth 2>/dev/null || echo unknown)
case "$admin_secrets_mode" in
    711|751|755) ;;
    *) die "up: deploy/secrets/admin_auth/ must be mode 0711 (found $admin_secrets_mode); run:
  sudo chmod 711 $PWD/secrets/admin_auth" ;;
esac

# The internal service keys are read by the distroless services as the
# same uid; a skipped chown would surface as the Allocator refusing to start.
[ -d secrets/service_keys ] || die "up: deploy/secrets/service_keys/ is missing; run deploy/scripts/generate-secrets.sh"
service_keys_owner=$(stat -c '%u' secrets/service_keys 2>/dev/null || echo unknown)
if [ "$service_keys_owner" != 65532 ]; then
    die "up: deploy/secrets/service_keys/ must be owned by uid 65532 (the service container user); run:
  sudo chown -R 65532:65532 $PWD/secrets/service_keys"
fi
# The player JWKS export (01-auth §5.2): auth writes it as the container uid and the
# verifiers mount it read-only. A missing directory would be created root-owned by
# Docker at `compose up`, and auth could then never write the file.
[ -d secrets/jwks ] || die "up: deploy/secrets/jwks/ is missing; run deploy/scripts/generate-secrets.sh"
[ "$(stat -c '%u' secrets/jwks 2>/dev/null || echo unknown)" = 65532 ] \
    || die "up: deploy/secrets/jwks/ must be owned by uid 65532 (the auth container user); run:
  sudo chown 65532:65532 $PWD/secrets/jwks"
[ -d secrets/allocator ] || die "up: deploy/secrets/allocator/ is missing; run deploy/scripts/generate-secrets.sh"
[ "$(stat -c '%u' secrets/allocator 2>/dev/null || echo unknown)" = 65532 ] \
    || die "up: deploy/secrets/allocator/ must be owned by uid 65532 (the allocator container user); run:
  sudo chown -R 65532:65532 $PWD/secrets/allocator"

# The optional telemetry service (compose profile `telemetry`, docs/guide/telemetry.md). Everything about
# it below is skipped on a host that has not named the profile in COMPOSE_PROFILES, which is every host
# until someone opts in.
telemetry_on=no
if profile_on telemetry; then
    telemetry_on=yes
fi
if [ "$telemetry_on" = yes ]; then
    [ -s secrets/telemetry/hmac.key ] || die "up: the telemetry profile is on and deploy/secrets/telemetry/hmac.key is missing; run deploy/scripts/generate-secrets.sh"
    [ "$(stat -c '%u' secrets/telemetry 2>/dev/null || echo unknown)" = 65532 ] \
        || die "up: deploy/secrets/telemetry/ must be owned by uid 65532 (the telemetry container user); run:
  sudo chown -R 65532:65532 $PWD/secrets/telemetry"
    [ -n "$(sed -n 's/^TELEMETRY_RW_PASSWORD=//p' .env | tail -n 1)" ] \
        || die "up: the telemetry profile is on and TELEMETRY_RW_PASSWORD is empty in deploy/.env; run deploy/scripts/generate-secrets.sh"
fi

# The optional AI egress service (compose profile `ai`, docs/guide/ai-features.md), on the same terms.
case ",$(sed -n 's/^COMPOSE_PROFILES=//p' .env | tail -n 1)," in
    *,ai,*)
        [ -d secrets/ai ] || die "up: the ai profile is on and deploy/secrets/ai/ is missing; run deploy/scripts/generate-secrets.sh"
        [ -n "$(sed -n 's/^AI_EGRESS_RW_PASSWORD=//p' .env | tail -n 1)" ] \
            || die "up: the ai profile is on and AI_EGRESS_RW_PASSWORD is empty in deploy/.env; run deploy/scripts/generate-secrets.sh"
        ;;
esac
# The optional fleet service (compose profile `fleet`, docs/guide/add-a-region.md): the same checks, for its
# CA and its role. Skipped on every host that has not named the profile.
fleet_on=no
case ",$(sed -n 's/^COMPOSE_PROFILES=//p' .env | tail -n 1)," in
    *,fleet,*) fleet_on=yes ;;
esac
if [ "$fleet_on" = yes ]; then
    [ -s secrets/fleet/ca.key ] && [ -s secrets/fleet/ca.crt ] \
        || die "up: the fleet profile is on and the fleet CA (deploy/secrets/fleet/ca.key, ca.crt) is missing; run deploy/scripts/generate-secrets.sh"
    [ "$(stat -c '%u' secrets/fleet 2>/dev/null || echo unknown)" = 65532 ] \
        || die "up: deploy/secrets/fleet/ must be owned by uid 65532 (the fleet container user); run:
  sudo chown -R 65532:65532 $PWD/secrets/fleet"
    [ -n "$(sed -n 's/^FLEET_RW_PASSWORD=//p' .env | tail -n 1)" ] \
        || die "up: the fleet profile is on and FLEET_RW_PASSWORD is empty in deploy/.env; run deploy/scripts/generate-secrets.sh"
fi

# --- 2. images --------------------------------------------------------------

if [ "$install" = yes ]; then
    echo
    echo "pulling the images of $version"
    # shellcheck disable=SC2086 # service names, split on purpose
    $COMPOSE pull $pull_services
    if [ -n "$build_services" ]; then
        # Not in any release: their content is this host's own (the game server export in
        # deploy/gameserver/build/, the game's site in SITE_CONTENT_DIR).
        echo
        echo "building what the release does not ship: $build_services"
        # shellcheck disable=SC2086
        $COMPOSE build $build_services
    fi
else
    echo
    echo "building images"
    $COMPOSE build
fi

# --- 3. infrastructure ------------------------------------------------------

# deploy/compose.yaml names the project `otomo` and the volume `postgres-data`, and
# Compose joins the two into `otomo_postgres-data`. COMPOSE_PROJECT_NAME overrides
# the project name, so it is read here rather than assumed; a `-p` flag on the
# Compose command line is the one override this does not see.
postgres_volume="${COMPOSE_PROJECT_NAME:-otomo}_postgres-data"

# Asked here, before the start below, and only because of that: on a host whose
# data directory is empty, postgres creates this volume itself while it starts. By
# the time infrastructure is healthy the answer would always be "yes" and step 4
# would have nothing to distinguish. Asked before it, the answer means what step 4
# needs - this host already has a provisioned database, rather than being about to
# get one from 01-provision.sh on this very start.
if docker volume inspect "$postgres_volume" >/dev/null 2>&1; then
    postgres_has_data=yes
else
    postgres_has_data=no
fi

echo
echo "starting postgres, valkey and the registry"
# The services come up after these, because every one of them needs a database
# that has been provisioned and a registry that answers.
$COMPOSE up -d postgres valkey registry

echo
echo "waiting for infrastructure"
wait_healthy postgres 30
wait_healthy valkey 30
wait_http "registry" registry 5000 /v2/

# --- 4. converge an existing data directory ---------------------------------

if [ "$postgres_has_data" = yes ]; then
    echo
    echo "existing postgres data volume; converging roles before any migration"
    # postgres/init/01-provision.sh runs only on a first start with an empty data
    # directory; that is a Postgres entrypoint rule, not something this script can
    # change. So a host whose postgres-data predates a role never learns about that
    # role: the role is absent, and the *-migrate one-shot that connects as it in
    # step 5 cannot authenticate and takes the whole `up` down with it. That is the
    # shape of every "the stack will not come up after a deploy" report on a host
    # older than the service being deployed - a host provisioned before ops existed
    # fails at ops-migrate with "role ops_rw does not exist" (or a password
    # authentication failure, if the role exists but its password has since
    # changed), and the same would be true of any role added after that host's
    # first start.
    #
    # provision-upgrade.sh is the remedy and needs the container running, which is
    # now true. It is called rather than its `compose exec` being repeated here so
    # that "converge an existing host" has one definition: that script also checks
    # every *_PASSWORD is present in .env and that postgres really is up, which are
    # the two ways this step fails on a host that has been sitting for a while. When
    # it exits for a missing password it names the key and says to run
    # deploy/scripts/generate-secrets.sh, which fills a missing key into an existing
    # .env and leaves every other value alone.
    ./scripts/provision-upgrade.sh
else
    echo
    echo "no postgres data volume yet; postgres runs 01-provision.sh on this first start"
fi

# --- 5. schemas, signing keys and the root account --------------------------

echo
echo "migrating auth, admin-auth, config, session, ops and patch, and whichever of allocator, economy and matchmaker run"
# `--no-deps` because Postgres is already up and healthy by this point; the
# alternative is Compose re-checking a dependency this script has just waited on.
# Every migration runs before any serve: compose.yaml encodes that order in
# depends_on, but `run --rm` bypasses it, so the order is explicit here. An optional service whose
# profile is off is skipped: `run` would start a service it names whatever the profiles say.
# (chat-migrate runs from chat's depends_on at `up`.)
$COMPOSE run --rm --no-deps auth-migrate
$COMPOSE run --rm --no-deps admin-auth-migrate
$COMPOSE run --rm --no-deps config-migrate
$COMPOSE run --rm --no-deps session-migrate
if profile_on allocator; then
    $COMPOSE run --rm --no-deps allocator-migrate
fi
$COMPOSE run --rm --no-deps ops-migrate
if profile_on economy; then
    $COMPOSE run --rm --no-deps economy-migrate
fi
if profile_on matchmaker; then
    $COMPOSE run --rm --no-deps matchmaker-migrate
fi
# Patch's own database: the recording index. Separate from config-migrate above, because
# Patch owns this schema and Config's is not Patch's to touch.
$COMPOSE run --rm --no-deps patch-migrate
if [ "$telemetry_on" = yes ]; then
    # Its role and database are created here rather than by the postgres container (see
    # postgres/provision-telemetry.sh), then its schema, in the same order as every other service.
    echo
    echo "provisioning and migrating telemetry"
    $COMPOSE run --rm --no-deps telemetry-provision
    $COMPOSE run --rm --no-deps telemetry-migrate
fi
if [ "$fleet_on" = yes ]; then
    echo
    echo "provisioning and migrating fleet"
    $COMPOSE run --rm --no-deps fleet-provision
    $COMPOSE run --rm --no-deps fleet-migrate
fi

if [ -s secrets/auth_signing_key.pem ]; then
    echo
    echo "signing key already present; not generating another"
else
    echo
    echo "generating the auth signing key"
    # This has to happen here, and in this order, for two reasons that are easy to
    # get wrong: genkey refuses to overwrite an existing file, so it cannot be a
    # one-shot Compose service on the dependency chain (a second `up` would fail
    # the chain and leave auth unable to start); and it inserts the public half as
    # a signing_key row, so it needs the migrated database above. `auth serve`
    # then refuses to start when the file's key has no active row
    # (services/auth/auth.go:133), which is why a key from `openssl` on the host
    # would not work.
    $COMPOSE run --rm --no-deps auth genkey
fi

# The device pepper (01-auth §5.4). genkey above writes it beside a new signing key,
# because compose sets AUTH_DEVICE_PEPPER_FILE; a host whose key predates the pepper
# gets it here. Like the key, it is written by the container as uid 65532 with mode
# 0400 and never overwritten: a replaced pepper strands every device binding, so
# back it up with the signing key.
if [ -s secrets/device_pepper ]; then
    echo
    echo "device pepper already present; not generating another"
else
    echo
    echo "generating the device pepper"
    $COMPOSE run --rm --no-deps auth genkey -pepper
fi

# admin-auth's key material is generated here and now that the database is
# migrated, exactly as auth's signing key is above, for the same reason:
# `admin_auth genkey` writes the key file and inserts the matching signing_key
# row, so it cannot be a one-shot Compose service (a second `up` would fail the
# chain) and cannot be produced by openssl on the host. The TOTP sealing key is
# written by `genkey -totp` and needs no database; `bootstrap-root` is idempotent
# and runs on every `up` so a fresh host gets its break-glass root and an existing
# one is a no-op.
if [ -s secrets/admin_auth/totp.key ]; then
    echo
    echo "admin-auth TOTP sealing key already present; not generating another"
else
    echo
    echo "generating the admin-auth TOTP sealing key"
    $COMPOSE run --rm --no-deps admin-auth genkey -totp /run/secrets/admin_auth/totp.key
fi

if [ -s secrets/admin_auth/signing_key.pem ]; then
    echo
    echo "admin-auth signing key already present; not generating another"
else
    echo
    echo "generating the admin-auth signing key"
    $COMPOSE run --rm --no-deps admin-auth genkey
fi

# The Allocator's join-ticket key needs no database: genkey only writes the file,
# and refuses to overwrite one, so this check is what makes a re-run a no-op. Skipped while the
# allocator profile is off; the first up.sh with it on generates the key.
if ! profile_on allocator; then
    :
elif [ -s secrets/allocator/signing_key.pem ]; then
    echo
    echo "allocator signing key already present; not generating another"
else
    echo
    echo "generating the allocator join-ticket signing key"
    $COMPOSE run --rm --no-deps allocator genkey
fi

# bootstrap-root reads the password file; generate-secrets.sh creates it and
# chowns the directory to the container's uid. A missing file is a hard error
# here rather than a crash loop inside the container.
if [ ! -s secrets/admin_auth/root_password ]; then
    echo "up: deploy/secrets/admin_auth/root_password is missing" >&2
    echo "up: run deploy/scripts/generate-secrets.sh, then re-run up.sh" >&2
    exit 1
fi

echo
echo "bootstrapping the break-glass root account"
# Idempotent and intentionally unconditional: it creates root on a fresh host and
# reports "root already exists" on every later run.
$COMPOSE run --rm --no-deps admin-auth bootstrap-root

# --- 6. everything ----------------------------------------------------------

echo
echo "starting the services"
if [ "$install" = yes ]; then
    # Every image is local by now (pulled or built above); --no-build makes a gap an error
    # instead of a silent build from this checkout.
    $COMPOSE up -d --no-build
else
    $COMPOSE up -d
fi

# --- 7. what is actually up -------------------------------------------------

echo
echo "waiting for services"
# /healthz and /readyz are on the metrics listener (:9090), not on the public
# :8080 - see services/auth/README.md:71 and
# services/gateway_dev/internal/server/server.go:105.
wait_http "auth liveness" auth 9090 /healthz
wait_http "auth readiness" auth 9090 /readyz
wait_http "auth JWKS" auth 8080 /.well-known/jwks.json
wait_http "admin-auth liveness" admin-auth 9090 /healthz
wait_http "admin-auth readiness" admin-auth 9090 /readyz
wait_http "admin-auth JWKS" admin-auth 8080 /.well-known/jwks.json
wait_http "config liveness" config 9090 /healthz
wait_http "config readiness" config 9090 /readyz
wait_http "patch liveness" patch 9090 /healthz
wait_http "patch readiness" patch 9090 /readyz
# Session's /readyz waits on Postgres, Valkey and both token domains' JWKS.
wait_http "session liveness" session 9090 /healthz
wait_http "session readiness" session 9090 /readyz
wait_http "dashboard liveness" dashboard 9090 /healthz
wait_http "dashboard readiness" dashboard 9090 /readyz
# The Allocator is internal-only; /readyz waits on Postgres. The optional services below are
# waited on only when their profile is on.
if profile_on allocator; then
    wait_http "allocator readiness" allocator 9090 /readyz
fi
# ops is internal-only; /readyz waits on Postgres and its first snapshot.
wait_http "ops readiness" ops 9090 /readyz
# economy is internal-only; /readyz waits on Postgres and on auth's exported JWKS, so a
# 503 here means the player key set is not readable yet, not that the ledger is down.
if profile_on economy; then
    wait_http "economy readiness" economy 9090 /readyz
fi
# The matchmaker is internal-only; /readyz waits on Postgres, Valkey and the
# queue index rebuilt from Postgres.
if profile_on matchmaker; then
    wait_http "matchmaker readiness" matchmaker 9090 /readyz
fi
# telemetry is optional and internal-only; /readyz waits on Postgres, Valkey, the log volume and both
# token domains' keys.
if [ "$telemetry_on" = yes ]; then
    wait_http "telemetry readiness" telemetry 9090 /readyz
fi
# fleet is optional; /readyz waits on Postgres and the staff key set.
if [ "$fleet_on" = yes ]; then
    wait_http "fleet readiness" fleet 9090 /readyz
fi
# The Gameplay Proxy is ready once it has the JWKS and the server list.
if profile_on allocator; then
    wait_http "gameplay-proxy readiness" gameplay-proxy 9090 /readyz
fi
# admin-ui is nginx, so it has no :9090 listener and its HTTP port is the only
# probe. The path is the app's own: the image answers 404 at the origin root.
wait_http "admin-ui" admin-ui 8080 /admin/
wait_http "gateway liveness" gateway 9090 /healthz
wait_http "gateway_dev liveness" gateway_dev 9090 /healthz

echo
echo "gateway readiness"
report_http "gateway" gateway 9090 /readyz
report_http "gateway_dev" gateway_dev 9090 /readyz

echo
$COMPOSE ps

# Read back rather than assumed: .env is what Compose interpolated, and a host
# that changed GATEWAY_PORT should see its own value printed here.
gateway_port=$(sed -n 's/^GATEWAY_PORT=//p' .env | tail -n 1)
gateway_dev_port=$(sed -n 's/^GATEWAY_DEV_PORT=//p' .env | tail -n 1)
gateway_bind_addr=$(sed -n 's/^GATEWAY_BIND_ADDR=//p' .env | tail -n 1)

cat <<EOF

The stack is up. Published ports, from deploy/.env:

  player edge   http://${gateway_bind_addr:-127.0.0.1}:${gateway_port:-8080}  (gateway; GATEWAY_BIND_ADDR in .env)
  staff plane   http://127.0.0.1:${gateway_dev_port:-8090}  (gateway_dev, loopback only)

Staff identity is admin-auth; its JWKS is at
http://admin-auth:8080/.well-known/jwks.json. A 503 from a gateway's /readyz means
one of its two token domains could not be fetched, not that the stack is down.

To check player login end to end through the player edge, run
deploy/scripts/smoke-player-login.sh.
EOF

if [ "$install" = yes ]; then
    cat <<EOF

Installed $version from published images (the lock is kept in deploy/$PROFILE_RENDER_DIR/images.lock).
A plain deploy/scripts/up.sh builds from this checkout again; to stay on released images,
upgrade with deploy/scripts/up.sh --version <next version>.
EOF
fi
