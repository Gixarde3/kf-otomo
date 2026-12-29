#!/bin/sh
# Restore databases from a backup.sh archive into a target Postgres, then run
# the verification queries (verify-restore.sh). The runbook with expected
# durations and the drill log is deploy/docs/RESTORE-RUNBOOK.md.
#
# Usage:
#   deploy/scripts/restore.sh <archive> --target <scratch|staging|production>
#                             --key <private-key-file> [--only db1,db2]
#                             [--prefix P] [--replace] [--with-roles]
#                             [--dry-run] [--no-verify]
#                             [--player ID] [--session ID] [--match ID]
#                             [--i-know-this-is-production]
#
#   <archive>     otomo-backup-<stamp>.tar.gz.{age,gpg,enc}. A <archive>.sha256
#                 sidecar beside it is checked first when present.
#   --target      scratch     restores into databases named restore_<db> (or
#                             --prefix) next to whatever is there; for drills and
#                             spot checks.
#                 staging     restores into databases named <db> (the staging
#                             stack's own names); needs --replace if they exist.
#                 production  see the guard below.
#   --key FILE    the PRIVATE key (age identity, gpg secret key, or the openssl
#                 key file). Supplied at run time; this script never looks for
#                 one on disk and never prints it. For a passphrase-protected gpg
#                 key set OTOMO_RESTORE_PASSPHRASE_FILE.
#   --only a,b    restore just these databases.
#   --replace     drop and recreate a target database that already exists.
#                 Without it an existing database is an error, checked before
#                 anything is dropped or created.
#   --with-roles  also load databases/globals.sql (the roles and their password
#                 hashes). Off by default: it would overwrite the target
#                 cluster's role passwords. Objects are restored with
#                 --no-owner --no-privileges either way.
#   --dry-run     decrypt, verify checksums, list the dumps and print what would
#                 be restored; change nothing in Postgres.
#   --no-verify   skip verify-restore.sh.
#   --allow-empty forwarded to verify-restore.sh (a brand-new cluster).
#   --player/--session/--match   forwarded to verify-restore.sh.
#
# PRODUCTION GUARD. OTOMO_PROFILE (dev|staging|production, no default) says what
# this environment is, and it is the only thing that can unlock production:
#   - OTOMO_PROFILE=production refuses ANY restore (including scratch) unless
#     --i-know-this-is-production is given;
#   - --target production requires BOTH --i-know-this-is-production AND
#     OTOMO_PROFILE=production, and --replace to overwrite anything;
#   - --target staging is refused under OTOMO_PROFILE=production.
# Restoring over production data is a disaster-recovery act, not a drill.
#
# Connection to the target: libpq environment (PGHOST, PGPORT, PGPASSWORD, ...),
# or RESTORE_PG_CONTAINER=<container> to run the client tools inside a docker
# container. Role: RESTORE_PG_USER (default $PGUSER, else otomo).
#
# The decrypted archive is unpacked into a 0700 temp directory (it holds the
# keys) and deleted on exit, success or not. deploy/secrets and env/deploy.env
# are NEVER copied back by this script.

set -eu
umask 077

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

die() {
    echo "restore.sh: $1" >&2
    exit 1
}
usage() {
    sed -n '/^# Usage:/,/^# PRODUCTION GUARD/p' "$0" | sed '$d; s/^# \{0,1\}//'
}

archive=
target=
key=
only=
prefix=
replace=0
with_roles=0
dry=0
verify=1
iknow=0
vplayer=
vsession=
vmatch=
vempty=0

while [ $# -gt 0 ]; do
    case $1 in
        --target) target=${2:-}; shift 2 ;;
        --key) key=${2:-}; shift 2 ;;
        --only) only=${2:-}; shift 2 ;;
        --prefix) prefix=${2:-}; shift 2 ;;
        --replace) replace=1; shift ;;
        --with-roles) with_roles=1; shift ;;
        --dry-run) dry=1; shift ;;
        --no-verify) verify=0; shift ;;
        --allow-empty) vempty=1; shift ;;
        --i-know-this-is-production) iknow=1; shift ;;
        --player) vplayer=${2:-}; shift 2 ;;
        --session) vsession=${2:-}; shift 2 ;;
        --match) vmatch=${2:-}; shift 2 ;;
        -h | --help) usage; exit 0 ;;
        -*) usage >&2; die "unknown option '$1'" ;;
        *) [ -z "$archive" ] || die "one archive only"; archive=$1; shift ;;
    esac
done

[ -n "$archive" ] || { usage >&2; exit 2; }
[ -f "$archive" ] || die "no such archive: $archive"
case $target in
    scratch | staging | production) ;;
    *) die "--target must be scratch, staging or production" ;;
esac

# --- the guard, before anything is read or decrypted -----------------------

# The host's profile file (deploy/scripts/set-profile.sh) names the profile when the variable is
# unset, parsed as lib.sh load_profile_name does; this script does not source lib.sh.
PROFILE_FILE=${OTOMO_PROFILE_FILE:-/etc/otomo/profile}
if [ -z "${OTOMO_PROFILE:-}" ] && [ -f "$PROFILE_FILE" ]; then
    OTOMO_PROFILE=$(sed -n 's/^OTOMO_PROFILE=//p' "$PROFILE_FILE" | tail -n 1 | tr -d ' \r')
fi
[ -n "${OTOMO_PROFILE:-}" ] || die "OTOMO_PROFILE is not set and $PROFILE_FILE does not name one. Choose one: dev|staging|production, or run deploy/scripts/set-profile.sh on this host. There is no default."
case $OTOMO_PROFILE in
    dev | staging | production) ;;
    *) die "invalid OTOMO_PROFILE '$OTOMO_PROFILE'" ;;
esac
if [ "$OTOMO_PROFILE" = production ] && [ "$iknow" != 1 ]; then
    die "REFUSED: OTOMO_PROFILE is production. A restore here can destroy live data; pass --i-know-this-is-production only for a real disaster recovery."
fi
if [ "$target" = production ]; then
    [ "$iknow" = 1 ] || die "REFUSED: --target production requires --i-know-this-is-production"
    [ "$OTOMO_PROFILE" = production ] || die "REFUSED: --target production requires OTOMO_PROFILE=production (it is $OTOMO_PROFILE)"
fi
if [ "$target" = staging ] && [ "$OTOMO_PROFILE" = production ]; then
    die "REFUSED: --target staging under OTOMO_PROFILE=production; run it from the staging environment"
fi

case $target in
    scratch) prefix=${prefix:-restore_} ;;
    staging | production) : ;;
esac
case $prefix in *[!A-Za-z0-9_]*) die "--prefix may only contain A-Za-z0-9_" ;; esac
case $only in *[!A-Za-z0-9_,]*) die "--only may only contain A-Za-z0-9_ and commas" ;; esac

[ -n "$key" ] || die "--key <private-key-file> is required (the private key is never on the host that made the backup)"
[ -f "$key" ] || die "key file not found: $key"

DOCKER=${DOCKER:-docker}
PGU=${RESTORE_PG_USER:-${PGUSER:-otomo}}
CONTAINER=${RESTORE_PG_CONTAINER:-}
export RESTORE_PG_USER=$PGU

# pgx <tool> <args...>; stdin is passed through.
pgx() {
    if [ -n "$CONTAINER" ]; then
        $DOCKER exec -i "$CONTAINER" "$@"
    else
        "$@"
    fi
}

t0=$(date +%s)
TMP=$(mktemp -d "${TMPDIR:-/tmp}/otomo-restore.XXXXXX")
chmod 700 "$TMP"
cleanup() {
    rc=$?
    rm -rf "$TMP"
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

# --- integrity of the encrypted file, no key needed ------------------------

if [ -f "$archive.sha256" ]; then
    ( cd "$(dirname -- "$archive")" && sha256sum -c "$(basename -- "$archive").sha256" >/dev/null 2>&1 ) \
        || die "the archive does not match $archive.sha256 (corrupt or truncated); not decrypting"
    echo "ok      sha256 sidecar matches"
else
    echo "WARNING: no $archive.sha256; relying on the cipher's own integrity and the inner SHA256SUMS" >&2
fi

# --- decrypt ---------------------------------------------------------------

plain="$TMP/archive.tar.gz"
case $archive in
    *.age)
        command -v age >/dev/null 2>&1 || die "age is not installed"
        age -d -i "$key" -o "$plain" "$archive" 2>"$TMP/err" || die "decryption failed (wrong key or damaged archive): $(head -c 200 "$TMP/err")"
        ;;
    *.gpg)
        command -v gpg >/dev/null 2>&1 || die "gpg is not installed"
        GNUPGHOME=$TMP/gnupg
        export GNUPGHOME
        mkdir -m 700 "$GNUPGHOME"
        gpg --batch --quiet --import "$key" 2>"$TMP/err" || die "cannot import the gpg key: $(head -c 200 "$TMP/err")"
        if [ -n "${OTOMO_RESTORE_PASSPHRASE_FILE:-}" ]; then
            gpg --batch --yes --quiet --pinentry-mode loopback --passphrase-file "$OTOMO_RESTORE_PASSPHRASE_FILE" -d -o "$plain" "$archive" 2>"$TMP/err" \
                || die "decryption failed (wrong key or damaged archive): $(head -c 200 "$TMP/err")"
        else
            gpg --batch --yes --quiet --pinentry-mode loopback --passphrase '' -d -o "$plain" "$archive" 2>"$TMP/err" \
                || die "decryption failed (wrong key or damaged archive): $(head -c 200 "$TMP/err")"
        fi
        ;;
    *.enc)
        command -v openssl >/dev/null 2>&1 || die "openssl is not installed"
        openssl enc -d -aes-256-cbc -pbkdf2 -iter 600000 -pass stdin -in "$archive" -out "$plain" < "$key" 2>"$TMP/err" \
            || die "decryption failed (wrong key or damaged archive): $(head -c 200 "$TMP/err")"
        ;;
    *.tar.gz)
        echo "WARNING: this archive is not encrypted" >&2
        cp "$archive" "$plain"
        ;;
    *) die "unrecognised archive name (expected .tar.gz.age, .tar.gz.gpg, .tar.gz.enc)" ;;
esac
echo "ok      decrypted"

# A wrong key with the CBC fallback can occasionally "decrypt" to garbage that
# passes padding; the gzip/tar read catches that.
tar -tzf "$plain" >/dev/null 2>&1 || die "decrypted data is not a tar.gz (wrong key or damaged archive)"
mkdir "$TMP/x"
tar -xzf "$plain" -C "$TMP/x"
rm -f "$plain"
DIR=$(find "$TMP/x" -mindepth 1 -maxdepth 1 -type d | head -n 1)
[ -n "$DIR" ] || die "the archive does not contain a single top-level directory"

# --- verify the contents ---------------------------------------------------

( cd "$DIR" && sha256sum -c SHA256SUMS >"$TMP/sums.log" 2>&1 ) || {
    tail -n 5 "$TMP/sums.log" >&2
    die "the archive does not match its own SHA256SUMS"
}
echo "ok      SHA256SUMS: $(wc -l < "$TMP/sums.log" | tr -d ' ') files"
head -n 1 "$DIR/MANIFEST.txt" | grep -q '^otomo backup' || die "MANIFEST.txt is missing or not an otomo backup manifest"
a_profile=$(sed -n 's/^profile  *//p' "$DIR/MANIFEST.txt" | head -n 1)
echo "archive: created $(sed -n 's/^created  *//p' "$DIR/MANIFEST.txt" | head -n 1), profile ${a_profile:-unknown}, $(sed -n 's/^postgres  *//p' "$DIR/MANIFEST.txt" | head -n 1 | cut -c1-40)"
[ "$a_profile" != production ] || [ "$target" = production ] || echo "NOTE: this archive holds PRODUCTION player data; the target must be handled to the same standard."

dbs=
for f in "$DIR"/databases/*.dump; do
    [ -e "$f" ] || die "the archive has no database dumps"
    n=$(basename "$f" .dump)
    case $n in *[!A-Za-z0-9_]*) die "database name '$n' in the archive has unexpected characters" ;; esac
    [ "$(dd if="$f" bs=5 count=1 2>/dev/null)" = PGDMP ] || die "$n.dump is not a pg_dump custom archive"
    pgx pg_restore -l < "$f" >/dev/null 2>"$TMP/err" || die "pg_restore cannot read $n.dump: $(head -c 200 "$TMP/err")"
    if [ -n "$only" ]; then
        case ",$only," in *",$n,"*) ;; *) continue ;; esac
    fi
    dbs="$dbs $n"
done
for o in $(printf '%s' "$only" | tr ',' ' '); do
    [ -f "$DIR/databases/$o.dump" ] || die "--only names '$o', which is not in the archive"
done
[ -n "$dbs" ] || die "nothing selected to restore"
echo "dumps:  $dbs (target $target, prefix '${prefix}')"

if [ "$dry" = 1 ]; then
    echo
    echo "DRY RUN: nothing was changed. Would restore:"
    for n in $dbs; do
        echo "  $n -> $prefix$n ($(wc -c < "$DIR/databases/$n.dump" | tr -d ' ') bytes)$([ "$replace" = 1 ] && echo ' [replace]')"
    done
    [ "$with_roles" = 1 ] && echo "  + roles from databases/globals.sql"
    echo "duration: $(($(date +%s) - t0))s"
    exit 0
fi

# --- restore ---------------------------------------------------------------

psqla() { pgx psql -X -q -At -v ON_ERROR_STOP=1 -U "$PGU" "$@" | tr -d '\r'; }

# Refuse before changing anything if a target database exists without --replace.
for n in $dbs; do
    have=$(psqla -d postgres -c "select 1 from pg_database where datname = '$prefix$n'" || true)
    if [ "$have" = 1 ] && [ "$replace" != 1 ]; then
        die "database $prefix$n already exists; refusing to overwrite (use --replace to drop and recreate it)"
    fi
done

if [ "$with_roles" = 1 ]; then
    echo "loading roles from globals.sql (existing roles are reported and left)"
    pgx psql -X -q -U "$PGU" -d postgres < "$DIR/databases/globals.sql" >/dev/null 2>"$TMP/roles.err" || true
    grep -v 'already exists' "$TMP/roles.err" | sed 's/^/  /' >&2 || true
fi

r0=$(date +%s)
for n in $dbs; do
    s=$(date +%s)
    t=$prefix$n
    if [ "$replace" = 1 ]; then
        psqla -d postgres -c "drop database if exists \"$t\" with (force)" >/dev/null
    fi
    psqla -d postgres -c "create database \"$t\"" >/dev/null
    if ! pgx pg_restore -U "$PGU" -d "$t" --no-owner --no-privileges --single-transaction < "$DIR/databases/$n.dump" 2>"$TMP/err"; then
        # Do not leave a half-restored database that looks like a result.
        psqla -d postgres -c "drop database if exists \"$t\" with (force)" >/dev/null 2>&1 || true
        die "pg_restore of $n failed and $t was dropped: $(head -c 300 "$TMP/err")"
    fi
    echo "ok      $n -> $t in $(($(date +%s) - s))s"
done
echo "restore: $(($(date +%s) - r0))s"

# --- verify ----------------------------------------------------------------

vrc=0
if [ "$verify" = 1 ]; then
    echo
    set -- --prefix "$prefix"
    [ -z "$only" ] || set -- "$@" --only "$only"
    [ -z "$vplayer" ] || set -- "$@" --player "$vplayer"
    [ -z "$vsession" ] || set -- "$@" --session "$vsession"
    [ -z "$vmatch" ] || set -- "$@" --match "$vmatch"
    [ "$vempty" = 0 ] || set -- "$@" --allow-empty
    sh "$SCRIPT_DIR/verify-restore.sh" "$@" || vrc=$?
fi

echo
echo "total duration: $(($(date +%s) - t0))s"
if [ "$vrc" -ne 0 ]; then
    echo "RESTORE RESULT: FAIL (verification failed)"
    exit 1
fi
if [ "$target" = scratch ]; then
    echo "Scratch databases kept: ${prefix}*. Drop them when done:"
    for n in $dbs; do echo "  dropdb -U $PGU $prefix$n"; done
fi
echo "RESTORE RESULT: PASS"
