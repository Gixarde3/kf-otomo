#!/bin/sh
# Throwaway-cluster check of deploy/scripts/backup.sh: take a real archive,
# restore one of its databases into a brand-new Postgres container, and compare
# every table's row count with the live cluster. Nothing it does touches the
# running stack - the restore container has its own name, its own volume and a
# different published port - and both are removed on the way out, including
# after a failure, so a test run does not leave a copy of the data on disk.
#
# Usage:
#   deploy/scripts/test-backup.sh [archive] [database]
#
#   [archive]   an archive from backup.sh (encrypted ones need RESTORE_KEY=<private
#               key file> in the environment). Default: the newest one in
#               $BACKUP_DIR/daily (~/otomo-backups/daily).
#   [database]  which database to restore. Default: the one whose dump is
#               largest, which is the one worth proving rather than the one that
#               is easy.
#
# Environment:
#   BACKUP_DIR              where archives live. Default $HOME/otomo-backups.
#   DOCKER                  the docker command. Default `docker`.
#   POSTGRES_CONTAINER      the live container to compare against, when it cannot
#                           be found through the Compose project.
#   RESTORE_TEST_PORT       loopback port for the throwaway cluster. Default 55432.
#
# It exits non-zero if the checksums do not verify, if anything fails to restore,
# or if a table's restored row count falls outside the counts taken before and
# after the restore on the live side. That last part is why the test reads the
# source twice: the stack keeps writing while the restore runs, so a table can
# legitimately gain rows between the dump and the comparison, and a test that
# compared a single snapshot would fail at random on a busy host and be ignored
# the second time it happened.

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR"
. ./scripts/lib.sh
select_profile

DOCKER=${DOCKER:-docker}
BACKUP_DIR=${BACKUP_DIR:-$HOME/otomo-backups}
POSTGRES_CONTAINER=${POSTGRES_CONTAINER:-}
RESTORE_TEST_PORT=${RESTORE_TEST_PORT:-55432}
TEST=otomo-restore-test
VOL=otomo-restore-test-data
IMG=postgres:17

archive=${1:-}
if [ -z "$archive" ]; then
    archive=$(ls -1t "$BACKUP_DIR"/daily/otomo-backup-*.tar.gz* 2>/dev/null | grep -v '.sha256$' | head -n 1 || true)
fi
[ -n "$archive" ] || die "test-backup.sh: no archive given and none found in $BACKUP_DIR/daily"
[ -f "$archive" ] || die "test-backup.sh: no such archive: $archive"
# An archive is a secret; unpack it where only this user can read the result and
# where a failure leaves nothing behind.
WORK=$(mktemp -d "${TMPDIR:-/tmp}/otomo-restore-test.XXXXXX")
chmod 700 "$WORK"

cleanup() {
    $DOCKER rm -f "$TEST" >/dev/null 2>&1 || true
    $DOCKER volume rm "$VOL" >/dev/null 2>&1 || true
    rm -rf "$WORK"
}
trap cleanup EXIT

echo "archive: $archive"
# Encrypted archives (.age, .gpg, .enc) need the private key, supplied as
# RESTORE_KEY=<file>; restore.sh is the tool for a real restore, this is the
# comparison against the live cluster.
case $archive in
    *.age) [ -n "${RESTORE_KEY:-}" ] || die "test-backup.sh: $archive is encrypted; set RESTORE_KEY=<private key file>"
        age -d -i "$RESTORE_KEY" "$archive" | tar -xz -C "$WORK" ;;
    *.gpg) [ -n "${RESTORE_KEY:-}" ] || die "test-backup.sh: $archive is encrypted; set RESTORE_KEY=<private key file>"
        GNUPGHOME=$WORK/gnupg; export GNUPGHOME; mkdir -m 700 "$GNUPGHOME"
        gpg --batch --quiet --import "$RESTORE_KEY"
        gpg --batch --quiet --pinentry-mode loopback --passphrase '' -d "$archive" | tar -xz -C "$WORK" ;;
    *.enc) [ -n "${RESTORE_KEY:-}" ] || die "test-backup.sh: $archive is encrypted; set RESTORE_KEY=<private key file>"
        openssl enc -d -aes-256-cbc -pbkdf2 -iter 600000 -pass stdin -in "$archive" < "$RESTORE_KEY" | tar -xz -C "$WORK" ;;
    *) tar -xzf "$archive" -C "$WORK" ;;
esac
rm -rf "$WORK/gnupg"
DIR=$(find "$WORK" -mindepth 1 -maxdepth 1 -type d | head -n 1)
[ -n "$DIR" ] || die "test-backup.sh: the archive does not contain a single top-level directory"

echo
echo "verifying the unpacked files against SHA256SUMS"
( cd "$DIR" && sha256sum -c SHA256SUMS > "$WORK/sums.log" 2>&1 ) || {
    tail -n 20 "$WORK/sums.log" >&2
    die "test-backup.sh: the archive does not match its own checksums"
}
echo "  ok      $(wc -l < "$WORK/sums.log" | tr -d ' ') files"

db=${2:-}
if [ -z "$db" ]; then
    # Largest dump, by name. `ls -S` on the dump files, not on the sizes in the
    # manifest, so a manifest that disagrees with the files shows up here.
    db=$(ls -1S "$DIR"/databases/*.dump | head -n 1 | sed 's|.*/||; s|\.dump$||')
fi
[ -f "$DIR/databases/$db.dump" ] || die "test-backup.sh: $db is not in this archive (it has: $(ls -1 "$DIR"/databases/*.dump | sed 's|.*/||; s|\.dump$||' | tr '\n' ' '))"

if [ -n "$POSTGRES_CONTAINER" ]; then
    src=$POSTGRES_CONTAINER
else
    src=$($COMPOSE ps -q postgres 2>/dev/null || true)
    [ -n "$src" ] || die "test-backup.sh: no running postgres container in this Compose project"
fi
su=$($DOCKER inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$src" | sed -n 's/^POSTGRES_USER=//p' | head -n 1)
[ -n "$su" ] || su=otomo

if $DOCKER inspect "$TEST" >/dev/null 2>&1; then
    die "test-backup.sh: a container named $TEST already exists; remove it first"
fi

# counts <container> <db>: every table in the public schema with its exact row
# count, one `table|count` line each. Sorted, so the two sides diff.
counts() {
    sql=$($DOCKER exec "$1" psql -U "$su" -d "$2" -Atc \
        "select string_agg(format('select %L, count(*) from %I.%I', table_name, table_schema, table_name), ' union all ')
           from information_schema.tables
          where table_schema = 'public' and table_type = 'BASE TABLE'")
    if [ -z "$sql" ]; then
        echo "(no tables)"
        return 0
    fi
    $DOCKER exec "$1" psql -U "$su" -d "$2" -AtF'|' -c "$sql" | sort
}

echo
echo "counting rows in the live '$db' before the restore"
counts "$src" "$db" > "$WORK/before.txt"
sed 's/^/  /' "$WORK/before.txt"

echo
echo "starting $TEST on 127.0.0.1:$RESTORE_TEST_PORT (image $IMG)"
# A throwaway password: this cluster exists for the length of the test and holds
# one restore of the data, so it is given its own credentials rather than the
# stack's. The roles from globals.sql are loaded over it, which is the point.
$DOCKER run -d --name "$TEST" --label otomo-restore-test=1 \
    -e POSTGRES_PASSWORD=throwaway-restore-test-only \
    -e POSTGRES_USER="$su" -e POSTGRES_DB=postgres \
    -p "127.0.0.1:$RESTORE_TEST_PORT:5432" \
    --mount "type=volume,source=$VOL,target=/var/lib/postgresql/data" \
    "$IMG" >/dev/null

i=0
while [ "$i" -lt 60 ]; do
    $DOCKER exec "$TEST" pg_isready -U "$su" -q 2>/dev/null && break
    i=$((i + 1))
    sleep 1
done
$DOCKER exec "$TEST" pg_isready -U "$su" || die "test-backup.sh: $TEST never became ready"

echo
echo "loading roles from databases/globals.sql"
# "role already exists" for the superuser the image itself created is expected;
# anything else is shown, because it is a role the restore will need.
$DOCKER exec -i "$TEST" psql -U "$su" -d postgres -q -f - 2> "$WORK/globals.err" < "$DIR/databases/globals.sql" || true
echo "  roles: $($DOCKER exec "$TEST" psql -U "$su" -d postgres -Atc "select string_agg(rolname, ', ' order by rolname) from pg_roles where rolcanlogin")"
if [ -s "$WORK/globals.err" ]; then
    echo "  psql said:"
    sed 's/^psql:[^:]*:[0-9]*: /    /' "$WORK/globals.err"
fi

echo
echo "restoring '$db'"
$DOCKER exec "$TEST" createdb -U "$su" "$db"
started=$(date +%s)
$DOCKER exec -i "$TEST" pg_restore -U "$su" -d "$db" --no-owner --no-privileges < "$DIR/databases/$db.dump" \
    || die "test-backup.sh: pg_restore failed"
echo "  pg_restore exit 0 in $(( $(date +%s) - started ))s"

echo
echo "tables in the restored database:"
$DOCKER exec "$TEST" psql -U "$su" -d "$db" -c '\dt' | sed 's/^/  /'

counts "$TEST" "$db" > "$WORK/restored.txt"
counts "$src" "$db" > "$WORK/after.txt"

# Join the three snapshots on the table name. Both sides are sorted, and `join`
# needs that; a table that exists on only one side comes out with "-".
join -t'|' -j1 -a1 -e'-' -o '0,1.2,2.2' "$WORK/restored.txt" "$WORK/before.txt" > "$WORK/j1.txt"
# The second join keeps both columns of the first result (restored and before)
# and appends the post-restore count; naming only 1.2 here dropped the "before"
# column and shifted everything left, which read as a row-count failure.
join -t'|' -j1 -a1 -e'-' -o '0,1.2,1.3,2.2' "$WORK/j1.txt" "$WORK/after.txt" > "$WORK/merged.txt"

echo
printf '  %-40s %10s %10s %10s\n' table restored before after
bad=0
while IFS='|' read -r t r b a; do
    printf '  %-40s %10s %10s %10s\n' "$t" "$r" "$b" "$a"
    ok=1
    case $r in '' | '-') ok=0 ;; esac
    case $b in '' | '-') ok=0 ;; esac
    case $a in '' | '-') ok=0 ;; esac
    if [ "$ok" = 1 ]; then
        # Between the two live snapshots, inclusive. A dump is a snapshot of its
        # own instant, so anything else means the row is missing or invented.
        if [ "$b" -le "$a" ]; then
            [ "$r" -ge "$b" ] && [ "$r" -le "$a" ] || ok=0
        else
            [ "$r" -ge "$a" ] && [ "$r" -le "$b" ] || ok=0
        fi
    fi
    [ "$ok" = 1 ] || bad=$((bad + 1))
done < "$WORK/merged.txt"
echo
[ "$bad" = 0 ] || die "test-backup.sh: $bad table(s) whose restored row count is not between the live counts"
echo "PASS: every table in the restored '$db' matches the live database"
