# Restore runbook

How to get the databases back from an encrypted backup archive, how long that
takes, how to prove the result, and the log you fill in when you drill it.
Background, encryption, offsite and alerts are in `BACKUP.md`.

This runbook covers **databases**. `deploy/secrets` and `env/deploy.env` are in
the archive too but are copied back **by hand** (step 8), never by a script.

## 0. What you need before you start

| Need | Where it is |
|---|---|
| The archive `otomo-backup-<stamp>.tar.gz.age` and its `.sha256` | On the host (`~/otomo-backups/daily`), or offsite. Copy **both** files |
| The **private key** (`backup.age.key`) | OFFLINE (password-manager vault / USB / paper). It is on no host. Fetch it onto the machine that runs the restore, use it, delete the copy |
| A target Postgres 17 you may write to | Staging's Postgres, or any scratch Postgres 17 |
| `age` (or `gpg` / `openssl` for older archives) and the Postgres 17 client tools (`psql`, `pg_restore`) | `apt install age postgresql-client-17` |
| `OTOMO_PROFILE` set to what *this* machine is | `dev`, `staging` or `production`. Never defaulted. On a host it is read from `/etc/otomo/profile` (written by `deploy/scripts/set-profile.sh`) when the variable is unset |

The restore **refuses** to run when `OTOMO_PROFILE=production` unless you pass
`--i-know-this-is-production`, and `--target production` needs that flag *and*
`OTOMO_PROFILE=production`. A drill is never run from production.

Connection to the target is the normal libpq environment, or a container:

```sh
export PGHOST=127.0.0.1 PGPORT=5432 PGPASSWORD=...      # a Postgres you can create databases in
export RESTORE_PG_USER=otomo                              # superuser name (default otomo)
# or, to run the client tools inside the staging stack's container:
export RESTORE_PG_CONTAINER=$(docker compose --env-file .env -f compose.yaml ps -q postgres)
```

## 1. Before the backup you will restore: note three known entities

A restore you can only compare with itself proves little. Before the backup you
will drill from is taken (or from the source database now), write down one real
player, one login session and one match, so step 6 can check them by id:

```sql
-- player (database session)
select player_id, display_name, discriminator from player_profile order by created_at desc limit 1;
-- login session (database auth): the newest refresh token
select token_id, account_id, created_at from refresh_token order by created_at desc limit 1;
-- match (database matchmaker)
select match_id, status, player_count from match order by created_at desc limit 1;
```

If you skip this, `verify-restore.sh` picks the **newest** of each from the
restored data and reports which it picked; that proves the data is readable and
shaped right, but not that it is the data you meant.

## 2. Check the archive without decrypting

```sh
cd /path/to/archive-dir
sha256sum -c otomo-backup-<stamp>.tar.gz.age.sha256        # must print: ...: OK
```

## 3. Dry run: decrypt, verify, list. Changes nothing in Postgres.

```sh
export OTOMO_PROFILE=staging
deploy/scripts/restore.sh otomo-backup-<stamp>.tar.gz.age \
    --target scratch --key /secure/path/backup.age.key --dry-run
```

Expect: `ok sha256 sidecar matches`, `ok decrypted`, `ok SHA256SUMS: N files`, the
manifest line (created, **profile**, Postgres version), `dumps: auth session ...`,
and `DRY RUN: nothing was changed`. A wrong key prints `decryption failed (wrong
key or damaged archive)`; a damaged file prints `does not match ...sha256`.

## 4. Restore into scratch (side by side with whatever is there)

```sh
deploy/scripts/restore.sh otomo-backup-<stamp>.tar.gz.age \
    --target scratch --key /secure/path/backup.age.key \
    --player <player_id> --session <token_id> --match <match_id>
```

Each dump `X` becomes database `restore_X` (`--prefix` changes it). Objects are
restored with `--no-owner --no-privileges` in one transaction; on failure the
partial database is dropped. An existing target is an error unless `--replace`.
`--only auth,session` restores a subset.

## 5. Restore into staging (the drill)

```sh
export OTOMO_PROFILE=staging
deploy/scripts/restore.sh otomo-backup-<stamp>.tar.gz.age \
    --target staging --replace --key /secure/path/backup.age.key \
    --player <player_id> --session <token_id> --match <match_id>
```

This **replaces** the staging databases (`auth`, `session`, `matchmaker`, ...)
with the archive's. Stop the staging services that write to them first
(`docker compose ... stop`) and start them after step 6 passes. Restoring
production data into staging puts real player data in staging; treat staging to
the same standard for the duration and wipe it after if it is not normally
production-grade. Add `--with-roles` only when the staging cluster has none of
the stack's roles (a rebuilt host): it overwrites role passwords.

## 6. Verify

`restore.sh` runs this at the end; run it by hand any time:

```sh
deploy/scripts/verify-restore.sh [--prefix restore_] \
    --player <player_id> --session <token_id> --match <match_id>
```

Without ids it picks the newest of each. Output is one `PASS` / `FAIL` / `SKIP`
line per check, the duration and `RESULT: PASS` (exit 0) or `RESULT: FAIL`
(exit 1).

The exact queries it runs (database in brackets; `:'id'` is the id):

```sql
-- row counts: every one must be readable (FAIL if the table is missing)
[auth]       select count(*) from public.account;            -- identity_binding, signing_key, refresh_token
[session]    select count(*) from public.player_profile;     -- friendship, party, party_member
[matchmaker] select count(*) from public.match;              -- queue_entry, match_player, match_record, match_record_player

-- known player
[session]    select display_name, discriminator, created_at from player_profile where player_id = :'id';
-- known login session, and that its account exists
[auth]       select t.account_id, t.revoked, (a.account_id is not null) as account_row
               from refresh_token t left join account a using (account_id) where t.token_id = :'id';
-- known match (match, else its match_record ledger row)
[matchmaker] select status, player_count, (select count(*) from match_player p where p.match_id = m.match_id)
               from match m where m.match_id = :'id';
-- integrity: no session without an account
[auth]       select count(*) from refresh_token t left join account a using (account_id) where a.account_id is null;  -- 0
```

Compare the counts with the source database taken at about the same moment
(`select count(*) ...` on production/staging). They differ by the rows written
since the archive; that gap is the data-loss window (up to 24h).

An empty table where an entity should be is a **FAIL** (`--allow-empty` turns it
into SKIP for a brand-new cluster only).

## 7. Clean up a scratch restore

```sh
for d in auth session matchmaker; do dropdb -U "$RESTORE_PG_USER" "restore_$d"; done
shred -u /secure/path/backup.age.key      # the working copy of the private key
```

The decrypted archive lives only in a `0700` temp directory that `restore.sh`
deletes on exit, success or failure.

## 8. Secrets and `.env` (manual, only in a real recovery)

For a rebuilt host, extract them from the decrypted archive yourself:

```sh
age -d -i /secure/path/backup.age.key otomo-backup-<stamp>.tar.gz.age | tar -xz -C "$(mktemp -d -m 700)"
# then copy secrets/ -> deploy/secrets and env/deploy.env -> deploy/.env deliberately.
```

Replacing a signing key invalidates every token in flight, so this is a decision.

## Recovery targets

| Target | Value | What it rests on |
|---|---|---|
| **RPO** (data that can be lost) | **24 hours**, at worst about 25 (the 03:00-03:45 window plus a slow run) | The nightly logical dump (`otomo-backup.timer`); `BackupStale` fires at 26 h. There is no WAL archiving, so a mistake made this morning is recovered to last night |
| **RTO, databases** (an existing host, data lost or damaged) | **30 minutes** from the decision to restore to players signing in | `restore.sh --target <env> --replace`: seconds at today's sizes (see "Expected duration"); the rest is fetching the archive and the key, and stopping and starting the stack |
| **RTO, whole stack** (the host is gone) | **4 hours** to a new VM serving players at the same address | `docs/guide/disaster-recovery.md`: a fresh VM, the release, the archive's secrets and `.env`, the databases, DNS. Valkey, metrics and logs start empty by design |

The scheduled restore test below proves the RPO every week (it fails when the newest archive is
older than 26 hours) and measures the database part of the RTO
(`otomo_restore_test_duration_seconds`). The whole-stack RTO is proved only by the drill in
`docs/guide/disaster-recovery.md`; run it at least once a year and after any change to how the
stack is deployed.

## Scheduled restore test

`deploy/scripts/restore-test.sh` does steps 2 to 7 of this runbook unattended: it fetches the
newest archive from the offsite target (or a directory), restores every database into scratch
databases named `rtest_*`, runs `verify-restore.sh` and its own integrity queries (every table of
every database read in full; the economy ledger reconciles: every cached balance equals the sum of
its journal entries), drops the scratch databases and writes `otomo_restore_test.prom` for
node_exporter. `otomo-restore-test.timer` runs it every Sunday at 05:00. Alerts:
`RestoreTestFailed` (the last attempt failed) and `RestoreTestStale` (no pass for 8 days), in
`deploy/observability/alerts.yml`.

**Where it runs.** On a **restore-test host**, never on production (`restore.sh` refuses under
`OTOMO_PROFILE=production`, so the unit fails there rather than restores). The host needs Postgres
17 client tools, `age`, read access to the offsite target, and a Postgres it may create databases
in: its own, or the staging stack's through `RESTORE_PG_CONTAINER`. It holds a key that decrypts
every archive, so it is trusted like the offline key: a machine nobody else logs into, not a game
server, not a shared box. Staging is acceptable when staging is held to that standard; production
data then passes through staging's Postgres for the minutes of the test.

**Its key.** Do not copy the offline private key onto it. Give it a **drill key** instead, as a
second age recipient:

```sh
# on the restore-test host, as the account the unit runs as
deploy/scripts/backup-keygen.sh --tool age --out ~/.config/otomo/drill-key
chmod 600 ~/.config/otomo/drill-key/backup.age.key
cat ~/.config/otomo/drill-key/backup.age.pub      # one line: age1...

# on every host that makes backups, from the checkout's deploy/ folder: append that line
# (saved as drill.pub) to the recipient file
sudo tee -a secrets/backup.age.pub < drill.pub > /dev/null
```

age encrypts every archive to every line of `backup.age.pub`, so from the next night on, archives
open with either the offline key or the drill key. To revoke the drill key, delete its line;
archives made while it was listed stay readable to it until retention deletes them (offsite keeps
30), so rotate it if the restore-test host is compromised (`docs/guide/key-rotation.md`).

**Install.**

```sh
sudo install -d -o otomo -m 755 /var/lib/otomo/textfile     # if node_exporter runs here
sudo install -m 600 /dev/null /etc/otomo-restore-test.conf
sudoedit /etc/otomo-restore-test.conf
#   OTOMO_RESTORE_TEST_SOURCE=rclone:offsite:otomo          (or dir:/srv/otomo-offsite)
#   OTOMO_RESTORE_TEST_KEY_FILE=/home/otomo/.config/otomo/drill-key/backup.age.key
#   OTOMO_RESTORE_TEST_STATUS_DIR=/var/lib/otomo/textfile
#   RESTORE_PG_CONTAINER=otomo-postgres-1                   (or PGHOST=..., PGUSER=..., PGPASSWORD=...)
#   OTOMO_BACKUP_ALERT_WEBHOOK=https://...                  optional; the failure message
sudo deploy/scripts/set-profile.sh staging                   # if the host has no profile yet
sudo cp deploy/systemd/otomo-restore-test.service deploy/systemd/otomo-restore-test.timer \
        deploy/systemd/otomo-backup-failed@.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now otomo-restore-test.timer
sudo systemctl start otomo-restore-test.service && journalctl -u otomo-restore-test -n 60
```

The rclone remote for the source needs only read and list rights; give it a read-only key, not
the backup host's write key. Run it by hand with `deploy/scripts/restore-test.sh` (the same
settings from the environment), and with `--keep` to leave the `rtest_*` databases for a look
after a failure; the next run drops them.

**What it does not prove.** That the offline private key still works (the drill key does the
test; check the stored copy with `restore.sh --dry-run --key <stored copy>` when you drill by hand),
that the secrets and `.env` in the archive bring a stack up (only the whole-stack drill does), and
anything about databases restored *into* a running stack (step 5).

`deploy/scripts/test-backup-restore.sh` tests it end to end against a local Postgres: a fake
rclone target, a second (drill) recipient, a stale archive, a key that is not a recipient, an empty
source, the production refusal, a concurrent run, and a backup whose ledger does not reconcile.

## Expected duration

| What | Time | Basis |
|---|---|---|
| Local test: 3 databases from the real migrations (auth, session, matchmaker), a handful of rows each, age encryption | **`pg_restore` 1-3 s; whole `restore.sh` including decrypt, checks and verification 5-11 s** | Measured by `test-backup-restore.sh` on a workstation against a local Postgres 17 |
| Small real archives (a staging and a production stack with little data, 130-180 KB), restored to a workstation scratch Postgres | **restore 4-5 s, `restore.sh` about 10 s total** | First drills. Expect this to grow roughly linearly with dump size |

What drives the time on real data: `pg_restore` is roughly linear in dump size
(rows and index builds), decryption and checksums are linear in archive size and
fast, verification is a few dozen indexed queries (seconds). Record the
`restore:` and `total duration:` lines printed by `restore.sh` in your drill log;
your own figures are the ones to plan with.

## Drill log

Keep one entry per drill where your team keeps its operational records (a private
repository, a wiki page, a ticket), not in this file: an entry names your hosts, your
archives and who did it. A drill is: restore the newest archive into staging (step 5),
verify (step 6), and write down who did it and what happened. Run one after any change
to the backup script, the encryption key or the schema, and at least quarterly.

Template (copy it, one block per drill):

```
Date (UTC):            YYYY-MM-DD HH:MM
Operator:              <name>
Archive:               otomo-backup-<stamp>.tar.gz.age  (sha256 <first 12 hex>)
Archive created on:    <host / profile from the manifest> at <time>
Private key used from: <vault / USB / paper copy>   (proves the stored copy works)
Target:                staging (<host>)   command: restore.sh ... --target staging --replace
Known entities:        player <id>   session <id>   match <id>   (given | auto-picked)
restore: <N>s    total duration: <N>s    archive size: <N> bytes
Verification:          player PASS/FAIL   session PASS/FAIL   match PASS/FAIL
                       row counts auth <n> / session <n> / matchmaker <n> vs source <n> / <n> / <n>
RESULT:                PASS / FAIL
Problems and fixes:    <none | what went wrong, what was changed>
Staging restored to normal afterwards: yes / no
```

A drill into `restore_*` scratch databases on a workstation proves the archive, the
checksum, the age key pair and `restore.sh`. It does **not** prove that the offline
stored copy of the key works unless you used that copy, and it does **not** prove a
restore into the staging stack itself (step 5). Do both before you rely on the backups.

## Host steps

The one-time setup on each host that takes backups. Each step touches a real host, a
real key or a real bucket, so do them deliberately, in order, per host: staging first,
production after the staging drill passes. Keep a copy of this list with your own hosts'
status next to your drill log.

- [ ] **Key pair** (once, on a trusted workstation, not on a host):
      `deploy/scripts/backup-keygen.sh --tool age --out ./otomo-backup-key`.
      Put `backup.age.key` offline (vault + second physical copy), delete the
      workstation copy. Keep `backup.age.pub`.
- [ ] **Install age** on the host (or in the container that runs the stack):
      `sudo apt install age rsync` (and `rclone` if using object storage).
- [ ] **Public key to the host:** copy `backup.age.pub` to
      `deploy/secrets/backup.age.pub` in the host's checkout.
- [ ] **Choose and configure the offsite target** (see `BACKUP.md`): a different disk,
      pool or machine from the one the stack runs on (`dir:` on a separate mount,
      `rsync:` to another host you control), or object storage (`rclone:<remote>:otomo`,
      configured with `rclone config` as the service user). Never the same pool.
- [ ] **Profile file** (once per host, shared with every other timer and hook):
      `sudo deploy/scripts/set-profile.sh staging` (`production` on a production host)
      writes `/etc/otomo/profile`. The profile is never put in the backup config below.
- [ ] **Config file** `/etc/otomo-backup.conf`, `0600 root:root`, backup settings only:
      ```
      OTOMO_BACKUP_OFFSITE=rclone:remote:otomo
      OTOMO_BACKUP_STATUS_DIR=/var/lib/otomo/textfile
      OTOMO_BACKUP_ALERT_WEBHOOK=https://...      # optional; secret
      ```
- [ ] **Status directory** for node_exporter:
      `sudo install -d -o <deploy user> -m 755 /var/lib/otomo/textfile`.
- [ ] **Deploy the compose change** (node_exporter reads the textfile directory)
      and the alert rules, then reload Prometheus.
- [ ] **Install the units.** They ship with a placeholder deploy account (`User=otomo`,
      checkout `/home/otomo/otomo`): change both to your host's before copying them.
      `sudo cp deploy/systemd/otomo-backup.service deploy/systemd/otomo-backup.timer deploy/systemd/otomo-backup-failed@.service /etc/systemd/system/`,
      `sudo systemctl daemon-reload`, `sudo systemctl enable --now otomo-backup.timer`,
      `systemctl list-timers otomo-backup.timer`.
- [ ] **Run one backup by hand** and look at it: `sudo systemctl start otomo-backup.service`,
      `journalctl -u otomo-backup.service -n 40`, confirm the archive is `.tar.gz.age`,
      the offsite copy exists, and `/var/lib/otomo/textfile/otomo_backup.prom` says
      `last_run_success 1`.
- [ ] **Prove the failure alert:** point `OTOMO_BACKUP_OFFSITE` at a bad target once
      (or `systemctl start otomo-backup-failed@otomo-backup.service`), see the crit
      journal line, the webhook message and `BackupFailed` on Prometheus; restore the config.
- [ ] **Drill into staging** (steps 3, 5 and 6 above, using the private key from
      its offline copy). Fill in your drill log, and record the real duration.
- [ ] **Production:** repeat the same list with `set-profile.sh production`; its first
      restore test is a `--target scratch` on staging or a workstation, never from
      the production profile.
