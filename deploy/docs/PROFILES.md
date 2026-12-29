# Build profiles

A build profile says which environment a stack or an artifact is for: dev, staging or
production. There are exactly three, they share nothing, and none is the default. The point
is that a staging artifact can never silently point at production: a missing profile, a
missing key or a stray host fails the build instead of falling back to something.

## What a profile is

`deploy/profiles/<name>.env`, one `KEY=value` per line, no secrets (secrets stay in the
generated, git-ignored `deploy/.env`). Every key is required:

| Key | Meaning |
| --- | --- |
| `OTOMO_ENVIRONMENT` | `dev`, `staging` or `production`; must equal the file name. |
| `OTOMO_PUBLIC_HOST` | The bare public hostname. Feeds the edge's server name and the Allocator's UDP address. |
| `OTOMO_PUBLIC_BASE_URL` | `https://<host>` (`http://` allowed only in dev); its host must be `OTOMO_PUBLIC_HOST`. |
| `OTOMO_PLAYER_CHANNEL` | `dev`, `staging` or `live`: the release channel players follow. |
| `OTOMO_CONFIG_CHANNEL` | `dev`, `staging` or `live`: the Config channel the Economy service follows, and the channel whose head release the Dashboard compares game servers with. |
| `OTOMO_REGISTRY` | The image registry. compose.yaml still hard-codes `127.0.0.1:5000/` in front of every image name (the stack's own registry service), so today this is informational and the orchestrator reads it. |
| `OTOMO_FORBIDDEN_HOSTS` | Comma list of the other environments' hostnames. `ci/scripts/profile-guard.sh` rejects any artifact that mentions one. |

Values may contain only `A-Za-z0-9._:/,@-`. A profile is parsed, never sourced.

The shipped staging and production profiles use example hosts (`staging.example.com` and
`play.example.com`): put your own hosts in them, and in each other's `OTOMO_FORBIDDEN_HOSTS`,
before the first deploy. The guard matches hosts as substrings, so one environment's host must
not contain another's (`test-profile.sh` checks this).

**Keeping real hosts out of a published tree.** A checkout can hold its own three profiles in
`internal/profiles/` at the top of the repository. When that directory exists `profile.sh`
reads it instead of `deploy/profiles/`, and `OTOMO_PROFILES_DIR` overrides both. The directory
is used whole (all three profiles), and `test-profile.sh` runs the same checks on it as on the
shipped ones.

## Using one

`OTOMO_PROFILE` must be set; there is no default:

```sh
OTOMO_PROFILE=dev        deploy/scripts/up.sh      # local development
OTOMO_PROFILE=staging    deploy/scripts/release.sh gateway
```

`up.sh`, `release.sh`, `provision-upgrade.sh`, `rotate-root-password.sh`,
`smoke-player-login.sh`, `backup.sh`, `test-backup.sh`, `docs/deploy-docs.sh` and `site/deploy-site.sh` all call `select_profile`
(`deploy/scripts/lib.sh`), which:

1. runs `deploy/scripts/profile.sh $OTOMO_PROFILE .rendered`, failing on an invalid name, a
   missing file, a missing or empty key, an unknown or duplicate key, or a bad value;
2. refuses if `deploy/.env` sets a profile-owned key (for example `OTOMO_PUBLIC_HOST`) to a
   different non-empty value, so a stale `.env` can neither override nor be overridden;
3. refuses if `deploy/.env` lacks an `OTOMO_*_TAG` that `compose.yaml` names;
4. points `$COMPOSE` at `--env-file .env --env-file .rendered/profile.env`.

`deploy/.rendered/` (git-ignored) holds:

- `profile.env`: the compose-consumable fragment (all seven keys).
- `env.json`: the admin UI runtime configuration, mounted read-only at
  `/admin/env.json` in the `admin-ui` container. Its `environment` uses the admin UI's
  vocabulary: production is `live`.

### Timers, hooks and cron

A caller with no interactive environment (the `otomo-backup` systemd timer, `deploy-docs.sh` and
`deploy-site.sh` run from a hook, cron) gets its profile from ONE persisted file: `/etc/otomo/profile`,
the single line `OTOMO_PROFILE=<name>`. Write it once per host with
`sudo deploy/scripts/set-profile.sh <dev|staging|production>`; `select_profile` reads it only when
`OTOMO_PROFILE` is unset in the environment (the variable wins). `OTOMO_PROFILE_FILE` moves the file.
If neither exists the script fails with a message naming the file and the fix, which for the
backup unit lands in `journalctl -u otomo-backup`. Nothing defaults to production or to any other
profile. The backup units read this file with `EnvironmentFile=` after `/etc/otomo-backup.conf`,
which holds only backup settings (offsite target, alert webhook, key paths; `deploy/docs/BACKUP.md`)
and must not name the profile; `restore.sh` reads the same file for its production guard.

Running `docker compose` by hand now needs the same two `--env-file` arguments (after
`select_profile`/`profile.sh` has rendered them) or the equivalent exports; Compose stops with
a "required" message otherwise.

`deploy/scripts/check-compose.sh` also requires `OTOMO_PROFILE` and verifies the rendering for
that profile (config channel, edge server name, the env.json mount, no forbidden host in the
rendered config). CI runs it for all three.

## No hidden defaults in compose.yaml

- Every image tag is `${OTOMO_<SVC>_TAG:?...}`; the old `:-local` fallback is gone. The value
  `local` still exists, but only as an explicit line in `deploy/.env.example` ("built on this
  host, never pushed"), which is what a dev host copies into `.env`. A production `.env` that
  says `local` is visible in the file and in `backup.sh`'s manifest rather than implied.
- `OTOMO_CONFIG_CHANNEL` used to default to `staging` and `OTOMO_PUBLIC_HOST` to empty or
  `localhost`; both are now required and come from the profile.
- `compose.smoke.yaml` only overrides one environment variable and names no image, so it was
  not affected. `ci/compose.yaml` is a separate file with its own tags and is untouched.
- See "Existing hosts: before the first deploy" below for what an older host must change.

## Existing hosts: before the first deploy

A host provisioned before profiles existed will refuse its first run until each of these is done:

- [ ] Name the host's profile: `sudo deploy/scripts/set-profile.sh <staging|production>` (needed by
      the backup timer and the docs/site hooks), and export `OTOMO_PROFILE` or rely on that file
      for manual runs of `up.sh` and `release.sh`.
- [ ] Add the six image tags compose used to default silently to `deploy/.env`:
      `OTOMO_ALLOCATOR_TAG`, `OTOMO_CHAT_TAG`, `OTOMO_EDGE_TAG`, `OTOMO_GAMEPLAY_PROXY_TAG`,
      `OTOMO_WIKI_DOCS_TAG`, `OTOMO_WIKI_SITE_TAG`. Use `local` or the SHA the running container
      uses (`docker ps --format '{{.Image}}'`). `select_profile` lists any that are missing.
- [ ] `OTOMO_PUBLIC_HOST` and `OTOMO_PUBLIC_BASE_URL` in `.env`, if set, must equal the profile's
      (its `OTOMO_PUBLIC_HOST` and `OTOMO_PUBLIC_BASE_URL`); a different value is
      refused. Easiest is to delete them from `.env`: the profile supplies them.
- [ ] `OTOMO_CONFIG_CHANNEL` is now required and comes from the profile. Economy used to follow
      `staging` when it was unset, on every host including production and dev; production now
      follows `live` and dev follows `dev`. Check that the `live` channel has a published
      release before the first production start, or Economy has nothing to load.
- [ ] Run `OTOMO_PROFILE=<name> deploy/scripts/profile.sh <name> /tmp/profile-check` and then
      `docker compose --env-file .env --env-file deploy/.rendered/profile.env config -q` once,
      before the deploy window.
- [ ] Manual `docker compose` calls (see the READMEs under `deploy/`) need the two `--env-file`
      arguments; prefer the scripts.

## The admin UI

`services/adminui` no longer has a default environment. `public/env.json` carries none, and
`loadEnvConfig` throws (the blocking start-up failure panel) when `environment` is missing,
empty or not one of `dev`, `staging`, `live`. The Vite dev server (`npm run dev` and mock
mode) is the one exception and reports `dev`.

## Keys nothing reads yet

`OTOMO_PLAYER_CHANNEL` and `OTOMO_REGISTRY` are required and validated but no script or compose
service consumes them today: the player channel is for the orchestrator (which release channel
players follow) and compose still hard-codes `127.0.0.1:5000/` in image names. They are in the
profile so the orchestrator and the guard share one source of truth; wire a consumer before
relying on either. `OTOMO_ENVIRONMENT` is read by the guard and `OTOMO_PUBLIC_BASE_URL` only
validated against the host.

## Adding or changing a profile

- New key: add it to `REQUIRED_KEYS` in `profile.sh`, to every profile file, and (if
  rendered) to the output section; extend `test-profile.sh`. Never give compose.yaml a default
  for it.
- New environment: add its name to the `case` in `profile.sh`, a `<name>.env`, and the loop in
  `check-compose` callers (`.github/workflows/ci.yml`, `ci/services/Jenkinsfile`); decide its
  `OTOMO_FORBIDDEN_HOSTS` and add the other profiles' lists to match.
- Changing a host: change it in its own profile and in every other profile's
  `OTOMO_FORBIDDEN_HOSTS`; `test-profile.sh` fails if they disagree.

## The guard

```sh
ci/scripts/profile-guard.sh staging rendered/env.json compose-config.txt image-env.txt dir/
```

Fails (exit 1, path and line, never the line's content) when a forbidden host appears or the
artifact claims another environment (`OTOMO_ENVIRONMENT=...`, or `"environment": "..."` in
env.json). Exit 2 is an unusable profile or empty scan. A line mentioning
`OTOMO_FORBIDDEN_HOSTS` is skipped, since a profile fragment names those hosts by design.
`.github/workflows/profiles.yml` runs the tests and the guard against rendered staging and
production output on pull requests.

## How the orchestrator uses this

The orchestrator (not part of this change) is expected to:

1. take the target environment as an explicit input and set `OTOMO_PROFILE` to it, never to a
   value inferred from the host it runs on;
2. run `profile.sh <name> <dir>` and treat a non-zero exit as a failed build;
3. build with `profile.env` as the env file, and ship `env.json` with the admin UI;
4. before publishing or promoting an image or bundle, dump what it contains (image env,
   `docker compose config`, rendered env.json, extracted strings) and run
   `profile-guard.sh <name> <dump>`; a non-zero exit blocks the promotion;
5. promote by rebuilding with the next profile, never by editing the artifact.
