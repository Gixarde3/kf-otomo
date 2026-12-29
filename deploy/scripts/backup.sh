#!/bin/sh
# One timestamped, ENCRYPTED archive of everything on this host that cannot be
# rebuilt from the repository or the registry, shipped to an explicit off-host
# target and verified there.
#
# Why this exists: `deploy/` is generated on the host and never committed. The
# Postgres cluster holds every row the deployment has ever written, and
# `deploy/secrets/` holds the material that the data is useless without - a
# device pepper that is replaced strands every device binding, and a signing key
# that is lost invalidates every issued token. The images can be rebuilt from a
# commit; the registry holds every tag that was ever pushed. None of that is
# true of the database or the keys, so this script is the one thing whose
# absence is a matter of when rather than if.
#
# What goes in, all in one gzipped tar (then encrypted as a whole):
#   databases/<name>.dump   pg_dump -Fc, one file per database, discovered from
#                           the cluster rather than listed here. A hardcoded list
#                           is a list that is wrong the first time someone adds a
#                           service, and it is wrong silently.
#   databases/globals.sql   pg_dumpall --globals-only: roles, and their
#                           passwords.
#   secrets/                deploy/secrets, as it is on disk.
#   env/deploy.env          deploy/.env. Every password the stack uses.
#   MANIFEST.txt            what the archive is: timestamp, host, git commit,
#                           image tags, and a name/size listing.
#   RESTORE.txt             how to get a database back out.
#   SHA256SUMS              over every file above.
#
# ENCRYPTION. The archive holds the signing keys and every password, so it is
# never stored or shipped in the clear. The tool is chosen from what is on the
# host, in this order, and the archive name says which:
#
#   age      .tar.gz.age   public-key. The host holds only a recipient (public)
#                          key, so a stolen host or a stolen offsite copy cannot
#                          be decrypted; the private key stays offline.
#   gpg      .tar.gz.gpg   public-key, same property, for hosts without age
#                          (gnupg is in a stock Debian install).
#   openssl  .tar.gz.enc   SYMMETRIC (aes-256-cbc, pbkdf2). The key file has to
#                          live on the host, so this only protects copies that
#                          leave it (offsite, a pulled disk), not a compromised
#                          host. Last resort; it is used only when no public-key
#                          tool and recipient file is available.
# Nothing is written unencrypted unless --allow-unencrypted is given (tests,
# development). Key material is read from files and never printed. Create keys
# with deploy/scripts/backup-keygen.sh.
#
# A <archive>.sha256 sidecar (sha256 of the ENCRYPTED file) is written next to
# every archive and shipped with it, so integrity can be checked without the
# private key.
#
# OFFSITE. OTOMO_BACKUP_OFFSITE is REQUIRED and has no default:
#   rclone:<remote>:<path>   object storage etc. (preferred)
#   rsync:user@host:<path>   any host with SSH, e.g. the school VM
#   dir:<path>               a directory (another NAS dataset or pool mounted
#                            here, or a test target)
#   none                     explicit "this archive lives only on this host";
#                            warned about on every run and exported as
#                            otomo_backup_offsite_enabled 0 (BackupNoOffsiteCopy)
# After the local archive is complete it is uploaded, read back and compared by
# sha256, and only then is the run reported good. A failed upload fails the run
# (non-zero, alert) but the local archive is kept. Offsite retention keeps the
# newest OTOMO_BACKUP_OFFSITE_KEEP archives (default 30), pruned only after a
# verified upload.
#
# FAILURE SIGNALS. Every failure exits non-zero, writes a line to stderr (the
# journal), and updates $OTOMO_BACKUP_STATUS_DIR/otomo_backup.prom and
# last-failure.txt. systemd's OnFailure= runs backup-alert.sh (journal + optional
# webhook) for the cases this script cannot report itself (kill, timeout).
#
# Usage:
#   deploy/scripts/backup.sh [-d DIR] [-n KEEP_DAILY] [-w KEEP_WEEKLY] [--local-pg] [--allow-unencrypted] [-h]
#
#   -d DIR          archive directory. Default $HOME/otomo-backups, or
#                   $BACKUP_DIR. Archives land in DIR/daily and DIR/weekly.
#   -n KEEP_DAILY   daily archives to keep. Default 7.
#   -w KEEP_WEEKLY  weekly archives to keep. Default 4.
#   --local-pg      dump through psql/pg_dump on PATH (libpq env: PGHOST, PGPORT,
#                   PGUSER, PGPASSWORD) instead of `docker exec` into the
#                   Postgres container. For tests and for a host with a
#                   native Postgres.
#   --allow-unencrypted
#                   write a plain .tar.gz. Refused otherwise.
#
# Environment:
#   OTOMO_PROFILE             required (dev|staging|production); see PROFILES.md.
#   OTOMO_BACKUP_OFFSITE      required, see above.
#   OTOMO_BACKUP_OFFSITE_KEEP offsite archives to keep. Default 30.
#   OTOMO_BACKUP_RECIPIENT_FILE  public key file for age/gpg. Default
#                   deploy/secrets/backup.age.pub, then backup.gpg.pub.
#   OTOMO_BACKUP_KEY_FILE     symmetric key for the openssl fallback. Default
#                   deploy/secrets/backup.key.
#   OTOMO_BACKUP_STATUS_DIR   where otomo_backup.prom is written. Default
#                   $BACKUP_DIR/status; on the hosts it is the node_exporter
#                   textfile directory.
#   OTOMO_BACKUP_ALERT_WEBHOOK  used by backup-alert.sh only.
#   BACKUP_DB_LIKE            comma-separated SQL LIKE patterns restricting which
#                   databases are dumped. Default all non-template databases.
#   BACKUP_REMOTE             DEPRECATED user@host:/path; treated as
#                   OTOMO_BACKUP_OFFSITE=rsync:<value> when OFFSITE is unset.
#   DOCKER, POSTGRES_CONTAINER, POSTGRES_SERVICE   as before (docker mode).
#
# Run it from the deploy directory of a checkout on the host:
#   cd ~/otomo/deploy && OTOMO_PROFILE=staging ./scripts/backup.sh
#
# Retention: every run writes into DIR/daily and the newest KEEP_DAILY archives
# there are kept. The first successful run of each ISO week is also copied into
# DIR/weekly and the newest KEEP_WEEKLY weekly archives are kept. Pruning is a
# plain newest-first count and never touches a file outside those directories.

set -eu

# The archive holds private keys. Create anything this script writes as
# owner-only from the first byte, rather than relying on a later chmod.
umask 077

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR"
. ./scripts/lib.sh
. ./scripts/backup-lib.sh

# lib.sh's die() only prints and exits. Here the reason is also kept, so the
# exit handler can record it in the status file.
FAIL_REASON=
die() {
    FAIL_REASON=$1
    echo "$1" >&2
    exit 1
}

usage() {
    sed -n '/^# Usage:/,/^# Environment:/p' "$0" | sed 's/^# \{0,1\}//'
}

DOCKER=${DOCKER:-docker}
POSTGRES_SERVICE=${POSTGRES_SERVICE:-postgres}
POSTGRES_CONTAINER=${POSTGRES_CONTAINER:-}
BACKUP_DIR=${BACKUP_DIR:-$HOME/otomo-backups}
KEEP_DAILY=${KEEP_DAILY:-7}
KEEP_WEEKLY=${KEEP_WEEKLY:-4}
PG_MODE=docker
ALLOW_UNENCRYPTED=0
BACKUP_DB_LIKE=${BACKUP_DB_LIKE:-}
OFFSITE=${OTOMO_BACKUP_OFFSITE:-}
OFFSITE_KEEP=${OTOMO_BACKUP_OFFSITE_KEEP:-30}

# Long options first (getopts has none), keeping everything else in order.
n=$#
while [ "$n" -gt 0 ]; do
    a=$1
    shift
    case $a in
        --local-pg) PG_MODE=local ;;
        --allow-unencrypted) ALLOW_UNENCRYPTED=1 ;;
        *) set -- "$@" "$a" ;;
    esac
    n=$((n - 1))
done

while getopts 'd:n:w:h' opt; do
    case $opt in
        d) BACKUP_DIR=$OPTARG ;;
        n) KEEP_DAILY=$OPTARG ;;
        w) KEEP_WEEKLY=$OPTARG ;;
        h) usage; exit 0 ;;
        *) usage >&2; exit 2 ;;
    esac
done
shift $((OPTIND - 1))
[ $# -eq 0 ] || { echo "backup.sh: unexpected argument '$1'" >&2; exit 2; }

# The profile has no default anywhere in this repository. Backups are run per
# host, and a backup that does not know which environment it is in cannot tell
# a production archive from a staging one in its own manifest. The systemd unit gets
# it from /etc/otomo/profile (lib.sh load_profile_name reads the same file when the
# variable is unset), never from /etc/otomo-backup.conf.
load_profile_name
[ -n "${OTOMO_PROFILE:-}" ] || { echo "OTOMO_PROFILE is not set and $PROFILE_FILE does not name one. Set OTOMO_PROFILE=dev|staging|production, or run deploy/scripts/set-profile.sh once on this host. There is no default." >&2; exit 2; }
case $OTOMO_PROFILE in
    dev | staging | production) ;;
    *) echo "backup.sh: invalid OTOMO_PROFILE '$OTOMO_PROFILE'" >&2; exit 2 ;;
esac

# Validates the profile, renders .rendered/profile.env and sets COMPOSE to include it.
select_profile

# A retention count of 0 would delete the archive this run just wrote.
for n in "$KEEP_DAILY" "$KEEP_WEEKLY" "$OFFSITE_KEEP"; do
    case $n in
        '' | *[!0-9]*) echo "backup.sh: retention counts must be whole numbers, got '$n'" >&2; exit 2 ;;
    esac
    [ "$n" -ge 1 ] || { echo "backup.sh: retention counts must be at least 1, got '$n'" >&2; exit 2; }
done

# --- offsite target: explicit, validated before any work -------------------

if [ -z "$OFFSITE" ] && [ -n "${BACKUP_REMOTE:-}" ]; then
    echo "backup.sh: BACKUP_REMOTE is deprecated; using OTOMO_BACKUP_OFFSITE=rsync:\$BACKUP_REMOTE" >&2
    OFFSITE="rsync:$BACKUP_REMOTE"
fi
[ -n "$OFFSITE" ] || { echo "backup.sh: OTOMO_BACKUP_OFFSITE is not set. Choose rclone:<remote>:<path>, rsync:user@host:<path>, dir:<path> or none. There is no default: a backup that stays on the disk it protects must be a decision." >&2; exit 2; }
OFF_KIND=${OFFSITE%%:*}
OFF_TARGET=${OFFSITE#*:}
case $OFF_KIND in
    none) [ "$OFFSITE" = none ] || { echo "backup.sh: OTOMO_BACKUP_OFFSITE=none takes no argument" >&2; exit 2; } ;;
    rclone)
        case $OFF_TARGET in *:*) ;; *) echo "backup.sh: rclone target must be rclone:<remote>:<path>" >&2; exit 2 ;; esac
        command -v rclone >/dev/null 2>&1 || { echo "backup.sh: rclone is not installed" >&2; exit 2; } ;;
    rsync)
        case $OFF_TARGET in *@*:*) ;; *:*) ;; *) echo "backup.sh: rsync target must be rsync:user@host:<path>" >&2; exit 2 ;; esac
        command -v rsync >/dev/null 2>&1 && command -v ssh >/dev/null 2>&1 || { echo "backup.sh: rsync and ssh are required for an rsync target" >&2; exit 2; } ;;
    dir) [ -d "$OFF_TARGET" ] || { echo "backup.sh: offsite directory $OFF_TARGET does not exist" >&2; exit 2; } ;;
    *) echo "backup.sh: unknown OTOMO_BACKUP_OFFSITE kind '$OFF_KIND'" >&2; exit 2 ;;
esac
case $OFF_KIND in
    rsync | rclone | dir)
        [ -n "$OFF_TARGET" ] || { echo "backup.sh: empty offsite target" >&2; exit 2; }
        # The path is interpolated into a remote shell command; only plain path
        # characters are allowed.
        case $OFF_TARGET in *[!A-Za-z0-9_./:@~+-]*) echo "backup.sh: offsite target has characters outside A-Za-z0-9_./:@~+-" >&2; exit 2 ;; esac ;;
esac

case $BACKUP_DB_LIKE in *[!A-Za-z0-9_%,-]*) echo "backup.sh: BACKUP_DB_LIKE may only contain A-Za-z0-9_%,-" >&2; exit 2 ;; esac

as_root() {
    if [ "${HAVE_SUDO:-0}" = 1 ]; then
        sudo -n "$@"
    else
        "$@"
    fi
}
if sudo -n true 2>/dev/null; then
    HAVE_SUDO=1
else
    HAVE_SUDO=0
fi

# --- encryption: decide before touching the database -----------------------

pick_recipient() {
    for f in "${OTOMO_BACKUP_RECIPIENT_FILE:-}" "$1"; do
        [ -n "$f" ] || continue
        if as_root test -f "$f" 2>/dev/null; then
            echo "$f"
            return 0
        fi
    done
    return 1
}

ENC=none
ENC_FILE=
if [ "$ALLOW_UNENCRYPTED" = 1 ]; then
    echo "WARNING: --allow-unencrypted: this archive holds every secret in the clear." >&2
else
    if command -v age >/dev/null 2>&1 && f=$(pick_recipient "$DEPLOY_DIR/secrets/backup.age.pub"); then
        ENC=age
        ENC_FILE=$f
    elif command -v gpg >/dev/null 2>&1 && f=$(pick_recipient "$DEPLOY_DIR/secrets/backup.gpg.pub"); then
        ENC=gpg
        ENC_FILE=$f
    elif command -v openssl >/dev/null 2>&1 && as_root test -f "${OTOMO_BACKUP_KEY_FILE:-$DEPLOY_DIR/secrets/backup.key}" 2>/dev/null; then
        ENC=openssl
        ENC_FILE=${OTOMO_BACKUP_KEY_FILE:-$DEPLOY_DIR/secrets/backup.key}
        echo "WARNING: using the symmetric openssl fallback; the key is on this host. Install age and run deploy/scripts/backup-keygen.sh." >&2
    else
        echo "backup.sh: no encryption is configured, and refusing to write the secrets unencrypted." >&2
        echo "  Run deploy/scripts/backup-keygen.sh (age or gpg), or pass --allow-unencrypted for a test." >&2
        exit 2
    fi
fi
case $ENC in
    age) EXT=.tar.gz.age ;;
    gpg) EXT=.tar.gz.gpg ;;
    openssl) EXT=.tar.gz.enc ;;
    none) EXT=.tar.gz ;;
esac

OTOMO_BACKUP_STATUS_DIR=${OTOMO_BACKUP_STATUS_DIR:-$BACKUP_DIR/status}

mkdir -p "$BACKUP_DIR/daily" "$BACKUP_DIR/weekly"
chmod 700 "$BACKUP_DIR" "$BACKUP_DIR/daily" "$BACKUP_DIR/weekly"

# A second run while the first is still dumping would produce a truncated
# archive rather than an error. Stale locks stay put deliberately.
lock="$BACKUP_DIR/.backup.lock"
if ! mkdir "$lock" 2>/dev/null; then
    echo "backup.sh: another backup appears to be running (remove $lock if it is not)" >&2
    exit 1
fi

stamp=$(date -u +%Y%m%dT%H%M%SZ)
archive="$BACKUP_DIR/daily/otomo-backup-$stamp$EXT"
work="$BACKUP_DIR/otomo-backup-$stamp"
plain="$BACKUP_DIR/otomo-backup-$stamp.plain.tar.gz"
tmpkeys=
OFF_OK=0
ARCHIVE_SIZE=0

# One exit handler: remove every plaintext intermediate, release the lock, and
# on failure record why. The plaintext staging directory used to be left behind
# by a failed run; it holds the secrets, so it is removed here.
finish() {
    rc=$?
    trap - EXIT
    rm -rf "$work" "$plain" "$archive.part" 2>/dev/null || true
    [ -z "$tmpkeys" ] || rm -rf "$tmpkeys" 2>/dev/null || true
    rmdir "$lock" 2>/dev/null || true
    if [ "$rc" -ne 0 ]; then
        reason=${FAIL_REASON:-"backup.sh exited $rc"}
        backup_log_crit "otomo-backup FAILED: $reason"
        backup_status_write fail "$reason" 0 0
    fi
    exit "$rc"
}
trap finish EXIT
trap 'FAIL_REASON="interrupted"; exit 1' INT TERM

[ ! -e "$archive" ] || die "backup.sh: $archive already exists; refusing to overwrite"

# --- the database ----------------------------------------------------------

pg_container=
if [ "$PG_MODE" = docker ]; then
    if [ -n "$POSTGRES_CONTAINER" ]; then
        pg_container=$POSTGRES_CONTAINER
    else
        pg_container=$($COMPOSE ps -q "$POSTGRES_SERVICE" 2>/dev/null || true)
        [ -n "$pg_container" ] || die "backup.sh: no running '$POSTGRES_SERVICE' container in this Compose project (override with POSTGRES_CONTAINER=...)"
    fi
    pg_superuser=$($DOCKER inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$pg_container" \
        | sed -n 's/^POSTGRES_USER=//p' | head -n 1)
    [ -n "$pg_superuser" ] || pg_superuser=otomo
else
    pg_superuser=${PGUSER:-postgres}
fi

# pgx <command...>: run a Postgres client where the cluster is reachable.
pgx() {
    if [ "$PG_MODE" = local ]; then
        "$@"
    else
        $DOCKER exec "$pg_container" "$@"
    fi
}

where_like=
if [ -n "$BACKUP_DB_LIKE" ]; then
    arr=$(printf '%s' "$BACKUP_DB_LIKE" | sed "s/,/','/g")
    where_like="and datname like any (array['$arr'])"
fi
# Discovered, not listed. datistemplate skips template0/template1.
databases=$(pgx psql -U "$pg_superuser" -d postgres -Atc \
    "select datname from pg_database where not datistemplate and datallowconn $where_like order by datname" | tr -d '\r')
[ -n "$databases" ] || die "backup.sh: the cluster reported no databases to dump"

mkdir -p "$work/databases" "$work/secrets" "$work/env"

echo "backing up $(printf '%s\n' "$databases" | wc -l | tr -d ' ') databases (profile $OTOMO_PROFILE, encryption $ENC, offsite $OFF_KIND)"

for db in $databases; do
    out="$work/databases/$db.dump"
    if ! pgx pg_dump -U "$pg_superuser" -Fc -d "$db" > "$out"; then
        die "backup.sh: pg_dump of '$db' failed; no archive written"
    fi
    if [ "$(dd if="$out" bs=5 count=1 2>/dev/null)" != "PGDMP" ]; then
        die "backup.sh: the dump of '$db' is not a pg_dump custom archive; no archive written"
    fi
    chmod 600 "$out"
    echo "  ok      $db ($(wc -c < "$out" | tr -d ' ') bytes)"
done

if ! pgx pg_dumpall -U "$pg_superuser" --globals-only > "$work/databases/globals.sql"; then
    die "backup.sh: pg_dumpall --globals-only failed; no archive written"
fi
chmod 600 "$work/databases/globals.sql"
[ -s "$work/databases/globals.sql" ] || die "backup.sh: globals dump is empty; no archive written"

# --- the secrets -----------------------------------------------------------

src_secrets=$(as_root find "$DEPLOY_DIR/secrets" -type f 2>/dev/null | wc -l | tr -d ' ')
[ "${src_secrets:-0}" -gt 0 ] || die "backup.sh: no files found under $DEPLOY_DIR/secrets; refusing to write an archive without the keys"

as_root tar -cf - -C "$DEPLOY_DIR" secrets | tar -xf - -C "$work" || die "backup.sh: copying $DEPLOY_DIR/secrets failed"

dst_secrets=$(find "$work/secrets" -type f | wc -l | tr -d ' ')
[ "$src_secrets" = "$dst_secrets" ] || die "backup.sh: captured $dst_secrets of $src_secrets secret files; no archive written"
chmod -R go-rwx "$work/secrets"
echo "  ok      secrets ($dst_secrets files)"

[ -f .env ] || die "backup.sh: $DEPLOY_DIR/.env is missing; the archive would have no passwords in it"
cp .env "$work/env/deploy.env"
chmod 600 "$work/env/deploy.env"
echo "  ok      deploy/.env"

# --- the manifest ----------------------------------------------------------

{
    echo "otomo backup"
    echo "created        $(date -u '+%Y-%m-%dT%H:%M:%SZ') (UTC)"
    echo "host           $(hostname 2>/dev/null || echo unknown)"
    echo "profile        $OTOMO_PROFILE"
    echo "deploy_dir     $DEPLOY_DIR"
    echo "archive        $(basename "$archive")"
    echo "encryption     $ENC"
    echo "postgres       $(pgx psql -U "$pg_superuser" -d postgres -Atc 'select version()' 2>/dev/null | tr -d '\r' || echo unknown)"
    if [ "$PG_MODE" = docker ]; then
        echo "pg_container   $($DOCKER inspect --format '{{.Name}} {{.Config.Image}}' "$pg_container" 2>/dev/null | sed 's|^/||')"
    fi
    echo "compose_sha256 $(sha256sum compose.yaml 2>/dev/null | cut -d' ' -f1)"
    echo
    echo "git"
    echo "  commit       $(git -C "$DEPLOY_DIR/.." rev-parse HEAD 2>/dev/null || echo 'not a git checkout')"
    echo "  branch       $(git -C "$DEPLOY_DIR/.." rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
    echo "  dirty_files  $(git -C "$DEPLOY_DIR/.." status --porcelain 2>/dev/null | wc -l | tr -d ' ')"
    echo
    echo "image tags named by deploy/.env (what Compose starts from)"
    sed -n 's/^\(OTOMO_[A-Z0-9_]*_TAG\)=\(.*\)$/  \1=\2/p' .env | grep -v '=$' || echo "  (none)"
    echo
    echo "running containers (service image)"
    if [ "$PG_MODE" = docker ]; then
        $COMPOSE ps --format '{{.Service}} {{.Image}}' 2>/dev/null | sed 's/^/  /' || echo "  (unavailable)"
    else
        echo "  (local postgres mode)"
    fi
    echo
    echo "databases"
    for db in $databases; do
        echo "  $db $(wc -c < "$work/databases/$db.dump" | tr -d ' ') bytes"
    done
    echo
    echo "files (names and sizes only)"
    ( cd "$work" && find . -type f ! -name MANIFEST.txt ! -name SHA256SUMS | sort | while read -r f; do
        printf '  %-46s %s\n' "$f" "$(wc -c < "$f" | tr -d ' ')"
    done )
} > "$work/MANIFEST.txt"
chmod 600 "$work/MANIFEST.txt"

cat > "$work/RESTORE.txt" <<'RESTORE'
Restoring from this archive
===========================

Use deploy/scripts/restore.sh; the full runbook is deploy/docs/RESTORE-RUNBOOK.md.

  deploy/scripts/restore.sh <archive> --target scratch --key <private-key-file>

The archive is encrypted (.age, .gpg or .enc). The private key is NOT on the
host it came from; fetch it from where it was stored offline. By hand, for an
.age archive:

  age -d -i <private-key-file> otomo-backup-<stamp>.tar.gz.age | tar -xz -C /tmp/otomo-restore
  cd /tmp/otomo-restore/otomo-backup-<stamp> && sha256sum -c SHA256SUMS
  createdb -U <superuser> <name>
  pg_restore -U <superuser> -d <name> --no-owner --no-privileges databases/<name>.dump

databases/globals.sql holds the roles; load it only into a cluster where that
is intended. deploy/secrets and env/deploy.env are copied back by hand, not by
a script: a restore that silently replaces a signing key invalidates every
token in flight, and that is a decision, not a step.
RESTORE

( cd "$work" && find . -type f ! -name SHA256SUMS | sort | xargs sha256sum > SHA256SUMS )
chmod 600 "$work/SHA256SUMS"

# --- the archive: tar, then encrypt the whole thing ------------------------

echo
echo "writing $archive"
started=$(date +%s)
tar -czf "$plain" -C "$BACKUP_DIR" "otomo-backup-$stamp"
rm -rf "$work"

case $ENC in
    none)
        mv "$plain" "$archive.part" ;;
    age)
        tmpkeys=$(mktemp -d "${TMPDIR:-/tmp}/otomo-bk.XXXXXX")
        as_root cat "$ENC_FILE" > "$tmpkeys/recipients" || die "backup.sh: cannot read recipient file $ENC_FILE"
        age -R "$tmpkeys/recipients" -o "$archive.part" "$plain" 2>"$tmpkeys/err" \
            || die "backup.sh: age encryption failed: $(head -c 200 "$tmpkeys/err")" ;;
    gpg)
        tmpkeys=$(mktemp -d "${TMPDIR:-/tmp}/otomo-bk.XXXXXX")
        as_root cat "$ENC_FILE" > "$tmpkeys/recipient.pub" || die "backup.sh: cannot read recipient file $ENC_FILE"
        GNUPGHOME=$tmpkeys/gnupg
        export GNUPGHOME
        mkdir -m 700 "$GNUPGHOME"
        gpg --batch --quiet --import "$tmpkeys/recipient.pub" 2>"$tmpkeys/err" \
            || die "backup.sh: cannot import the gpg recipient key: $(head -c 200 "$tmpkeys/err")"
        # One recipient per primary key in the file: the first fpr after each pub.
        fprs=$(gpg --batch --with-colons --list-keys 2>/dev/null | awk -F: '/^pub:/{want=1; next} /^fpr:/{ if (want) { print $10; want=0 } }')
        [ -n "$fprs" ] || die "backup.sh: no usable gpg public key in $ENC_FILE"
        set --
        for fp in $fprs; do set -- "$@" -r "$fp"; done
        gpg --batch --yes --quiet --trust-model always --compress-algo none "$@" -e -o "$archive.part" "$plain" 2>"$tmpkeys/err" \
            || die "backup.sh: gpg encryption failed: $(head -c 200 "$tmpkeys/err")" ;;
    openssl)
        tmpkeys=$(mktemp -d "${TMPDIR:-/tmp}/otomo-bk.XXXXXX")
        as_root cat "$ENC_FILE" > "$tmpkeys/key" || die "backup.sh: cannot read key file $ENC_FILE"
        [ -s "$tmpkeys/key" ] || die "backup.sh: key file $ENC_FILE is empty"
        openssl enc -aes-256-cbc -pbkdf2 -iter 600000 -salt -pass stdin -in "$plain" -out "$archive.part" < "$tmpkeys/key" 2>"$tmpkeys/err" \
            || die "backup.sh: openssl encryption failed: $(head -c 200 "$tmpkeys/err")" ;;
esac
# The plaintext archive is removed the moment the ciphertext exists.
rm -f "$plain"
[ -s "$archive.part" ] || die "backup.sh: encryption produced an empty file"
chmod 600 "$archive.part"
if [ -e "$archive" ]; then
    die "backup.sh: $archive appeared while this run was working; refusing to overwrite"
fi
mv "$archive.part" "$archive"
elapsed=$(($(date +%s) - started))

ARCHIVE_SIZE=$(wc -c < "$archive" | tr -d ' ')
archive_sum=$(sha256sum "$archive" | cut -d' ' -f1)
# Sidecar: sha256sum -c format, so `sha256sum -c <archive>.sha256` works in place.
printf '%s  %s\n' "$archive_sum" "$(basename "$archive")" > "$archive.sha256"
chmod 600 "$archive.sha256"
echo "  ok      $archive"
echo "          $(du -h "$archive" | cut -f1) ($ARCHIVE_SIZE bytes, $ENC) in ${elapsed}s"
echo "          sha256 $archive_sum"

# --- weekly promotion ------------------------------------------------------

week=$(date -u +%G-W%V 2>/dev/null || true)
case $week in
    [0-9][0-9][0-9][0-9]-W[0-9][0-9]) ;;
    *) week="" ;;
esac
if [ -n "$week" ]; then
    have_week=0
    for f in "$BACKUP_DIR"/weekly/otomo-backup-*-"$week"$EXT; do
        if [ -e "$f" ]; then
            have_week=1
        fi
    done
    if [ "$have_week" = 0 ]; then
        wname="otomo-backup-$stamp-$week$EXT"
        cp "$archive" "$BACKUP_DIR/weekly/$wname"
        chmod 600 "$BACKUP_DIR/weekly/$wname"
        printf '%s  %s\n' "$archive_sum" "$wname" > "$BACKUP_DIR/weekly/$wname.sha256"
        chmod 600 "$BACKUP_DIR/weekly/$wname.sha256"
        echo "promoted to weekly ($week)"
    fi
fi

# --- local retention -------------------------------------------------------

# Archives of every flavour this script has ever produced are counted together,
# so switching encryption tool does not strand the old ones past retention.
# Each archive takes its .sha256 sidecar with it.
list_archives() {
    ls -1 "$1" 2>/dev/null | grep -E '^otomo-backup-.*\.tar\.gz(\.age|\.gpg|\.enc)?$' | sort || true
}
prune() {
    dir=$1
    keep=$2
    total=$(list_archives "$dir" | wc -l | tr -d ' ')
    [ "$total" -gt "$keep" ] || return 0
    remove=$((total - keep))
    echo "pruning $remove from $dir (keeping $keep)"
    list_archives "$dir" | head -n "$remove" | while read -r old; do
        echo "  drop    $old"
        rm -f "$dir/$old" "$dir/$old.sha256"
    done
}
prune "$BACKUP_DIR/daily" "$KEEP_DAILY"
prune "$BACKUP_DIR/weekly" "$KEEP_WEEKLY"

# --- offsite ---------------------------------------------------------------

# off_put <file> <name>, off_sum <name>, off_ls, off_rm <name>. Four verbs per
# transport. Verification downloads and hashes the object (rclone cat / ssh
# sha256sum / sha256sum): the archives are small, and a provider-side checksum
# is not offered by every backend.
rhost=${OFF_TARGET%%:*}
rpath=${OFF_TARGET#*:}
case $OFF_KIND in
    dir)
        off_put() { cp "$1" "$OFF_TARGET/$2.part" && mv "$OFF_TARGET/$2.part" "$OFF_TARGET/$2"; }
        off_sum() { sha256sum "$OFF_TARGET/$1" | cut -d' ' -f1; }
        off_ls() { ls -1 "$OFF_TARGET"; }
        off_rm() { rm -f "$OFF_TARGET/$1"; } ;;
    rclone)
        off_put() { rclone copyto "$1" "${OFF_TARGET%/}/$2"; }
        off_sum() { rclone cat "${OFF_TARGET%/}/$1" | sha256sum | cut -d' ' -f1; }
        off_ls() { rclone lsf --files-only "${OFF_TARGET%/}"; }
        off_rm() { rclone deletefile "${OFF_TARGET%/}/$1"; } ;;
    rsync)
        off_put() {
            rsync -t -e 'ssh -o BatchMode=yes' "$1" "$rhost:${rpath%/}/$2.part" \
                && ssh -o BatchMode=yes "$rhost" "mv -f '${rpath%/}/$2.part' '${rpath%/}/$2'"
        }
        off_sum() { ssh -o BatchMode=yes "$rhost" "sha256sum '${rpath%/}/$1'" | cut -d' ' -f1; }
        off_ls() { ssh -o BatchMode=yes "$rhost" "ls -1 '${rpath%/}'"; }
        off_rm() { ssh -o BatchMode=yes "$rhost" "rm -f '${rpath%/}/$1'"; } ;;
esac

if [ "$OFF_KIND" = none ]; then
    echo
    echo "WARNING: OTOMO_BACKUP_OFFSITE=none; this archive exists only on this host." >&2
    echo "         A disk or host loss loses the data and the keys together." >&2
    OFF_OK=0
else
    name=$(basename "$archive")
    echo
    echo "shipping to $OFF_KIND target"
    off_put "$archive" "$name" || die "backup.sh: offsite upload failed ($OFF_KIND); the local archive is kept at $archive"
    off_put "$archive.sha256" "$name.sha256" || die "backup.sh: offsite upload of the checksum failed ($OFF_KIND)"
    remote_sum=$(off_sum "$name" 2>/dev/null || true)
    if [ "$archive_sum" != "$remote_sum" ]; then
        die "backup.sh: the offsite copy does not match (local $archive_sum, remote ${remote_sum:-missing}); the local archive is kept"
    fi
    echo "  ok      verified offsite (sha256 $archive_sum)"
    OFF_OK=1

    # Offsite retention, only after a verified upload.
    all=$(off_ls 2>/dev/null | tr -d '\r' | grep -E '^otomo-backup-.*\.tar\.gz(\.age|\.gpg|\.enc)?$' | sort || true)
    total=$(printf '%s\n' "$all" | grep -c . || true)
    if [ "$total" -gt "$OFFSITE_KEEP" ]; then
        remove=$((total - OFFSITE_KEEP))
        echo "pruning $remove offsite (keeping $OFFSITE_KEEP)"
        printf '%s\n' "$all" | head -n "$remove" | while read -r old; do
            if off_rm "$old" && off_rm "$old.sha256"; then
                echo "  drop    $old (offsite)"
            else
                echo "  WARNING: could not delete $old offsite" >&2
            fi
        done
    fi
fi

backup_status_write ok "" "$ARCHIVE_SIZE" "$OFF_OK"
echo "done: status written to $OTOMO_BACKUP_STATUS_DIR/otomo_backup.prom"
