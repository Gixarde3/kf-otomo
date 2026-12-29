#!/bin/sh
# Verification queries for a restored otomo cluster or scratch database set.
# Run by restore.sh at the end of every restore, and by hand during the drill
# (RESTORE-RUNBOOK.md). Read-only: it only SELECTs.
#
# Usage:
#   deploy/scripts/verify-restore.sh [--prefix P] [--player ID] [--session ID] [--match ID]
#                                    [--allow-empty] [--only db1,db2]
#
#   --prefix P       the restored databases are named P<db> (restore.sh --target
#                    scratch uses restore_). Default: none (staging, in place).
#   --player ID      a player_id in session.player_profile        (a uuid)
#   --session ID     a token_id in auth.refresh_token - the login session (a uuid)
#   --match ID       a match_id in matchmaker.match / match_record (a uuid)
#   With no id for an entity, the NEWEST row of that kind is picked
#   automatically (by created_at) and reported, so a drill with no prior notes
#   still proves something. An explicit id is the stronger check: note one
#   before the backup (RESTORE-RUNBOOK.md) and pass it here.
#   --allow-empty    an empty table where an entity should be is SKIP, not FAIL.
#                    Default FAIL: a restore that produced no players is not a
#                    restore. Use it for a brand-new staging cluster only.
#   --only a,b       verify just these databases (matches restore.sh --only).
#
# Connection: libpq environment (PGHOST, PGPORT, PGPASSWORD, ...) or
# RESTORE_PG_CONTAINER=<docker container> to run psql inside it. The role is
# RESTORE_PG_USER (default $PGUSER, else otomo).
#
# What "player", "session" and "match" are, from the migrations:
#   player   services/session  player_profile(player_id uuid, display_name,
#            discriminator, created_at) - the player's public identity; its id
#            is auth's account_id.
#   session  services/auth     refresh_token(token_id uuid, account_id, family_id,
#            revoked, expires_at, created_at) - a login session. Also checked:
#            the account it belongs to exists (FK target).
#   match    services/matchmaker  match(match_id uuid, status, player_count,
#            created_at) with its match_player rows; match_record is the
#            ledger row and is accepted when match has no such id.
#
# Output: one PASS / FAIL / SKIP line per check, then the duration. Exit 0 only
# if no check FAILed.

set -eu

prefix=
player=
session=
match=
allow_empty=0
only=

while [ $# -gt 0 ]; do
    case $1 in
        --prefix) prefix=${2:-}; shift 2 ;;
        --player) player=${2:-}; shift 2 ;;
        --session) session=${2:-}; shift 2 ;;
        --match) match=${2:-}; shift 2 ;;
        --allow-empty) allow_empty=1; shift ;;
        --only) only=${2:-}; shift 2 ;;
        -h | --help) sed -n '2,/^set -eu/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
        *) echo "verify-restore.sh: unknown argument '$1'" >&2; exit 2 ;;
    esac
done

uuid_re='^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$'
for pair in "player:$player" "session:$session" "match:$match"; do
    v=${pair#*:}
    [ -z "$v" ] || printf '%s' "$v" | grep -Eq "$uuid_re" || { echo "verify-restore.sh: --${pair%%:*} must be a uuid" >&2; exit 2; }
done
case $prefix in *[!A-Za-z0-9_]*) echo "verify-restore.sh: prefix may only contain A-Za-z0-9_" >&2; exit 2 ;; esac

DOCKER=${DOCKER:-docker}
PGU=${RESTORE_PG_USER:-${PGUSER:-otomo}}
CONTAINER=${RESTORE_PG_CONTAINER:-}

psqlx() {
    if [ -n "$CONTAINER" ]; then
        $DOCKER exec -i "$CONTAINER" psql -X -q -At -U "$PGU" "$@"
    else
        psql -X -q -At -U "$PGU" "$@"
    fi
}

# q <db> <sql>: run one statement with :'id' bound to $QID. CRs trimmed.
QID=
q() {
    printf '%s\n' "$2" | psqlx -v ON_ERROR_STOP=1 -v "id=$QID" -d "$1" -f - 2>/dev/null | tr -d '\r'
}

fails=0
pass() { echo "PASS  $1"; }
fail() { echo "FAIL  $1"; fails=$((fails + 1)); }
skip() { echo "SKIP  $1"; }

want_db() {
    [ -z "$only" ] && return 0
    case ",$only," in *",$1,"*) return 0 ;; *) return 1 ;; esac
}
db_exists() {
    [ "$(psqlx -d postgres -c "select 1 from pg_database where datname = '$prefix$1'" | tr -d '\r')" = 1 ]
}

started=$(date +%s)
echo "verify-restore: databases ${prefix}auth ${prefix}session ${prefix}matchmaker (role $PGU)"

# --- row counts ------------------------------------------------------------
# Exact counts of the tables that carry the data players notice. A missing table
# is a FAIL (the restore dropped something); zero rows is reported, and the
# entity checks below decide whether empty is acceptable.
counts() {
    svc=$1
    shift
    want_db "$svc" || { skip "$svc: not selected (--only)"; return 0; }
    db_exists "$svc" || { fail "$svc: database $prefix$svc does not exist"; return 0; }
    for t in "$@"; do
        n=$(q "$prefix$svc" "select count(*) from public.$t" || true)
        case $n in
            '' | *[!0-9]*) fail "$svc.$t: table missing or unreadable" ;;
            *) pass "$svc.$t: $n rows" ;;
        esac
    done
}
counts auth account identity_binding signing_key refresh_token
counts session player_profile friendship party party_member
counts matchmaker queue_entry match match_player match_record match_record_player

# --- known entities --------------------------------------------------------
# entity <label> <svc> <given-id> <newest-sql> <lookup-sql>
entity() {
    label=$1
    svc=$2
    given=$3
    newest=$4
    lookup=$5
    want_db "$svc" || { skip "$label: $svc not selected"; return 0; }
    db_exists "$svc" || { fail "$label: database $prefix$svc does not exist"; return 0; }
    how=given
    id=$given
    if [ -z "$id" ]; then
        how="newest by created_at"
        id=$(q "$prefix$svc" "$newest" || true)
        if [ -z "$id" ]; then
            if [ "$allow_empty" = 1 ]; then
                skip "$label: no rows in $prefix$svc to pick from"
            else
                fail "$label: no rows in $prefix$svc to pick from (--allow-empty for a new cluster)"
            fi
            return 0
        fi
    fi
    QID=$id
    row=$(q "$prefix$svc" "$lookup" || true)
    if [ -n "$row" ]; then
        pass "$label $id ($how): $row"
    else
        fail "$label $id ($how): not found in $prefix$svc"
    fi
}

entity player session "$player" \
    "select player_id from public.player_profile order by created_at desc, player_id limit 1" \
    "select 'name=' || display_name || '#' || lpad(discriminator::text, 4, '0') || ' created=' || to_char(created_at at time zone 'utc', 'YYYY-MM-DD HH24:MI:SS') || 'Z' from public.player_profile where player_id = :'id'"

entity session auth "$session" \
    "select token_id from public.refresh_token order by created_at desc, token_id limit 1" \
    "select 'account=' || t.account_id || ' revoked=' || t.revoked || ' account_row=' || (a.account_id is not null) from public.refresh_token t left join public.account a using (account_id) where t.token_id = :'id'"

entity match matchmaker "$match" \
    "select match_id from public.match order by created_at desc, match_id limit 1" \
    "select * from (select 'status=' || status || ' players=' || player_count || ' match_player_rows=' || (select count(*) from public.match_player p where p.match_id = m.match_id) from public.match m where m.match_id = :'id' union all select 'record source=' || source || ' players=' || (select count(*) from public.match_record_player p where p.match_id = r.match_id) from public.match_record r where r.match_id = :'id') x limit 1"

# A restored token pointing at no account means the auth dump was partial.
if want_db auth && db_exists auth; then
    orphans=$(q "${prefix}auth" "select count(*) from public.refresh_token t left join public.account a using (account_id) where a.account_id is null" || true)
    case $orphans in
        0) pass "auth: no refresh_token without an account" ;;
        '' | *[!0-9]*) fail "auth: orphan check could not run" ;;
        *) fail "auth: $orphans refresh_token rows have no account" ;;
    esac
fi

elapsed=$(($(date +%s) - started))
echo "verify-restore: finished in ${elapsed}s"
if [ "$fails" -gt 0 ]; then
    echo "RESULT: FAIL ($fails check(s) failed)"
    exit 1
fi
echo "RESULT: PASS"
