# telemetry

The telemetry and crash-reporting service: how a client is doing (session health, frame times, load times,
latency, loss, by client version, OS and GPU vendor) and what is crashing (grouped, counted, triaged).

Source of truth: `design/36-telemetry-and-crash-reporting.md`. The guide for operators is
`docs/guide/telemetry.md`; this README is for people changing the service.

It is **optional**. Nothing here runs unless the compose profile `telemetry` is on, and the SDK sends
nothing until the game turns consent on.

## The one idea

**The client is hostile and the data is personal.** Everything a client sends is validated, bounded and
scrubbed before it is stored, stored as text and shown as text, and kept only for a bounded time. The
service knows no event name (design/29: it takes an operator's allow-list), no client address (nothing
reads one) and no player id (only an HMAC of it).

## Shape

| | |
|---|---|
| Listeners | public `:8080` (player and staff routes, behind the gateways), metrics `:9090` (`/healthz`, `/readyz`, `/metrics`, pprof), and the optional internal `:8081` (`TELEMETRY_INTERNAL_ADDR`, the subject routes) |
| One service key, optional | `telemetry_session.key` (`TELEMETRY_PRIVACY_KEY_PATH`), presented by Session's privacy orchestrator on the internal listener; nothing else calls the service but a client (through `gateway`) and staff (through `gateway_dev`) |
| State | Postgres (its own database and role), Valkey database 4 (per-player counters only), one volume (crash logs) |
| Memory | container limit **64 MB**, `GOMEMLIMIT` 40 MiB; see "Cost" |
| Commands | `serve` (default), `migrate` |

```
internal/
  api/          route table, player and staff handlers, COM-5 errors
  auth/         player and staff token verification (copied from economy, as every service copies it)
  config/       environment, with bounds on every limit
  fingerprint/  stack-frame normalisation and the crash fingerprint
  ingest/       batch and crash-report validation; the only way client JSON becomes a value
  jwksfile/     the exported key set, re-read when it changes
  limiter/      per-player rate limit and daily quota (Valkey, Lua, fail closed)
  logstore/     crash logs as files on the service volume, with a byte cap
  metrics/      Prometheus collectors, closed label sets only
  schema/       the operator's allow-list of gameplay events
  scrub/        PII scrubbing (paths, e-mail, IPs, tokens) and control-character handling
  server/       listeners, guards, middleware
  servicekey/   the internal listener's one key (telemetry_session.key)
  store/        every SQL statement; retention and partition management
  sweep/        the retention job
  upload/       the multipart upload helper (hard caps, SHA-256 check, no temp files)
  version/      client-version comparison for the regression rule
migrations/     goose, embedded
```

Per-service copies instead of a shared module: `auth`, `jwksfile` and the multipart helper are copied
into this service (`services/auth/README.md`, "Scope"); a change to economy's verifier or Patch's recording
upload cannot change what this service accepts.

## Routes

Player (token from Auth, `iss https://auth.otomo.internal`, `aud otomo:player`):

| route | gateway class | |
|---|---|---|
| `POST /api/player/telemetry/batch` | `telemetry.write` | session start / end summaries and allow-listed gameplay events, JSON, 64 KiB, 50 events |
| `POST /api/player/telemetry/crash` | `diagnostics.upload` | multipart: `report` (JSON, 64 KiB), optional `sha256` and `log` (256 KiB) |

Staff (token from admin-auth, `aud otomo:staff`): `viewer` reads, `live_ops` triages. The table is
`internal/api/routes.go`; the wire contract and error codes are `design/36`.

Everything in a response that came from a client carries `"text_encoding": "plain"`. **A staff UI must
render those strings as text** (`{{ x }}` in Vue, never `v-html`; never into Markdown or an interpreted
attribute). The log download is `text/plain` with `Content-Disposition: attachment` and `nosniff`.

## Data and retention

See the table in `design/36`. The sweep (`internal/sweep`) runs on start and every `TELEMETRY_SWEEP_INTERVAL`:
creates the next monthly session partitions, drops expired ones whole, deletes expired rows, removes log
files whose events are gone and files no row references, and, over the volume cap, evicts the oldest logs
(keeping their reports). Every step is a metric; a failing step does not stop the others. Each half of a
pass takes its advisory lock without waiting, and a copy that does not get it skips that half (see
"Several copies" below).

| table | what | retention (env, default) |
|---|---|---|
| `client_session` | one client run under the player's HMAC: version, OS bucket, GPU vendor, device hash, locale, frame and load timings | `TELEMETRY_SESSION_RETENTION_DAYS`, 90 |
| `device_profile` | a hardware profile, keyed by its own hash, shared by every player with that hardware | `TELEMETRY_DEVICE_RETENTION_DAYS`, 365 since last seen |
| `crash_event` and its log file | one scrubbed crash report under the player's HMAC | `TELEMETRY_CRASH_EVENT_RETENTION_DAYS`, 60 |
| `crash_regression_vote` | which players' reports count toward reopening a group | with its crash group |
| `crash_group`, `crash_group_dim`, `crash_audit` | counters and staff triage; no player key | `TELEMETRY_CRASH_GROUP_RETENTION_DAYS`, 365 since last seen |
| `*_daily` rollups | counts per day; no player key | `TELEMETRY_ROLLUP_RETENTION_DAYS`, 730 |

## Export and erase one player

Session's privacy orchestrator (design/41-player-data-rights.md) calls the internal listener with
`telemetry_session.key`. The listener runs only when `TELEMETRY_INTERNAL_ADDR` and
`TELEMETRY_PRIVACY_KEY_PATH` are both set (they are refused one without the other); a key path whose file
does not exist yet leaves it off with a warning.

```
GET    /internal/telemetry/subjects/{player_id}    every row filed under the player, newest first
DELETE /internal/telemetry/subjects/{player_id}    erase them; idempotent
```

The service computes the player's HMAC itself; the player id never reaches the database. The export
carries `client_sessions`, the `device_profiles` those sessions ran on, `crash_events` (the scrubbed
reports), up to 20 `crash_logs` inline, and `crash_regression_votes`. **Erase rule: delete** the player's
sessions, crash events with their log files, and regression votes, in one transaction. Hardware profiles,
crash groups and the daily rollups are counters with no player key and are kept: once the sessions are gone,
nothing links them to the player.

Several copies (design/38-replica-audit.md). The database half of a pass (partitions, row retention) runs
on one copy at a time, under an advisory lock (`store.SweepLockKey`); partition drops also take the
partition lock and use `DROP TABLE IF EXISTS`, so a copy of the previous release dropping at the same time
does not make either fail. The file half runs once per log volume, under a lock keyed by the volume's id.
That id is a random UUID in `volume-id` at the root of `TELEMETRY_LOG_ROOT`, written by the first copy to
open the volume and stored with each log's row (`crash_event.log_volume`). A copy evicts only its own
volume's logs and marks a log removed only once its file is gone there; the orphan sweep deletes a file only
when no row claims it any more and it is older than an hour (an upload whose row is not committed yet keeps
its file); rows from before the column existed are adopted by the volume that holds their file.

**One log volume shared by every copy is the supported shape.** With a volume per copy nothing is lost or
wrongly evicted, but a log can only be downloaded through a copy that mounts its volume (others answer 404),
and each volume has its own cap. Do not delete `volume-id`: a new id leaves the logs already stored under the
old one to retention alone.

## Security notes

* Strict decoding: the body must be one JSON object, at most 6 levels deep (checked by scanning, before
  `encoding/json` sees it), at most the byte cap; unknown fields are ignored on player routes (a newer SDK
  must work) and refused on staff bodies. A control character in a single-line field refuses that event
  (batch) or the report (crash).
* No decompression anywhere: `Content-Encoding` other than identity is `415`, and the upload helper refuses
  encoded parts. There is nothing to bomb.
* Parameterised SQL only. Where a query's shape varies (the crash list), it is built from fixed fragments
  in `internal/store/admin.go` and every value is a bound parameter; sort column and direction come from
  fixed sets. Partition DDL takes its identifier and bounds from the clock and quotes the identifier.
* Files: the only path component that reaches the filesystem is a UUID the service generated; a staff
  route parses it as a UUID before use. Uploads are read into bounded buffers and written by temp-file-and-rename
  inside the service volume only.
* The player id is `HMAC-SHA256(key, id)` truncated to 128 bits; the key is a file the operator owns.
  Valkey keys use the HMAC too.
* The rate limiter fails closed (503 with `Retry-After`) if Valkey is down. A batch is charged one request unit
  *before* its body is read (a rejected batch costs what an accepted one does), its events afterwards; crash
  uploads are charged per player and against one global budget; one player has one crash upload in flight; batches
  and uploads have slot counts; and every body has a short read deadline of its own (a trickling client holds
  nothing for long).
* A client's version is a claim. A version not shaped like a release, or newer than `TELEMETRY_NEWEST_VERSION`, is
  stored as `unknown` (crashes) or `other` (sessions) and cannot move a group's last version or reopen it, and
  a resolved group reopens only after `TELEMETRY_REGRESSION_MIN_PLAYERS` distinct players report a qualifying
  version. The release manifest is the right authority and is not wired in yet; the operator names the newest release.
* What anonymous accounts can crowd out is bounded: one player holds at most 3 events per group, the oldest 5 are
  never trimmed, a group keeps at most 10 logs, the log volume is evicted (oldest first) at 90% so a new log is
  always accepted, and the daily rollup holds at most 1000 distinct keys per day (the rest count as `other`).
* `:9090` serves pprof, `/metrics`, `/healthz` and `/readyz` with no authentication, exactly as every other
  service does. It is on `otomo-net` only and no gateway routes to it; do not publish it.
* Scrubbing is regex-based, deliberately conservative (privacy over precision), idempotent, and linear time
  (Go's RE2). It is not perfect: a user name that is also an ordinary word in a message is not found. The
  guide says so.

## Cost

Measured in-process on the development machine (a Go test driving the real handlers, not a container's
RSS) and estimated for a small host; see `docs/guide/telemetry.md`.

* **RAM**: container limit **64 MB**, `GOMEMLIMIT` 40 MiB. Idle, the Go heap is about 3 MB and the runtime's
  total about 13 MB; add the pgx pool, the Valkey client and the key set, and an idle container sits around
  20 to 30 MB. A crash upload is the expensive request: scrubbing a full 256 KiB log allocates about 6 MB
  in passing. At most `TELEMETRY_MAX_CONCURRENT_UPLOADS` (4) are processed at once and the rest get
  `503 busy`; with 16 clients uploading maximum-size reports at the same moment the measured peak heap was
  about 21 MB. Without that cap the same burst peaked at 69 MB, which is why it exists.
* **Disk**: the log volume is capped (512 MiB default; `TELEMETRY_LOG_MAX_MB`). Postgres: one session row
  is about 250 bytes plus indexes, so 1 million sessions in the 90-day window is on the order of 400 MB with
  both indexes; the daily rollups and crash groups are tiny. Lower `TELEMETRY_SESSION_RETENTION_DAYS` to shrink it.
* **CPU**: one batch is one transaction with 1 to 6 small statements. A 256 KiB log scrubs in tens of milliseconds.

## Testing

```sh
gofmt -l .        # prints nothing
go vet ./...
go test ./...     # the Postgres tests skip without TELEMETRY_TEST_DATABASE_URL
```

`ci/compose.yaml` sets the variable for CI; locally point it at a database you do not mind losing (the tests
migrate it and truncate its tables). The handler tests do not need Valkey: the limiter has an in-memory
implementation with the same semantics. The Lua script and key layout are tested against a real server when
`TELEMETRY_TEST_VALKEY_URL` is set (CI sets it); that test was also run against an in-process Lua emulator
while it was written, which is how the "keys must share a hash slot" requirement was found.

## What is not here

* Configuring the event allow-list from Config instead of a mounted file (design/29's "policy as data",
  second mechanism). The file is closed by default and validated as strictly as the traffic.
* An admin UI. The designer's screens are listed below.
* Symbolication or source-code lookup, alert rules, e-mail or chat notification, issue-tracker links.
* Release automation (`deploy/scripts/release.sh` does not know this service), and reading the newest release from
  the Patch/Config manifest instead of `TELEMETRY_NEWEST_VERSION`.

## UI notes (for the admin UI designer)

Base path `/api/admin/telemetry`, through `gateway_dev`, staff token. Rendering rule for every screen:
**client strings are text**. Objects carrying them say `"text_encoding": "plain"`.

| screen | endpoints | notes |
|---|---|---|
| **Crashes** (list) | `GET /crashes?status=open\|resolved\|ignored\|regressed&version=1.4.2&sort=count\|last_seen\|first_seen&order=asc\|desc&limit=50&offset=0` | `{groups:[{id, type, title, kind, count, first_seen, last_seen, first_version, last_version, status, regressed, regression_count, resolved_in_version, ...}], total, limit, offset}`. Tabs for the four statuses; a regression badge; a version filter fed from the overview's versions. |
| **Crash detail** | `GET /crashes/{id}` | `{group, events:[{id, received_at, client_version, os, gpu, report, log_stored, log_bytes}], breakdown:[{dim: os\|gpu\|version, value, count}], daily:[{day, count}], audit:[{at, actor, action, detail}]}`. `report` is JSON text: `type`, `message`, `frames[]`, `breadcrumbs[]`; render frames in a monospace list, never as HTML. |
| triage actions | `POST /crashes/{id}/resolve` body `{"fixed_in":"1.4.3"}` (optional; empty body means "as of the last version seen"), `POST /crashes/{id}/ignore`, `POST /crashes/{id}/reopen` | `live_ops`. Each returns the updated group. Show who did it from `audit`. Explain regression: resolving with a fix version reopens the group on a report from that version or newer; without one, on a strictly newer version. |
| **Log download** | `GET /crashes/{id}/events/{event_id}/log` | `text/plain` attachment; offer as a download link, not an inline view. `404` when `log_stored` is false. |
| **Client health** | `GET /overview?days=30` | rows are sums and counts per day x version x os x gpu_vendor; compute means as `sum / n` (`frame_p95_sum / frame_n`, `boot_ms_sum / boot_n`, `loss_pct_sum / loss_n`, `hitch_sum / sessions_ended`) and crash rate as `crashes / sessions`. Percentiles are the mean of each session's percentile, say so in a tooltip. |
| **Gameplay events** | `GET /events?days=30` | rows with no `prop` are daily counts; with `prop` and `value`, an enum/bool breakdown; with `n/sum/min/max`, a numeric prop. |
| privacy and retention panel | none | static text from the guide: what is kept, for how long, that the player is stored as an HMAC. |

Errors are COM-5. A `viewer` token gets `403 insufficient_role` on the three triage routes; hide the buttons
for viewers.
