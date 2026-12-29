# Rolling back

`deploy/scripts/rollback.sh` re-points one service at a previous image tag, waits for readiness,
runs the smoke test, and appends a rollback record to `deploy/releases.jsonl`.

```sh
OTOMO_PROFILE=staging deploy/scripts/rollback.sh --service auth --to <tag|release_id>
```

* `--to` is a tag or a `release_id` of a release with `status: ok` in the release record
  (RELEASE.md). The image is pulled by tag and its digest must equal the recorded one; a tag that
  was re-pushed to other bytes is refused.
* Exit 0 only if the previous tag came up ready **and** the smoke test passed. Otherwise exit 1 and
  the record names the failed step. Exit 3 means refused by the data rule (below).
* A tag with no record is accepted only with `--target-version N`, your assertion of the goose
  version that tag ran on: without it the data rule cannot be checked.

## The data rollback rule

Migrations follow **expand / contract**. A release may only *expand* the schema (add; never remove
or tighten what the previous release uses). Removal happens in a *later* release, once the release
that stopped using the thing is live and is no longer a rollback target.

A tag rollback does not touch the database. Therefore:

1. **Allowed** only if every migration applied since the target release is
   `-- otomo:compat backward`, i.e. the old code runs on the new schema. `rollback.sh` reads the
   headers of the migrations with a version above the target's `migration_version_after` up to the
   live goose version.
2. **Refused** (exit 3, nothing changed, refusal recorded) if any of them is `breaking`, has no
   header, or its file is missing. The message lists them.
3. Then the only way back is to **restore the pre-release dump** (taken by `release.sh` before it
   migrated: `deploy/release-dumps/<release_id>-<db>.dump`) in a **maintenance window**:
   * every row the service wrote after the dump is **lost**;
   * announce and enable maintenance (admin UI) so nobody writes during it;
   * `rollback.sh --service S --to <tag> --data-restore <dump> --confirm-maintenance` stops the
     service, runs `pg_restore --clean --if-exists --single-transaction` into the service database
     (one transaction: a failed restore leaves it unchanged), checks that goose reports exactly the
     target's version, starts the old tag, waits for readiness and runs the smoke test;
   * `--data-restore` is rejected when nothing is breaking: do not destroy data you need not;
   * it covers one database. Other services' databases are not restored; a change spanning
     services needs one dump and one restore per service in the same window.
4. With no dump (`--no-dump`, or a migration that failed before one existed) use the
   `deploy/scripts/backup.sh` archives; each contains RESTORE.txt with the commands.

An automatic rollback after a failed release obeys the same rule. When it is refused the new code
stays up and the operator decides; a restore is never automatic.

## Staging rollback test (owner runs this on the staging host)

Goal: prove the previous tag serves traffic and the smoke test passes after a rollback. Assumes the
host checkout is on the branch under test, `deploy/.env` exists and the stack is up
(`OTOMO_PROFILE=staging deploy/scripts/up.sh`). First, anywhere: `sh deploy/scripts/test-release.sh`
prints `test-release: all passed`.

```sh
cd ~/otomo/deploy
export OTOMO_PROFILE=staging
export SMOKE_BASE_URL=http://127.0.0.1:8080   # gateway on the host; unset to go through the tunnel
export SMOKE_MIN_FREE_SERVERS=0               # only if staging has no registered game server

# 0. Baseline: smoke passes before anything changes.
sh scripts/smoke-release.sh
#    expect 7 PASS lines, then: smoke-release: 7 passed, 0 failed

# 1. Release A: a service without migrations first (the clean case).
SHA_A=$(git rev-parse --short HEAD)
sh scripts/release.sh gateway "$SHA_A"
#    expect: RELEASED gateway <SHA_A> digest sha256:... goose n/a

# 2. Release B: an explicit second tag (re-tag the same tree; --rebuild forces a new image).
sh scripts/release.sh gateway 0.0.1-rbtest --rebuild
#    expect: RELEASED gateway 0.0.1-rbtest ...

# 3. Roll back to A by tag.
sh scripts/rollback.sh --service gateway --to "$SHA_A"
#    expect: "ok      gateway readiness (/readyz)", 7 PASS lines,
#            "ROLLED BACK gateway <SHA_A> (sha256:...); ready and smoke passed", exit 0
grep '^OTOMO_GATEWAY_TAG=' .env      # = SHA_A
docker inspect --format '{{.Config.Image}}' \
  "$(docker compose --env-file .env --env-file .rendered/profile.env -f compose.yaml ps -q gateway)"
#    expect: 127.0.0.1:5000/otomo-gateway:<SHA_A>
tail -n 3 releases.jsonl             # release A ok, release B ok, rollback ok with image_tag A

# 4. A service whose release applies a backward migration (the allowed path), e.g. economy,
#    when the new tag carries one:
sh scripts/release.sh economy <new tag>
sh scripts/rollback.sh --service economy --to <previous tag>
#    expect: "every migration since the target is backward-compatible", exit 0

# 5. The refusal (changes nothing): after a release that applied a breaking migration
#    (economy 00005, matchmaker 00003 and allocator 00005 are marked breaking):
sh scripts/rollback.sh --service matchmaker --to <tag before that migration>
#    expect: ROLLBACK REFUSED ... <version>:breaking, exit 3, service still on its tag

# 6. Automatic rollback: release a tag whose service cannot become ready.
sh scripts/release.sh gateway <broken tag>
#    expect: RELEASE FAILED at step 'ready', "rolling back gateway to ...", exit 1,
#            last two records: kind rollback status ok (trigger auto); kind release status rolled_back
```

Pass criteria: steps 0 to 4 exit 0 with PASS lines; step 5 exits 3; step 6 exits 1 and leaves the
previous tag serving (`rollback ... ready and smoke passed`).

### Results

| Date | Host | Step | Result |
|---|---|---|---|
| 2026-11-07 | school VM, staging | 0 baseline smoke | 7 passed, 0 failed |
| 2026-11-07 | school VM, staging | 2 release gateway `0.0.1-rbtest` (`--rebuild`, from f4a35fb) | RELEASED, smoke 7/7 |
| 2026-11-07 | school VM, staging | 3 rollback gateway to `4dce48b` by tag | exit 0, ready, smoke 7/7; `.env` and the running container both on `4dce48b`, digest equal to the recorded `sha256:6aa61db5…` |
| 2026-11-07 | school VM, staging | 4 rollback allocator `4dce48b` (v7) to `5fc3e87` (v6) over backward migration 00007 | "every migration since the target is backward-compatible", exit 0, smoke 7/7; then returned to `4dce48b` the same way, exit 0 |
| 2026-11-07 | school VM, staging | 5 matchmaker to an untracked tag with `--target-version 2` (below breaking 00003) | ROLLBACK REFUSED `3:breaking`, record `status=refused`; matchmaker not restarted, still on `4dce48b` |
| 2026-11-07 | school VM, staging | 6 automatic rollback | Not run on the host (needs a deliberately broken image). Covered by `test-release.sh`: readiness failure, smoke failure and breaking-migration veto cases all pass |

`test-release.sh` on the VM: all passed, after fixing the missing-profile check to ignore the
host's `/etc/otomo/profile`. Rehearse `--data-restore` only on a
disposable database: release a service with a `breaking` migration, note `dump_file` in its
record, run `rollback.sh --service S --to <tag> --data-restore <dump_file> --confirm-maintenance`,
and expect the goose version in the new record's `migration_version_after` to equal the target's.
