# Releasing a service

`deploy/scripts/release.sh` moves one service onto a new image behind gates. Any failed gate
stops the release, marks the record failed, names the step, and exits non-zero.

```sh
OTOMO_PROFILE=staging deploy/scripts/release.sh <service> [tag] \
    [--no-auto-rollback] [--no-dump] [--rebuild] [--allow-dirty]
```

`<service>` is one of: auth, admin-auth, session, allocator, ops, matchmaker, chat, economy,
config, patch, gameplay-proxy, dashboard, gateway, gateway_dev. The old
`release.sh auth|gateway|gateway_dev [tag]` call is unchanged. The edge, admin UI, wiki sites and
game server have no `/readyz`; they are still deployed with `up.sh`.

`OTOMO_PROFILE` has no default. A missing profile, a floating tag (`latest`, `main`, `staging`,
...), an unknown service, or a `deploy/.env` without the service's `OTOMO_*_TAG` stops the script
before any step runs (nothing was attempted, so no record).

## The gates, in order

| Step | What it does | Fails when |
| --- | --- | --- |
| preflight | docker present, tag variable in `.env`, Postgres running | any is missing |
| previous | records the tag in `.env` and the digest of the image the container runs now | never (a first release has none) |
| image | `docker pull <registry>/otomo-<svc>:<tag>`; if absent, build and push (`--rebuild` forces). Reads the **digest** back | build or push fails; no digest; a build would not be commit `<tag>` (hex tag is not HEAD) or the tree is dirty |
| plan | goose version of the service database now; pending migrations of the new code with their compat header | Postgres cannot be asked |
| dump | `pg_dump -Fc` of **that** database, only if migrations are pending, to `deploy/release-dumps/<release_id>-<db>.dump` (file 0600, directory 0700) | the dump fails or is not a `PGDMP` archive |
| migrate | the service's `*-migrate` one-shot from the **new** image, **before** the new code runs; reads the goose version again | the one-shot fails; the version went down or is below the newest migration in the tag |
| activate | writes the tag to `deploy/.env`, `up -d --no-deps <svc>` | compose fails |
| ready | `/readyz` (:9090, via the probe container) of the service and every running service that `depends_on` it, `RELEASE_READY_TRIES` x 2 s (default 240 s: dependants such as economy re-sync with Config on a 60 s poll, so after a restart they need minutes, not seconds) | any stays non-2xx |
| smoke | `smoke-release.sh`: login, match, economy read | any check fails |
| record | one line appended to `deploy/releases.jsonl` | - |

`--no-deps` because the migration already ran; a plain `up` would recreate the `*-migrate`
container and anything it pulls in. `/readyz` for the gateway too (the old script gated it on
`/healthz`): a release has to be able to fail, and `/readyz` is what says its token domains loaded.

The dump is a per-database `pg_dump`, not `backup.sh`: `backup.sh` archives every database plus
secrets and rotates, which is right nightly and wrong as a per-release step. `backup.sh` remains the
host backup.

## Failure and automatic rollback

* **Before `activate`**: the running service is untouched and `.env` still names the old tag. If a
  migration partly ran, the dump from the `dump` step is the way back (ROLLBACK.md).
* **After `activate`** (ready or smoke failed): `rollback.sh --service S --to <previous tag>` runs
  automatically (`--no-auto-rollback` turns it off), so the data rule applies: if the migrations
  this release applied include one marked `breaking` (or without a header), the rollback is
  **refused**, the new code stays up, the record says `auto_rollback: refused`, and the operator
  follows ROLLBACK.md. A restore is never automatic. With no previous tag (first release) nothing
  is rolled back (`no_previous`).
* The failed release is still recorded: `status` is `rolled_back` if the automatic rollback
  succeeded, else `failed`.

## The release record

`deploy/releases.jsonl` (override: `OTOMO_RELEASE_RECORD`). Append-only JSON Lines, git-ignored,
one object per release or rollback, never rewritten. It holds versions, tags, digests, times, paths
and the operator's login. It never holds a password, token or `.env` value.

| Field | Meaning |
| --- | --- |
| `kind` | `release` or `rollback` |
| `release_id` | `<UTC time>-<service>-<tag>` (`...-rollback-<tag>` for rollbacks) |
| `time`, `profile`, `service`, `actor` | when, which profile, which service, who (`OTOMO_ACTOR` or `id -un`) |
| `git_sha` | HEAD of the checkout that ran the script |
| `image_tag`, `image_digest` | what was released (registry `sha256:` digest of the image) |
| `previous_tag`, `previous_digest` | what ran before (for a rollback: what was rolled back from) |
| `migration_version_before`, `migration_version_after` | highest applied goose version of the service database; `null` for a service without one |
| `migrations_applied` | `["<version>:<backward\|breaking\|unknown>", ...]` applied by this release |
| `dump_file` | the pre-release dump (release) or the dump restored (rollback) |
| `status` | `ok`, `failed`, `rolled_back` (release only), `refused` (rollback only) |
| `failed_step`, `auto_rollback` | which step failed; `none`, `ok`, `failed`, `refused`, `disabled`, `no_previous` |
| `trigger`, `for_release` | `manual` or `auto`; for an automatic rollback, the release it undid |
| `steps` | `[{"name","status","seconds"}, ...]` |

Reading it (no `jq` needed; with `jq`: `jq -c 'select(.service=="auth")' deploy/releases.jsonl`):

```sh
tail -n 1 deploy/releases.jsonl                                       # the latest
grep '"service":"auth"' deploy/releases.jsonl | grep '"status":"ok"' | tail -n 3
grep -o '"image_tag":"[^"]*","image_digest":"[^"]*"' deploy/releases.jsonl | tail -n 5
```

`rollback.sh --to <tag|release_id>` accepts only releases whose `status` is `ok`: they served
traffic and passed the smoke test.

## Migration compatibility header

Every `services/*/migrations/*.sql` starts with `-- otomo:compat backward` or
`-- otomo:compat breaking` (CI: `ci/scripts/check-migration-compat.sh`). Mark `backward` only if the
**previous** release's code still runs correctly on the schema after the migration (add a nullable
or defaulted column, a table, an index, a widened CHECK). Mark `breaking` for a drop, rename, type
change, a new NOT NULL or CHECK the old writer would violate, or rows the old reader cannot scan. An
optional `-- otomo:compat-note <why>` line may follow.

All existing migrations were read. Three are `breaking`: economy `00005_progress_counter_gauge`
(old code breaks `CHECK best >= value`), matchmaker `00003_match_descriptor` (old code activates a
match without a descriptor) and allocator `00005_match_allocation` (match allocations have NULL
`party_id`/`player_ids`, which older code cannot scan). The rest are `backward`. Economy `00009`
is `backward` on purpose: it carries no such CHECK precisely so the previous release can write.

## Smoke

`deploy/scripts/smoke-release.sh [--base-url URL] [--continue] [--min-free-servers N] [--no-enqueue]
[--skip-internal]`. One reserved player (`SMOKE_DEVICE_ID`), non-destructive. Each check prints
`PASS`/`FAIL` with its duration; the script stops at the first failure unless `--continue`.

1. `POST /auth/anonymous`, then `POST /me/init` and `GET /me`.
2. Matchmaker `/readyz` (internal :9090); then create a party of one, enqueue one ticket, cancel it,
   leave the party (also on failure).
3. Allocator `allocator_servers{state="free"}` >= `--min-free-servers` (default 1) from the
   allocator's `/metrics` (internal :9090). No edge route publishes it, so it is read from
   `otomo-net` with the same probe container as `/readyz`. On a stack with no registered game
   server pass `--min-free-servers 0` (or `SMOKE_MIN_FREE_SERVERS=0`).
4. `GET /api/player/economy/wallet`.

Base URL: `--base-url`, else `SMOKE_BASE_URL`, else the profile's `OTOMO_PUBLIC_BASE_URL`. On the
host, `SMOKE_BASE_URL=http://127.0.0.1:8080` tests the gateway without the tunnel. `release.sh` and
`rollback.sh` call it with no arguments, so set defaults through the environment. The enqueue puts
a real entry in the pool for about a second; set `SMOKE_ENQUEUE=0` where that is not acceptable.

**Pool and lobby settings.** The enqueue check queues in `SMOKE_MM_POOL` (default `duo`) with `SMOKE_MM_SETTINGS` (default `{}`), from the environment or `deploy/smoke.env` (see `smoke.env.example`). A pool with a lobby section needs matching settings, e.g. `{"expedition":"expedition_1"}`; without them the matchmaker answers `409 no_pool_for_settings`.

**Settling after a restart.** Right after a service restarts, the services that depend on it need a
moment: the matchmaker, for instance, reloads its rules from Patch/Config on a poll, and answers
`503 queue_unavailable` ("no matchmaking rules are loaded yet") until it has. A check that fails with
a *transient* signal (HTTP 502/503/504, no response, connection refused, `queue_unavailable`) is
retried for up to `--settle` seconds (default 180, `SMOKE_SETTLE_SECONDS`; `--settle 0` turns it off;
`SMOKE_RETRY_SLEEP` sets the pause between tries, default 3 s) and the PASS line says which attempt
passed. Any other failure, an HTTP 500, a missing field or a wrong status, is final at once, so a
real defect is never hidden by a retry. The first real release on the staging VM failed, and then
failed its own rollback, exactly because the gate had no settle time. The default of 180 s covers
two of the matchmaker's 60 s rules polls (`MATCHMAKER_RULES_POLL_INTERVAL`): if one poll lands inside
Patch's restart window and fails, the next one is a minute later. The party check starts by leaving
any party the reserved smoke player is still in, so an aborted earlier run, or an earlier attempt of
the same check while it settles, cannot make it fail with `409 already_in_party`.

## Tests

`sh deploy/scripts/test-release.sh` (fake `docker` and `curl`; no Docker needed) and
`sh ci/scripts/test-check-migration-compat.sh`; both run in `.github/workflows/profiles.yml`.

## Published images (a whole-stack release)

`release.sh` above moves one service on one host, from source. A tagged release ships the whole
stack as published images instead, for hosts that should not build at all
(docs/guide/install-a-release.md is the operator's page):

- Images are published from the public repository (`otomo-live/otomo`) only: every job in
  `.github/workflows/images.yml` is conditioned on `github.repository == 'otomo-live/otomo'`, so
  the same file in any other repository (including a private copy) runs nothing and a tag pushed
  there publishes nothing.
- Pushing a tag `vX.Y.Z` to the public repository runs `.github/workflows/images.yml`: every image compose builds, except
  the game server and `wiki-site` (operator content), for linux/amd64 and linux/arm64, pushed to
  `vars.OTOMO_IMAGE_NAMESPACE` (default `ghcr.io/otomo-live`) as `otomo-<name>`, with SBOM and
  max provenance attestations, each digest signed keylessly with cosign. It then writes
  `images.lock` (`<name>=<image>@sha256:<digest>`) and attaches it to the GitHub release of that
  tag if one exists, else leaves it as the run's `images-lock` artifact: create the release, then
  `gh release upload vX.Y.Z images.lock`. A `workflow_dispatch` run (in the public repository) is
  a dry run: both platforms build, nothing is pushed.
- `deploy/scripts/up.sh --version vX.Y.Z` installs it: fetches the lock (or `--lock FILE|URL`),
  verifies every signature against `https://github.com/<OTOMO_RELEASE_REPO>/.github/workflows/images.yml@refs/tags/vX.Y.Z`
  (refuses without cosign unless `--no-verify`), exports one `OTOMO_IMAGE_*` per image, pulls, and
  starts with `up -d --no-build`. `--dry-run` prints the plan and changes nothing.
- Without `--version` nothing changed: every `image:` is `${OTOMO_IMAGE_<NAME>:-<the local tag>}`
  and the variables are unset, so `up.sh`, `release.sh` and `rollback.sh` build and tag exactly as
  before. Do not put `OTOMO_IMAGE_*` in `.env`.
- CI: `ci/scripts/check-image-vars.py` (compose-invariants) keeps every built image on a variable
  and the workflow's matrix equal to compose's images and build contexts;
  `deploy/scripts/test-up-version.sh` (profiles.yml) tests the install path with fake docker and
  cosign.
- The Go, admin UI and wiki build stages run on the build platform (`FROM --platform=$BUILDPLATFORM`,
  `GOARCH=$TARGETARCH`), so arm64 images need no emulated compiler; an amd64 build is unchanged.

## Game client downloads

A game's own client releases are not this script's job. What otomo provides for them:

- `wiki-site` mounts `SITE_DOWNLOADS_DIR` read-only at `/downloads`; the landing site's
  `/download/` page reads `/downloads/latest.json`. How a game's CI writes there (a forced SSH
  command, a sync job) is up to the deployment; keep its write access to that one directory.
- Content packs and the update gate go through Config's normal admin API (`packs`, releases,
  `channels/{ch}/client_update`), so they roll back with the release like everything else.
