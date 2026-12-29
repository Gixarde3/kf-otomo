# matchmaker

The Otomo matchmaker. Its design is
`design/19-milestone-2-plan.md` §4, and this README is the reference for what is built. It owns the queue of waiting parties
and the matches formed from them. Session keeps owning the party itself,
and the Allocator keeps owning game servers (03 §3).

The first milestone (03 §13: MM-1, MM-2) built the service skeleton, its schema (03 §6.1), the
durable queue and the Valkey index (03 §6.3). Formation followed: the lane worker that pairs
waiting parties into a match, and placement of those matches — the worker reserves a server
for the whole match from the Allocator before it writes it, and closes the match again when the
Allocator's outbox reports that its allocation ended (MA-3). The metric and alert set is still to
come. Session gained the match state and the internal roster read, and the client match API
gives a client the queue: queue a party, read
where it stands, cancel it, learn from the read that a match was found, and get a fresh credential
for it on reconnect. It also keeps Session's party state in step with the queue.

It also keeps the platform's record that a match happened, and the claim that record owes
Economy: the Allocator registers the match it placed with its roster, a game server reports the
match ended, and this service tells Economy once per player — decision T1, a reward is paid only
against a match the platform observed. The roster a claim is built from is always the registered
one, never a request body.

## Listeners

| Variable | Default | Serves |
|---|---|---|
| `MATCHMAKER_LISTEN_ADDR` | `:8080` | the player API: `POST`, `GET` and `DELETE /api/player/match` and `POST /api/player/match/ticket`, each behind a player token (see "Player API") |
| `MATCHMAKER_INTERNAL_ADDR` | `:8081` | `POST /internal/matchmaker/matches` (the Allocator), `POST /internal/matchmaker/matches/{id}/ended` (a game server, and the Allocator's outbox) and `GET /internal/matchmaker/matches/{id}/players` (chat); every request needs a service key |
| `MATCHMAKER_METRICS_ADDR` | `:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/` |

No port is published: the gateway forwards `/api/player/match` and its subtree to the public
listener, and the internal listener is reachable on `otomo-net` only.

## Configuration

See `.env.example`. `serve` needs `MATCHMAKER_DATABASE_URL`, `MATCHMAKER_VALKEY_URL`,
`MATCHMAKER_CALLBACK_KEY_PATH`, `MATCHMAKER_GAMESERVER_KEY_PATH`, `MATCHMAKER_ECONOMY_URL`,
`MATCHMAKER_ECONOMY_KEY_FILE`, `MATCHMAKER_ALLOCATOR_URL`, `MATCHMAKER_ALLOCATOR_KEY_FILE`,
`MATCHMAKER_SESSION_URL` and `MATCHMAKER_SESSION_KEY_FILE` (03 §8.2); `migrate` needs only the
database URL. Every problem in the environment is reported at once and the start is refused.
`MATCHMAKER_DB_MAX_CONNS` defaults to 8, `MATCHMAKER_ECONOMY_TIMEOUT` to 5s,
`MATCHMAKER_ALLOCATOR_TIMEOUT` to 5s, `MATCHMAKER_SESSION_TIMEOUT` to 5s and
`MATCHMAKER_CLAIM_RETRY_INTERVAL` to 1s (03 §8.2). The pools need `MATCHMAKER_PATCH_URL` and
`MATCHMAKER_PATCH_KEY_FILE` (required), `MATCHMAKER_RULES_CHANNEL` (`live`),
`MATCHMAKER_RULES_POLL_INTERVAL` (60s) and `MATCHMAKER_QUEUE_MAX_WAIT` (0s, meaning the pools' own).
Formation adds `MATCHMAKER_FORMATION_DEBOUNCE` (1s), `MATCHMAKER_FORMATION_CLAIM_TTL` (30s) and
`MATCHMAKER_REGION` (`default`). Several regions (design/43) add `MATCHMAKER_FLEET_URL` (empty:
one region, exactly as before; set to the fleet service's internal listener, every enrolled region
is placed in through the fleet relay), `MATCHMAKER_REGION_WIDEN_AFTER` (20s; 0 never widens),
`MATCHMAKER_REGION_MAX_LATENCY` (150ms) and `MATCHMAKER_REGION_REFRESH` (10s). The repair pass adds `MATCHMAKER_REPAIR_INTERVAL` (30s) and
`MATCHMAKER_REPAIR_MIN_AGE` (1m). A player's export and erasure need `MATCHMAKER_PRIVACY_KEY_PATH`
(`matchmaker_session.key`, optional; unset, the two subject routes answer 401), and retention is
`MATCHMAKER_RETENTION_MATCHES` (2160h), `MATCHMAKER_RETENTION_QUEUE_ENTRIES` (720h),
`MATCHMAKER_RETENTION_MATCH_RECORDS` (2160h) and `MATCHMAKER_RETENTION_SWEEP_INTERVAL` (1h); see
[Player data](#player-data). The player API adds
`MATCHMAKER_PLAYER_JWKS_FILE` (or `MATCHMAKER_PLAYER_JWKS_URL`, local development only),
`MATCHMAKER_PLAYER_ISSUER` (`https://auth.otomo.internal`), `MATCHMAKER_PLAYER_AUDIENCE`
(`otomo:player`), `MATCHMAKER_JWKS_REFRESH` (30s) and `MATCHMAKER_JWT_CLOCK_SKEW` (30s).
`/readyz` reports 503 until a key set has loaded: a service that cannot verify a player is not
ready to accept one.

`MATCHMAKER_ALLOCATOR_URL` and `MATCHMAKER_SESSION_URL` must be absolute `http`/`https` URLs with
no path: each client appends its own routes, and a value it cannot dial is refused at start rather
than at the first match. The key files are read at start too, so a missing or truncated
`allocator_matchmaker.key` or `session_matchmaker.key` is a container that does not come up.

## Player API

The public listener is everything a client can reach (design/19 MM-5, MG-1). Three
methods on one resource and a ticket route, which the gateway forwards unchanged (no prefix
stripping) on a rate-limit bucket of its own (`GATEWAY_MATCH_RATE_LIMIT_*`, MG-2):

| Route | Who may call it | Answers |
|---|---|---|
| `POST /api/player/match?party_id=<uuid>` | the party's leader | `201` queued: ticket, lane, position, `queue_timeout_at`; `200` when the party was already queued, with the ticket the first call was given |
| `GET /api/player/match?party_id=<uuid>` | any member of the party | `state` `idle`, `queued` (ticket, lane, position, wait, `queue_timeout_at`) or `in_match` (match id, descriptor, `credential: null`) |
| `DELETE /api/player/match?party_id=<uuid>` | the party's leader | `200` withdrawn; a repeat is `200` with `cancelled: false` |
| `POST /api/player/match/ticket` | any player in a live match | `200` the read's match view with a fresh `credential` for the caller |
| `GET /api/player/match/regions` | any player | `200 {default_region, regions: [{region, targets: [{address, port, proxy_id}]}], max_age_seconds}`: the latency-probe targets, up to three proxies per region (design/43 §2) |
| `PUT /api/player/match/latencies` | any player | `204`: the caller's measured round trip per region, `{"latencies": {"eu-west": 42}}`, kept 10 minutes and read when their party queues; a single-region deployment keeps nothing |

The POST body is the lane and an optional revision: `{"pool_id": "...", "settings": {"k": "v"},
"revision": 7}`, and optionally the leader's `latencies` (as on `PUT /api/player/match/latencies`). With
several regions the entry records the party's worst-member latency per region, and formation places
the match in the region with the lowest one among the regions with capacity, widening as the party
waits (design/43 §3). `pool_id` defaults to the rules' `default_pool` (03 R8). The party's **size is not
accepted**: it is read from Session's roster, so a client cannot queue a party of one and arrive in
a match of four. A `revision` that is not the party's current one is `409 revision_mismatch` (R5),
before anything is written. `queue_timeout_at` is `enqueued_at` plus the pool's `max_wait`, or plus
`MATCHMAKER_QUEUE_MAX_WAIT` when that is set.

The pool is checked against `matchmaking.rules` after the leader check: a pool the rules do not name
is `400 invalid_request`; settings the pool's `lobby` does not take, including a setting it filters
on that is missing, are `409 no_pool_for_settings` (R8); a party larger than its `party_max_size` is
`409 party_too_large` (R11). Before the first good document has loaded every enqueue is `503
queue_unavailable`: there is no pool to check against.

- **The token is the caller; the roster is the permission.** Every route verifies the player token
  in-process against the JWKS file Auth exports, the way Session and Economy do (COM-4): EdDSA only,
  a required `exp`, the pinned issuer and audience, and a `sub` that must be a UUID. The party id in
  the query is then checked against Session's roster read — `session_matchmaker.key`, the same read
  formation uses. The leader queues and cancels; every member may read; anyone else is `403
  forbidden`, and a party Session does not hold is `404 not_found`. Queueing, cancelling or reading
  another player's party is not possible through these routes, which is a property of the check
  rather than of the client.
- **Enqueue is idempotent because the store is.** The handler calls `store.Queue.Enqueue` — the same
  call that publishes the lane's wake — so a repeat, including one racing the first, answers the
  existing entry and its ticket (`200` instead of `201`). A party already in a match is `409
  already_matched`, which is the store's own `ErrAlreadyMatched` and not a code invented at this
  layer.
- **Cancel is idempotent and loses no race with formation.** It withdraws a `queued` entry, and a
  repeat answers `200` with `cancelled: false` and the same ticket. A party whose match formation has
  just written is `409 already_matched` rather than silently cancelled. A party whose entry is
  `claimed` — a formation is reserving a server for its match right now — is `409 match_in_progress`:
  cancelling it would abandon a match the other parties are already in, and a moment later the party
  is either matched or back in the queue and cancellable.
- **`in_match` carries exactly what a client needs to connect**: the match id and
  `match.descriptor` as the Allocator wrote it — `transport`, `region`, `host`,
  `ports{master,game,name}`, `proxied` — beside the match's `status`, `transport` and `region` as
  columns. It names no other player, and it is the only place a client learns that a match was
  found.
- **Push, then read.** Once formation writes a match, each member of each of its parties gets one
  `match.found` on Session's stream (D-M6, through MS-2's emit route): `{match_id, party_id,
  revision}`, with no placement and no credential. The event only says to read now; `GET` is where
  the match is, and a client that missed the event (or polls) learns it there. The read is cheap,
  writes nothing and never mints: `credential` is present and `null`.
- **Reconnect is a read and a ticket.** `POST /api/player/match/ticket` takes no body (or `{}`) and
  no party id: the caller is the token's subject, and any player the match was formed with may ask,
  whichever party they are in now. It finds the caller's newest match in `match_player`, asks the
  Allocator for a join ticket on that match's live allocation
  (`POST /internal/matches/{match_id}/tickets`, `allocator_matchmaker.key`), and answers the read's
  match view with `credential {kind: "placement_claim", value, expires_at}`. Every call mints a new
  one and none is stored (R21); the placement is the same every time. `404 no_match` is a player in
  no live match, `409 match_ended` one whose match is over (by the queue or the Allocator), and `502
  allocator_unavailable` an Allocator that could not be asked.
- **Session's party state follows the queue.** The queue entry is the truth (R23) and Session's
  state is moved after it, on Session's conditional state route (`session_matchmaker.key`):
  - a new entry moves the party `forming → queued`, with the leader's `revision` (R3, R5). If
    Session refuses, the entry just written is withdrawn and the enqueue answers `409
    party_locked` (the party is launching, in a game or matched), `409 revision_mismatch`, or `503
    queue_unavailable` (Session could not be asked). A party Session already shows as `queued` is
    an earlier move whose answer was lost, not a refusal;
  - a cancel withdraws the entry, then moves the party `queued → forming` (R9). If Session cannot
    be told, the cancel answers `502 session_unavailable`; the entry is already withdrawn, so a
    retry answers `cancelled: false` and makes the move;
  - a written match moves each of its parties `queued → matched`, with the match id and the
    Allocator's descriptor (no credential);
  - a timeout (R15) moves the party `queued → forming` and a match end moves it `matched →
    forming`, before the members are told.

  Every move is conditional on its `from`, so a party Session already has elsewhere is left
  there. Because a queued party is `queued` in Session, Session refuses a member's leave with `409
  party_locked` (R10): the leader cancels, and then the member can leave.

Errors use the COM-5 envelope. `401` for a token that is missing, expired or from the wrong
identity domain (with the reason as the code: `missing_token`, `expired`, `aud_mismatch`, …); `403`
for a caller the roster does not put in that party; `404` for a party Session does not hold; `409`
for `already_matched`, `match_in_progress`, `revision_mismatch`, `party_locked` and `match_ended`;
`502 session_unavailable` or `allocator_unavailable` when a service cannot be asked, because the
answer is unknown rather than no.

## Queue

- **Postgres is the truth and Valkey is the index (03 §6.3).** `queue_entry` is 03 §6.1's
  table: one row per party per time it queued, with `status` `queued`, `claimed`,
  `matched`, `cancelled`, `failed` or `ended`, and the lane (`pool_id`, `settings_key`)
  it waits in. A queue entry holds no player identity.
- **One live entry per party (R2)** is the partial unique index `queue_entry_live_party`
  over `queued`, `claimed` and `matched`. A party that finished an entry (cancelled,
  failed, ended) can queue again with a new entry and a new ticket.
- **A player is in at most one live queue entry** because Session's `party_member` is keyed
  by `player_id` (a player is in one party) and a party holds one live entry.
- **Enqueue is idempotent per party (R2, R3).** A repeat of a queued or claimed party,
  including one racing the first, returns the existing entry and its `ticket_id` (`q_` plus
  16 hex characters); a matched party is `ErrAlreadyMatched` (`409 already_matched` at the
  API). Whether the party may queue at all (leader, revision, `forming`, presence, pool)
  is the client match API's check.
- **`settings_key`** is the party's lobby settings as `k=v` pairs sorted by key and joined
  by `&`. A key or value that is empty or holds `&` or `=` is refused.
- **The index** is one sorted set per lane, `mm:queue:{pool_id}:{settings_key}`, member
  `entry_id`, score `enqueued_at` in unix milliseconds. Enqueue also publishes the entry id
  on `mm:wake:{pool_id}:{settings_key}` so the lane's worker wakes at once. The
  index only proposes candidates; formation re-reads them from Postgres.
- **Enqueue writes the row, then the index.** If the index write fails, the row is kept and
  the error returned; the retry gets the same ticket and writes the index.
- **Rebuild at start.** `serve` rebuilds every lane from `queue_entry WHERE status =
  'queued'` before it reports ready: each lane is built into a scratch key and renamed over
  the live one, and lane keys with no queued entry are deleted. A Valkey restart without
  persistence loses nothing.

`match`, `match_group` and `match_player` exist as 03 §6.1 gives them, and formation writes
them (see below).

## Formation

`serve` runs the lane worker: the loop that turns queued parties into a match and reserves a
server for it. It is design/19 MM-3 and MM-4: once a match is written, each party is moved to
`matched` in Session and each of its members is sent one `match.found`
(`internal/formation/session_found.go`). A Session that cannot be told does not undo the match;
`matchmaker_events_total{type="match.found"}` counts the outcome.

- **What a match is made of is the pool's, from `matchmaking.rules` (03 §8.1).** The loader polls
  the live server manifest from Patch with `patch_matchmaker.key`, hash-checks the blob, and only
  a document that parses — and whose lobby settings `session.rules` allows — replaces the last
  good one. There are no compiled-in pools: until the first good document a lane forms nothing
  (`no_rules`) and every enqueue is `503`. `matchmaker_rules_polls_total{result}` and
  `matchmaker_rules_release_id` say what the loader is doing.
- **Whole parties, first-fit, to exactly `match_size` (R14).** From the lane's oldest party
  (`enqueued_at`, then `entry_id`), each party that fits the slots left is added and one that
  would overshoot is skipped, until the match is full. `3, 2, 3` at 8 is one match of three
  parties; nothing forms short of `match_size`, and no party is split.
- **A long wait widens the pool, never the match (R16).** Once the oldest party has waited the
  pool's `expand_after_seconds`, each pool of `expand_to` whose lobby takes the lane's settings is
  tried in turn, at **its** `match_size`, over that party, the rest of its lane and the target's
  lane in one FIFO order, leaving out any party larger than the target's `party_max_size`. The
  match is then the target pool's: written in its lane and placed on its transport.
- **No party waits past `max_wait` without an outcome (R15).** When a lane cannot fill a match and
  its oldest party has waited the pool's `max_wait_seconds` (or `MATCHMAKER_QUEUE_MAX_WAIT`), that
  one entry is marked `failed` with `end_reason = 'timeout'` and each member is sent
  `match.failed{party_id, revision, reason: "timeout"}` through Session's event route. One entry
  per attempt, so a thin lane fails its parties one at a time. A claimed party is never timed out.
- **A lane is one pool and one `settings_key`, and only its own entries are matched** (03 §3),
  except that a party that has waited may be matched in a pool of its `expand_to`.
- **Two things start an attempt.** Enqueue publishes the entry id on
  `mm:wake:{pool_id}:{settings_key}`; the worker subscribes to `mm:wake:*` and resolves the id to
  its lane through Postgres, because a lane key cannot be split back into its halves (either may
  contain `:`). A burst is coalesced for 25 ms so a hundred enqueues in one lane are one pass.
  The second trigger is the sweep every `MATCHMAKER_FORMATION_DEBOUNCE` (default 1s) over every
  lane that holds a queued party. The wake is latency; the sweep is correctness, because a
  publish is not durable and the queue is.
- **Claim, place, write.** Formation claims the parties — one transaction over the lane's
  `FOR UPDATE SKIP LOCKED` candidates, then `status = 'claimed'` with `claim_match_id` and
  `claim_expires_at` — reserves a server for the whole match from the Allocator, and only then
  writes the match in **one** transaction: the `match` row, one `match_group` per party, one
  `match_player` per player a roster names, and the entries marked `matched` with `match_id` set. A
  crash between the claim and the write loses nothing: the claim expires and the entries return to
  the queue. A reservation made before a write that then failed is released on the way out, so the
  server goes back to the pool instead of waiting for the reservation to expire.
- **The claim is what stops a double match.** A claimed entry is not `queued`, so another
  formation cannot see it. An expired claim (`claim_expires_at <= now()`) goes back to the queue
  in the claim itself and in the sweep. The match write is guarded on `claim_match_id`, so a
  formation whose claim was taken while it was placing writes nothing: the transaction — match,
  groups and players included — rolls back and the attempt reports `claim_lost`.
- **The match is written `active`, with its reservation.** `formation.Placer` asks the Allocator for
  one server for the whole match (`POST /internal/matches` `{match_id, player_count, transport}`
  with `allocator_matchmaker.key`) and gets back an allocation id and a descriptor. The match row is
  written in the same transaction with `status = 'active'`, `allocation_id`, `transport` and
  `region` from the descriptor, and the descriptor itself in `match.descriptor`. The schema calls
  that pairing the same fact — `status <> 'active' OR allocation_id IS NOT NULL` — and a second
  constraint added with the descriptor requires an active match to carry one.
- **The descriptor is stored as JSON, not as columns.** `match` already had `transport`, `region`,
  `endpoint_address` and `endpoint_port`, and those four cannot describe a room server: its
  descriptor is a host, a port triple (`master`, `game`, `name`) and `proxied`, and a transport
  added later may carry fields neither shape has. `migrations/00003_match_descriptor.sql` adds
  `descriptor jsonb`, holding the Allocator's object byte for byte, which is what the player-facing
  API hands to a client. `transport` and `region` stay as columns for queries;
  `endpoint_address`/`endpoint_port` remain in the schema and are no longer written.
- **Placement is wired.** `formation.Placer` is the implementation of `formation.Placement` that
  ships and `matchmaker.go` builds it — a test drives the worker that function returns against a
  fake Allocator, so a regression to `formation.Unplaced` fails the build's tests rather than
  showing up as matches that never leave `reserving`. `Unplaced` remains as the fallback a
  hand-assembled worker gets.
- **The roster is wired too, and it is read, never invented.** A queue entry holds no player
  identity (03 §3), so formation asks Session for each claimed party's members: `GET
  /internal/session/parties/{party_id}/roster` (MS-1), presented with `session_matchmaker.key`,
  answers `{party_id, leader_id, players[], size, revision}` — membership only, no presence, so a
  member whose heartbeat lapsed is still in the match. The reads for one match run concurrently;
  each party's players keep the order Session names them in and the union keeps that order with
  duplicates removed. Every player in the party is written as one `match_player` row, and nothing
  else is: not the slot count padded, not a roster trimmed to fit.
- **A roster that disagrees with the queue fails the formation.** A party whose roster names a
  different number of distinct players than its `party_size`, a body whose `size` disagrees with
  `players`, or one player in two parties of the same match, is refused: the claim goes back to the
  queue, no reservation is made and no match — not even a partial one — is written. A roster read
  that fails is the same outcome, reported as `error`. `formation.NoRoster` still exists for a
  test or a hand-assembled worker, but it is not what the service runs with, and a worker given it
  fails every attempt rather than writing a match nobody is in.
- **A failed formation leaks neither parties nor a server.** A placement that refuses — `503
  no_capacity`, a 4xx, an Allocator that cannot be reached — returns the parties to the queue and
  writes no match, in any status. A reservation that *was* made and whose match write then fails
  (a lost claim, a database error) is released with `DELETE /internal/allocations/{id}` on the same
  path, best-effort and logged: a release that fails does not replace the error that stopped the
  match. Because that release is best-effort, and because an Allocator that answered nothing
  readable may still have reserved, such an attempt also records its match for the repair pass
  (below) in the same statement that returns its parties; one the Allocator answered plainly
  (`no_capacity`, a 4xx) holds nothing and records nothing.
- **Every attempt is counted and logged.** `matchmaker_formation_attempts_total{result}` carries
  `formed`, `not_enough`, `claim_lost`, `placement_failed`, `error`, `timed_out`, `no_rules` or `lane_busy` (another
  copy was claiming in the lane; it forms it), every label initialised
  to 0. One log line per attempt carries the lane and the outcome, at the level that outcome
  deserves: `info` for a formed match and for claims returned by the sweep, `debug` for a lane
  that is merely short of parties or has no pool loaded (it repeats every second and is the normal state of a thin
  queue), `warn` for a lost claim or a refused placement, `error` for anything else.

## Matches and the claim

The match a claim is owed for lives in `match_record` (and `match_record_player`), not in
`match`: `match` is a match this service *formed* from the queue, so its lane, allocation,
transport and region are NOT NULL, while the Allocator only tells this service an id and a
roster. Filling the formation columns with invented values would make the queue's match
indistinguishable from one the platform never placed.

- **`POST /internal/matchmaker/matches`** registers a match: `{match_id, player_ids, source}`.
  It is idempotent per match id — a repeat with the same roster writes nothing and answers
  `200 {created: false}`; the first call answers `201 {created: true}`. A repeat with a
  *different* roster is `409 roster_conflict`, because the roster is the fact a payout is built
  from and a caller that could extend it after the match would be adding a player who was never
  in it. `source` is required: it is how an audit separates a live match from a rebuilt one, and
  it is what the claim carries to Economy.
- **`POST /internal/matchmaker/matches/{id}/ended`** records that the match ended, once. The
  body is optional and any `player_ids` in it is **ignored** — the claim uses the registered
  roster, so a game server cannot widen the claim that authorises its own payout (T1). An
  unknown match id is `404`. A second end answers `200 {already_ended: true}` with the first
  end's timestamp and the same roster, and emits nothing.
- **The same path, called by the Allocator, closes a formed match** (03 §7.5). Its outbox sends
  `{match_id, allocation_id, reason}`, the reason being `ended`, `expired`, `server_dead` or
  `server_restarted`, whenever it ends the allocation a match this service formed runs on. If the
  match is `active` on that allocation, it becomes `ended`, its queue entries become `ended` with
  the Allocator's reason (so each party can queue again), and each member of each party gets
  `match.returned {match_id, party_id, revision, reason}` through Session, after the commit. The
  answer is `204` with no body for a first delivery, a duplicate and an unknown match alike: the
  outbox retries anything else, and a retry could change nothing. A store failure is `500`, so the
  outbox tries again; a Session that cannot be told is logged and does not change the answer.
  Which contract a request gets is decided by the key, never by the body: the Allocator's body
  from a game server's key is `400`, and so is a game server's body from the Allocator's key.
- **The Allocator's end never makes a claim due.** A server dying or a reservation expiring is
  not a match the players finished, and `match_record` is left alone: only a game server's end
  writes `ended_at` there (T1, below).


- **`GET /internal/matchmaker/matches/{id}/players`** answers who was in a match this service
  formed: `{match_id, player_ids[]}`, read from `match_player`, in player-id order. It is what a
  chat service asks to decide a match channel's audience — the roster of a match that just ran has
  to survive the match, and Session's party clears its `match_id` when one ends, so the answer has
  to come from here. `404 match_not_found` for an id this service never formed; a match with no
  `match_player` rows is a `200` with an empty list, because "nobody was in it" is an answer and a
  404 would make a caller report an outage instead of a refusal.
- **The end persists, then the claim follows.** `ended_at` is written and committed before
  Economy is told anything, and `claimed_at` is what says the claim arrived. The pair
  (`ended_at` set, `claimed_at` NULL) is the durable pending state, and the claim sweep
  (`MATCHMAKER_CLAIM_RETRY_INTERVAL`, one second) sends what is due. This is why a crash between
  the two loses nothing: the next process finds the pending row. Emitting inside the ended
  request instead would make an Economy outage a 502 the game server has to retry, and a game
  server that never retried would lose the claim.
- **One POST per match, carrying the roster.** Economy's route records a match as a single fact
  and writes one row per player from it; four calls would let a retry leave a half-recorded
  match. "One claim per player" is what Economy's store ends up holding, keyed by
  (`match_id`, `player_id`).
- **At least once, and once in effect.** The sweep holds the row (`SELECT … FOR UPDATE SKIP
  LOCKED`) across the call, so two sweeps cannot both send one match's claim, and a repeated end
  never reaches the sweep at all. If this process dies between Economy's `204` and the commit,
  the row is still pending and the same claim is sent again; Economy's write is idempotent on
  (`match_id`, `player_id`), so the effect there is still one row per player.
- **A failed claim is deferred, never dropped.** Every failure — a 4xx included — leaves the row
  pending with a backoff (one second, doubling, capped at a minute) and the reason in
  `claim_last_error`. A wrong key or role is an operator's job, not a reason to forget a reward;
  once it is fixed the claim goes out on the next attempt.

## Repair

Every fact is a row, so recovery is asking and converging, never remembering (03 §9, R20; design/19
MM-6). One pass runs every `MATCHMAKER_REPAIR_INTERVAL` and asks the Allocator
(`GET /internal/matches/{match_id}`) two questions:

- **Did a formation that did not write its match leave a server reserved?** A formation writes
  nothing before it reserves, so its match id lives only on its claimed entries. When the claim is
  returned (by the attempt itself when it cannot be sure it holds nothing, or by the expired-claim
  sweep after its process died), the match id is written to `reservation_check` in the same
  statement. The pass asks about each: a live allocation is released, nothing held or an allocation
  already over needs nothing, and a match that was written after all is left alone. A check the
  Allocator cannot answer, or whose release fails, is kept and asked again, the interval doubling
  per attempt up to an hour. The spec adopts a reservation that landed; this service releases it
  instead, because by the time the claim has expired its parties are back in the queue and may be
  in another match, and there is no match row to adopt into.
- **Is an active match's server still up?** The Allocator's outbox delivers a match's end and never
  gives up, but nothing here would otherwise notice an end that never arrived. The pass asks about
  active matches that have run for `MATCHMAKER_REPAIR_MIN_AGE`, least recently checked first. One
  whose allocation has ended is ended exactly as the callback ends it: entries `ended` with the
  Allocator's reason, each party moved back to `forming` and told `match.returned`. An Allocator
  that says it never held the match's allocation is disagreeing with this service, not reporting a
  dead server (another database, another deployment), so nothing is ended on that answer: it is
  counted as `unknown` and logged as an error for an operator.

Formation repairs one more thing as it goes. A party Session answers it has no record of was
dissolved while it queued: a staff force-disband deletes a party in any state and does not
withdraw its entry. No later pass could match it, and as its lane's oldest entry it would be
claimed and refused on every pass, so the lane would never form. Formation cancels that entry
when the roster read says so, and the attempt's other parties go back to wait for the next pass.
A roster that cannot be read for any other reason withdraws nothing.

## Player data

A player's export and erasure (design/41-player-data-rights.md) reach this service from Session's
privacy worker on two internal routes, with `matchmaker_session.key`:

- **`GET /internal/matchmaker/subjects/{player_id}`** answers
  `{"schema_version":1,"service":"matchmaker","player_id","data":{"formed_matches":[...],"registered_matches":[...]}}`:
  every formed match the player was in (match id, party id, pool, status, region, transport,
  created and ended) and every registered match they were on the roster of (match id, source,
  registered, ended, claimed). At most 10 000 rows a section, newest first; a cut section is named
  in `truncated`.
- **`DELETE /internal/matchmaker/subjects/{player_id}`** deletes the player's `match_player` and
  `match_record_player` rows in one transaction and answers what it did per table
  (`actions: [{table, rule, rows, note}]`). The rule is **deleted**: nothing that remains depends on
  those rows. The match keeps its `player_count`, the other players' rows are untouched, and a
  claim not yet sent to Economy goes without the erased player; a registered match whose unsent
  claim is left with nobody on its roster is deleted too, because there is nobody to pay. A second
  call deletes nothing and answers zeros. A malformed id is `400 validation_failed`.

`queue_entry`, `match_group` and the Valkey ordering index are **kept** by an erasure: they name
parties and entries, never players, and which player a party held is Session's, which Session's
own erasure removes. The Valkey index holds only waiting entries and is cleared as they leave.

Retention, enforced by a sweep every `MATCHMAKER_RETENTION_SWEEP_INTERVAL` under an advisory lock
(`mmretain`), so of several copies one sweeps at a time, at most 1 000 rows per table a pass. Zero
keeps a table's rows.

| Table | Holds | Kept | Variable |
|---|---|---|---|
| `match`, `match_group`, `match_player` | a formed match and its roster | 90 days after it ended or was abandoned; a live match is never swept | `MATCHMAKER_RETENTION_MATCHES` |
| `queue_entry` | a party's place in a queue | 30 days after it finished, once no kept match points at it | `MATCHMAKER_RETENTION_QUEUE_ENTRIES` |
| `match_record`, `match_record_player` | a registered match and its claim roster | 90 days after it ended and Economy holds the claim (or after registration, if it never ended); an owed claim is never swept | `MATCHMAKER_RETENTION_MATCH_RECORDS` |
| `reservation_check` | a match id to ask the Allocator about | until the repair pass has its answer (see Repair) | none |

## Metrics and alerts

`/metrics` on `:9090` serves the 03 §10 series beside the request counters and
`matchmaker_formation_attempts_total`:

| Series | Labels | What it says |
|---|---|---|
| `matchmaker_queue_depth` | `pool` | Parties waiting, queued or claimed, read from Postgres at scrape time; 0 for a pool nobody waits in |
| `matchmaker_queue_wait_seconds` | `pool`, `outcome` (`matched`, `timeout`) | How long a party waited, in the pool it waited in |
| `matchmaker_fill_blocked_total` | `pool` | Passes that could not fill a match with whole parties (R14) |
| `matchmaker_matches_total` | `pool`, `result` (`formed`, `abandoned`, `ended`, `timeout`) | `abandoned` is a formation that asked for a server and did not write its match |
| `matchmaker_allocator_calls_total`, `_seconds` | `result` (`created`, `existing`, `no_capacity`, `error`) | Every reservation call, retries included |
| `matchmaker_claims_expired_total` | | Entries the sweep returned because their formation did not finish |
| `matchmaker_repairs_total` | `kind` (`reservation`, `match_end`), `result` | What each repair check found or did |
| `matchmaker_events_total` | `type` (`match.found`, `match.failed`, `match.returned`), `result` (`ok`, `error`) | Events this service had Session send |
| `matchmaker_rules_release_id`, `matchmaker_rules_polls_total` | `result` | The rules in force (see Formation) |

No label carries an identity. The `otomo-matchmaker` group in `deploy/observability/alerts.yml`
reads them: `MatchmakerDown` (1m, critical), `MatchmakerQueueStalled` (a pool with parties waiting
and no match formed in a minute, for 2m, critical) and `MatchmakerNoCapacity` (no_capacity answers
for 10m, warning); `PlayerServiceDown` covers the matchmaker too. Each has a firing and a quiet
case in `alerts_test.yml`. The Dashboard's service page for the matchmaker draws them in its
Matchmaking panel (`mm_*` templates).

## Internal listener

Every request to `:8081` is checked for a key this service knows before any route is matched: no
key, a malformed key or an unknown key is `401 unauthorized`, so an unauthenticated caller cannot
map the internal surface. A known key of a role the route does not admit is `403 forbidden`, and
a valid key on an unknown path is `404 not_found`.

The routes and the roles they admit are one table, `internal/api/routes.go`, and every route
names its roles: a route with no roles would admit every role in `servicekey.Roles`, so a role
added later would silently widen it. The two sides of a match are deliberately different callers:

| Route | Role | Presented by |
|---|---|---|
| `POST /internal/matchmaker/matches` | `allocator` | the Allocator |
| `POST /internal/matchmaker/matches/{id}/ended` | `gameserver`, `allocator` | a game server; the Allocator's outbox |
| `GET /internal/matchmaker/matches/{id}/players` | `chat`, `patch` | chat; Patch |
| `GET`, `DELETE /internal/matchmaker/subjects/{player_id}` | `session` | Session's privacy worker |

A game server cannot register a match, and the Allocator's end cannot make a claim due: the guard
hands the handler the role it admitted, and an Allocator request on the ended path only ever
closes a formed match. If one key could both name a roster and declare it over, the claim would be
its own word twice. Chat is read-only here for the same reason in the other direction: the caller
that needs a match's audience is not the caller that places or closes the match.

The server builds its router from that table and refuses to start on a route with no handler, so
a path in the table is either served or the process does not run.

Errors use the COM-5 envelope, `{"error": {"code", "message", "request_id"}}`.

## Service keys

The keys, generated by `deploy/scripts/generate-secrets.sh`:

| File | Accepted by | Presented by | Used from |
|---|---|---|---|
| `matchmaker_allocator.key` | matchmaker | Allocator | now (register a match, and end a formed one) |
| `matchmaker_gameserver.key` | matchmaker | a game server | now (report a match ended) |
| `matchmaker_chat.key` | matchmaker | chat | now (read a match's players) |
| `economy_matchmaker.key` | economy | matchmaker | now (the match claim) |
| `session_matchmaker.key` | Session | matchmaker | now (rosters, the party's state moves, `match.failed` on a timeout, `match.returned` when a match ends) |
| `allocator_matchmaker.key` | Allocator | matchmaker | now (reserve a match's server, and mint a reconnecting player's ticket) |
| `patch_matchmaker.key` | Patch | matchmaker | now (the `matchmaking.rules` loader) |
| `matchmaker_patch.key` | matchmaker | Patch | now (read a match's players for a replay upload) |
| `matchmaker_session.key` | matchmaker | Session | now (a player's export and erasure) |

## Running the checks

```sh
docker compose -f ci/compose.yaml run --rm go ci/scripts/go-checks.sh matchmaker
```

The store tests need `MATCHMAKER_TEST_DATABASE_URL` and `MATCHMAKER_TEST_VALKEY_URL`
(`ci/compose.yaml` sets both) and skip without them.

`smoke/queue.hurl` checks a running service from `otomo-net`: readiness, the public listener's
401 without a player token, and the internal listener's 401 without a key and 403 with a key of
the wrong role:

```sh
hurl --test --variable host=matchmaker --variable key="$(cat deploy/secrets/service_keys/matchmaker_allocator.key)" services/matchmaker/smoke/queue.hurl
```

### The stack test

`smoke/stack.sh` builds Session, the Allocator, the Matchmaker and the Gateway from the working
tree, runs them as processes against fresh databases, and checks them end to end
(03 §9, §12). It is the Jenkins job's Smoke stage and the `Matchmaker stack` GitHub workflow:

```sh
docker compose -f ci/compose.yaml run --rm go ci/scripts/smoke.sh matchmaker
docker compose -f ci/compose.yaml run --rm -e CLIENTS=500 go ci/scripts/smoke.sh matchmaker
```

| Phase | What it proves |
|---|---|
| contract | `smoke/match.hurl` through the Gateway: queue, a repeat, cancel, two parties placed in one match, the read without a credential, the reconnect ticket, the game server's end reaching both parties, `409 match_ended` after it, and queuing again |
| crash | the Matchmaker is killed with `-9` after the Allocator reserved a server and before the match was written; after a restart the parties are matched again, the dead formation's server is `released` by the repair pass (not left to expire), and no allocation is orphaned |
| restart | the Matchmaker is killed during a live match and the game server ends the match while it is down; after a restart a lone queued party is still queued and the ended match's parties read idle |
| load | `load/queue.js` (k6): `CLIENTS` players (default 100; the workflow runs 500) each lead a party of one and queue the duo pool at once; every one must be placed. The p95 wait is printed, and the §12 invariants are checked in the databases: no party in two live entries, no player in two active matches, no match with two allocations, no live allocation without an active match |

The stand-ins are `session/smoke/keygen` (player tokens and the JWKS) and `smoke/smoketool`: the
Patch rules read (`smoke/rules.json`), a fleet of game servers that register, heartbeat and end
their matches, a proxy in front of the Allocator that can hold a reservation's answer, and the
invariant queries. Nothing goes through the Gameplay Proxy. Hurl is fetched at a pinned version
and checked against its SHA-256, and k6 is built with `go install` at a pinned version.
The team keeps the measured numbers with its test records.

