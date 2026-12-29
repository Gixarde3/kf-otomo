#!/bin/sh
# End-to-end test of backup.sh -> encryption -> offsite -> restore.sh ->
# verify-restore.sh, and of the scheduled restore test (restore-test.sh), against a REAL
# Postgres, with no Docker.
#
# It builds a throwaway deploy tree (copies of the scripts, profiles and
# compose.yaml, a fake .env and fake secrets), creates the databases `auth`,
# `session`, `matchmaker` and `economy` on the server named by PGHOST/PGPORT/PGUSER from the
# real goose migrations in services/*/migrations (the "-- +goose Up" section of
# each file, in order) plus fake rows, runs the scripts in --local-pg mode and
# compares the restored tables with the source. Everything it creates is dropped
# on exit.
#
# Usage:
#   PGHOST=127.0.0.1 PGPORT=54329 PGUSER=postgres sh deploy/scripts/test-backup-restore.sh
#
# Needs: psql, pg_dump, pg_restore, pg_dumpall, openssl, tar, sha256sum. age and
# gpg cases are run when the tools exist and reported as SKIP when they do not.
# The server must not already have databases named auth, session or matchmaker
# or starting with restore_ (the test refuses to start rather than touch them).
# Docker mode of backup.sh (docker exec) is not exercised here; that is
# test-backup.sh against a live stack.

set -u

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
DEPLOY_SRC=$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)
REPO=$(CDPATH= cd -- "$DEPLOY_SRC/.." && pwd)

: "${PGHOST:=127.0.0.1}" "${PGPORT:=54329}" "${PGUSER:=postgres}"
export PGHOST PGPORT PGUSER

T=$(mktemp -d "${TMPDIR:-/tmp}/otomo-bkrt.XXXXXX")
failures=0
passes=0
fail() { echo "  FAIL: $1" >&2; failures=$((failures + 1)); }
pass() { echo "  ok: $1"; passes=$((passes + 1)); }
skip() { echo "  SKIP: $1"; }

# expect_ok / expect_fail <label> <stderr-or-stdout fragment> <cmd...>
expect_fail() {
    label=$1; frag=$2; shift 2
    if "$@" > "$T/out" 2>&1; then
        fail "$label: succeeded, want failure"
    elif [ -n "$frag" ] && ! grep -q -- "$frag" "$T/out"; then
        fail "$label: output lacks '$frag': $(tail -n 3 "$T/out")"
    else
        pass "$label"
    fi
}
expect_ok() {
    label=$1; shift
    if "$@" > "$T/out" 2>&1; then pass "$label"; else fail "$label: $(tail -n 5 "$T/out")"; fi
}

SQL() { psql -X -q -At -v ON_ERROR_STOP=1 "$@"; }
dropall() {
    for d in auth session matchmaker economy restore_auth restore_session restore_matchmaker restore_economy rt_auth rt_session rt_matchmaker rt_economy rtest_auth rtest_session rtest_matchmaker rtest_economy; do
        SQL -d postgres -c "drop database if exists \"$d\" with (force)" >/dev/null 2>&1 || true
    done
}
cleanup() {
    dropall
    rm -rf "$T"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

for d in auth session matchmaker economy; do
    [ "$(SQL -d postgres -c "select 1 from pg_database where datname in ('$d','restore_$d')")" = "" ] \
        || { echo "refusing: database $d or restore_$d already exists on $PGHOST:$PGPORT" >&2; trap - EXIT; rm -rf "$T"; exit 2; }
done

# --- fixture: real schemas, fake rows --------------------------------------

migrate() {
    db=$1; svc=$2
    SQL -d postgres -c "create database \"$db\"" >/dev/null
    for f in "$REPO"/services/"$svc"/migrations/*.sql; do
        sed -n '/^-- +goose Up/,/^-- +goose Down/p' "$f" | sed '/^-- +goose/d' | SQL -d "$db" >/dev/null \
            || { echo "migration failed: $f" >&2; exit 2; }
    done
}
echo "== fixture: goose Up sections of auth, session, matchmaker, economy"
migrate auth auth
migrate session session
migrate matchmaker matchmaker
migrate economy economy

P1=11111111-1111-4111-8111-111111111111
P2=22222222-2222-4222-8222-222222222222
SESS=33333333-3333-4333-8333-333333333333
SESS_OLD=33333333-3333-4333-8333-333333333332
M1=44444444-4444-4444-8444-444444444444
SQL -d auth >/dev/null <<SQLX
insert into account(account_id, created_at) values ('$P1', now() - interval '2 days'), ('$P2', now() - interval '1 day');
insert into identity_binding(method, external_id, account_id) values ('device', 'dev-aaa', '$P1'), ('device', 'dev-bbb', '$P2');
insert into signing_key(kid, public_key) values ('k1', '\xdeadbeef00ff');
insert into refresh_token(token_id, account_id, family_id, token_hash, expires_at, created_at) values
  ('$SESS_OLD', '$P1', gen_random_uuid(), '\x01', now() + interval '30 days', now() - interval '2 days'),
  ('$SESS', '$P2', gen_random_uuid(), '\x02', now() + interval '30 days', now() - interval '1 hour');
SQLX
SQL -d session >/dev/null <<SQLX
insert into player_profile(player_id, display_name, discriminator, created_at) values
  ('$P1', 'Tanuki', 1, now() - interval '2 days'), ('$P2', 'Kitsune', 42, now() - interval '1 day');
insert into friendship(player_lo, player_hi, state, requested_by) values ('$P1', '$P2', 'accepted', '$P1');
SQLX
SQL -d matchmaker >/dev/null <<SQLX
insert into match(match_id, pool_id, settings_key, status, player_count, transport, region, ended_at)
  values ('$M1', 'casual', 'default', 'ended', 2, 'udp', 'eu', now());
insert into match_player(match_id, party_id, player_id) values ('$M1', gen_random_uuid(), '$P1'), ('$M1', gen_random_uuid(), '$P2');
insert into match_record(match_id, source, ended_at) values ('$M1', 'test', now());
insert into match_record_player(match_id, player_id) values ('$M1', '$P1'), ('$M1', '$P2');
SQLX
# economy: one grant, faucet -> player, so the ledger reconciles (restore-test.sh checks it).
LA_FAUCET=55555555-5555-4555-8555-555555555551
LA_PLAYER=55555555-5555-4555-8555-555555555552
TX1=55555555-5555-4555-8555-555555555553
SQL -d economy >/dev/null <<SQLX
insert into ledger_account(id, owner_kind, owner_id, currency) values
  ('$LA_FAUCET', 'system:faucet', '00000000-0000-0000-0000-000000000000', 'gold'), ('$LA_PLAYER', 'player', '$P1', 'gold');
insert into ledger_balance(account_id, balance) values ('$LA_FAUCET', -100), ('$LA_PLAYER', 100);
insert into ledger_entry(id, txn_id, account_id, delta, reason) values
  (gen_random_uuid(), '$TX1', '$LA_FAUCET', -100, 'test'), (gen_random_uuid(), '$TX1', '$LA_PLAYER', 100, 'test');
SQLX

counts() { # counts <db>: table|rows, sorted
    sql=$(SQL -d "$1" -c "select string_agg(format('select %L, count(*) from public.%I', table_name, table_name), ' union all ') from information_schema.tables where table_schema='public' and table_type='BASE TABLE' and table_name <> 'goose_db_version'")
    SQL -d "$1" -F'|' -c "$sql" | tr -d '\r' | sort
}
counts auth > "$T/src.auth"; counts session > "$T/src.session"; counts matchmaker > "$T/src.matchmaker"; counts economy > "$T/src.economy"

# --- a fake deploy tree ----------------------------------------------------

mkdep() { # mkdep <dir>
    D=$1
    mkdir -p "$D/scripts" "$D/secrets" "$D/profiles"
    cp "$DEPLOY_SRC"/scripts/*.sh "$D/scripts/"
    cp "$DEPLOY_SRC"/profiles/*.env "$D/profiles/"
    cp "$DEPLOY_SRC/compose.yaml" "$D/compose.yaml"
    : > "$D/.env"
    for tag in $(grep -o 'OTOMO_[A-Z0-9_]*_TAG' "$DEPLOY_SRC/compose.yaml" | sort -u); do echo "$tag=test" >> "$D/.env"; done
    echo "POSTGRES_PASSWORD=fake-password-for-test" >> "$D/.env"
    echo "fake-signing-key-material" > "$D/secrets/signing.key"
    echo "fake-pepper" > "$D/secrets/device_pepper"
}
DEP=$T/deploy
mkdep "$DEP"
BK=$T/backups
OFF=$T/offsite
mkdir -p "$OFF"

export OTOMO_PROFILE=staging
# Hermetic: never read the profile file of the machine running the test.
export OTOMO_PROFILE_FILE="$T/no-such-profile-file"
export BACKUP_DB_LIKE=auth,session,matchmaker,economy
export OTOMO_BACKUP_STATUS_DIR=$T/status
BACKUP="sh $DEP/scripts/backup.sh --local-pg -d $BK"
RESTORE="sh $DEP/scripts/restore.sh"

newest() { ls -1 "$BK"/daily/otomo-backup-*"$1" 2>/dev/null | sort | tail -n 1; }

# --- age -------------------------------------------------------------------

if command -v age >/dev/null 2>&1 && command -v age-keygen >/dev/null 2>&1; then
    echo "== age: public-key encryption, offsite dir, restore, verify"
    sh "$DEP/scripts/backup-keygen.sh" --tool age --out "$T/keys-age" > "$T/keygen.out" 2>&1 || fail "keygen age: $(cat "$T/keygen.out")"
    sh "$DEP/scripts/backup-keygen.sh" --tool age --out "$T/keys-age2" > /dev/null 2>&1
    grep -q 'AGE-SECRET-KEY' "$T/keygen.out" && fail "keygen printed private key material" || pass "keygen does not print the private key"
    expect_fail "keygen refuses to overwrite" "refusing to overwrite" sh "$DEP/scripts/backup-keygen.sh" --tool age --out "$T/keys-age"
    cp "$T/keys-age/backup.age.pub" "$DEP/secrets/backup.age.pub"

    export OTOMO_BACKUP_OFFSITE="dir:$OFF"
    expect_ok "backup (age, offsite dir)" $BACKUP
    A=$(newest .tar.gz.age)
    [ -n "$A" ] && pass "archive is .tar.gz.age" || fail "no .tar.gz.age archive"
    [ -f "$A.sha256" ] && pass "sidecar written" || fail "no sidecar"
    [ "$(head -c 2 "$A" | od -An -tx1 | tr -d ' \n')" != 1f8b ] && ! grep -aq 'signing.key' "$A" && pass "archive is not gzip and does not contain plaintext names" || fail "archive looks unencrypted"
    [ -f "$OFF/$(basename "$A")" ] && cmp -s "$A" "$OFF/$(basename "$A")" && cmp -s "$A.sha256" "$OFF/$(basename "$A").sha256" && pass "offsite copy identical" || fail "offsite copy missing or different"
    grep -q '^otomo_backup_last_run_success 1' "$T/status/otomo_backup.prom" && grep -q '^otomo_backup_offsite_enabled 1' "$T/status/otomo_backup.prom" && pass "status file: success, offsite 1" || fail "status file after success: $(cat "$T/status/otomo_backup.prom" 2>&1)"
    [ ! -e "$T/status/last-failure.txt" ] && pass "no last-failure.txt after success" || fail "stale last-failure.txt"
    [ -z "$(ls -d "$BK"/otomo-backup-* 2>/dev/null | grep -v '\.' )" ] && [ -z "$(ls "$BK"/*.plain.tar.gz 2>/dev/null)" ] && pass "no plaintext staging left behind" || fail "plaintext leftovers in $BK"

    expect_ok "restore --dry-run" $RESTORE "$A" --target scratch --key "$T/keys-age/backup.age.key" --dry-run
    grep -q 'DRY RUN' "$T/out" && pass "dry-run says so" || fail "dry-run output"
    [ "$(SQL -d postgres -c "select count(*) from pg_database where datname like 'restore_%'")" = 0 ] && pass "dry-run created nothing" || fail "dry-run created databases"

    expect_ok "restore scratch + verify (auto ids)" $RESTORE "$A" --target scratch --key "$T/keys-age/backup.age.key"
    cp "$T/out" "$T/restore-auto.out"
    grep -q 'RESTORE RESULT: PASS' "$T/out" && grep -q "PASS  player $P2 (newest" "$T/out" && grep -q "PASS  session $SESS (newest" "$T/out" && grep -q "PASS  match $M1 (newest" "$T/out" && pass "auto-picked newest player/session/match all PASS" || fail "auto verify output: $(grep -E 'FAIL|RESULT' "$T/out")"
    echo "  --- measured: $(grep 'total duration' "$T/out"), $(grep '^restore:' "$T/out")"
    for s in auth session matchmaker economy; do
        counts "restore_$s" > "$T/dst.$s"
        cmp -s "$T/src.$s" "$T/dst.$s" && pass "$s: every table row count equals the source" || fail "$s: counts differ: $(diff "$T/src.$s" "$T/dst.$s" | head -n 4)"
    done
    [ "$(SQL -d restore_auth -c "select encode(public_key,'hex') from signing_key")" = deadbeef00ff ] && pass "bytea value survived" || fail "bytea mismatch"

    expect_fail "restore refuses an existing target without --replace" "already exists" $RESTORE "$A" --target scratch --key "$T/keys-age/backup.age.key"
    expect_fail "staging target refuses existing databases without --replace" "already exists" $RESTORE "$A" --target staging --key "$T/keys-age/backup.age.key"
    expect_ok "restore --replace with explicit ids" $RESTORE "$A" --target scratch --replace --key "$T/keys-age/backup.age.key" --player $P1 --session $SESS_OLD --match $M1
    grep -q "PASS  player $P1 (given)" "$T/out" && grep -q "PASS  session $SESS_OLD (given)" "$T/out" && pass "explicit ids verified" || fail "explicit ids: $(grep -E 'FAIL|player|session' "$T/out")"
    expect_fail "verify FAILs on an unknown player id" "FAIL  player" sh "$DEP/scripts/verify-restore.sh" --prefix restore_ --player 99999999-9999-4999-8999-999999999999
    expect_ok "restore --only matchmaker into another prefix" $RESTORE "$A" --target scratch --prefix rt_ --only matchmaker --key "$T/keys-age/backup.age.key"
    [ "$(SQL -d postgres -c "select string_agg(datname, ',' order by datname) from pg_database where datname like 'rt\\_%'")" = rt_matchmaker ] && pass "--only restored one database" || fail "--only"

    expect_fail "wrong key fails" "decryption failed" $RESTORE "$A" --target scratch --prefix wk_ --key "$T/keys-age2/backup.age.key"
    cp "$A" "$T/corrupt.tar.gz.age"; cp "$A.sha256" "$T/corrupt.tar.gz.age.sha256"
    printf 'X' | dd of="$T/corrupt.tar.gz.age" bs=1 seek=300 conv=notrunc 2>/dev/null
    expect_fail "corrupted archive fails the checksum" "does not match" $RESTORE "$T/corrupt.tar.gz.age" --target scratch --prefix wk_ --key "$T/keys-age/backup.age.key"
    rm -f "$T/corrupt.tar.gz.age.sha256"
    expect_fail "corrupted archive without sidecar fails decryption" "decryption failed" $RESTORE "$T/corrupt.tar.gz.age" --target scratch --prefix wk_ --key "$T/keys-age/backup.age.key"
    [ "$(SQL -d postgres -c "select count(*) from pg_database where datname like 'wk\\_%'")" = 0 ] && pass "failed restores created nothing" || fail "failed restore left databases"

    # production guard
    OTOMO_PROFILE=production expect_fail "profile production refuses scratch restore" "REFUSED" $RESTORE "$A" --target scratch --prefix pg_ --key "$T/keys-age/backup.age.key"
    expect_fail "--target production needs the flag" "REFUSED" $RESTORE "$A" --target production --key "$T/keys-age/backup.age.key"
    expect_fail "--target production with the flag but staging profile" "REFUSED" $RESTORE "$A" --target production --i-know-this-is-production --key "$T/keys-age/backup.age.key"
    OTOMO_PROFILE=production expect_fail "--target staging under production profile" "REFUSED" $RESTORE "$A" --target staging --key "$T/keys-age/backup.age.key"
    (unset OTOMO_PROFILE; expect_fail "restore without OTOMO_PROFILE" "OTOMO_PROFILE is not set" $RESTORE "$A" --target scratch --key "$T/keys-age/backup.age.key")
    [ "$(SQL -d postgres -c "select count(*) from pg_database where datname like 'pg\\_%'")" = 0 ] && pass "refused restores created nothing" || fail "refused restore created databases"

    # retention: local (-n 2) and offsite (KEEP=2)
    dropall_restore() { for d in restore_auth restore_session restore_matchmaker restore_economy rt_matchmaker; do SQL -d postgres -c "drop database if exists \"$d\" with (force)" >/dev/null 2>&1; done; }
    dropall_restore
    OTOMO_BACKUP_OFFSITE_KEEP=2 expect_ok "backup #2" sh -c "sleep 1; $BACKUP -n 2"
    OTOMO_BACKUP_OFFSITE_KEEP=2 expect_ok "backup #3" sh -c "sleep 1; $BACKUP -n 2"
    [ "$(ls "$BK"/daily/*.tar.gz.age | wc -l | tr -d ' ')" = 2 ] && [ "$(ls "$BK"/daily/*.sha256 | wc -l | tr -d ' ')" = 2 ] && pass "local retention keeps 2 archives with sidecars" || fail "local retention: $(ls "$BK/daily")"
    [ "$(ls "$OFF"/*.tar.gz.age | wc -l | tr -d ' ')" = 2 ] && [ "$(ls "$OFF"/*.sha256 | wc -l | tr -d ' ')" = 2 ] && pass "offsite retention keeps 2 archives with sidecars" || fail "offsite retention: $(ls "$OFF")"
    [ "$(ls "$BK"/weekly/*.tar.gz.age 2>/dev/null | wc -l | tr -d ' ')" = 1 ] && pass "weekly promoted once" || fail "weekly: $(ls "$BK/weekly")"

    # offsite failures. A fake rclone: "remote" r: is the directory $T/rc.
    mkdir -p "$T/bin" "$T/rc"
    cat > "$T/bin/rclone" <<'RC'
#!/bin/sh
# fake rclone over a directory. RCLONE_FAKE=fail|corrupt|ok
root=$FAKE_RCLONE_ROOT
map() { echo "$root/${1#*:}"; }
# a path is remote when it starts with the fake remote's name; anything else is local
side() { case $1 in fake:*) map "$1" ;; *) echo "$1" ;; esac; }
case $1 in
    copyto)
        [ "${RCLONE_FAKE:-ok}" = fail ] && { echo "fake rclone: network down" >&2; exit 1; }
        src=$(side "$2"); dst=$(side "$3")
        mkdir -p "$(dirname "$dst")"
        if [ "${RCLONE_FAKE:-ok}" = corrupt ]; then head -c 100 "$src" > "$dst"; else cp "$src" "$dst"; fi ;;
    cat) cat "$(map "$2")" ;;
    lsf) shift; for a in "$@"; do case $a in -*) ;; *) ls -1 "$(map "$a")" ;; esac; done ;;
    deletefile) rm -f "$(map "$2")" ;;
    *) echo "fake rclone: unsupported $1" >&2; exit 2 ;;
esac
RC
    chmod +x "$T/bin/rclone"
    export FAKE_RCLONE_ROOT=$T/rc
    OLDPATH=$PATH
    PATH=$T/bin:$PATH
    export OTOMO_BACKUP_OFFSITE="rclone:fake:otomo"
    sleep 1
    expect_ok "backup with rclone target" $BACKUP
    n=$(ls "$T/rc/otomo"/*.tar.gz.age | wc -l | tr -d ' ')
    [ "$n" = 1 ] && pass "rclone target received the archive" || fail "rclone target contents"
    sleep 1
    RCLONE_FAKE=fail expect_fail "offsite upload failure exits non-zero" "offsite upload failed" sh -c "$BACKUP"
    grep -q '^otomo_backup_last_run_success 0' "$T/status/otomo_backup.prom" && [ -s "$T/status/last-failure.txt" ] && pass "failure: status file marks failed and records the reason" || fail "status after offsite failure"
    ok_ts=$(sed -n 's/^otomo_backup_last_success_timestamp_seconds //p' "$T/status/otomo_backup.prom")
    [ "$ok_ts" -gt 0 ] && pass "last success timestamp preserved across a failure" || fail "last success lost"
    [ -f "$(newest .tar.gz.age)" ] && pass "local archive kept after offsite failure" || fail "local archive missing"
    sleep 1
    RCLONE_FAKE=corrupt expect_fail "offsite copy mismatch exits non-zero" "does not match" sh -c "$BACKUP"

    # --- the scheduled restore test (restore-test.sh), from the rclone target ---
    echo "== restore-test.sh: newest archive from offsite, restore, integrity, drop"
    # A second age recipient: the drill key a restore-test host holds, so the offline key
    # stays offline. age encrypts to every line of the recipient file.
    cat "$T/keys-age2/backup.age.pub" >> "$DEP/secrets/backup.age.pub"
    sh "$DEP/scripts/backup-keygen.sh" --tool age --out "$T/keys-age3" > /dev/null 2>&1
    sleep 1
    expect_ok "backup to two age recipients (offline key + drill key)" $BACKUP
    RT="sh $DEP/scripts/restore-test.sh"
    export OTOMO_RESTORE_TEST_STATUS_DIR=$T/rtstatus OTOMO_RESTORE_TEST_LOCK=$T/rt.lock
    RTP=$T/rtstatus/otomo_restore_test.prom
    rtest_dbs() { SQL -d postgres -c "select count(*) from pg_database where starts_with(datname, 'rtest_')"; }
    expect_ok "restore test from rclone with the drill key" $RT --source rclone:fake:otomo --key "$T/keys-age2/backup.age.key"
    grep -q 'RESTORE TEST: PASS' "$T/out" && grep -q 'PASS  economy: every cached balance' "$T/out" && grep -q 'PASS  auth: ' "$T/out" \
        && pass "restore test: verify-restore and integrity queries PASS" || fail "restore test output: $(grep -E 'FAIL|PASS' "$T/out" | head -n 8)"
    grep -q '^otomo_restore_test_last_run_success 1' "$RTP" && [ "$(sed -n 's/^otomo_restore_test_archive_age_seconds //p' "$RTP")" -ge 0 ] \
        && [ "$(sed -n 's/^otomo_restore_test_last_success_timestamp_seconds //p' "$RTP")" -gt 0 ] \
        && pass "restore test status: success, archive age and timestamp recorded" || fail "restore test status: $(cat "$RTP" 2>&1)"
    [ "$(rtest_dbs)" = 0 ] && pass "restore test dropped its scratch databases" || fail "rtest_* databases left behind"
    expect_ok "restore test from a dir source with the offline key" $RT --source "dir:$BK/daily" --key "$T/keys-age/backup.age.key"
    expect_ok "restore test --keep leaves the databases" $RT --source "dir:$BK/daily" --key "$T/keys-age/backup.age.key" --keep
    [ "$(rtest_dbs)" = 4 ] && pass "--keep kept rtest_*" || fail "--keep: $(rtest_dbs) rtest_* databases"
    expect_ok "a second run replaces kept databases and drops them" $RT --source "dir:$BK/daily" --key "$T/keys-age/backup.age.key"
    [ "$(rtest_dbs)" = 0 ] && pass "scratch databases gone after the next run" || fail "rtest_* left after the next run"
    ok_before=$(sed -n 's/^otomo_restore_test_last_success_timestamp_seconds //p' "$RTP")

    sleep 1
    OTOMO_RESTORE_TEST_MAX_AGE_HOURS=0 expect_fail "an archive older than the limit fails" "older than 0h" $RT --source "dir:$BK/daily" --key "$T/keys-age/backup.age.key"
    grep -q '^otomo_restore_test_last_run_success 0' "$RTP" && [ "$(sed -n 's/^otomo_restore_test_last_success_timestamp_seconds //p' "$RTP")" = "$ok_before" ] \
        && [ -s "$T/rtstatus/restore-test-last-failure.txt" ] && pass "failure recorded; last success kept" || fail "status after a stale archive: $(cat "$RTP")"
    expect_fail "a key that is not a recipient fails" "restore.sh failed" $RT --source "dir:$BK/daily" --key "$T/keys-age3/backup.age.key"
    mkdir -p "$T/empty"
    expect_fail "an empty source fails" "no otomo-backup-" $RT --source "dir:$T/empty" --key "$T/keys-age/backup.age.key"
    (unset OTOMO_RESTORE_TEST_SOURCE; expect_fail "no source configured fails" "OTOMO_RESTORE_TEST_SOURCE" $RT --key "$T/keys-age/backup.age.key")
    OTOMO_PROFILE=production expect_fail "refused on a production host" "REFUSED" $RT --source "dir:$BK/daily" --key "$T/keys-age/backup.age.key"
    mkdir "$T/rt.lock"
    expect_fail "a second concurrent run is refused" "another restore test is running" $RT --source "dir:$BK/daily" --key "$T/keys-age/backup.age.key"
    rmdir "$T/rt.lock"
    # A ledger whose cached balance disagrees with its journal restores fine and verifies fine;
    # only the integrity query catches it.
    SQL -d economy -c "update ledger_balance set balance = balance + 1 where account_id = '$LA_PLAYER'" >/dev/null
    sleep 1
    OTOMO_BACKUP_OFFSITE="dir:$OFF" expect_ok "backup of a ledger that does not reconcile" $BACKUP
    expect_fail "restore test catches a ledger that does not reconcile" "integrity queries failed" $RT --source "dir:$OFF" --key "$T/keys-age/backup.age.key"
    grep -q 'FAIL  economy: 1 account' "$T/out" && pass "the failing account is counted" || fail "ledger failure output: $(grep FAIL "$T/out")"
    SQL -d economy -c "update ledger_balance set balance = balance - 1 where account_id = '$LA_PLAYER'" >/dev/null
    [ "$(rtest_dbs)" = 0 ] && pass "failed restore tests dropped their scratch databases" || fail "rtest_* left after failures"
    unset OTOMO_RESTORE_TEST_STATUS_DIR OTOMO_RESTORE_TEST_LOCK
    PATH=$OLDPATH

    # alert script
    echo "== alert script"
    SECRET_URL="http://127.0.0.1:9/hook/SECRETTOKEN123"
    OTOMO_BACKUP_ALERT_WEBHOOK=$SECRET_URL sh "$DEP/scripts/backup-alert.sh" otomo-backup.service > "$T/alert.out" 2>&1
    rc=$?
    grep -q 'otomo-backup FAILED: unit=otomo-backup.service' "$T/alert.out" && pass "alert writes a clear failure line" || fail "alert line"
    [ "$rc" -ne 0 ] && ! grep -q SECRETTOKEN123 "$T/alert.out" && pass "unreachable webhook: non-zero and the URL is not logged" || fail "webhook leak or rc=$rc"
    NODE=$(command -v node || ls "$HOME/tools/node/node.exe" 2>/dev/null || true)
    if [ -n "$NODE" ] && command -v curl >/dev/null 2>&1; then
        cat > "$T/hook.js" <<'JS'
const http = require('http'), fs = require('fs');
const s = http.createServer((q, r) => { let b = ''; q.on('data', d => b += d); q.on('end', () => { fs.writeFileSync(process.argv[3], q.url + '\n' + b); r.end('ok'); s.close(); }); });
s.listen(+process.argv[2], '127.0.0.1');
JS
        "$NODE" "$T/hook.js" 18099 "$T/hook.got" &
        hp=$!
        sleep 1
        OTOMO_BACKUP_ALERT_WEBHOOK="http://127.0.0.1:18099/hook/ABC" sh "$DEP/scripts/backup-alert.sh" otomo-backup.service > "$T/alert2.out" 2>&1
        wait "$hp" 2>/dev/null
        grep -q 'delivered' "$T/alert2.out" && grep -q '"text":"otomo-backup FAILED' "$T/hook.got" && ! grep -q '/hook/ABC' "$T/alert2.out" && pass "webhook receives a JSON POST; URL not logged" || fail "webhook delivery: $(cat "$T/alert2.out")"
    else
        skip "webhook delivery (needs node and curl)"
    fi
else
    skip "age/age-keygen not installed: age cases skipped"
fi

# --- unencrypted refusal ---------------------------------------------------

echo "== encryption is mandatory"
mkdep "$T/deploy-noenc"
export OTOMO_BACKUP_OFFSITE=none
expect_fail "no key configured: refused" "refusing to write the secrets unencrypted" sh "$T/deploy-noenc/scripts/backup.sh" --local-pg -d "$T/bk-noenc"
[ ! -e "$T/bk-noenc/daily" ] || [ -z "$(ls "$T/bk-noenc/daily" 2>/dev/null)" ] && pass "nothing written when refused" || fail "files written when refused"
expect_ok "--allow-unencrypted works" sh "$T/deploy-noenc/scripts/backup.sh" --local-pg -d "$T/bk-noenc" --allow-unencrypted
U=$(ls -1 "$T/bk-noenc"/daily/*.tar.gz | head -n 1)
[ "$(head -c 2 "$U" | od -An -tx1 | tr -d ' \n')" = 1f8b ] && pass "unencrypted archive is a plain gzip" || fail "unencrypted archive format"
grep -q 'WARNING: offsite\|OTOMO_BACKUP_OFFSITE=none' "$T/out" && pass "offsite=none is warned about" || fail "no offsite=none warning"
grep -q '^otomo_backup_offsite_enabled 0' "$T/status/otomo_backup.prom" && pass "status: offsite_enabled 0" || fail "status offsite flag"
echo "dummy" > "$T/dummy.key"
expect_ok "restore of an unencrypted archive (key unused)" $RESTORE "$U" --target scratch --prefix rt_ --only auth --key "$T/dummy.key"
(unset OTOMO_BACKUP_OFFSITE; expect_fail "OTOMO_BACKUP_OFFSITE unset: refused" "OTOMO_BACKUP_OFFSITE is not set" sh "$T/deploy-noenc/scripts/backup.sh" --local-pg -d "$T/bk-noenc" --allow-unencrypted)
(unset OTOMO_PROFILE; expect_fail "OTOMO_PROFILE unset: refused" "OTOMO_PROFILE is not set" sh "$T/deploy-noenc/scripts/backup.sh" --local-pg -d "$T/bk-noenc" --allow-unencrypted)
# The one persisted profile (/etc/otomo/profile, written by set-profile.sh) is what the systemd
# unit relies on: backup.sh and restore.sh read it when the variable is unset.
OTOMO_PROFILE_FILE="$T/host-profile" sh "$T/deploy-noenc/scripts/set-profile.sh" staging >/dev/null 2>&1 || fail "set-profile.sh staging"
expect_ok "backup takes OTOMO_PROFILE from the host profile file" env -u OTOMO_PROFILE OTOMO_PROFILE_FILE="$T/host-profile" sh "$T/deploy-noenc/scripts/backup.sh" --local-pg -d "$T/bk-noenc" -n 5 --allow-unencrypted
grep -q '(profile staging' "$T/out" && pass "backup reports the file's profile" || fail "backup did not report the file's profile: $(tail -n 3 "$T/out")"
printf 'OTOMO_PROFILE=production\r\n' > "$T/host-profile-prod"
expect_fail "restore under a production host profile file is refused" "REFUSED" env -u OTOMO_PROFILE OTOMO_PROFILE_FILE="$T/host-profile-prod" $RESTORE "$U" --target scratch --prefix pf_ --only auth --key "$T/dummy.key"
expect_ok "the variable wins over the host profile file" env OTOMO_PROFILE=staging OTOMO_PROFILE_FILE="$T/host-profile-prod" $RESTORE "$U" --target scratch --prefix pf_ --only auth --replace --key "$T/dummy.key"
SQL -d postgres -c 'drop database if exists "pf_auth" with (force)' >/dev/null 2>&1 || true
OTOMO_BACKUP_OFFSITE="dir:$T/missing" expect_fail "offsite dir that does not exist: refused up front" "does not exist" sh "$T/deploy-noenc/scripts/backup.sh" --local-pg -d "$T/bk-noenc" --allow-unencrypted

# --- gpg -------------------------------------------------------------------

if command -v gpg >/dev/null 2>&1; then
    echo "== gpg: public-key fallback"
    mkdep "$T/deploy-gpg"
    sh "$T/deploy-gpg/scripts/backup-keygen.sh" --tool gpg --out "$T/keys-gpg" > "$T/keygen-gpg.out" 2>&1 || fail "keygen gpg: $(tail -n 5 "$T/keygen-gpg.out")"
    cp "$T/keys-gpg/backup.gpg.pub" "$T/deploy-gpg/secrets/backup.gpg.pub"
    # age has no recipient file in this tree, so gpg is the first usable tool.
    expect_ok "backup (gpg)" sh "$T/deploy-gpg/scripts/backup.sh" --local-pg -d "$T/bk-gpg"
    G=$(ls -1 "$T/bk-gpg"/daily/*.tar.gz.gpg 2>/dev/null | head -n 1)
    [ -n "$G" ] && pass "archive is .tar.gz.gpg" || fail "no gpg archive"
    expect_ok "restore (gpg) + verify" sh "$T/deploy-gpg/scripts/restore.sh" "$G" --target scratch --prefix rt_ --replace --key "$T/keys-gpg/backup.gpg.key"
    grep -q 'RESTORE RESULT: PASS' "$T/out" && pass "gpg round trip PASS" || fail "gpg round trip"
else
    skip "gpg not installed"
fi

# --- openssl symmetric fallback -------------------------------------------

echo "== openssl: symmetric fallback"
mkdep "$T/deploy-ossl"
openssl rand -hex 32 > "$T/deploy-ossl/secrets/backup.key"
cp "$T/deploy-ossl/secrets/backup.key" "$T/ossl.key"
openssl rand -hex 32 > "$T/ossl-wrong.key"
# age and gpg have no recipient file in this tree, so openssl is chosen.
expect_ok "backup (openssl)" sh "$T/deploy-ossl/scripts/backup.sh" --local-pg -d "$T/bk-ossl"
grep -q 'symmetric openssl fallback' "$T/out" && pass "fallback warns that the key is on the host" || fail "no fallback warning"
O=$(ls -1 "$T/bk-ossl"/daily/*.tar.gz.enc 2>/dev/null | head -n 1)
[ -n "$O" ] && pass "archive is .tar.gz.enc" || fail "no openssl archive"
expect_ok "restore (openssl) + verify" $RESTORE "$O" --target scratch --prefix rt_ --replace --key "$T/ossl.key"
expect_fail "openssl wrong key fails" "decryption failed\|not a tar.gz" $RESTORE "$O" --target scratch --prefix wk_ --key "$T/ossl-wrong.key"

echo
echo "passed: $passes, failed: $failures"
[ "$failures" -eq 0 ] || exit 1
echo "PASS: backup -> encrypt -> offsite -> restore -> verify"
