#!/bin/sh
# Helpers shared by release.sh and rollback.sh. Sourced, never executed, after
# lib.sh and select_profile (so $COMPOSE already carries the profile env-file).
#
# What lives here: the service table, the goose version query, migration compat lookup, image
# digests, the step recorder and the append-only release record. See deploy/docs/RELEASE.md.

REPO_DIR=$(CDPATH= cd -- "$DEPLOY_DIR/.." && pwd)
RELEASE_RECORD=${OTOMO_RELEASE_RECORD:-$DEPLOY_DIR/releases.jsonl}
RELEASE_DUMP_DIR=${OTOMO_RELEASE_DUMP_DIR:-$DEPLOY_DIR/release-dumps}
SMOKE_SCRIPT=${OTOMO_SMOKE_SCRIPT:-$DEPLOY_DIR/scripts/smoke-release.sh}
READY_TRIES=${RELEASE_READY_TRIES:-120}   # x 2 s in wait_http: the readiness bound (default 240 s)
# The registry as the selected profile names it (profile.env is rendered by select_profile).
OTOMO_REGISTRY=$(sed -n "s/^OTOMO_REGISTRY=//p" "$DEPLOY_DIR/$PROFILE_RENDER_DIR/profile.env" | tail -n 1)
[ -n "$OTOMO_REGISTRY" ] || { echo "release-lib: the profile has no OTOMO_REGISTRY" >&2; exit 1; }

# --- service table -----------------------------------------------------------
# Compose service names, as compose.yaml spells them. Everything in this list has a metrics
# listener on :9090 with /readyz and an image tagged by OTOMO_<NAME>_TAG. The edge, admin UI,
# wiki sites and game server have no /readyz and are not released with these gates (up.sh).
RELEASE_SERVICES="auth admin-auth session allocator ops matchmaker chat economy config patch gameplay-proxy dashboard gateway gateway_dev"

# svc_load <name>: sets SVC (compose name), SVC_TAG_VAR, SVC_IMAGE (repository name without
# registry), SVC_MIGRATE (the *-migrate one-shot, empty when the service has no database) and
# SVC_DB (the database that one-shot migrates; its directory under services/ is the same name).
# Returns 1 for a name that is not releasable.
svc_load() {
    SVC=$(printf '%s' "$1" | sed 's/_/-/g')
    [ "$1" = gateway_dev ] && SVC=gateway_dev
    SVC_MIGRATE= SVC_DB=
    case $SVC in
        auth | session | allocator | ops | matchmaker | chat | economy | config | patch)
            SVC_DB=$SVC
            SVC_MIGRATE=$SVC-migrate
            ;;
        admin-auth)
            SVC_DB=admin_auth
            SVC_MIGRATE=admin-auth-migrate
            ;;
        gameplay-proxy | dashboard | gateway | gateway_dev) ;;
        *) return 1 ;;
    esac
    _up=$(printf '%s' "$SVC" | tr 'a-z-' 'A-Z_')
    SVC_TAG_VAR=OTOMO_${_up}_TAG
    SVC_IMAGE=otomo-$(printf '%s' "$SVC" | tr '-' '_')
    return 0
}

# svc_dependants <service>: releasable services whose compose depends_on names <service>. Their
# readiness is waited for too, because Auth's JWKS, Config's rules and so on are what they
# report on. Parsed from compose.yaml (map-form depends_on), so it cannot drift from it.
svc_dependants() {
    awk -v want="$1" '
        /^  [A-Za-z_-]+:[ ]*$/ { cur = $1; sub(/:$/, "", cur); indep = 0; next }
        /^    depends_on:/ { indep = 1; next }
        indep && /^      [A-Za-z_-]+:/ { d = $1; sub(/:$/, "", d); if (d == want) print cur; next }
        /^    [A-Za-z]/ { indep = 0 }
    ' "$DEPLOY_DIR/compose.yaml" | while read -r dep; do
        for s in $RELEASE_SERVICES; do
            [ "$s" = "$dep" ] && [ "$dep" != "$1" ] && echo "$dep"
        done
    done
}

# --- tag policy -----------------------------------------------------------------
# valid_tag <tag>: the characters Docker and the sed in set_env_tag accept, and never a
# floating name. A tag that can be re-pushed to point at other bytes cannot be rolled back to.
valid_tag() {
    case $1 in
        '' | -* | *[!A-Za-z0-9._-]*) return 1 ;;
        latest | main | master | dev | develop | staging | production | stable | current | head | HEAD) return 1 ;;
    esac
    return 0
}

env_tag() { sed -n "s/^$1=//p" "$DEPLOY_DIR/.env" | tail -n 1; }

set_env_tag() { # var tag
    sed -i "s|^$1=.*|$1=$2|" "$DEPLOY_DIR/.env"
}

# --- images ---------------------------------------------------------------------
# image_digest <ref>: sha256:... for an image reference or id. The registry digest when the image
# has one (it has, once pushed or pulled), else the local image id, so the record is never empty.
image_digest() {
    _d=$(docker image inspect --format '{{index .RepoDigests 0}}' "$1" 2>/dev/null | sed -n 's/.*@//p' | head -n 1)
    [ -n "$_d" ] || _d=$(docker image inspect --format '{{.Id}}' "$1" 2>/dev/null | head -n 1)
    printf '%s' "$_d"
}

# running_digest <service>: the digest of the image the service's container runs, or empty.
running_digest() {
    _cid=$($COMPOSE ps -q "$1" 2>/dev/null | head -n 1 || true)
    [ -n "$_cid" ] || return 0
    _img=$(docker inspect --format '{{.Image}}' "$_cid" 2>/dev/null | head -n 1 || true)
    [ -n "$_img" ] || return 0
    image_digest "$_img"
}

# --- goose / migrations -----------------------------------------------------------
# goose_version <service>: the highest applied goose version of the service's database, 0 for a
# database goose has not touched yet; non-zero exit when Postgres cannot be asked. It runs psql
# inside the postgres container as the container's own superuser, like backup.sh, so no password
# is on any command line. The table is probed first because referring to a missing one is a
# parse error, not an empty result.
goose_version() {
    svc_load "$1" || return 1
    [ -n "$SVC_DB" ] || { echo ""; return 0; }
    _has=$($COMPOSE exec -T postgres sh -c "psql -U \"\$POSTGRES_USER\" -d $SVC_DB -Atc \"SELECT to_regclass('public.goose_db_version') IS NOT NULL\"" 2>/dev/null | tr -d '\r' | head -n 1) || return 1
    case $_has in
        t) ;;
        f)
            echo 0
            return 0
            ;;
        *) return 1 ;;
    esac
    _v=$($COMPOSE exec -T postgres sh -c "psql -U \"\$POSTGRES_USER\" -d $SVC_DB -Atc \"SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied\"" 2>/dev/null | tr -d '\r' | head -n 1) || return 1
    case $_v in
        '' | *[!0-9]*) return 1 ;;
    esac
    echo "$_v"
}

# Migration files of service <db dir> at <tag>: from git when the tag is a revision in this
# checkout (the code that image was built from), else from the working tree.
mig_dir_of() { echo "services/$1/migrations"; }
mig_in_git() { git -C "$REPO_DIR" rev-parse -q --verify "$1^{commit}" >/dev/null 2>&1; }
mig_ls() { # db tag -> file names
    if mig_in_git "$2"; then
        git -C "$REPO_DIR" ls-tree --name-only "$2" "$(mig_dir_of "$1")/" 2>/dev/null | sed 's|.*/||' | grep '\.sql$' || true
    else
        ls "$REPO_DIR/$(mig_dir_of "$1")" 2>/dev/null | grep '\.sql$' || true
    fi
}
mig_first_line() { # db tag file
    if mig_in_git "$2"; then
        git -C "$REPO_DIR" show "$2:$(mig_dir_of "$1")/$3" 2>/dev/null | head -n 1 | tr -d '\r'
    else
        head -n 1 "$REPO_DIR/$(mig_dir_of "$1")/$3" 2>/dev/null | tr -d '\r'
    fi
}

# migrations_between <db> <tag> <from> <to>: one "VERSION:compat" line for every migration with
# from < version <= to in that code, compat being backward, breaking or unknown (header missing
# or the file absent from this checkout). An empty <to> means "newest".
migrations_between() {
    mig_ls "$1" "$2" | sort | while read -r f; do
        v=$(printf '%s' "$f" | sed -n 's/^0*\([0-9][0-9]*\)_.*/\1/p')
        [ -n "$v" ] || continue
        [ "$v" -gt "$3" ] || continue
        [ -z "${4:-}" ] || [ "$v" -le "$4" ] || continue
        case $(mig_first_line "$1" "$2" "$f") in
            "-- otomo:compat backward") c=backward ;;
            "-- otomo:compat breaking") c=breaking ;;
            *) c=unknown ;;
        esac
        echo "$v:$c"
    done
}

# --- JSON (no jq on the host) ---------------------------------------------------------
json_str() { printf '%s' "$1" | tr -d '\n\r' | sed 's/\\/\\\\/g; s/"/\\"/g'; }
jq_s() { printf '"%s"' "$(json_str "$1")"; }
jq_n() { case $1 in '' | *[!0-9]*) printf 'null' ;; *) printf '%s' "$1" ;; esac; }

# rec_field <line> <key>: the first value of a top-level key of a record line. Top-level keys all
# precede the steps array, whose own "status" would otherwise shadow the record's.
rec_field() {
    printf '%s' "$1" | awk -v k="\"$2\":" '{
        i = index($0, k); if (!i) exit
        s = substr($0, i + length(k))
        if (substr(s, 1, 1) == "\"") { s = substr(s, 2); sub(/".*/, "", s) } else sub(/[,}].*/, "", s)
        print s }'
}

now_utc() { date -u +%Y-%m-%dT%H:%M:%SZ; }
new_release_id() { # service tag
    printf '%s-%s-%s' "$(date -u +%Y%m%dT%H%M%SZ)" "$1" "$2"
}
actor() { printf '%s' "${OTOMO_ACTOR:-$(id -un 2>/dev/null || echo unknown)}"; }

# --- steps ------------------------------------------------------------------------
STEPS_JSON=
FAILED_STEP=
# run_step <name> <function> [args]: runs the function in this shell, times it, records it.
run_step() {
    _n=$1
    shift
    echo
    echo "== step: $_n"
    _t0=$(date +%s)
    if "$@"; then _rc=0; else _rc=$?; fi
    _secs=$(($(date +%s) - _t0))
    if [ "$_rc" -eq 0 ]; then _st=ok; else _st=failed; FAILED_STEP=$_n; echo "== step FAILED: $_n" >&2; fi
    STEPS_JSON="${STEPS_JSON:+$STEPS_JSON,}{\"name\":$(jq_s "$_n"),\"status\":\"$_st\",\"seconds\":$_secs}"
    return "$_rc"
}

# append_record: one JSON line, appended (never rewritten). Every value is a version, tag, digest,
# time or path; nothing from .env or the environment but the tag variables is read. R_* are set by
# the caller. Key order matters (rec_field): scalars first, steps last.
append_record() {
    mkdir -p "$(dirname "$RELEASE_RECORD")"
    printf '{"kind":%s,"release_id":%s,"time":%s,"profile":%s,"service":%s,"git_sha":%s,"image_tag":%s,"image_digest":%s,"previous_tag":%s,"previous_digest":%s,"migration_version_before":%s,"migration_version_after":%s,"migrations_applied":[%s],"dump_file":%s,"status":%s,"failed_step":%s,"auto_rollback":%s,"trigger":%s,"for_release":%s,"actor":%s,"steps":[%s]}\n' \
        "$(jq_s "${R_KIND:-release}")" "$(jq_s "$R_ID")" "$(jq_s "$(now_utc)")" "$(jq_s "$OTOMO_PROFILE")" \
        "$(jq_s "$SVC")" "$(jq_s "${R_GIT:-}")" "$(jq_s "${R_TAG:-}")" "$(jq_s "${R_DIGEST:-}")" \
        "$(jq_s "${R_PREV_TAG:-}")" "$(jq_s "${R_PREV_DIGEST:-}")" "$(jq_n "${R_VER_BEFORE:-}")" "$(jq_n "${R_VER_AFTER:-}")" \
        "${R_MIGS:-}" "$(jq_s "${R_DUMP:-}")" "$(jq_s "$R_STATUS")" "$(jq_s "${FAILED_STEP:-}")" \
        "$(jq_s "${R_AUTO_ROLLBACK:-none}")" "$(jq_s "${R_TRIGGER:-manual}")" "$(jq_s "${R_FOR_RELEASE:-}")" \
        "$(jq_s "$(actor)")" "$STEPS_JSON" >>"$RELEASE_RECORD"
}

git_sha_now() { git -C "$REPO_DIR" rev-parse HEAD 2>/dev/null || true; }

# --- shared steps -----------------------------------------------------------------
# wait_ready <service>: /readyz of the service and of every running dependant, each bounded by
# READY_TRIES x 2 s. A dependant that is not running is reported and skipped; it has nothing to say.
wait_ready() {
    _ok=0
    for _t in "$1" $(svc_dependants "$1"); do
        if [ "$_t" != "$1" ] && [ -z "$($COMPOSE ps -q "$_t" 2>/dev/null | head -n 1)" ]; then
            echo "  info    $_t is not running; its readiness is not waited for"
            continue
        fi
        wait_http "$_t readiness" "$_t" 9090 /readyz "$READY_TRIES" || _ok=1
    done
    return "$_ok"
}

run_smoke() {
    sh "$SMOKE_SCRIPT" ${SMOKE_ARGS:-}
}
