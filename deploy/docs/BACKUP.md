# Backup and restore

What on this host cannot be rebuilt, how to capture it, and how to get it back.
Read this with `README.md`'s "Traps worth having written down": the archive
exists because most of what is on the host *can* be rebuilt, and the parts that
cannot are the parts nobody misses until they are gone.

Two things are irreplaceable:

- **The Postgres cluster.** Every row the deployment has ever written.
- **`deploy/secrets` and `deploy/.env`.** `deploy/` is generated on the host and
  never committed. A signing key that is lost invalidates every issued token; a
  device pepper that is replaced strands every device binding; the `.env` holds
  every password the stack runs with. Nothing in the repository reproduces any
  of it.

Everything else - the images in the registry, the Compose file, the service
configuration - is in Git and can be rebuilt from a commit. The archive records
which commit, so that it is obvious what to rebuild.

## What is in an archive

One gzipped tar, **encrypted as a whole**, `otomo-backup-<UTC timestamp>.tar.gz.age`
(or `.gpg` / `.enc`, see Encryption), with a `.sha256` sidecar beside it. Inside:

| Path | What it is | Why it is there |
|---|---|---|
| `databases/<name>.dump` | `pg_dump -Fc`, one per database | The rows, with each object's owner and ACL |
| `databases/globals.sql` | `pg_dumpall --globals-only` | Roles and their passwords. A per-database dump restores rows but not the role that owns them |
| `secrets/` | `deploy/secrets`, verbatim | The signing keys, the TOTP key, the root password, the service keys |
| `env/deploy.env` | `deploy/.env` | Every password the stack runs with |
| `MANIFEST.txt` | Timestamp, host, **profile**, Postgres version, git commit and branch, the `OTOMO_*_TAG` values, the encryption used, name and size of every file | A dump restores into a schema, and the schema is whatever the images at those tags ran their migrations for |
| `RESTORE.txt` | Pointer to `restore.sh` and the by-hand commands | So the archive explains itself |
| `SHA256SUMS` | Checksums of every file above | A restore proves the archive is intact before it overwrites anything |

The database list is **discovered** from the cluster (`pg_database` where
`not datistemplate and datallowconn`), not written down in the script. A
hardcoded list is wrong the first time a service is added, and wrong silently.
`BACKUP_DB_LIKE` can restrict it (tests only).

The nightly job is a logical dump **per Postgres database**: one `-Fc` file each,
so a single database can be restored without the others (`restore.sh --only`).

## Encryption

The archive holds the signing keys, the device pepper and every password, so it
is never stored or shipped in the clear. `backup.sh` encrypts the **whole**
archive and **refuses to run unencrypted** unless `--allow-unencrypted` is passed
(tests, development). Key material is read from files and never printed.

| Tool | Archive | Host holds | Used when |
|---|---|---|---|
| `age` (**preferred**) | `.tar.gz.age` | only the PUBLIC recipient key (`deploy/secrets/backup.age.pub`) | `age` is installed and the recipient file exists |
| `gpg` | `.tar.gz.gpg` | only the PUBLIC key (`deploy/secrets/backup.gpg.pub`) | no age, but gnupg (in a stock Debian) and the key file exist |
| `openssl enc -aes-256-cbc -pbkdf2` | `.tar.gz.enc` | the SYMMETRIC key (`deploy/secrets/backup.key`) | last resort: neither of the above is usable |

Why age: one small static tool (`apt install age` on Debian 12+/Ubuntu 22.04+),
no keyring, no trust database, authenticated encryption, and a recipient is one
line of text. The point of the public-key schemes is that **a stolen host, or a
stolen offsite copy, cannot be decrypted**: the private key is generated
elsewhere and kept offline. The openssl fallback cannot give that: the key has
to be on the host to encrypt unattended, so it only protects copies that *leave*
the host (a lost disk, a bucket leak), not a compromised host; and CBC is not
authenticated, so integrity rests on the `.sha256` sidecar and the checksums
inside. It exists so that no host is ever forced to choose between "no backup"
and "plaintext backup"; `backup.sh` warns on every run that uses it.

Generate the keys on a trusted workstation, never on the server:

```sh
deploy/scripts/backup-keygen.sh --tool age --out ./otomo-backup-key
```

It prints the public key, writes `backup.age.pub` (goes to the host as
`deploy/secrets/backup.age.pub`) and `backup.age.key` (**private, store
offline**: password-manager vault plus a second copy on USB or paper somewhere
else; not on any host that runs the stack, not in the repository). It refuses to
overwrite an existing key, because a regenerated key strands every archive made
for the old one. Losing the private key means losing every archive: **test the
stored copy** with `restore.sh --dry-run --key <stored copy>` before relying on it.
To rotate, generate a new pair, install the new public key, and keep the old
private key as long as any archive for it is retained (offsite keeps 30 days).

The public key is also inside every archive (it lives in `deploy/secrets`); that
is harmless.

## Where archives live, and for how long

```
~/otomo-backups/
  daily/   otomo-backup-20261026T151743Z.tar.gz.age          + .sha256
  weekly/  otomo-backup-20261026T151743Z-2026-W44.tar.gz.age + .sha256
  status/  otomo_backup.prom, last-failure.txt   (unless OTOMO_BACKUP_STATUS_DIR is set)
```

All directories are `0700`, archives `0600`. `BACKUP_DIR` (or `-d`) moves the root.

Local retention is a plain newest-first count over those two directories and
touches nothing else; archives of every format count together:

- **daily**: the newest 7 (`-n` / `KEEP_DAILY`).
- **weekly**: the first successful run of each ISO week is copied into `weekly/`
  and the newest 4 are kept (`-w` / `KEEP_WEEKLY`).
- **offsite**: the newest 30 archives (`OTOMO_BACKUP_OFFSITE_KEEP`), pruned only
  **after** a verified upload. Local archives are never deleted to make room or
  after an upload; only these retention counts delete anything.

The numbers are about how far back a mistake can be noticed, not about disk.

## Running it by hand

```sh
cd ~/otomo/deploy
export OTOMO_PROFILE=staging OTOMO_BACKUP_OFFSITE=none    # none = explicit, warned about
./scripts/backup.sh                 # into ~/otomo-backups, 7 daily / 4 weekly
./scripts/backup.sh -n 14 -w 8      # different retention for this run
./scripts/backup.sh -d /mnt/big     # a different root
```

`OTOMO_PROFILE` and `OTOMO_BACKUP_OFFSITE` have **no defaults** (a backup that
stays on the disk it protects must be a decision). When `OTOMO_PROFILE` is unset, the host's
`/etc/otomo/profile` (written by `deploy/scripts/set-profile.sh`) names it, as for every script. Every run takes a lock
(`.backup.lock`), refuses to start while another is running, and refuses to
overwrite an existing archive. The plaintext staging directory (it holds the
secrets) is removed on success **and** on failure.

Reading `deploy/secrets` needs root, because the directories are owned by the
uid the distroless services run as. The script uses `sudo -n` for the read and
keeps everything it writes owned by the invoking user; without passwordless sudo
it fails loudly rather than writing an archive with no keys in it.

## Offsite target

`OTOMO_BACKUP_OFFSITE` selects the target. After the encrypted archive is
complete it is uploaded (with its `.sha256`), **read back and compared by
sha256**, and only then is the run reported good.

| Value | Transport | Notes |
|---|---|---|
| `rclone:<remote>:<path>` | `rclone copyto`; verify by `rclone cat \| sha256sum` | **Preferred.** Object storage over HTTPS (S3, Backblaze B2, Cloudflare R2): reachable from the cloud VM (measured 2026-10-26). Configure the remote with `rclone config` as the service user |
| `rsync:user@host:<path>` | rsync over ssh, `.part` then rename; verify by `ssh sha256sum` | Any host with SSH. The legacy `BACKUP_REMOTE=user@host:/path` still works and is mapped to this, with a notice |
| `dir:<path>` | `cp`; verify by `sha256sum` | A directory on another filesystem: a mounted share, **another NAS dataset or pool**, or a test target |
| `none` | - | Explicit. Warned about on every run, and exported as `otomo_backup_offsite_enabled 0` (alert `BackupNoOffsiteCopy`) |

A failed upload, or a copy that does not match, **fails the run** (non-zero, an
alert) and **keeps the local archive**. The offsite path is restricted to plain
path characters because it is interpolated into a remote command. Offsite
retention deletes through the same credential; if the credential cannot delete
(a write-only bucket key, which is a good idea), pruning warns and the bucket's
own lifecycle rule does the expiry.

**Choosing the offsite for each host** (a host step: nothing in the repository configures it):

- **A host on a NAS or other ZFS storage** (for example the stack in a container on it).
  A copy on the same pool is not offsite. Use `dir:` onto a **different dataset on a
  different pool or disk** (bind-mounted into the container, for example at
  `/srv/otomo-offsite`), or `rsync:` to another of your hosts over ssh. Best is both: a
  second dataset for a fast restore, another host or object storage for a site loss.
- **A cloud or hosted VM.** It can usually reach object storage and public SSH hosts but
  not your LAN, so: `rclone:` to a bucket, or `rsync:` to a host with a public address. A
  machine on your LAN can instead *pull* from the VM (run `rsync` on that side), which
  keeps any credential for the LAN machine off the VM.
- Whichever is chosen, the archive is already encrypted to a key the offsite
  holder does not have, so the offsite operator can lose or leak it safely.

## Failure alert

Three signals, each independent so one broken path does not hide a failure:

1. **Journal.** Any failure prints `otomo-backup FAILED: <reason>` (stderr and
   `logger -p daemon.crit`); find it with `journalctl -t otomo-backup -p crit`.
2. **Systemd `OnFailure=`.** `otomo-backup.service` has
   `OnFailure=otomo-backup-failed@%n.service` which runs
   `deploy/scripts/backup-alert.sh`: a crit journal line, the status file marked
   failed, and, if `OTOMO_BACKUP_ALERT_WEBHOOK` is set in `/etc/otomo-backup.conf`
   (0600 root), a JSON POST (`{"text":...,"content":...}`, so Slack, Mattermost
   and Discord webhooks work). The URL is a credential: it is handed to curl on
   stdin and never logged. This path also covers a script that was killed (the
   45-minute `TimeoutStartSec`, an OOM kill) and so could not report itself.
3. **Prometheus.** `backup.sh` writes `otomo_backup.prom` (node_exporter textfile
   collector format) into `OTOMO_BACKUP_STATUS_DIR`; on the hosts that is
   `/var/lib/otomo/textfile`, which `deploy/compose.yaml` hands to node_exporter
   (`--collector.textfile.directory=/host/var/lib/otomo/textfile`). Rules in
   `deploy/observability/alerts.yml` (group `otomo-backup`, unit tests in
   `alerts_test.yml`):

   | Alert | Fires when | Severity |
   |---|---|---|
   | `BackupStale` | last success older than **26h** for 5m | critical |
   | `BackupFailed` | `otomo_backup_last_run_success == 0` for 1m | critical |
   | `BackupNoOffsiteCopy` | `otomo_backup_offsite_enabled == 0` for 1h | warning |
   | `BackupMetricsMissing` | the metric is absent for 2h (timer not installed, directory not mounted) | warning |

   The observability stack has no Alertmanager yet (see the header of
   `alerts.yml`), so these are visible on Prometheus' `/alerts` page; the webhook
   is what actually reaches a human until one exists.

   A failed run keeps the previous last-success timestamp, so `BackupStale`
   still counts from the last good archive. `last-failure.txt` in the status
   directory holds the latest reason (no secrets).

## Scheduling

`deploy/systemd/otomo-backup.timer` runs the service **daily at 03:00 local time
with `RandomizedDelaySec=45min`** (so between 03:00 and 03:45), `Persistent=true`
(a run missed while the host was down happens at the next boot) and
`AccuracySec=1min`. The service has `Nice=10`, idle IO class, and a 45-minute
timeout. The 26-hour `BackupStale` threshold is derived from this: a healthy
last success is never older than about 24h45m. If you change `OnCalendar`,
change that threshold with it.

```sh
# once per host: name its build profile (the units have no interactive environment)
sudo deploy/scripts/set-profile.sh production   # or staging / dev

sudo cp deploy/systemd/otomo-backup.service deploy/systemd/otomo-backup.timer \
        deploy/systemd/otomo-backup-failed@.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now otomo-backup.timer
systemctl list-timers otomo-backup.timer
journalctl -u otomo-backup.service -n 40
```

Configuration lives in `/etc/otomo-backup.conf` (documented at the top of
`otomo-backup.service`). Installing the timer on a host is a **host step**; the
checklist is in `RESTORE-RUNBOOK.md`.

The profile is NOT in that file: it comes from `/etc/otomo/profile`, written once per host by
`sudo deploy/scripts/set-profile.sh <dev|staging|production>` (`deploy/docs/PROFILES.md`), the same
file every other timer, hook and cron caller reads. The units read both files (`EnvironmentFile=`),
profile file last. Without `/etc/otomo/profile` (or `OTOMO_PROFILE` in the environment) the backup
refuses to run, `journalctl -u otomo-backup` shows "OTOMO_PROFILE is not set and /etc/otomo/profile
does not name one" and `OnFailure=` raises the alert; it never assumes a profile.

To run it now without waiting for the timer:

```sh
sudo systemctl start otomo-backup.service
```

## Restoring

`deploy/scripts/restore.sh` and the step-by-step runbook with a drill log template are
in **`RESTORE-RUNBOOK.md`**. In one line:

```sh
OTOMO_PROFILE=staging deploy/scripts/restore.sh <archive> --target scratch --key <private-key-file>
```

It verifies the `.sha256` sidecar, decrypts (private key supplied at run time),
verifies the inner `SHA256SUMS` and `pg_restore -l` of every dump, restores each
database into `restore_<name>` (or in place with `--target staging`), and runs
`verify-restore.sh`: row counts of the key tables plus a known player, login
session and match. **It refuses to run when `OTOMO_PROFILE` is production**
unless `--i-know-this-is-production` is passed, and `--target production` needs
both that flag and `OTOMO_PROFILE=production`.

Notes that cost time to rediscover:

- Objects are restored `--no-owner --no-privileges`; roles (`globals.sql`) are
  loaded only with `--with-roles`, because that overwrites role passwords in the
  target cluster.
- The archive is `pg_dump` 17 format. `MANIFEST.txt` names the server version;
  a restore into an older major is not supported by `pg_restore`.
- Keys and `.env` are copied back by hand, never by a script. A restore that
  silently replaced a signing key would invalidate every token in flight, and
  that is a decision rather than a step.

`deploy/scripts/test-backup.sh` compares an archive with a **live** cluster in a
throwaway Postgres container (needs Docker; for encrypted archives set
`RESTORE_KEY=<private key file>`). `deploy/scripts/test-backup-restore.sh` is the
self-contained end-to-end test that needs only a Postgres server.

## Tests

```sh
export PATH="$HOME/tools/pgsql/bin:$PATH"          # psql, pg_dump, pg_restore
PGHOST=127.0.0.1 PGPORT=54329 PGUSER=postgres sh deploy/scripts/test-backup-restore.sh
```

It creates `auth`, `session` and `matchmaker` from the real goose `Up` sections
in `services/*/migrations`, loads fake rows, and runs, with `--local-pg`: backup
(age, gpg and openssl) to an offsite directory and to a fake rclone remote,
restore into scratch databases, row-count comparison with the source, the
verification queries, retention, and the failure paths: wrong key, corrupted
archive, unencrypted refused, missing profile or offsite, offsite failure and
mismatch (non-zero plus a failed status file), a webhook that does not leak its
URL, and every production-guard refusal. It drops everything it created. The
age cases are skipped, and reported as skipped, when `age` is not installed.

## What is not covered

- **The registry and its images.** Rebuildable from the commit in
  `MANIFEST.txt`, at the tag in `.env`. Nothing prunes the registry, so old tags
  are still there.
- **Valkey.** It holds session state, not durable state. Losing it logs players
  out; they log back in.
- **Observability history.** Prometheus and Loki keep 72 hours of local data by
  design, and it is not the record of anything.
- **Wiki and site content**, if it lives in a separate checkout on the host. It
  is in Git and is rebuilt by `docs/deploy-docs.sh`.
- **Point-in-time recovery.** These are nightly logical dumps: the newest
  archive is up to 24 hours old, and no WAL is kept. Recovering from a mistake
  made this morning means accepting the loss of the morning, or adding
  archiving - a different design with a different disk cost.
- **Off-host copies**, while `OTOMO_BACKUP_OFFSITE=none`.
- **The private decryption key.** By design it is on no host; keeping it safe is the operator's job (see Encryption).
- **Anything not in `deploy/secrets` or `deploy/.env`.** A secret written
  somewhere else on the host by hand is not in the archive.
