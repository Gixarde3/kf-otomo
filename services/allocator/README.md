# Allocator

Internal-only game-server allocation service. It owns the game-server pool and the
allocations made from it: Session asks it for a server on behalf of a party, game
servers register and heartbeat with it, and it mints the short-lived join tickets a
player presents to a game server.

The Allocator has **no Gateway route**. It is reachable only from inside the compose
network, and every route authenticates with a per-role service key (design decision
D4). Design: `design/14-launch-handoff.md`; edge and gameplay plan:
`design/15-allocator-and-edge-plan.md`.

## What exists today

- Three commands: `serve` (the default), `migrate`, and `genkey`, which writes the
  join-ticket signing key.
- Both HTTP listeners, structured JSON logging, Prometheus metrics (`allocator_`
  prefix), request IDs, panic recovery and graceful shutdown.
- A Postgres pool with a cached readiness ping; `/readyz` reports it honestly.
- Session's and the game server's service keys are loaded at start-up, so a missing or
  malformed key fails the container rather than the first request.
- The join-ticket signing key is loaded at start-up and its public half is served at
  `GET /.well-known/jwks.json`. Every other internal route is registered through
  `server.Deps.Routes`; the table that names each route and the one service-key role it
  admits is `internal/api/routes.go`, and the full role × route matrix is tested in
  `internal/api/roles_test.go`. Any path not in that table is the COM-5 404.

## Running it

```sh
export ALLOCATOR_DATABASE_URL='postgres://allocator:pw@localhost:5432/allocator'
export ALLOCATOR_PUBLIC_ADDRESS=localhost

go run . migrate    # apply migrations/00001_init.sql
go run . genkey     # write the join-ticket signing key
go run . serve      # or just: go run .
```

`genkey` writes to `ALLOCATOR_SIGNING_KEY_PATH`, or to
`/run/secrets/allocator/signing_key.pem` when that is unset, and refuses to overwrite
an existing file.

`serve` refuses to start if the configuration is invalid, Postgres is unreachable, or
a key file cannot be read. `migrate` connects to `ALLOCATOR_DATABASE_URL` only: it does
not need the key files or `ALLOCATOR_PUBLIC_ADDRESS`.

### Tests

```sh
go test -count=1 ./...
```

The tests do not require a database.

## Configuration

Every variable is read once at start-up. `ALLOCATOR_DATABASE_URL` and
`ALLOCATOR_PUBLIC_ADDRESS` are required by `serve`; `migrate` needs only the former.
The rest have defaults, and the three key paths have defaults pointing at the compose
secrets mount. A configuration error prints **every** problem at once and exits `1`.

| Variable | Required | Default | Meaning |
|---|---|---|---|
| `ALLOCATOR_LISTEN_ADDR` | no | `:8080` | Internal API listener. |
| `ALLOCATOR_METRICS_ADDR` | no | `:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/`. Never exposed publicly. |
| `ALLOCATOR_DATABASE_URL` | **yes** | — | `postgres://allocator:...@postgres:5432/allocator`. |
| `ALLOCATOR_DB_MAX_CONNS` | no | `8` | See the connection budget. |
| `ALLOCATOR_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error`. |
| `ALLOCATOR_SIGNING_KEY_PATH` | no | `/run/secrets/allocator/signing_key.pem` | PKCS#8 PEM private key that signs join tickets. Generate with `allocator genkey`. |
| `ALLOCATOR_SESSION_KEY_PATH` | no | `/run/secrets/allocator_session.key` | Base64url key Session presents when asking for a server. |
| `ALLOCATOR_GAMESERVER_KEY_PATH` | no | `/run/secrets/allocator_gameserver.key` | Base64url key game servers register and heartbeat with. |
| `ALLOCATOR_PROXY_KEY_PATH` | no | `/run/secrets/allocator_proxy.key` | Base64url key the Gameplay Proxy reads the pool with. |
| `ALLOCATOR_MATCHMAKER_KEY_PATH` | no | `/run/secrets/allocator_matchmaker.key` | Base64url key the Matchmaker reserves a server for a match with. |
| `ALLOCATOR_DASHBOARD_KEY_PATH` | no | `/run/secrets/allocator_dashboard.key` | Base64url key the staff Dashboard reads each server's reported release with. |
| `ALLOCATOR_CALLBACK_KEY_PATH` | no | `/run/secrets/session_allocator.key` | Base64url key the Allocator presents when calling Session back. |
| `ALLOCATOR_SESSION_URL` | no | `http://session:8081` | Session's Compose address for callbacks. |
| `ALLOCATOR_PUBLIC_ADDRESS` | **yes** | — | Gameplay Proxy host handed to a player for a placement made without the proxy registry (a region where no proxy has registered; see [Gameplay proxy fleet](#gameplay-proxy-fleet)). |
| `ALLOCATOR_PUBLIC_PORT` | no | `27000` | Gameplay Proxy port handed to a player. |
| `ALLOCATOR_REGION` | no | `default` | Region stamped on every connection descriptor; lowercase letters, digits and dashes. |
| `ALLOCATOR_ISSUER` | no | `https://allocator.otomo.internal` | `iss` on every join ticket. |
| `ALLOCATOR_AUDIENCE` | no | `otomo:gameserver` | `aud` on every join ticket. |
| `ALLOCATOR_TICKET_TTL` | no | `60s` | Join-ticket lifetime; between `10s` and `10m`. |
| `ALLOCATOR_RESERVATION_TTL` | no | `60s` | How long a server is held before the party connects; between `10s` and `10m`. |
| `ALLOCATOR_HEARTBEAT_TIMEOUT` | no | `15s` | Silence after which a game server is considered gone. |
| `ALLOCATOR_REAP_INTERVAL` | no | `5s` | Reaper period; must be shorter than the heartbeat timeout. |
| `ALLOCATOR_RETENTION_ENDED_ALLOCATIONS` | no | `2160h` | How long an ended or expired allocation (with its player ids, leader and host) and its room events are kept after it ended. `0` keeps them. See "Player data". |
| `ALLOCATOR_RETENTION_SWEEP_INTERVAL` | no | `1h` | How often the retention sweep runs. One copy sweeps at a time (a Postgres advisory lock). |
| `ALLOCATOR_READ_TIMEOUT` | no | `10s` | `ReadHeaderTimeout` is fixed at `5s`. |
| `ALLOCATOR_WRITE_TIMEOUT` | no | `10s` | |
| `ALLOCATOR_IDLE_TIMEOUT` | no | `60s` | |
| `ALLOCATOR_SHUTDOWN_TIMEOUT` | no | `15s` | Bound on `http.Server.Shutdown`, shared by both listeners. |
| `ALLOCATOR_P2P_ENABLED` | no | `false` | Serve the `p2p_host` transport and the relay routes (design 31). Off: `p2p_host` is `400 unknown_transport`. |
| `ALLOCATOR_P2P_ALLOW_UNPROFILED` | no | `false` | Let a host candidate with no host profile at all host, ranked after every profiled one. Needed for the matchmaker's id-only candidates until Session publishes host profiles. |
| `ALLOCATOR_P2P_MAX_HOST_RTT_MS` | no | `120` | Default largest RTT to the relay a host may have; a request's `host_policy` may override it. |

Keep the sum of every service's `*_DB_MAX_CONNS` below Postgres `max_connections`
(COM-14).

## Join-ticket signing key

`genkey` is a one-shot command with no database: it writes the Ed25519 key the
Allocator signs join tickets with, as a PKCS#8 PEM file with `0600` permissions, and
prints the path and the key's kid.

```sh
go run . genkey                          # $ALLOCATOR_SIGNING_KEY_PATH, else /run/secrets/allocator/signing_key.pem
go run . genkey -out /tmp/allocator.pem  # explicit path
```

It refuses to overwrite an existing file. To rotate, generate a new key file and
restart `serve` with `ALLOCATOR_SIGNING_KEY_PATH` pointing at it; tickets live for
`ALLOCATOR_TICKET_TTL` (60 s by default), so nothing accepts the old key for long after
the swap.

The kid is the RFC 7638 JWK thumbprint of the public key — the base64url SHA-256 of the
canonical `{"crv":"Ed25519","kty":"OKP","x":"..."}`. It rides in every ticket's JWT
header and in the published key set, so a verifier picks the right key by kid instead
of trying each one, and a rotation needs no out-of-band name agreement.

The public half is served at `GET /.well-known/jwks.json`. That route is unauthenticated
on purpose: game servers and the Gameplay Proxy fetch it to verify tickets, and it
carries only public key material.

## Listeners

| Port | Purpose |
|---|---|
| `8080` | Internal API. Session and game servers only; no Gateway route. |
| `9090` | `/healthz` (always plain `ok`), `/readyz` (503 until Postgres answers), `/metrics`, `/debug/pprof/`. Never routed to from outside the compose network. |

## Secrets it mounts

Read-only files under `/run/secrets`, generated by
`deploy/scripts/generate-secrets.sh`:

- `allocator/signing_key.pem` — `ALLOCATOR_SIGNING_KEY_PATH`.
- `allocator_session.key` — `ALLOCATOR_SESSION_KEY_PATH`.
- `allocator_gameserver.key` — `ALLOCATOR_GAMESERVER_KEY_PATH`.
- `allocator_proxy.key` — `ALLOCATOR_PROXY_KEY_PATH`.
- `allocator_matchmaker.key` — `ALLOCATOR_MATCHMAKER_KEY_PATH`.
- `session_allocator.key` — `ALLOCATOR_CALLBACK_KEY_PATH`.

Key material is never logged and never appears in an error message; a load failure
names the file and the role only.

## Game-server registry

Game servers call these with the **gameserver** service key (one shared key in M1, so
any game server can act for any `server_id`):

| Route | Answer |
|---|---|
| `POST /internal/servers/register` `{server_id, internal_addr, capacity, transport?, endpoint?}` | `204`; re-registering resets the server to `free` and ends its live allocation (`server_restarted`); `400 invalid_request` names every bad field |
| `POST /internal/servers/{server_id}/heartbeat` `{players_connected, build?, config_release?, docs_release_id?, docs_staged_release_id?}` | `200 {"allocation": null \| {allocation_id, player_ids, expires_at, match_id?}}` (`match_id` is the Matchmaker's id, present on a match allocation only: the game server reports a finished match to Economy under it); the first player moves `reserved` → `active`; unknown or dead server → `404 not_registered` |
| `POST /internal/servers/{server_id}/ended` `{allocation_id}` | `204` (idempotent); a different allocation → `409 allocation_mismatch` |

The four optional heartbeat strings report what the process has installed, so staff can
tell whether it has pulled the newest release: `build` (image tag), `config_release` (the
`X-Otomo-Release` of the Config bundle it holds), `docs_release_id` (the Patch docs release
installed) and `docs_staged_release_id` (downloaded, not yet installed; empty when nothing
is staged). Each is at most 128 characters from `A-Za-z0-9._:/@+-` starting with a letter or
digit, or empty; anything else is `400 invalid_request` naming the field. A heartbeat with
none of them (every server before this change) stays valid and leaves the stored values as
they were; one with any of them replaces all four and stamps `reported_at`. Re-registering
clears them, because the process that reported them is gone.

The staff Dashboard reads them with the **dashboard** service key:

| Route | Answer |
|---|---|
| `GET /internal/servers/status` | `200 {"servers": [{server_id, internal_addr, state, transport, capacity, players_connected, registered_at, last_heartbeat, build, config_release, docs_release_id, docs_staged_release_id, reported_at}]}` for every non-dead server ordered by `server_id`; the five release fields are `null` until the server reports them |

`transport` selects the module that serves a placement on the server (design/22): `otomo-udp`
(the default, and what an empty field means) or `photon`. `internal_addr` is required of
`otomo-udp` only and is the address the Gameplay Proxy dials. A `photon` record names its
room server instead and must not carry an `internal_addr`:

```json
{
  "server_id": "room-sg-1",
  "capacity": 8,
  "transport": "photon",
  "endpoint": {
    "host": "rooms.sg.example.com",
    "ports": { "master": 5055, "game": 5056, "name": 5058 },
    "room": "kf-8f21"
  }
}
```

A missing or out-of-range port, a host with a port of its own, two roles on one port and an
unknown transport name are all refused at registration, with every problem in one message
(the `OPS_SERVICE_KEY_PATHS` habit) and the accepted names listed.

A reaper runs every `ALLOCATOR_REAP_INTERVAL`. A server with no heartbeat for
`ALLOCATOR_HEARTBEAT_TIMEOUT` becomes `dead`, and its live allocation ends with
`server_dead`. It then expires any reservation whose `ALLOCATOR_RESERVATION_TTL` has
passed: the allocation becomes `expired` and the server it held, if it still points at
it, goes back to `free`. Every end sets `callback_pending`, the outbox the callback
drain sends to the allocation's owner. DB-backed tests use `ALLOCATOR_TEST_DATABASE_URL` and hold
an advisory lock for their whole run, so packages never overlap.

## Allocations

Session calls these with the **session** service key. Each create answer carries a
`descriptor` (design/22 §2.2) built by the reserved server's transport module, and the
`address`/`port` pair beside it for a client that predates descriptors:

- `otomo-udp`: `{"transport": "otomo-udp", "region": …, "endpoint": {address, port},
  "proxied": true}`, with `address`/`port` filled from the bound proxy (`endpoint.proxy_id`
  names it) or, without one, from `ALLOCATOR_PUBLIC_ADDRESS`/`_PORT` —
  the Gameplay Proxy's public endpoint, never a game server's.
- `photon`: `{"transport": "photon", "region": …, "host": …, "ports": {master, game, name},
  "room": …, "proxied": false}` and **no** `address`/`port`, because no otomo process is in
  the path.

The per-player credential stays in `tickets`: a descriptor describes one placement, which
can be up to eight players.

| Route | Answer |
|---|---|
| `POST /internal/allocations` `{party_id, player_ids, leader_id?}` (`leader_id`, if given, must be one of `player_ids`; the game server makes them lobby host) | `201` new; `200` same party and same players (fresh tickets); `409 allocation_conflict`; `503 no_capacity` |
| `GET /internal/allocations/{id}` | the allocation, or `404` |
| `GET /internal/allocations?party_id=` | the party's latest allocation (Session's repair poll), or `404` |
| `POST /internal/allocations/{id}/tickets` `{player_id}` | a fresh ticket; `404` if the player isn't in it; `409 allocation_ended` |

Reservation is one transaction. A transaction-scoped advisory lock per party serialises
retries for one party; the free-server pick is `FOR UPDATE SKIP LOCKED`, so different
parties never take the same server. Servers need a heartbeat within the timeout and
enough capacity. Tickets are signed after commit.

## Gameplay proxy fleet

Design 39 §3. A Gameplay Proxy started with `PROXY_ID` registers itself with the **proxy**
key every few seconds:

| Route | Key | Answer |
|---|---|---|
| `POST /internal/proxies/heartbeat` `{proxy_id, region, address, port, max_sessions, sessions, relay, draining}` | proxy | `200 {}`; `400 invalid_request` naming every bad field |
| `GET /internal/proxies?region=` | matchmaker | `{"proxies": [...]}`: every registered proxy of the region (all regions without the parameter), least loaded first, with `assigned` (players of live allocations bound to it), `rooms`, `max_rooms` and `healthy` |

Every reservation of a proxied transport (`otomo-udp`, `p2p_host`) is bound, in its own
transaction, to the least loaded healthy proxy of the Allocator's region (`ALLOCATOR_REGION`):
healthy is reported within `ALLOCATOR_HEARTBEAT_TIMEOUT` and not draining; load is
`max(assigned, sessions) / max_sessions`; a proxy without room for the placement's players
is skipped, and a room also needs `relay` and a relay heartbeat (`relay_status`, same id)
with rooms to spare. The allocation keeps the proxy's id, address and port; the descriptor's
`endpoint` is that proxy's `{address, port, proxy_id}`, the legacy `address`/`port` pair
follows it, and every ticket minted for the allocation (the first and every re-issue) carries
`prx` = the proxy id. A region with registered healthy proxies but no room is
`503 no_capacity`.

A region where no proxy has registered (or every one is stale) is served exactly as before:
no binding, `ALLOCATOR_PUBLIC_ADDRESS`/`_PORT` in the descriptor and no `prx`.

## Match allocations

The Matchmaker reserves one server for a whole match with the **matchmaker** service key.
A match is several parties on one server, so this is a sibling of the party route and not
a call per party: two per-party calls can land on two servers and split one match between
them (design/19 §7 D-M4 and MA-2, which name the route).

| Route | Answer |
|---|---|
| `POST /internal/matches` `{match_id, player_count, transport?, region?}` | `201` new; `200` the same match, size and transport again (idempotent); `400 invalid_request`; `400 unknown_transport`; `400 region_not_served` (`region` is not this Allocator's `ALLOCATOR_REGION`: one Allocator runs per region and the Matchmaker reaches the others through the fleet link, design/43); `409 match_conflict`; `503 no_capacity` |
| `GET /internal/matches/{match_id}` | `200` the match's allocation in the shape `GET /internal/allocations/{allocation_id}` answers: the live one while there is one, otherwise the newest it held, with `status` and `end_reason`; `400 invalid_request`; `404 not_found` (never held). The Matchmaker's repair pass asks this instead of assuming (03-matchmaker §7.4, R20) |
| `DELETE /internal/allocations/{allocation_id}` | `204` released; `204` when it had already ended; `400 invalid_request`; `404 not_found` |
| `POST /internal/matches/{match_id}/tickets` `{player_id}` | `200 {allocation_id, ticket, expires_at}`; `400 invalid_request`; `404 not_found` (never held); `409 allocation_ended` |

The reserve answer carries the `descriptor` a caller hands to a client and no tickets: a
match allocation is made before the Matchmaker has a roster. A player's ticket is minted
afterwards, one per request and never stored (03-matchmaker R21), on the tickets route:
it is signed for the match's live allocation and its server with the player as the
subject, exactly as a party's ticket is, so the Gameplay Proxy and the game server check
both the same way. A match allocation holds no player list, so the route does not check
membership: the Matchmaker formed the match and knows its players, and only its key
reaches the route. The Matchmaker uses it when a player reconnects
(`POST /api/player/match/ticket`).

```json
{
  "allocation_id": "0b7e…",
  "match_id": "d100…",
  "server_id": "room-sg-1",
  "status": "reserved",
  "player_count": 8,
  "descriptor": {"transport": "photon", "region": "default", "host": "rooms.sg.example.com",
                 "ports": {"master": 5055, "game": 5056, "name": 5058}, "proxied": false},
  "expires_at": "2026-10-01T12:01:00Z"
}
```

`transport` selects which servers the reservation may take. An empty field means
`otomo-udp`, the same default a registration uses; a name this build does not serve is a
`400 unknown_transport`, which is deliberately a different answer from `503 no_capacity`
— no retry fixes a name nothing serves, while a retry can find a server. `player_count`
is what capacity is checked against (MA-1 makes a server's capacity its match size) and
must be between 1 and 64; `match_id` must be a UUID.

The reservation uses the party path's primitives: an advisory lock per match serialises
retries, the pick is `FOR UPDATE SKIP LOCKED` and also filters on `transport` and on a
heartbeat inside `ALLOCATOR_HEARTBEAT_TIMEOUT`, and a partial unique index
(`allocation_live_match`) makes a second hold for one match impossible. Releasing ends
the allocation with `end_reason = 'released'` and returns the server to the pool.

A match allocation has no `party_id` and no `player_ids`. Its owner is the Matchmaker,
so every end of it except a release sets `callback_pending` and the drain sends it to
the Matchmaker rather than Session (see Callbacks, below). A release is the Matchmaker
handing the server back itself, so there is nobody to tell.

## Reservation expiry

A reservation is a hold, not an assignment: if the party never connects, the server must
come back for someone else. `(*Pool).ExpireReservations` runs in the reaper every tick,
after the dead-server sweep. One statement moves every `reserved` allocation whose
`expires_at` is in the past to `expired` (`end_reason = 'expired'`, `ended_at = now()`,
`callback_pending = true`) and frees the server still pointing at it. The allocation rows
are locked `FOR UPDATE`, so a heartbeat that activates a reservation at the same moment
either wins (the reservation was used) or sees it already expired, never both. The server
update is guarded by `allocation_id = that allocation AND state = 'reserved'`, so a server
that re-registered and took a different hold is not freed by an old reservation's expiry.

## Player data: export, erasure, retention

design/41-player-data-rights.md is the design. Session's privacy orchestrator calls two routes
with `allocator_session.key` (role `session`, the key Session already presents here):

| Route | Answer |
|---|---|
| `GET /internal/allocator/subjects/{player_id}` | `200 {schema_version:1, service:"allocator", player_id, data:{allocations:[{allocation_id, party_id, match_id, server_id, status, end_reason, roles:["player"\|"leader"\|"host"], created_at, ended_at}], room_events:[{room_id, allocation_id, type, at, bytes_up, bytes_down}]}, truncated?}`; each section is capped at 10000 rows, newest first. |
| `DELETE /internal/allocator/subjects/{player_id}` | `200 {schema_version:1, service:"allocator", player_id, actions:[{table, rule, rows, note}]}`; idempotent. |

Both answer `400 validation_failed` for an id that is not a UUID; any other key is `403`.

**What reads an ended allocation.** Session's repair poll reads an allocation's status (LB-4),
the Matchmaker reads its match's allocation, Patch asks `GET /internal/matches/{id}/host` before
it accepts a replay, and the callback outbox keeps the row until its owner has been told. So an
erasure does not delete an ended row: in every ended or expired allocation it replaces the
player's id in `player_ids`, `leader_id` and `host_player_id`, and in `room_event.player_id`,
with one random id that is drawn for that erasure and stored nowhere. The row still counts its
players and leads to nobody. A **live** allocation (reserved or active) is left alone and
reported as `kept`: the game server, the relay and the signed roster name the player while the
match runs, and rewriting the id would break it for everyone. Its room events are left too. The
retention sweep removes both once the allocation has ended.

**Retention.** Every `ALLOCATOR_RETENTION_SWEEP_INTERVAL` one copy takes the advisory lock
`pool.RetentionLockKey`; the others skip that pass. It deletes, in batches of 5000:
- ended and expired allocations older than `ALLOCATOR_RETENTION_ENDED_ALLOCATIONS` (90 days by
  default), if `callback_pending` is false and no game server still names the allocation;
- room events older than that period whose allocation is gone.

| Table | What, why | Retention | Export section | Erase |
|---|---|---|---|---|
| `allocation` | A party's or match's server: party players (`player_ids`), leader, peer host; the lobby, the roster and replay checks | Live: until it ends. Ended: `ALLOCATOR_RETENTION_ENDED_ALLOCATIONS` (90 days) once its owner has been told | `allocations` | Ended: anonymised. Live: kept |
| `room_event` | A peer-hosted room's joins, leaves and host changes, with byte counts | As its allocation | `room_events` | Anonymised (live rooms: kept) |
| `game_server`, `relay_status` | Servers and relays; no player id | Not player data | none | n/a |
| `gameplay_proxy`, and `allocation.proxy_id` / `proxy_address` / `proxy_port` | Which gameplay proxy relays a match (design/39); infrastructure, no player id | The registry row while the proxy reports; the allocation columns go with their allocation | none | kept: an erasure anonymises the player ids on the row and leaves the proxy columns, which name a server, not a person |

## Callbacks

Every path that ends an allocation — a game server reporting `ended`, the reaper's
`server_dead`, a re-registration's `server_restarted`, or reservation expiry — sets
`callback_pending`, the allocation outbox. A background drain (`internal/callback`) runs
every second and delivers up to 50 due rows. It claims them one at a time, each just before
its POST, with `FOR UPDATE SKIP LOCKED` plus a 30 s lease on that row alone, so the lease
always outlasts the request (at most 5 s) and two Allocator instances never send the same
event at once however slow the owner is. The lease's expiry is also its token: the drain
records the outcome only while the row still holds the lease it took, so a drain whose
lease ran out cannot overwrite the next claimer or count an attempt twice
(design/38-replica-audit.md, risk 5). Delivery is at least once: an instance killed between
its POST and the write leaves the row leased, and another instance sends it again once the
lease runs out. Both owners ignore a repeat (Session's return and the Matchmaker's
end are conditional on the party or match still being on that allocation). It drains by
origin: a party allocation's end goes to Session, and a match allocation's end to the
Matchmaker.

### Session

For a party allocation it calls Session:

```
POST {ALLOCATOR_SESSION_URL}/internal/session/allocations/{allocation_id}/ended
Authorization: Bearer <ALLOCATOR_CALLBACK_KEY_PATH>
Content-Type: application/json
{"party_id": "...", "reason": "<end_reason>"}
```

`2xx` clears `callback_pending`. Anything else — a non-2xx status or a network error,
each bounded by a 5 s per-request timeout — increments `callback_attempts` and re-arms
the row at `now() + 1, 2, 4, 8` seconds for attempts 1–4. At attempt 5 the drain gives up:
it clears `callback_pending` and logs a warning, and Session's repair poll
(`GET /internal/allocations?party_id=`) recovers the event from the allocation row. The
key is never logged.

`ALLOCATOR_CALLBACK_KEY_PATH` is read at start-up with the same base64url and ≥32-byte
validation as the service keys it accepts; a missing or malformed file fails `serve`.

### Matchmaker

For a match allocation it calls the Matchmaker (03-matchmaker §7.5):

```
POST {ALLOCATOR_MATCHMAKER_URL}/internal/matchmaker/matches/{match_id}/ended
Authorization: Bearer <ALLOCATOR_MATCHMAKER_CALLBACK_KEY_PATH>
Content-Type: application/json
{"match_id": "...", "allocation_id": "...", "reason": "<end_reason>"}
```

The Matchmaker answers `204` for a first delivery, a duplicate and an unknown match alike,
and `2xx` clears `callback_pending`. A failure is retried on the same 1, 2, 4, 8 second
schedule, then doubling to one minute apart, and **never given up**: Session has a repair
poll to fall back on, but the Matchmaker has none for a match that is already running, so
a dropped end would leave the match's parties matched for good. A drain started without a
Matchmaker leaves match ends pending rather than sending them anywhere else.
`ALLOCATOR_MATCHMAKER_URL` defaults to `http://matchmaker:8081`, the Matchmaker's internal
listener, and `ALLOCATOR_MATCHMAKER_CALLBACK_KEY_PATH` to
`/run/secrets/matchmaker_allocator.key`, a different file from Session's; the key is read
at start-up with the same validation.

## Metrics

`/metrics` on the private listener carries the HTTP instruments (`allocator_http_*`,
`allocator_build_info`) and the domain instruments below. Every counter label
combination is pre-initialised to `0`, so a series exists before the first event; the
server gauge emits all four states on every scrape.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `allocator_servers` | gauge | `state` | Game servers in the pool by state (`free`, `reserved`, `busy`, `dead`). Queried on each scrape with a 2 s timeout; a state with no servers is reported as `0`. |
| `allocator_servers_scrape_errors_total` | counter | — | Scrapes of `allocator_servers` that failed to query Postgres. The failed scrape emits no server series. |
| `allocator_allocations_total` | counter | `result` | `POST /internal/allocations` outcomes: `created`, `existing`, `no_capacity`, `conflict`, `invalid`, `error`. |
| `allocator_allocation_seconds` | histogram | — | `POST /internal/allocations` handling time in seconds; buckets `.005 .01 .025 .05 .1 .25 .5 1 2.5 5`. |
| `allocator_reaped_total` | counter | `kind` | Allocations ended by the reaper: `dead` (server missed its heartbeat) or `expired` (reservation TTL passed). |
| `allocator_callbacks_total` | counter | `result` | Session callback drain outcomes: `delivered` (2xx), `retry` (scheduled again), `gave_up` (attempts exhausted; Session's repair poll recovers the event). |
| `allocator_p2p_rooms_total` | counter | `result` | Peer-hosted room reservations: `created`, `fallback` (placed on `fallback_transport`), `no_host`, `no_capacity`. |
| `allocator_p2p_room_ends_total` | counter | `reason` | Rooms the relay ended: `ended`, `host_lost`. |
| `allocator_p2p_relay_heartbeats_total` | counter | `result` | Relay heartbeats: `ok`, `invalid`, `error`. |
| `allocator_p2p_room_events_total` | counter | `type` | Presence events recorded from the relay. |
| `allocator_p2p_host_claims_total` | counter | `result` | Host-claim decisions on the tickets routes: `issued`, `not_host`, `key_required`, `not_p2p`. |

## Peer-hosted rooms (`p2p_host`)

Design 31, behind `ALLOCATOR_P2P_ENABLED`. One player's client hosts the match; every
other player reaches it through the Gameplay Proxy in relay mode. The exact wire, including
the SDK side, is [`docs/p2p-wire-contract.md`](../../docs/p2p-wire-contract.md); deviations
from the design are in [`docs/p2p-implementation-notes.md`](../../docs/p2p-implementation-notes.md).

- **A room is an allocation on a `game_server` row** (`room-` + 32 hex, transport `p2p_host`,
  `internal_addr` `relay`) inserted `reserved` in the reservation transaction. Migration
  00007's trigger turns every `SET state = 'free'` on such a row into `dead`, so the unchanged
  end, release, expiry and reaper paths retire a room instead of offering it, and neither the
  party pick (which ignores transport) nor a dedicated match can ever take one. Registration
  refuses room ids and the `p2p_host` transport; the game-server heartbeat and ended routes
  refuse room ids.
- **Host selection** (`internal/hostselect`, behind the `Selector` interface): eligible means
  `can_host`, opted in, a probe younger than 15 min with loss < 2 % and RTT ≤
  `max_host_rtt_ms`, and not (≥ 5 rooms hosted with reliability `(clean+1)/(hosted+2)` < 0.6)
  over 30 days of `allocation.host_player_id`. The pick is the lowest
  `rtt × (2 − reliability)`; ties go to the leader, then the lowest player id. Nobody eligible
  is `409 no_host`, or the named `fallback_transport` in the same transaction.
- **Capacity:** the relay reports `max_rooms` in its heartbeat (`relay_status`); a room is
  refused `503 no_capacity` (then fallback) when no relay reported within
  `ALLOCATOR_HEARTBEAT_TIMEOUT` or the live rooms already fill it. With a registered fleet
  the room is also bound to one relaying proxy with rooms to spare and lives there: only
  that relay's heartbeat keeps it alive, and another relay listing it is told it ended.
- **Routes:** `POST /internal/matches` and `POST /internal/allocations` take `transport`,
  `host_candidates`, `host_policy`, `fallback_transport` (and `leader_id` on the match route)
  and answer `host_player_id`; the descriptor carries `room` and `host_player_id`. The party
  route's `tickets` omits the host. Both tickets routes take `host_key`: the room's host gets a
  `role: host` claim with `cnf.jkt`; anyone else sending one is `403 not_host`, the host
  without one `409 host_key_required`, a non-room `409 not_p2p`. The proxy key reaches
  `POST /internal/rooms/heartbeat`, `POST /internal/rooms/{room_id}/ended`
  (`ended`/`host_lost`) and `POST /internal/rooms/events` (append-only `room_event`).
- **Liveness:** a relay heartbeat refreshes every room it lists and every room still waiting
  for its host; the first non-zero `players_connected` makes the allocation `active`. An
  active room the relay stops listing is reaped `server_dead`; a room nobody hosts expires.
- **`transport` on party allocations** is new and optional: absent keeps the old "any free
  server" pick; a name restricts it (this closes design 31's finding that a party launch could
  land on a photon record when the caller cares).
- Every claim now carries `region`; host claims add `role` and `cnf`. Client claims are
  otherwise unchanged, so dedicated servers and old proxies verify them as before.
