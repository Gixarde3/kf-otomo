#!/bin/sh
# Helpers shared by deploy/scripts/up.sh and deploy/scripts/release.sh.
#
# Sourced, never executed:
#   . "$(dirname -- "$0")/lib.sh"
#
# Everything here exists because the Go services are distroless. There is no
# shell, no wget and no curl in those images, so a Compose healthcheck has nothing
# to run and `docker compose exec gateway ...` has nothing to exec. Readiness is
# therefore polled from outside, by starting a throwaway container on the same
# network, which is also exactly what COM-8's deploy step has to do.

# Already pulled by the time any probe runs: the stack's own Valkey image, which
# is Alpine. Using it rather than curlimages/curl means a probe needs no image
# that the deployment does not already have, and adds no tag to keep current.
# `--entrypoint sh` is not optional - the Valkey entrypoint rewrites any command
# that is not `valkey-server` into one, so `docker run ... wget` would start a
# server instead of a probe.
PROBE_IMAGE=valkey/valkey:8-alpine

# The one way either script invokes Compose. `--env-file` is explicit rather than
# relying on Compose finding deploy/.env on its own, and the file is named rather
# than discovered so that running from anywhere still reads the same stack. Both
# scripts cd to the deploy directory before this is used, which is what makes the
# relative paths here correct.
COMPOSE="docker compose --env-file .env -f compose.yaml"

# --- Extra compose files (one stack on several hosts, console federation) -----
# OTOMO_COMPOSE_FILES in deploy/.env names further compose files, relative to deploy/, layered
# over compose.yaml in order: a host's role in a split stack (multihost/compose.core.yaml or
# multihost/compose.edge.yaml, design/48 §8) and the federation wiring (federation/compose.*.yaml).
# OTOMO_HOST_ROLE (core or edge) says which part of a split stack this host runs. Both unset is a
# single host, and every script behaves exactly as it did before they existed. The values are read
# out of .env, never sourced, like every other value here.
compose_extra_files() {
    _files=$(sed -n 's/^OTOMO_COMPOSE_FILES=//p' .env 2>/dev/null | tail -n 1 | tr -d '\r"')
    _out=
    for _f in $_files; do
        case $_f in
            /* | *..*) die "OTOMO_COMPOSE_FILES: '$_f' must be a path under deploy/ without '..'" ;;
        esac
        [ -f "$_f" ] || die "OTOMO_COMPOSE_FILES names $_f, which does not exist under deploy/"
        _out="$_out -f $_f"
    done
    printf '%s' "$_out"
}

host_role() {
    _role=${OTOMO_HOST_ROLE:-$(sed -n 's/^OTOMO_HOST_ROLE=//p' .env 2>/dev/null | tail -n 1 | tr -d '\r"')}
    case $_role in
        '' | core | edge) printf '%s' "$_role" ;;
        *) die "OTOMO_HOST_ROLE is '$_role'; it is core, edge or unset (a single host)" ;;
    esac
}

# Compose sets this name explicitly in deploy/compose.yaml. A generated
# <project>_<network> name would depend on the directory the stack was started
# from, which is not something a probe should have to be right about.
NETWORK=otomo-net

die() {
    echo "$1" >&2
    exit 1
}

# --- Compose profiles ----------------------------------------------------------
# compose_profile_on <name>: COMPOSE_PROFILES in deploy/.env names the profile (read from .env, as
# Compose reads it). The optional service profiles (economy, chat, matchmaker, allocator,
# docs/architecture/optional-services.md) also count as on in an .env without
# OTOMO_OPTIONAL_SERVICES_CHOSEN: such an .env predates them, its host runs all four, and
# generate-secrets.sh names them once (up.sh refuses to start until it has).
OPTIONAL_SERVICE_PROFILES="economy chat matchmaker allocator"
compose_profile_on() {
    _cp=",$(sed -n 's/^COMPOSE_PROFILES=//p' .env 2>/dev/null | tail -n 1 | tr -d ' \r'),"
    case $_cp in
        *",$1,"*) return 0 ;;
    esac
    case " $OPTIONAL_SERVICE_PROFILES " in
        *" $1 "*) grep -q '^OTOMO_OPTIONAL_SERVICES_CHOSEN=' .env 2>/dev/null || return 0 ;;
    esac
    return 1
}

# service_profile <service>: the optional service profile a releasable service belongs to, or
# nothing for a service that always runs. Mirrors the `profiles:` lines in compose.yaml
# (ci/scripts/check-optional-profiles.py checks the compose side).
service_profile() {
    case $1 in
        economy | economy-migrate) echo economy ;;
        chat | chat-migrate) echo chat ;;
        matchmaker | matchmaker-migrate) echo matchmaker ;;
        allocator | allocator-migrate | gameplay-proxy) echo allocator ;;
    esac
}

# --- Build profile -----------------------------------------------------------
# select_profile: every script that runs Compose calls this once, after cd to deploy/.
#
# OTOMO_PROFILE (dev, staging or production) has NO default. It is validated and rendered by
# scripts/profile.sh into .rendered/ (git-ignored): profile.env is handed to Compose as a second
# --env-file, after .env, and env.json is mounted into the admin UI. compose.yaml has no fallback
# for the profile's keys or for any image tag, so Compose fails on a gap instead of guessing.
#
# Two things are refused here rather than resolved silently:
#   - a key the profile owns that .env also sets to a different, non-empty value (the profile
#     must not be overridden by a stale .env, and .env must not override the profile);
#   - an OTOMO_*_TAG that compose.yaml names and .env does not set.
PROFILE_RENDER_DIR=.rendered

# The profile can also be persisted on the host, for callers that have no interactive environment:
# the systemd backup timer, deploy hooks, cron. ONE mechanism for all of them: a one-line file
# `OTOMO_PROFILE=<name>` (default /etc/otomo/profile, override OTOMO_PROFILE_FILE), written once by
# whoever provisions the host. The environment variable wins when both exist. Neither set is an
# error: nothing here defaults to production or to anything else. The file is parsed, never sourced.
PROFILE_FILE=${OTOMO_PROFILE_FILE:-/etc/otomo/profile}

# load_profile_name: fill OTOMO_PROFILE from $PROFILE_FILE when the variable is unset. Never fails;
# callers decide what an empty result means (select_profile dies, backup.sh checks it first).
load_profile_name() {
    if [ -z "${OTOMO_PROFILE:-}" ] && [ -f "$PROFILE_FILE" ]; then
        OTOMO_PROFILE=$(sed -n 's/^OTOMO_PROFILE=//p' "$PROFILE_FILE" | tail -n 1 | tr -d ' \r')
    fi
}

select_profile() {
    load_profile_name
    [ -n "${OTOMO_PROFILE:-}" ] || die "OTOMO_PROFILE is not set and $PROFILE_FILE does not name one. Set OTOMO_PROFILE=dev|staging|production, or write 'OTOMO_PROFILE=<name>' to $PROFILE_FILE once on this host (deploy/docs/PROFILES.md). There is no default."
    [ -f .env ] || die "deploy/.env is missing; run deploy/scripts/generate-secrets.sh"
    sh ./scripts/profile.sh "$OTOMO_PROFILE" "$PROFILE_RENDER_DIR" >/dev/null || exit 1

    for key in $(sed -n 's/^\(OTOMO_[A-Z_]*\)=.*/\1/p' "$PROFILE_RENDER_DIR/profile.env"); do
        want=$(sed -n "s/^$key=//p" "$PROFILE_RENDER_DIR/profile.env")
        have=$(sed -n "s/^$key=//p" .env | tail -n 1)
        if [ -n "$have" ] && [ "$have" != "$want" ]; then
            die "deploy/.env sets $key=$have but profile '$OTOMO_PROFILE' says $want. Remove it from .env; the profile owns it."
        fi
    done

    missing=
    for tag in $(grep -o '${OTOMO_[A-Z0-9_]*_TAG' compose.yaml | sed 's/^..//' | sort -u); do
        grep -q "^$tag=." .env || missing="$missing $tag"
    done
    [ -z "$missing" ] || die "deploy/.env does not set:$missing. Add them (see deploy/.env.example); compose.yaml has no fallback."

    _extra=$(compose_extra_files) || exit 1
    HOST_ROLE=$(host_role) || exit 1
    COMPOSE="docker compose --env-file .env --env-file $PROFILE_RENDER_DIR/profile.env -f compose.yaml$_extra"
}

# http_get <host> <port> <path>: the response headers (status line first), then the body,
# fetched with the probe image's BusyBox `wget -S` (headers go to stderr, merged here).
#
# This used to be a hand-written HTTP/1.0 request piped into `nc`. That was not reliable: BusyBox
# nc closes the socket as soon as its stdin ends, and a Go server cancels the request context when
# the client goes away, so a /readyz whose handler was still pinging Postgres answered
# `503 postgres unreachable: context canceled`. Whether a probe passed depended on a race between
# the handler and nc's EOF, so healthy services (all 200 in under 3 ms when asked from the host)
# failed their release gate and then their own rollback. `wget` is a normal HTTP/1.1 client that
# waits for the answer. PROBE_IMAGE is pinned, so its BusyBox wget is known to be there.
http_get() {
    docker run --rm --network "$NETWORK" --entrypoint sh "$PROBE_IMAGE" -c \
        "wget -q -S -O - 'http://$1:$2$3' 2>&1 | sed 's/^  //'"
}

# http_status <host> <port> <path>: just the status line, e.g. `HTTP/1.1 200 OK`.
http_status() {
    http_get "$1" "$2" "$3" 2>/dev/null | head -n 1
}

# wait_http <label> <host> <port> <path> [tries]: 0 once the response is 2xx.
wait_http() {
    label=$1
    host=$2
    port=$3
    path=$4
    tries=${5:-30}

    i=0
    line=""
    while [ "$i" -lt "$tries" ]; do
        line=$(http_status "$host" "$port" "$path" || true)
        case $line in
            *" 2"*)
                echo "  ok      $label ($path)"
                return 0
                ;;
        esac
        i=$((i + 1))
        sleep 2
    done

    echo "  FAILED  $label ($path) -> ${line:-no response after $((tries * 2))s}" >&2
    return 1
}

# report_http <label> <host> <port> <path>: prints a status without judging it.
# Used for /readyz on the gateways, which is 503 by design until the staff
# identity provider exists.
#
# The arguments are named rather than positional for a reason: the first version
# of this passed "$1 $2 $3" straight through, which made the *label* the host and
# the host the port, so every call reported "no response" while the service was
# answering 503 in under a second. A single-shot probe has no retry to hide that,
# so it silently turned a correct 503 into a false alarm in the deploy log.
report_http() {
    label=$1
    host=$2
    port=$3
    path=$4
    line=$(http_status "$host" "$port" "$path" || true)
    echo "  info    $label ($path) -> ${line:-no response}"
}

# container_health <service>: the Compose container's Docker health status, or
# empty when it has none or is not running.
container_health() {
    cid=$($COMPOSE ps -q "$1" 2>/dev/null || true)
    [ -n "$cid" ] || return 1
    docker inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{else}}none{{end}}' "$cid" 2>/dev/null
}

# wait_healthy <service> [tries]: 0 once Docker reports the healthcheck green.
# A service with no healthcheck is not waited for, and reports `none` so the
# caller can see that rather than assuming something was checked.
wait_healthy() {
    service=$1
    tries=${2:-30}

    i=0
    status=""
    while [ "$i" -lt "$tries" ]; do
        status=$(container_health "$service" || true)
        case $status in
            healthy)
                echo "  ok      $service is healthy"
                return 0
                ;;
            unhealthy)
                echo "  FAILED  $service reported unhealthy" >&2
                return 1
                ;;
            none)
                echo "  info    $service has no healthcheck; not waited for"
                return 0
                ;;
        esac
        i=$((i + 1))
        sleep 2
    done

    echo "  FAILED  $service did not become healthy in $((tries * 2))s (last: ${status:-no container})" >&2
    return 1
}
