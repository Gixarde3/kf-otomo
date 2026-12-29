# ops

The ops gate service: it owns the maintenance state, caches each channel's update gate,
owns the update gate an operator states directly, and serves all three to the enforcers
(gateway, auth, session) as one snapshot.

Design: `design/25-ops-gates.md`. This service (OG-1, OG-4) is the service,
its schema and the snapshot. The admin API and preview, maintenance writes and audit, the
update-cache reconciler and Patch's client routes, and every enforcer were built on top of it;
see the sections below.

## Running it

```sh
export OPS_DATABASE_URL='postgres://ops_rw:pw@localhost:5432/ops?sslmode=disable'
export OPS_SERVICE_KEY_PATHS='gateway=./ops_gateway.key,auth=./ops_auth.key,session=./ops_session.key'

go run . migrate     # create the schema; a second run is a no-op
go run . serve       # or just: go run .
```

`serve` exits 1 at start-up when the configuration is wrong, a key file is missing or
short, Postgres does not answer, or the first snapshot cannot be built (which is what a
database that was never migrated looks like).

## Listeners

| Env | Default | Serves |
|---|---|---|
| `OPS_LISTEN_ADDR` | `:8080` | Nothing in M2: every path is a COM-5 `404` |
| `OPS_INTERNAL_ADDR` | `:8081` | `GET /internal/ops/snapshot` and the admin API, behind keys. `internal/api/routes.go` is the table and [`openapi/admin-ops.yaml`](openapi/admin-ops.yaml) describes every route with the roles it admits |
| `OPS_METRICS_ADDR` | `:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/` |

None is published. The container sits on `otomo-net` only, and the one route to it is
`gateway_dev`'s `/api/admin/ops/` prefix, which forwards to the internal listener
(`deploy/scripts/check-compose.sh` asserts both). The snapshot's callers are the
enforcers, which reach it on `otomo-net` directly.

## The snapshot

`GET /internal/ops/snapshot` with `Authorization: Bearer <key>`:

- No key, a malformed key or an unknown key is `401 unauthorized`. A genuine key of a
  role the snapshot does not admit is `403 forbidden`. The roles admitted are `gateway`,
  `auth` and `session`, one key file each (`ops_gateway.key`, `ops_auth.key`,
  `ops_session.key`), compared in constant time against every configured key.
- `200` is the body in 02-ops-gates §6, with `ETag: "<revision>"` and
  `Cache-Control: no-cache`. A matching `If-None-Match` is `304` with no body and the same
  two headers. `server_time` is UTC.
- `503 unavailable` only before the first snapshot has been built.

The snapshot is read from Postgres in one repeatable-read transaction every 5 s and
served from memory, so a request never waits on the database. A failed rebuild keeps the
last good snapshot; `ops_snapshot_age_seconds` shows how old it is. The same rows always
give the same bytes, so an equal revision means an identical policy; only `server_time`
differs between two responses.

### Revision

One sequence, `ops_snapshot_revision`, numbers every domain. The maintenance row, every
`ops_update_cache` row and the `ops_update_gate` document carry the revision of their last
write, and the snapshot's top-level `revision` is the greatest of them. This amends §16, which seeded the
maintenance row with a literal `1` from a sequence that also starts at 1: the seed now
takes `nextval`, so no revision is ever handed out twice (decision G5).

An enforcer refuses a snapshot whose revision is below the one it holds, so a revision
must never be handed out at or below one anything has already seen. The sequence alone
does not guarantee that: a row written by hand, or a database restored behind its
enforcers, can carry a revision the sequence has not reached, and an enforcer can hold a
revision from a row that has since been overwritten. Every write that takes a revision
(the maintenance record, the update gate, an update cache row) therefore takes the
greater of `nextval` and one past the floor - the highest revision in those three tables
and in `ops_enforcer_seen.held_revision` - and moves the sequence there, under a
transaction-scoped advisory lock so two writers never take the same number. At start ops
moves a sequence that is behind past the floor and logs a WARN naming both numbers. The
snapshot's top-level `revision` stays the greatest row revision, so it is always the
latest write's.

An enforcer that still holds more than the snapshot (it fetched a revision ops no longer
stores, and nothing has been saved since) is marked `ahead` in the status route, makes
`applied` false with `enforcers_ahead`, is logged once as an ERROR per change, and is
counted in `ops_enforcers_ahead`, which the `OpsEnforcerAhead` alert watches. Saving the
maintenance record or the update gate again recovers it: the save's revision is above
what every enforcer holds.

### A channel with no cached gate

The reconciler below writes `ops_update_cache`. Until a channel has a release, a fresh
deployment's snapshot has `"update":{"channels":{}}`. **A channel that is absent from
`update.channels` means "no gate", exactly like `client_update: null`**: an enforcer
allows every build on that channel. That keeps the feature additive: no channel is gated
until a release carries a block and the reconciler has cached it (decision G6).

### The update reconciler

Ops keeps each channel's cached policy equal to what Patch has loaded, from
`GET /internal/patch/client/{channel}` with `patch_ops.key` (02-ops-gates §12).

- **A watch per channel** long-polls Patch and hears of a release as soon as Patch loads it.
  `config_release` is a notification on Config's database, and ops may not connect there
  (R43, COM-6), so it reaches ops through Patch. A row written this way has `source=notify`.
- **A poll every `OPS_RECONCILE_INTERVAL`** compares every channel again and corrects a
  mismatch with `source=poll`. A mismatch that outlives a two-second grace is a release the watch
  missed, and it counts in `ops_update_cache_drift_total{channel,source}`.
- **A failed fetch changes nothing.** The row stays, so a Patch outage cannot reopen a closed
  gate. It counts in `ops_update_fetch_errors_total{channel,reason}`, the watch backs off from 1 s
  to `OPS_RETRY_BACKOFF_MAX`, and `ops_update_cache_age_seconds{channel}` climbs.

An unchanged policy writes nothing, so the revision moves only when the policy does (R6). A
rollback brings back an earlier release id, so the id is compared for equality, never order.
With `OPS_PATCH_KEY_PATH` unset the reconciler is off and the cache keeps what it holds.

With several copies of ops, one reconciles at a time: the copy holding the advisory lock
`store.ReconcileLockKey` ("opsrecon") in ops' database runs the watches and the poll, and the
others try for the lock every `OPS_RECONCILE_INTERVAL`. Each term starts from the cache rows,
so a copy taking over compares against what the previous holder wrote, not against what it
held itself, and a copy asking a Patch copy that is still on an older release cannot write it
back over the newer one (design/38-replica-audit.md). A killed holder's lock goes with its
connection, so another copy takes over within one interval; a holder whose lock connection
fails stops within 5 s. Only the holder reports `ops_update_cache_release_id` and
`ops_update_cache_age_seconds`. The holder keeps one connection of the pool for the lock.

### `update.gates`: the operator's half

`update.channels` is what each channel's release says, copied by the reconciler.
`update.gates` is the list an operator typed on the admin UI's Update gate page: for a
channel and a platform, the oldest build it accepts, where to send the player, what to
tell them, and whether the gate refuses or only warns. It is one document
(`ops_update_gate`, one row, replaced whole, audited as `update_gate.update`) rather than a
row per gate, because the page always reads and writes it as a whole.

The two members are not merged in the body. Merging them here would make the snapshot a
policy rather than a statement of what is stored, and choosing between them is the
evaluator's job (OG-5): an enforcer takes the stricter of the two for a platform it is
given. An empty `update.gates` is `[]`, not null, and means no operator has gated
anything.

## Configuration

| Variable | Required | Default | Notes |
|---|---|---|---|
| `OPS_DATABASE_URL` | yes | none | `postgres://ops_rw:…@postgres:5432/ops` |
| `OPS_DB_MAX_CONNS` | no | `4` | Counts towards the COM-14 connection budget |
| `OPS_SERVICE_KEY_PATHS` | yes (`serve`) | none | One key per role: `gateway=<path>,auth=<path>,session=<path>`. All three are required and an unknown role is refused at start-up. `game_server=<path>` is optional: it admits a game's own backend that enforces the gates for clients the gateway does not front |
| `OPS_LISTEN_ADDR`, `OPS_INTERNAL_ADDR`, `OPS_METRICS_ADDR` | no | `:8080`, `:8081`, `:9090` | Must differ |
| `OPS_STAFF_JWKS_URL`, `OPS_STAFF_ISSUER`, `OPS_STAFF_AUDIENCE` | no | none | Staff token verification, unused until decision G7 moves the admin API from role keys to staff tokens |
| `OPS_ADMIN_KEY_PATHS` | no | none | The admin API's key set, one per staff role: `viewer=<path>,live_ops=<path>,admin=<path>`. All three required if any is given; unset leaves the routes registered and admitting nobody |
| `OPS_ADMIN_REQUIRE_PRECONDITIONS` | no | `false` | `true` makes a maintenance `PUT` need `If-Match` (428 without) and a write that closes more need a `preview_id` (422 without). Either is checked whenever it is sent |
| `OPS_PATCH_URL`, `OPS_PATCH_KEY_PATH` | no (the reconciler is off without them) | `http://patch:8081`, none | The reconciler's source |
| `OPS_RECONCILE_INTERVAL`, `OPS_RETRY_BACKOFF_MAX` | no | `30s`, `30s` | The reconciler's timing |
| `OPS_ENFORCER_REFRESH` | no | `30s` | The enforcers' `GATE_SNAPSHOT_REFRESH`; only feeds the status' `expected_apply_seconds` hint (twice this plus the 5 s snapshot rebuild, because an enforcer reports a revision as held one poll after fetching it) |
| `OPS_READ_TIMEOUT`, `OPS_WRITE_TIMEOUT`, `OPS_IDLE_TIMEOUT`, `OPS_SHUTDOWN_TIMEOUT` | no | `10s`, `30s`, `120s`, `15s` | |
| `OPS_LOG_LEVEL` | no | `info` | |

The staff and Patch settings are parsed now, so a malformed URL fails at start-up, and
become required only when the routes that use them land (decision G7).

## Maintenance API

The record lives in `ops_maintenance` and is read and written with the staff role keys.
The 02-ops-gates rules that compare a write with the stored record are in
`internal/maintenance` and `internal/api/maintenance_gate.go`:

- `PUT /api/admin/ops/maintenance` takes `If-Match: "<revision>"`. A stale value is `409
  stale_revision` with `details.current_revision`; a body identical to the stored record
  is `200` with the unchanged revision and no audit row (R48).
- A window is whole minutes, at most 24 hours and not wholly in the past; an exempt class
  is a route class that a window can close (R20, R21, R23). These problems join the other
  validation problems in one `400 validation_failed`.
- Exempting a write class (`session.write`, `economy.write`) needs the admin key (`403
  forbidden`, `details.field` `exempt_classes`).
- `POST /api/admin/ops/preview` with `kind` `maintenance` answers, for a candidate record
  or the stored one, the decision, rule and 503 body for one class at a moment, the
  decision for every class with its routes, and a `preview_id`. A `PUT` that sends
  `preview_id` must send the one for exactly that record at the current revision (`422
  preview_required`). `kind` `update` is below.
- The notice id is minted as `ntc_<yyyymmdd>_<6 hex>` for a new window, kept across edits
  of the same window, taken as given when `notice_id` is sent, and cleared when the record
  is off (R49).

## Read routes and the update preview

Every read is any staff role, and every one reads the snapshot being served, so the
console shows what the enforcers decide with. Before the first build they are `503`.

- `GET /api/admin/ops/status`: the snapshot's revision and age; maintenance's mode,
  effective mode and `effective_until` (when the effective mode next changes), which the
  console reads and never computes; each cached channel's release and age. It also says whether a change has reached the
  enforcers: each poll of the snapshot carries the revision the enforcer holds
  (`If-None-Match`) and optionally `X-Otomo-Instance` (the hostname), and ops keeps the
  latest per key role and instance (at most 64, dropped after 10 minutes without a poll).
  Each copy of ops writes what it sees to `ops_enforcer_seen` (a changed revision at once,
  otherwise at most every 15 s) and the route reads every copy's rows, so the answer does not
  depend on which copy an enforcer or the console reached. `enforcers[]` lists them (`role`,
  `instance`, `held_revision`, `last_seen`, `age_seconds`, `ahead`); `applied` is true when
  every enforcer seen in the last 90 s holds `snapshot_revision`, and false with
  `applied_reason` `no_enforcers_seen`, `enforcers_behind` or `enforcers_ahead` otherwise.
  `ahead` marks an enforcer seen in the last 90 s holding a revision above
  `snapshot_revision`: it refuses the current policy as older than its own (see Revision);
  `expected_apply_seconds` is the hint for how long that should take.
- `GET /api/admin/ops/update` and `/update/{channel}`: the cached release block per
  channel (`cached: null` when nothing is cached, which is no gate) and the operator's
  gates. An unknown channel is `404`.
- `GET /api/admin/ops/classes`: the registry, whether a window may exempt each class and
  whether that needs admin, and what the served snapshot gives each class now.
- `GET /api/admin/ops/audit?limit=&before=&action=`: `ops_audit` newest first, 50 by
  default and at most 200, paged by `next_before`. `action` is `maintenance.update` or
  `update_gate.update`.
- `POST /api/admin/ops/preview` with `kind` `update`: the decision, rule and `426` or `503`
  body a sample client gets (`channel`, `platform`, `client_version`, `launcher`, `locale`,
  and `class`, which defaults to `session.boot`), from the served snapshot or with a
  candidate (`base_release_id`, `min_client_version`, `client_update`, Config's publish
  shape) in place of the channel's release. It includes the operator's gates and
  maintenance, which Config's own preview cannot see. Its `preview_id` is
  `clientgate.PreviewID`, the one Config's publish checks.

## Metrics

`ops_snapshot_revision`, `ops_snapshot_age_seconds`,
`ops_snapshot_requests_total{result}` (`200`, `304`, `401`, `403`, `500`, `503`),
`ops_update_cache_release_id{channel}`, `ops_update_cache_age_seconds{channel}`,
`ops_update_cache_drift_total{channel,source}`, `ops_update_fetch_errors_total{channel,reason}`,
`ops_enforcers_ahead` (enforcers holding a revision above the served one),
`ops_maintenance_mode{mode}` and `ops_maintenance_window_active` (the effective mode,
computed at scrape time), `ops_admin_writes_total{result}` (`ok`, `stale`, `invalid`,
`forbidden`), `ops_http_requests_total{listener,route,method,status}`,
`ops_build_info{version}`. No label carries a key, a header value or a caller. The alerts
on these are in `deploy/observability/alerts.yml` (`otomo-ops-gates`).

## Tests

`go test ./...` runs everything; the store tests skip unless `OPS_TEST_DATABASE_URL`
points at a throwaway Postgres (the migration test drops and recreates the schema).
`smoke/snapshot.hurl` is 02-ops-gates §18 manual step 1 against a running stack:

```sh
hurl --test --variable ops=http://ops:8081 --variable key="$(sudo cat deploy/secrets/service_keys/ops_gateway.key)" \
  services/ops/smoke/snapshot.hurl
```
