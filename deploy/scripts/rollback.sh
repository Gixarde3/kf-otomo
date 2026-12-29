#!/bin/sh
# Roll one service back to a previous image tag. See deploy/docs/ROLLBACK.md.
#
# Usage:
#   OTOMO_PROFILE=<profile> deploy/scripts/rollback.sh --service S --to <tag|release_id>
#                  [--data-restore DUMP --confirm-maintenance]
#
#   --to                a tag, or a release_id from deploy/releases.jsonl. Either way the target
#                       must be a release that finished "ok" (it served traffic and passed the
#                       smoke test), unless --target-version asserts the schema version of a tag
#                       that has no record.
#   --data-restore      path to the pre-release pg_dump (deploy/release-dumps/...-<db>.dump) of the
#                       service's database. Needed, and only accepted, when a migration applied
#                       since the target is marked `-- otomo:compat breaking` (or has no header).
#                       The service is stopped, the database is restored from the dump, and every
#                       row written after the dump is LOST. Needs --confirm-maintenance: run it
#                       in a maintenance window (ops gate), never against live traffic.
#   --target-version N, --target-digest D, --trigger auto|manual, --for-release ID
#                       what release.sh passes for an automatic rollback.
#
# The data rule: a tag rollback leaves the database where it is. It is allowed only if every
# migration applied since the target was `backward` (the old code still runs on the new schema).
# Otherwise it is REFUSED (exit 3) and the record says so.
#
# Steps (timed, recorded): resolve, compat, image (pull; digest must equal the recorded one),
# [restore], activate, ready, smoke, record. A rollback that does not come back ready and pass the
# smoke test fails (exit 1). Exit 0 only when the previous tag serves traffic and the smoke passed.

set -u

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR" || exit 2
. ./scripts/lib.sh
select_profile
. ./scripts/release-lib.sh

service= to= restore= confirm=0 tver= tdigest= trigger=manual for_rel=
while [ $# -gt 0 ]; do
    case $1 in
        --service) service=${2:-}; shift 2 ;;
        --to) to=${2:-}; shift 2 ;;
        --data-restore) restore=${2:-}; shift 2 ;;
        --confirm-maintenance) confirm=1; shift ;;
        --target-version) tver=${2:-}; shift 2 ;;
        --target-digest) tdigest=${2:-}; shift 2 ;;
        --trigger) trigger=${2:-}; shift 2 ;;
        --for-release) for_rel=${2:-}; shift 2 ;;
        *) echo "rollback.sh: unknown argument '$1'" >&2; exit 2 ;;
    esac
done
[ -n "$service" ] && [ -n "$to" ] || { echo "usage: rollback.sh --service S --to <tag|release_id> [--data-restore DUMP --confirm-maintenance]" >&2; exit 2; }
svc_load "$service" || { echo "rollback.sh: '$service' is not a releasable service. One of: $RELEASE_SERVICES" >&2; exit 2; }
case $tver in *[!0-9]*) echo "rollback.sh: --target-version must be a number" >&2; exit 2 ;; esac
case $trigger in auto | manual) ;; *) echo "rollback.sh: --trigger is auto or manual" >&2; exit 2 ;; esac

# --- resolve the target from the release record ---------------------------------------
t_tag= t_digest= t_ver= t_src=
if [ -f "$RELEASE_RECORD" ]; then
    while IFS= read -r line; do
        [ "$(rec_field "$line" service)" = "$SVC" ] && [ "$(rec_field "$line" status)" = ok ] || continue
        if [ "$(rec_field "$line" release_id)" = "$to" ] || [ "$(rec_field "$line" image_tag)" = "$to" ]; then
            t_tag=$(rec_field "$line" image_tag)
            t_digest=$(rec_field "$line" image_digest)
            t_ver=$(rec_field "$line" migration_version_after)
            t_src=$(rec_field "$line" release_id)
        fi
    done <"$RELEASE_RECORD"
fi
if [ -z "$t_tag" ]; then
    valid_tag "$to" || { echo "rollback.sh: '$to' is neither an ok release in $RELEASE_RECORD nor a usable tag" >&2; exit 2; }
    t_tag=$to
    t_src="tag (no record)"
fi
[ -z "$tver" ] || t_ver=$tver
[ -z "$tdigest" ] || t_digest=$tdigest
[ "$t_ver" = null ] && t_ver=
if [ -n "$SVC_DB" ] && [ -z "$t_ver" ]; then
    echo "rollback.sh: no verified release record for '$to' says which schema version it ran with, so the data rule cannot be checked. Pass --target-version N (the goose version that tag ran on) to assert it." >&2
    exit 2
fi
cur_tag=$(env_tag "$SVC_TAG_VAR")
[ "$cur_tag" != "$t_tag" ] || { echo "rollback.sh: $SVC already runs $t_tag; nothing to roll back" >&2; exit 2; }

R_KIND=rollback R_ID=$(new_release_id "$SVC" "rollback-$t_tag")
R_TAG=$t_tag R_DIGEST=$t_digest R_PREV_TAG=$cur_tag R_GIT=$(git_sha_now)
R_TRIGGER=$trigger R_FOR_RELEASE=$for_rel R_VER_AFTER= R_VER_BEFORE= R_PREV_DIGEST= R_DUMP= R_MIGS=
R_AUTO_ROLLBACK=none
echo "rolling back $SVC: $cur_tag -> $t_tag ($t_src) on profile $OTOMO_PROFILE ($R_ID)"

# --- steps ------------------------------------------------------------------------
REFUSED=0
s_compat() {
    command -v docker >/dev/null 2>&1 || { echo "compat: docker is not on PATH" >&2; return 1; }
    R_PREV_DIGEST=$(running_digest "$SVC")
    [ -n "$SVC_DB" ] || { echo "  $SVC has no database; no data rule applies"; [ -z "$restore" ] || { echo "compat: --data-restore given but $SVC has no database" >&2; return 1; }; return 0; }
    R_VER_BEFORE=$(goose_version "$SVC") || { echo "compat: cannot read goose_db_version of $SVC_DB" >&2; return 1; }
    echo "  schema is at $R_VER_BEFORE; target ran at ${t_ver}"
    BAD=
    if [ "$R_VER_BEFORE" -gt "$t_ver" ]; then
        # The migrations to judge are the ones the CURRENT code carries, i.e. the ones that were applied.
        BAD=$(migrations_between "$SVC_DB" "$cur_tag" "$t_ver" "$R_VER_BEFORE" | grep -v ':backward$' || true)
        _n=$(migrations_between "$SVC_DB" "$cur_tag" "$t_ver" "$R_VER_BEFORE" | wc -l)
        # A version in the range with no file at all cannot be judged either.
        [ "$_n" -ge $((R_VER_BEFORE - t_ver)) ] || BAD="$BAD
missing:unknown"
    fi
    BAD=$(printf '%s' "$BAD" | sed '/^$/d')
    if [ -z "$BAD" ]; then
        echo "  every migration since the target is backward-compatible"
        [ -z "$restore" ] || { echo "compat: --data-restore was given but nothing since $t_tag is breaking; a tag rollback is enough and a restore would only destroy data" >&2; return 1; }
        return 0
    fi
    if [ -z "$restore" ]; then
        REFUSED=1
        {
            echo "ROLLBACK REFUSED: these migrations applied since $t_tag are not marked backward-compatible:"
            printf '%s\n' "$BAD" | sed 's/^/    /'
            echo "The previous image may not run on the current schema, and a tag rollback does not undo data changes."
            echo "Data rollback rule (deploy/docs/ROLLBACK.md): restore the pre-release dump of $SVC_DB in a maintenance window:"
            echo "    rollback.sh --service $SVC --to $to --data-restore <deploy/release-dumps/...-$SVC_DB.dump> --confirm-maintenance"
        } >&2
        return 1
    fi
    [ "$confirm" -eq 1 ] || { echo "compat: --data-restore also needs --confirm-maintenance (the service is stopped and rows written since the dump are lost)" >&2; return 1; }
    [ -f "$restore" ] || { echo "compat: dump '$restore' does not exist" >&2; return 1; }
    [ "$(head -c 5 "$restore")" = PGDMP ] || { echo "compat: '$restore' is not a pg_dump custom archive" >&2; return 1; }
    case $restore in *"-$SVC_DB.dump") ;; *) echo "compat: '$restore' is not named *-$SVC_DB.dump; refusing to restore a dump of a different database" >&2; return 1 ;; esac
    R_DUMP=$restore
    echo "  breaking migrations present; will restore $SVC_DB from $restore"
}

s_image() {
    export "$SVC_TAG_VAR=$t_tag"
    _ref=$OTOMO_REGISTRY/$SVC_IMAGE:$t_tag
    if ! docker pull "$_ref" >/dev/null 2>&1; then
        docker image inspect "$_ref" >/dev/null 2>&1 || { echo "image: $_ref is neither in the registry nor local" >&2; return 1; }
        echo "  using local $_ref"
    fi
    _d=$(image_digest "$_ref")
    if [ -n "$t_digest" ] && [ "$_d" != "$t_digest" ]; then
        echo "image: $_ref is $_d but the release record says $t_digest; the tag was re-pushed, refusing" >&2
        return 1
    fi
    [ -n "$R_DIGEST" ] || R_DIGEST=$_d
    echo "  digest $_d"
}

s_restore() {
    [ -n "$restore" ] || { echo "  no data restore"; return 0; }
    echo "  MAINTENANCE: stopping $SVC and restoring $SVC_DB; rows written after the dump are lost"
    $COMPOSE stop "$SVC" || return 1
    $COMPOSE exec -T postgres sh -c "pg_restore -U \"\$POSTGRES_USER\" --clean --if-exists --single-transaction -d $SVC_DB" <"$restore" || { echo "restore: pg_restore failed; $SVC_DB is unchanged (single transaction)" >&2; return 1; }
    _v=$(goose_version "$SVC") || return 1
    [ "$_v" = "$t_ver" ] || { echo "restore: database is at version $_v after the restore, expected $t_ver; the dump is not the one taken before the breaking release" >&2; return 1; }
}

s_activate() {
    set_env_tag "$SVC_TAG_VAR" "$t_tag"
    $COMPOSE up -d --no-deps "$SVC" || { echo "activate: compose up failed" >&2; return 1; }
}
s_ready() { wait_ready "$SVC"; }
s_smoke() { run_smoke; }

finish() { # status exit
    R_STATUS=$1
    if [ -n "$SVC_DB" ]; then R_VER_AFTER=$(goose_version "$SVC" 2>/dev/null || true); fi
    append_record
    echo "record: $RELEASE_RECORD ($R_ID status=$R_STATUS)"
    exit "$2"
}

fail_step() {
    echo >&2
    if [ "$REFUSED" -eq 1 ]; then finish refused 3; fi
    echo "ROLLBACK FAILED at step '$FAILED_STEP' ($R_ID)" >&2
    finish failed 1
}

run_step compat s_compat || fail_step
run_step image s_image || fail_step
run_step restore s_restore || fail_step
run_step activate s_activate || fail_step
run_step ready s_ready || fail_step
run_step smoke s_smoke || fail_step

echo
echo "ROLLED BACK $SVC to $t_tag ($R_DIGEST); ready and smoke passed"
finish ok 0
