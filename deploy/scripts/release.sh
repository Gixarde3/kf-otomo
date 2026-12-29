#!/bin/sh
# Release one service behind gates (the deploy half of COM-8). See deploy/docs/RELEASE.md.
#
# Usage:
#   OTOMO_PROFILE=<dev|staging|production> deploy/scripts/release.sh <service> [tag]
#                  [--no-auto-rollback] [--no-dump] [--rebuild] [--allow-dirty]
#
# <service> is any compose service in RELEASE_SERVICES (release-lib.sh): auth, admin-auth, session,
# allocator, ops, matchmaker, chat, economy, config, patch, gameplay-proxy, dashboard, gateway,
# gateway_dev. [tag] defaults to the short git SHA of HEAD. The CLI that took only auth|gateway|
# gateway_dev still works unchanged.
#
# The sequence. Every step is timed and recorded; the first failure stops the release:
#
#   preflight  profile selected (before anything, by lib.sh), tag is not a floating name, host
#              .env carries the service's tag variable, Postgres is up, the tree is clean when the
#              tag is HEAD's SHA, a built tag is HEAD's SHA
#   previous   the tag and image digest the service runs now, kept for rollback
#   image      pull <registry>/otomo-<svc>:<tag>; if it is not there, build and push it. The digest
#              is read back and recorded
#   plan       the service database's goose version now; migrations the new code adds, and whether
#              any is marked breaking (-- otomo:compat)
#   dump       pg_dump -Fc of THAT database if migrations are pending, before touching it
#   migrate    the service's *-migrate one-shot, FIRST, from the new image; the new goose version
#   activate   .env names the new tag; `up -d --no-deps <svc>`
#   ready      /readyz of the service and its running dependants, bounded
#   smoke      smoke-release.sh: login, match, economy read
#   record     one line appended to deploy/releases.jsonl
#
# A failure after `activate` (the new code was started) rolls back to the previous tag by calling
# rollback.sh, unless --no-auto-rollback, unless there was no previous tag, and unless the migrations
# this release applied include one marked breaking: that rollback is refused by rollback.sh, the new
# code stays up, and the operator is told to follow deploy/docs/ROLLBACK.md. A failure before it
# leaves the running service and .env untouched. Exit status: 0 released; 1 failed (record written);
# 2 usage or pre-flight refusal before any step ran.

set -u

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR" || exit 2
. ./scripts/lib.sh
select_profile
. ./scripts/release-lib.sh

AUTO_ROLLBACK=1 DO_DUMP=1 REBUILD=0 ALLOW_DIRTY=0
service= tag=
while [ $# -gt 0 ]; do
    case $1 in
        --no-auto-rollback) AUTO_ROLLBACK=0 ;;
        --no-dump) DO_DUMP=0 ;;
        --rebuild) REBUILD=1 ;;
        --allow-dirty) ALLOW_DIRTY=1 ;;
        -*) echo "release.sh: unknown option '$1'" >&2; exit 2 ;;
        *)
            if [ -z "$service" ]; then service=$1
            elif [ -z "$tag" ]; then tag=$1
            else echo "release.sh: unexpected argument '$1'" >&2; exit 2; fi
            ;;
    esac
    shift
done
if [ -z "$service" ]; then
    echo "usage: release.sh <service> [tag] [--no-auto-rollback] [--no-dump] [--rebuild] [--allow-dirty]" >&2
    echo "services: $RELEASE_SERVICES" >&2
    exit 2
fi
svc_load "$service" || { echo "release.sh: '$service' is not a releasable service. One of: $RELEASE_SERVICES" >&2; exit 2; }

HEAD_SHA=$(git_sha_now)
if [ -z "$tag" ]; then
    tag=$(git -C "$REPO_DIR" rev-parse --short HEAD 2>/dev/null || true)
    [ -n "$tag" ] || { echo "release.sh: no tag given and no git revision to fall back on; pass one explicitly" >&2; exit 2; }
fi
valid_tag "$tag" || { echo "release.sh: tag '$tag' is not allowed: a release tag must be immutable (a git SHA or an explicit version), made of letters, digits, dot, underscore, dash; floating names such as latest/main/staging are refused" >&2; exit 2; }

IMAGE=$OTOMO_REGISTRY/$SVC_IMAGE:$tag
R_ID=$(new_release_id "$SVC" "$tag")
R_TAG=$tag R_GIT=$HEAD_SHA R_KIND=release R_TRIGGER=manual
R_PREV_TAG= R_PREV_DIGEST= R_DIGEST= R_VER_BEFORE= R_VER_AFTER= R_MIGS= R_DUMP= R_AUTO_ROLLBACK=none
CODE_STARTED=0

echo "releasing $SVC as $tag on profile $OTOMO_PROFILE ($R_ID)"

# --- steps ------------------------------------------------------------------------
s_preflight() {
    command -v docker >/dev/null 2>&1 || { echo "preflight: docker is not on PATH" >&2; return 1; }
    grep -q "^$SVC_TAG_VAR=" .env || { echo "preflight: $SVC_TAG_VAR is not in deploy/.env; regenerate it from deploy/.env.example" >&2; return 1; }
    # An optional service whose profile is off is not released: `compose up <service>` would start it
    # whatever COMPOSE_PROFILES says (docs/architecture/optional-services.md).
    _prof=$(service_profile "$SVC")
    if [ -n "$_prof" ] && ! compose_profile_on "$_prof"; then
        echo "preflight: $SVC runs only with the compose profile '$_prof', which COMPOSE_PROFILES in deploy/.env does not name; add it there first" >&2
        return 1
    fi
    # The edge host of a split stack has no Postgres, and releases only services that have no
    # database (deploy/multihost/README.md); every other host needs it as before.
    if [ "${HOST_ROLE:-}" = edge ]; then
        [ -z "$SVC_MIGRATE" ] || { echo "preflight: $SVC has a database, which lives on the core host; release it there" >&2; return 1; }
    else
        [ -n "$($COMPOSE ps -q postgres 2>/dev/null | head -n 1)" ] || { echo "preflight: postgres is not running; start the stack with deploy/scripts/up.sh first" >&2; return 1; }
    fi
}

# An image built here is built from this checkout, so a hex tag must be this commit and the tree
# must be clean; otherwise the tag would name bytes that no commit contains.
check_buildable() {
    [ -n "$HEAD_SHA" ] || return 0
    case $tag in
        *[!0-9a-f]*) ;;
        *)
            case $HEAD_SHA in
                "$tag"*) ;;
                *) echo "image: $IMAGE is not in the registry and this checkout is not commit $tag (HEAD is $HEAD_SHA); check that commit out or push the image first" >&2; return 1 ;;
            esac
            ;;
    esac
    if [ "$ALLOW_DIRTY" -eq 0 ] && [ -n "$(git -C "$REPO_DIR" status --porcelain --untracked-files=no 2>/dev/null)" ]; then
        echo "image: the working tree has uncommitted changes, so an image built now would not be commit $tag. Commit them, or pass --allow-dirty." >&2
        return 1
    fi
}

s_previous() {
    R_PREV_TAG=$(env_tag "$SVC_TAG_VAR")
    R_PREV_DIGEST=$(running_digest "$SVC")
    echo "  previous: tag ${R_PREV_TAG:-<none>} digest ${R_PREV_DIGEST:-<not running>}"
}

s_image() {
    export "$SVC_TAG_VAR=$tag"
    if [ "$REBUILD" -eq 0 ] && docker pull "$IMAGE" >/dev/null 2>&1; then
        echo "  pulled $IMAGE"
    else
        check_buildable || return 1
        echo "  building $SVC as $tag"
        $COMPOSE build "$SVC" || return 1
        $COMPOSE push "$SVC" || return 1
    fi
    R_DIGEST=$(image_digest "$IMAGE")
    [ -n "$R_DIGEST" ] || { echo "image: cannot read a digest for $IMAGE" >&2; return 1; }
    echo "  digest $R_DIGEST"
}

PENDING= PENDING_BREAKING=0
s_plan() {
    [ -n "$SVC_MIGRATE" ] || { echo "  $SVC has no database"; return 0; }
    R_VER_BEFORE=$(goose_version "$SVC") || { echo "plan: cannot read goose_db_version of $SVC_DB" >&2; return 1; }
    PENDING=$(migrations_between "$SVC_DB" "$tag" "$R_VER_BEFORE" "")
    PENDING_BREAKING=0
    case $PENDING in *breaking* | *unknown*) PENDING_BREAKING=1 ;; esac
    echo "  goose version before: $R_VER_BEFORE; pending: ${PENDING:-none}" | tr '\n' ' '
    echo
    [ "$PENDING_BREAKING" -eq 0 ] || echo "  NOTE: a pending migration is breaking/unknown: tag rollback past it will be refused"
}

s_dump() {
    [ -n "$PENDING" ] || { echo "  no pending migrations; no dump"; return 0; }
    [ "$DO_DUMP" -eq 1 ] || { echo "  dump skipped (--no-dump)"; return 0; }
    mkdir -p "$RELEASE_DUMP_DIR" && chmod 700 "$RELEASE_DUMP_DIR" 2>/dev/null
    _f=$RELEASE_DUMP_DIR/$R_ID-$SVC_DB.dump
    (umask 077; $COMPOSE exec -T postgres sh -c "pg_dump -U \"\$POSTGRES_USER\" -Fc -d $SVC_DB" >"$_f") || { rm -f "$_f"; echo "dump: pg_dump of $SVC_DB failed" >&2; return 1; }
    # Same check backup.sh makes: a psql error on stdout must not pass as a dump.
    [ "$(head -c 5 "$_f")" = PGDMP ] || { rm -f "$_f"; echo "dump: output is not a pg_dump custom archive" >&2; return 1; }
    R_DUMP=$_f
    echo "  dump $R_DUMP ($(wc -c <"$_f") bytes)"
}

s_migrate() {
    [ -n "$SVC_MIGRATE" ] || { echo "  $SVC has no migrations"; return 0; }
    # The tag is exported, so this is the NEW image's goose; .env still names the old one.
    $COMPOSE run --rm --no-deps "$SVC_MIGRATE" || { echo "migrate: $SVC_MIGRATE failed" >&2; return 1; }
    R_VER_AFTER=$(goose_version "$SVC") || { echo "migrate: cannot read goose_db_version of $SVC_DB afterwards" >&2; return 1; }
    [ "$R_VER_AFTER" -ge "$R_VER_BEFORE" ] || { echo "migrate: version went backwards ($R_VER_BEFORE -> $R_VER_AFTER)" >&2; return 1; }
    _want=$(migrations_between "$SVC_DB" "$tag" 0 "" | tail -n 1 | cut -d: -f1)
    if [ -n "$_want" ] && [ "$R_VER_AFTER" -lt "$_want" ]; then
        echo "migrate: database is at $R_VER_AFTER but $tag carries migration $_want" >&2
        return 1
    fi
    R_MIGS=$(migrations_between "$SVC_DB" "$tag" "$R_VER_BEFORE" "$R_VER_AFTER" | sed 's/.*/"&"/' | paste -sd, -)
    echo "  goose version after: $R_VER_AFTER"
}

s_activate() {
    set_env_tag "$SVC_TAG_VAR" "$tag"
    CODE_STARTED=1
    $COMPOSE up -d --no-deps "$SVC" || { echo "activate: compose up failed" >&2; return 1; }
}

s_ready() { wait_ready "$SVC"; }
s_smoke() { run_smoke; }

# --- failure and success ------------------------------------------------------------
finish_failed() {
    echo >&2
    echo "RELEASE FAILED at step '$FAILED_STEP' ($R_ID, $SVC $tag)" >&2
    R_STATUS=failed
    if [ "$CODE_STARTED" -eq 1 ]; then
        if [ "$AUTO_ROLLBACK" -ne 1 ]; then
            R_AUTO_ROLLBACK=disabled
            echo "auto-rollback disabled (--no-auto-rollback): $SVC still runs $tag. Roll back with: deploy/scripts/rollback.sh --service $SVC --to ${R_PREV_TAG:-<tag>}" >&2
        elif [ -z "$R_PREV_TAG" ]; then
            R_AUTO_ROLLBACK=no_previous
            echo "no previous tag to roll back to (first release of $SVC)" >&2
        else
            echo "rolling back $SVC to $R_PREV_TAG" >&2
            _vb=${R_VER_BEFORE:-}
            if sh ./scripts/rollback.sh --service "$SVC" --to "$R_PREV_TAG" ${_vb:+--target-version "$_vb"} \
                --trigger auto --for-release "$R_ID" ${R_PREV_DIGEST:+--target-digest "$R_PREV_DIGEST"}; then
                R_AUTO_ROLLBACK=ok
                R_STATUS=rolled_back
            else
                _rc=$?
                if [ "$_rc" -eq 3 ]; then
                    R_AUTO_ROLLBACK=refused
                    echo "auto-rollback REFUSED (breaking migration): $SVC still runs $tag. See deploy/docs/ROLLBACK.md (data rollback rule)." >&2
                else
                    R_AUTO_ROLLBACK=failed
                    echo "auto-rollback FAILED: $SVC is in an unknown state; see deploy/docs/ROLLBACK.md" >&2
                fi
            fi
        fi
    fi
    append_record
    echo "record: $RELEASE_RECORD ($R_ID status=$R_STATUS)" >&2
    exit 1
}

run_step preflight s_preflight || finish_failed
run_step previous s_previous || finish_failed
run_step image s_image || finish_failed
run_step plan s_plan || finish_failed
run_step dump s_dump || finish_failed
run_step migrate s_migrate || finish_failed
run_step activate s_activate || finish_failed
run_step ready s_ready || finish_failed
run_step smoke s_smoke || finish_failed

R_STATUS=ok
append_record
echo
$COMPOSE ps "$SVC" 2>/dev/null || true
echo
echo "RELEASED $SVC $tag digest ${R_DIGEST} goose ${R_VER_AFTER:-n/a} ($R_ID)"
echo "record: $RELEASE_RECORD"
