# Session

The social state of a player outside a match — profile, presence, friends, blocks, follows
and party — and the event stream that tells a client when any of it changes.

**What exists today is the foundation, not the features:** config, HTTP server, middleware,
the COM-5 error shape, COM-10 metrics, graceful shutdown, the two-domain token guard
(SES-A1), the schema and migrations (SES-A2), the Valkey event producer (SES-A4) and the
audit writer (SES-A5). Profiles are built (SE-2: `POST /me/init`, `GET /me`, `PATCH /me`),
with the name rules in `internal/rules`, and so are the event long-poll (SE-4: `GET /events`)
and parties (SE-6: every `/party` route).
**Every other route handler is a `501` stub**. See
"Scope" at the bottom for what that means in practice.

Sources of truth: `design/04-session-minimal.md` (§3.1 the data model, §3.2 the event stream,
§4 the producer, §5 the route table), `design/06-auth-identity-contract.md` §3 (the staff
identity domain), `design/00-common-stack.md` (the COM-* conventions).

---

## Running it

Two commands, one binary. Unlike Auth there is nothing to generate: this service holds no
signing key, so a fresh deployment needs only a database and a Valkey.

```sh
export SESSION_DATABASE_URL='postgres://session_rw:pw@localhost:5432/session'
export SESSION_VALKEY_URL='valkey://default:pw@localhost:6379/0'
export SESSION_PLAYER_JWKS_URL='http://localhost:8081/.well-known/jwks.json'
export SESSION_STAFF_JWKS_URL='http://localhost:8082/.well-known/jwks.json'

go run . migrate          # apply the embedded goose migrations
go run . serve            # or just: go run .
```

The same commands work in the container, because the entrypoint is the binary:

```sh
docker run --rm --env-file session.env otomo-session:staging migrate
docker run --rm --env-file session.env -p 8080:8080 otomo-session:staging serve
```

### Commands

| Command | Does |
|---|---|
| `serve` (default) | Runs both listeners until `SIGTERM`/`SIGINT`, then shuts down gracefully. |
| `migrate` | Applies the embedded goose migrations. Idempotent. |

Unknown commands print usage and exit `2`. A configuration error prints **every** problem at
once and exits `1`.

Migrations are a separate command rather than startup work: several replicas starting at once
would each try to migrate, and a schema change should be a deliberate, observable act with
its own exit code rather than a side effect of a restart.

---

## Configuration

Every variable is read once at startup. `SESSION_DATABASE_URL`, `SESSION_VALKEY_URL` and the
six `SESSION_{PLAYER,STAFF}_{JWKS_URL,ISSUER,AUDIENCE}` values are required by `serve`;
`migrate` needs only `SESSION_DATABASE_URL`. The process exits `1` at boot rather than
starting in a half-working state — including when Postgres or Valkey is unreachable.

See `.env.example` for a copy-pasteable template.

| Variable | Required | Default | Notes |
|---|---|---|---|
| `SESSION_LISTEN_ADDR` | no | `:8080` | Public listener. Gateway proxies the two `/api/*/session/*` prefixes here. |
| `SESSION_METRICS_ADDR` | no | `:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/`. Never exposed publicly. |
| `SESSION_INTERNAL_ADDR` | no | `:8081` | The Allocator's end-of-match callback (LB-4). No gateway points at it. Must differ from the other two listeners. |
| `SESSION_CALLBACK_KEY_PATH` | no | none | The D4 key the Allocator presents on the internal listener (`session_allocator.key`). Unset: every call there answers `401`, and only the repair poll returns a party from its match. Set but unreadable: start-up fails. |
| `SESSION_MATCHMAKER_KEY_PATH` | no | none | The D4 key the Matchmaker presents on its internal routes (`session_matchmaker.key`, design/19-milestone-2-plan.md). Unset: those routes answer `401`. Set but unreadable: start-up fails. |
| `SESSION_ECONOMY_CALLER_KEY_PATH` | no | none | The D4 key the economy service presents to ask whether a player exists (`session_economy.key`), on `GET /internal/session/players/{player_id}` and no other route. Not to be confused with `SESSION_ECONOMY_KEY_PATH`, the opposite direction. Unset: that read answers `401` to economy, which then refuses to record entitlements (`503 identity_unavailable`) rather than record one for a player it cannot verify. |
| `SESSION_CHAT_KEY_PATH` | no | none | The D4 key the chat service presents to read a party's roster (`session_chat.key`), which is how a party channel's audience is answered instead of stored. Unset: that read answers `401` to chat, and chat turns it into `membership_unavailable` for every party channel. It opens the roster and nothing else. |
| `SESSION_DATABASE_URL` | **yes** | — | `postgres://session_rw:...@postgres:5432/session` |
| `SESSION_DB_MAX_CONNS` | no | `8` | See the connection budget below. |
| `SESSION_VALKEY_URL` | **yes** (`serve`) | — | Presence, pending-event lists, and the wake-up channel. `valkey://` and `redis://` both parse. |
| `SESSION_PLAYER_JWKS_FILE` | **yes** in a deployment | none | The JWKS file Auth exports (`AUTH_JWKS_EXPORT_PATH`), mounted read-only; the player domain's trust root. Re-stat'ed every 30 s and reloaded on an mtime or size change; a missing or unparseable file keeps the last good set. Until a set has loaded every player token is refused and `/readyz` names the file (01-auth §5.2). |
| `SESSION_PLAYER_JWKS_URL` | local development only | none | Auth's JWKS over HTTP, not PHP Admin Auth's. Ignored, with a startup warning, when `SESSION_PLAYER_JWKS_FILE` is set; one of the two is required by `serve`. |
| `SESSION_PLAYER_ISSUER` | **yes** (`serve`) | — | Must differ from the staff issuer. |
| `SESSION_PLAYER_AUDIENCE` | **yes** (`serve`) | — | Must differ from the staff audience. |
| `SESSION_STAFF_JWKS_URL` | **yes** (`serve`) | — | PHP Admin Auth's JWKS (contract §3). |
| `SESSION_STAFF_ISSUER` | **yes** (`serve`) | — | |
| `SESSION_STAFF_AUDIENCE` | **yes** (`serve`) | — | |
| `SESSION_JWKS_REFRESH` | no | `30s` | One ticker per domain. Must be positive — `0` is a startup error, not a way to switch fetching off. |
| `SESSION_JWT_CLOCK_SKEW` | no | `30s` | Leeway on `exp`/`nbf`. `0` is accepted for containers sharing a clock source. |
| `SESSION_EVENT_HOLD` | no | `25s` | How long `GET /events` will hold a request open (§4). Validated at startup. The value must already be below `SESSION_READ_TIMEOUT`, which must be below Gateway's 35 s read timeout for that route (§5a), because a hold longer than the proxy's timeout turns every idle poll into a 504. |
| `SESSION_PATCH_URL` | no | `http://patch:8081` | Patch's internal listener, where the rules loader (LB-1) reads the server manifest. |
| `SESSION_PATCH_KEY_PATH` | no | none | The D4 key Session presents to Patch (`patch_session.key`). Unset: the loader is off and the compiled-in rules apply. Set but unreadable: start-up fails. |
| `SESSION_RULES_CHANNEL` | no | `live` | Whose `session.rules` and `session.rank` to follow: `dev`, `staging` or `live`. |
| `SESSION_RULES_POLL` | no | `60s` | How often the loaders ask Patch, with `If-None-Match`. Both documents are followed on it. |
| `SESSION_REQUIRE_RELEASE_HEADER` | no | `false` | SE-8: refuse a player request without `X-Otomo-Release` (`409 release_outdated`). Off until the SDK sends the header; a request with a release other than the live one is refused either way. |
| `GATE_SNAPSHOT_URL` / `GATE_SERVICE_KEY_PATH` | no | empty | The ops gates: ops's snapshot (`http://ops:8081/internal/ops/snapshot` in compose) and `ops_session.key`. Empty leaves the gate unarmed. |
| `GATE_SNAPSHOT_REFRESH` / `GATE_SNAPSHOT_MAX_AGE` / `GATE_CLOCK_OFFSET_MAX` | no | `30s` / `300s` / `300s` | How often the snapshot is fetched (conditional GET), when a held one counts as stale, and the clamp on the clock offset. |
| `GATE_ENFORCE_CLIENT_VERSION` / `GATE_ENFORCE_MAINTENANCE` | no | `off` / `off` | `off`, `warn` or `enforce`; `off` or `enforce`. One `.env` value shared with Gateway and Auth. |
| `GATE_ENFORCE_CLIENT_VERSION` | no | `off` | The update gate, one value shared with Auth (design/25-ops-gates.md): `off` checks nothing, `warn` counts and logs the 426 it would send and lets the request through, `enforce` answers `426 client_outdated`. |
| `SESSION_ALLOCATOR_URL` | no | `http://allocator:8080` | Where lobby launches (LB-3) ask for a game server, and where the repair poll (LB-4) reads an allocation back. |
| `SESSION_ALLOCATOR_KEY_PATH` | no | none | The D4 key Session presents to the Allocator (`allocator_session.key`). Unset: `POST /party/launch` and `/party/launch/ticket` answer `503 launch_unavailable`, and the repair poll is off. Set but unreadable: start-up fails. |
| `SESSION_ECONOMY_URL` | no | `http://economy:8081` | Economy's internal listener, read for a display slot's item (its catalogue entry and whether the caller holds it). Must be an absolute URL. |
| `SESSION_ECONOMY_KEY_PATH` | no | none | The D4 key Session presents to economy (`economy_session.key`). Unset: setting a display slot answers `503 display_unavailable` and the reads keep working, because a stored pointer needs no catalogue. Set but unreadable: start-up fails. |
| `SESSION_AUTH_URL` / `SESSION_AUTH_KEY_PATH` / `SESSION_AUTH_TIMEOUT` | no | none / none / `1s` | Auth's internal listener (`http://auth:8081` in compose) and the D4 key Session presents there (`auth_session.key`), for `linked_accounts` on `GET /api/admin/session/players/{id}` (design/21 §9). Either unset, or Auth not answering within the timeout: the field is `null` and the page shows "unavailable"; the rest of the detail is unchanged. Key set but unreadable: start-up fails. |
| `SESSION_AGE_TRUST_CLIENT` | no | `false` | Whether a player's own client may set any age state and record a guardian's or platform's consent (`PUT /me/age`). Off, the client may only declare `minor`; a game server (internal route) or staff sets the rest. |
| `SESSION_DATA_ERASE_COOLDOWN` | no | `72h` | How long a player's own erasure request waits before anything is removed; the player can cancel until then. `0` starts at once. A staff request has no cool-down. |
| `SESSION_DATA_EXPORT_COOLDOWN` | no | `24h` | How long a player's own export request waits before it runs; it shows in the player's list on every device and can be cancelled meanwhile. It stands in for asking the player to sign in again. `0` runs at once. A staff export has no cool-down. |
| `SESSION_DATA_EXPORT_INTERVAL` | no | `24h` | How often a player may ask for an export (`429 data_request_too_soon` inside it). `0` is no limit. |
| `SESSION_DATA_BUNDLE_TTL` | no | `168h` | How long a finished export can be downloaded; the sweep then clears it. A failed export's finished sections are cut down to their size after the same time. |
| `SESSION_PRIVACY_INTERVAL` / `SESSION_PRIVACY_LEASE` / `SESSION_PRIVACY_BACKOFF` / `SESSION_PRIVACY_FAIL_AFTER` / `SESSION_PRIVACY_TIMEOUT` | no | `10s` / `10m` / `1m` / `10` / `30s` | The request worker: how often it looks for a due request, how long a claimed request is held before another copy may take it over, how long a failed step waits, how many attempts a step gets before the request fails (staff can retry it), and one call's timeout. |
| `SESSION_PRIVACY_CHAT_URL` / `SESSION_PRIVACY_CHAT_KEY_PATH` | no | none | Chat's internal listener and `chat_session.key`, for its subject routes. Auth, the economy and Patch are reached with `SESSION_AUTH_*`, `SESSION_ECONOMY_*` and `SESSION_PATCH_*`. |
| `SESSION_PRIVACY_MATCHMAKER_URL` / `SESSION_PRIVACY_MATCHMAKER_KEY_PATH` | no | none | The Matchmaker's internal listener and `matchmaker_session.key`. |
| `SESSION_PRIVACY_TELEMETRY_URL` / `SESSION_PRIVACY_TELEMETRY_KEY_PATH` | no | none | Telemetry's internal listener (`http://telemetry:8081` when the profile runs) and `telemetry_session.key`. For any of the three: unset, or a key file that does not exist, leaves the service out (a warning at start-up) and each request records it as not asked; a key file that exists and is unusable fails start-up. |
| `SESSION_RETENTION_RANK_AWARDS` / `SESSION_RETENTION_EXT_WRITES` | no | `4320h` / `4320h` | How long the idempotency keys of battle-point awards and extension writes are kept. `0` keeps them. |
| `SESSION_RETENTION_AUDIT_LOG` | no | `0` (keep) | How long staff audit rows are kept. |
| `SESSION_RETENTION_DATA_REQUESTS` | no | `17520h` | How long a finished export or erasure request, with what each service did, is kept as the record of it. `0` keeps it. |
| `SESSION_RETENTION_EXPERIMENT_EXPOSURES` | no | `8760h` | How long a player's experiment exposures are kept (design/37 §11.1). The metrics job reads them until nine days after an experiment ends, so keep this longer than the longest experiment. `0` keeps them. |
| `SESSION_RETENTION_SWEEP_INTERVAL` | no | `1h` | How often the retention sweep runs. One copy sweeps at a time (a Postgres advisory lock). |
| `SESSION_EXPERIMENT_METRICS_EVERY` | no | `1h` | How often the experiment metrics job runs (design/37 §11.2); `0` turns it off. It reads sign-ins from Auth and money and matches from the economy with the keys above; a metric whose source has no key is not computed. Of several copies, the one holding the job's advisory lock runs it. |
| `SESSION_READ_TIMEOUT` | no | `35s` | `ReadHeaderTimeout` is fixed at `5s`. |
| `SESSION_WRITE_TIMEOUT` | no | `40s` | Above `ReadTimeout` on purpose: it is the budget for writing one answer, and the longest answer is a long-poll's, which cannot start until the hold is over. |
| `SESSION_IDLE_TIMEOUT` | no | `120s` | |
| `SESSION_SHUTDOWN_TIMEOUT` | no | `15s` | Bound on `http.Server.Shutdown`, shared by all three listeners. |
| `SESSION_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error`. |
| `SESSION_TEST_DATABASE_URL` | no | — | Read only by the `internal/store` tests. Never set in a deployment. |
| `SESSION_TEST_VALKEY_URL` | no | — | Read only by the `internal/events` tests. Never set in a deployment. |

An empty value is treated as unset, so it falls back to the default rather than failing —
which is what makes `docker run --env-file` with blank lines behave.

### The two issuers must be distinguishable

Startup refuses a configuration where both domains share an issuer *and* an audience. The
keys already differ in any real deployment, so this is a second line of defence: it stops a
copy-pasted env file from silently making the staff domain accept player tokens, which would
put every `/api/admin/session/*` route behind the wrong identity.

### Connection budget (COM-14)

`SESSION_DB_MAX_CONNS` defaults to `8`. Keep the sum of every service's `MaxConns` below
Postgres's `max_connections`, minus a margin for admin sessions and the one-shot `migrate`
container. Raise it only alongside the Postgres setting.

---

## HTTP surface

### Public listener (`SESSION_LISTEN_ADDR`)

Routes are registered at their **external** paths — Gateway proxies `/api/player/session/*`
and `/api/admin/session/*` as wildcard prefixes without stripping them.

| Route | Domain | Min role | Status |
|---|---|---|---|
| `POST /api/player/session/me/init` | player | none | `200` profile, created on the first call (SE-2) |
| `GET /api/player/session/me` | player | none | `200` profile, or `404 profile_not_found` (SE-2). The profile carries `next_rename_at`: when the rename cooldown ends, or `null` when a rename is allowed now |
| `PATCH /api/player/session/me` | player | none | `200` profile, the same body as `GET /me` (display map and `next_rename_at` included); `400 invalid_display_name` with `details: {rule, min_length, max_length}`, where `rule` is `required`, `encoding`, `length`, `characters` or `reserved`; `409 name_unavailable` (every discriminator tried was taken) / `409 name_taken` (only under `names.unique`: another player holds the bare name, see [Display names](#display-names-and-namesunique)); `429 rate_limit_exceeded` with `Retry-After` inside the rename cooldown, and `details: {retry_after_seconds, retry_at, cooldown_hours}` with the same number (SE-2). A saved rename sends `profile.renamed` (see [Renaming from the game](#renaming-from-the-game)). Spec: [`openapi/player-profile.yaml`](openapi/player-profile.yaml) |
| `GET /api/player/session/names/check?name=` | player | none | `200 {available: bool, reason?}`; `reason` is `invalid` (breaks the length or character rules, or no `name`), `reserved`, `cooldown` (the caller renamed too recently) or `taken` (`names.unique` only); absent when available. The same rules in the same order as `PATCH /me`, for the caller, and it changes and locks nothing. The caller's own current name is available. `404 profile_not_found`; `429 rate_limit_exceeded` with `Retry-After` past 30 checks a minute per player. Advisory: a name free now can be taken before the rename, and `PATCH /me` decides |
| `POST /api/player/session/presence/heartbeat` | player | none | `204`; `{"status"}` is `online`, `in_menus`, `in_game` or `away`, else `400 invalid_status`; `429 rate_limit_exceeded` with `Retry-After` under 10 s after the last beat (SE-3) |
| `GET /api/player/session/friends` | player | none | `200 {friends, incoming, outgoing}`; each entry `{player_id, display_name, discriminator, since}`, friends also `status` (presence). One SQL query and one Valkey pipeline (SE-5) |
| `POST /api/player/session/friends/requests` | player | none | `{"display_name","discriminator"}` (a number). `200 {player_id, display_name, discriminator, state}`, `state` is `pending`, or `accepted` when they had already asked you. `400 invalid_player_tag`, `403 blocked`, `404 player_not_found` / `profile_not_found`, `409 already_friends` / `friend_limit`, `429 rate_limit_exceeded` past 20 an hour (SE-5) |
| `POST /api/player/session/friends/requests/{player_id}/accept` | player | none | `200` the new friend; `404 request_not_found`, `409 friend_limit` (SE-5) |
| `POST /api/player/session/friends/requests/{player_id}/decline` | player | none | `204`; `404 request_not_found` (SE-5) |
| `DELETE /api/player/session/friends/{player_id}` | player | none | `204`: ends a friendship, or withdraws or refuses a request; `404 not_friends` (SE-5) |
| `GET /api/player/session/friends/invite` | player | none | `200 {code, created_at, expires_at, redemptions}`: the caller's ONE invite, made on the first read; `expires_at` is `null` unless `invites.ttl_seconds` is set (an expired code is replaced by a fresh one on the next read). `403 invites_disabled`, `404 profile_not_found` |
| `POST /api/player/session/friends/invite/rotate` | player | none | No body. Revokes the current code and answers a new one, same shape as the GET. The friendships the old code made stay. `403 invites_disabled`, `404 profile_not_found` |
| `POST /api/player/session/friends/invite/redeem` | player | none | `{"code"}` (case, spaces and hyphens ignored). Makes the caller and the code's owner friends at once: `200` the owner as a friend entry `{player_id, display_name, discriminator, since, state:"accepted", status?, party_size?, party_max?}`, also when they already were friends (a retry is a 200 and changes nothing). `400 invalid_code` (no code) / `400 invalid_target` (your own code), `403 blocked` (either direction, as for a friend request) / `403 invites_disabled`, `404 invite_not_found` (unknown, malformed, revoked, expired or used up: one answer, so nothing is revealed about which) / `404 profile_not_found`, `409 friend_limit`, `429 rate_limit_exceeded` with `Retry-After` past `invites.redeem_rate` |
| `GET /api/player/session/blocks` | player | none | `200 {"blocked":[{player_id, display_name, discriminator, since}]}`, most recent first: who the caller has blocked, so a game can offer Unblock (blocking ends the friendship, so nothing else lists them) |
| `POST /api/player/session/blocks/{player_id}` | player | none | `204`, also when already blocked; ends the friendship and every party invite between the two in the same transaction (SE-5) |
| `DELETE /api/player/session/blocks/{player_id}` | player | none | `204`, also when not blocked; does not restore the friendship (SE-5) |
| `POST /api/player/session/follows` | player | none | `{"display_name","discriminator"}` (the same tag `POST /friends/requests` resolves) **or** `{"player_id"}` (an id this plane already handed the caller; exactly one form). `200 {player_id, display_name, discriminator, since}`, also when the caller already follows them (a follow is idempotent). `400 invalid_player_tag` (also neither or both forms) / `400 invalid_player_id` (malformed uuid) / `400 invalid_target` (a self-follow), `403 blocked` (either direction), `404 player_not_found` / `404 profile_not_found` |
| `DELETE /api/player/session/follows/{player_id}` | player | none | `204`, also when not following: unfollow is idempotent and removes only the caller's direction, never the other player's follow of them |
| `GET /api/player/session/follows/followers` | player | none | `200 {followers: [{player_id, display_name, discriminator, since}]}`, most recent follow first. A player blocked in either direction is not listed |
| `GET /api/player/session/follows/following` | player | none | `200 {following: [...]}`, the same shape and the same block filter: whom the caller follows |
| `GET /api/player/session/follows/count` | player | none | `200 {followers, following}`, both numbers filtered exactly as the lists are, so a count is the length of its list |
| `POST /api/player/session/party` | player | none | `201` party; `409 already_in_party` (SE-6) |
| `GET /api/player/session/party` | player | none | `200` party with `state`, `settings`, `members[].ready`, `members[].status` (presence), and `match {allocation_id, address, port}` while `in_game` (never a ticket); `404 not_in_party` (SE-6, LB-2, LB-3) |
| `POST /api/player/session/party/invites` | player | none | `201` invite; any member may invite (SE-6) |
| `POST /api/player/session/party/invites/{invite_id}/accept` | player | none | `200` party; `409 party_full`, `410 invite_expired` (SE-6) |
| `POST /api/player/session/party/invites/{invite_id}/decline` | player | none | `204` (SE-6) |
| `POST /api/player/session/party/leave` | player | none | `204`; a leader leaving promotes the longest-standing member (SE-6) |
| `POST /api/player/session/party/kick/{player_id}` | player | none | `200` party; leader only, `{"revision"}` required (SE-6) |
| `POST /api/player/session/party/promote/{player_id}` | player | none | `200` party; leader only, `{"revision"}` required (SE-6) |
| `PATCH /api/player/session/party/settings` | player | none | `200` party; leader only, `{"settings","revision"}`; `400 invalid_settings`, `409 party_locked`; clears every ready (LB-2) |
| `POST /api/player/session/party/ready` | player | none | `200` party; any member, `{"ready"}`; `409 party_locked` outside `forming` (LB-2) |
| `POST /api/player/session/party/launch` | player | none | `202` party in `launching`; leader only, `{"revision"}`, every member ready; `409 not_ready`, `409 invalid_settings`, `409 party_locked` while `in_game`, `queued` or `matched`; a press while `launching` answers `202` again and starts nothing; `503 launch_unavailable` without an Allocator key (LB-3) |
| `POST /api/player/session/party/launch/ticket` | player | none | `200 {address, port, ticket, ticket_expires_at}`, a fresh join ticket for the caller while `in_game`; `409 not_in_game`, `409 match_ended`, `404 not_in_match`, `503 allocator_unavailable` (LB-3) |
| `GET /api/player/session/loadout` | player | none | `200` the caller's loadout in the current schema version, revision in the document and in `ETag`; `404 loadout_not_found` before a first save or once the saved loadout has outlived the game's `lifetime_seconds` (an optional member of the `session.loadout` rules document: absent or 0 means a loadout never expires; the next save then starts again at revision 1 and the removal is audited as `loadout.expire`), `404 loadout_not_enabled`, `503 rules_unavailable` (LO-4) |
| `PUT /api/player/session/loadout` | player | none | `200` the stored loadout; `If-Match` required (the revision last read, `0` for a first save): `428 precondition_required`, `400 invalid_if_match`; the body is checked against the schema first: `422 invalid_loadout` with `issues[{pointer,message}]`, `422 unknown_schema_version`, `413 loadout_too_large`, `409 schema_version_outdated`; `409 loadout_locked` for a ready player when the game's `ready_policy` is `lock` (an optional member of the `session.loadout` rules document: `free`, the default, lets a ready player keep saving and a launch uses whatever is saved then); a stale revision is `409 revision_conflict` with `current`; `503 rules_unavailable` (try again, the client keeps the edit); each save that lands writes a `loadout.save` audit row (actor, schema version, revision before and after, not the document) in the same transaction (LO-4, LO-5) |
| `GET /api/player/session/party/loadouts` | player | none | `200 {party_id, members: [{player_id, revision, loadout}]}`, every member of the caller's own party in member order, the caller included; `loadout` is `null` and `revision` 0 for a member with none saved (or expired); members only, `404 not_in_party` otherwise. A saved loadout also sends each other member a `party.loadout_changed` event `{party_id, player_id, revision}`, so a loadout screen can show teammates' picks live |
| `GET /api/player/session/display` | player | none | `200 {slot: item_id}`, every slot the caller has set and nothing else; `{}` when none — the same map appears as `display` on `GET /api/player/session/me` |
| `PUT /api/player/session/display/{slot}` | player | none | `200` the caller's map after the change; body `{"item_id"}`; `400 slot_unknown` for a slot the `session.rules` document does not declare (`display.slots`: absent declares none, and an item's `display_slot` is economy's side of the same name), `400 invalid_body` without `item_id`, `404 item_unknown` for an id economy's catalogue does not have, `422 item_not_displayable` when the item's `display_slot` is absent or names another slot, `403 item_not_owned` when the caller does not hold it, `503 display_unavailable` without an economy key. Idempotent: the same item twice is `200` and one row |
| `DELETE /api/player/session/display/{slot}` | player | none | `200` the caller's map after the change; `400 slot_unknown`; clearing a slot that was never set is `200`. Ownership is not re-checked on any read: an item leaving the inventory is economy's concern and the slot is fixed the next time it is set |
| `GET /api/player/session/rank` | player | none | `200 {ranks: [{rule_type, points, tier, updated_at}]}`, one entry per battle rule type the `session.rank` policy names, in the policy's order, plus any rule type the player still has points in that the policy has since dropped (listed last). A player with no row reads `points: <start_points>` (0 unless the policy sets one), the tier those points fall in and `updated_at: null` — "not played yet" is not an error; `tier` is derived from the ladder in force now, so publishing a new one re-tiers every read |
| `GET /api/player/session/rank/{rule_type}` | player | none | `200 {rule_type, points, tier, updated_at}` for one battle rule type, `start_points` in its tier when the player has no row; `404 unknown_rule_type` for one the policy does not name. The player is the token's subject: no route takes a player id |
| `GET /api/player/session/rank/board?rule_type=&limit=&offset=&named_only=&scope=` | player | none | `200 {rule_type, limit, offset, named_only, scope, rows: [{player_id, points, tier, display_name, discriminator, position}], you: {position, points, tier}}` — one page of the ranking board for one battle rule type, points descending (a player with no row sorts at `start_points`), ties broken by `player_id` ascending so that two pages of the same board cannot drop a row or repeat one. `you` is the caller's own line and 1-based position whether or not it falls on the page they asked for (a caller with no row reads `start_points`, and the tier those points fall in, even when not listed); `position: 0` means the caller is not on the board at all (no profile, or unnamed while only named players are listed), which is not an error. `named_only` defaults to **true**: players who have chosen a name are listed by default (pass `named_only=false` for every player), and a named player with no awards is still listed, at the rule type's `start_points` in its tier. `limit` defaults to 50 and is clamped to 200. `scope` is `all` (default) or `following`: `following` keeps only players the caller follows (the follow lists' block filter), ordered and paged the same over the filtered set; every row's `position` is its 1-based place on the full ladder (so a following board has gaps), and `you` stays the caller's full-ladder place. `400 validation_failed` for a missing `rule_type`, a `scope` other than those two, a limit below 1, a negative offset or a `named_only` that is not a boolean; `400 unknown_rule_type`, exactly as the award route refuses one |
| `GET /api/player/session/events` | player | none | `200` event list, `[]` when the hold ends or a newer poll replaces this one, or `{"resync":true}`; `400 invalid_after` (SE-4) |
| `GET /api/admin/session/players?q=&status=&cursor=&limit=` | staff | viewer | `200 {items: [{player_id, display_name, discriminator, status, party_id, last_seen_at}], next_cursor}`, ordered by name. `q` is a player id, `Name#1234`, or the start of a name; empty lists everyone. With `status` a page can be short or empty with a `next_cursor`, because presence is filtered after the read, at most 2,000 rows per request |
| `GET /api/admin/session/players/{id}` | staff | viewer | `200 {player_id, display_name, discriminator, created_at, name_changed_at (null when never renamed), ext (as GET /me), status, last_seen_at, session_started_at, party: {id, state, members} or null, match, client_release}`; `404 player_not_found`. `session_started_at`, `match` and `client_release` are always `null`: Session records none of them yet |
| `GET /api/admin/session/players/{id}/timeline?cursor=&limit=` | staff | viewer | `200 {events: [{at, kind, detail}], next_cursor}`, newest first. Read from the player's event stream, so it holds at most 100 events and empties 10 minutes after the last one |
| `POST /api/admin/session/parties/{party_id}/disband` | staff | live_ops | `{"reason", "expected_member_count"}`. `200 {party_id, disbanded_at, members, audit_id}`; `422 reason_required` under 8 characters; `409 stale_party` with `details.current_member_count` when the count moved; `404 party_not_found`. In any state, audited in the same transaction (`party.disband_forced`), every member gets `party.disbanded` (SE-7) |
| `GET /api/admin/session/audit?limit=&cursor=&actor=&action=&from=&to=` | staff | viewer | `200 {entries, next_cursor}` in Config's shape with `source: "session"`, newest first; the Dashboard merges it (SE-7) |
| anything else | — | — | `404`, or `405` with `Allow` when the path exists under another method |

The route table is data (`internal/api/routes.go`), and `routes_test.go` holds a hand-written
second copy of §5's table so that a route added or dropped in one place fails the suite.

**Every path on the public listener is authenticated, including the fallback.** An
unauthenticated request to `/metrics`, `/nope` or `/` gets `401 missing_token` — not `404` —
so an anonymous caller cannot even learn which paths exist. A valid player token on those
paths gets the `404`.

### The two identity domains (SES-A1)

Which verifier runs is a property of the route's group, so the guard is per-route middleware
rather than one wrapper around the mux. A player route can only be satisfied by a token
signed by Auth's key and carrying Auth's issuer and audience; a staff route only by PHP Admin
Auth's. Nothing in the request can move a call from one domain to the other.

| Situation | Answer |
|---|---|
| No token, or a token with no `Bearer` | `401 missing_token` |
| Malformed token | `401 invalid_token` |
| Signature not from this domain's key | `401 invalid_signature` |
| Expired (beyond the clock skew) | `401 expired` |
| Right key, wrong issuer or audience | `401 iss_mismatch` / `401 aud_mismatch` |
| Valid token, role below the route's minimum | `403 insufficient_role` |
| No verifier configured for the group | `500 internal_error` |

401 and 403 are not interchangeable: a token the caller can fix by presenting a different one
is 401; a correctly-issued token that simply is not allowed is 403, and the client should stop
retrying. **The reason string is both the COM-5 `code` and the metric label**, so what a
client sees and what a dashboard spikes on are the same word.

In a real two-issuer deployment the cross-domain reason is `invalid_signature`, not
`iss_mismatch`: the two domains publish different keys, so the other domain's `kid` is not in
this key set at all and verification fails before any claim is compared. `iss_mismatch` is
what a *single-key-set* deployment would produce, which is why the two-issuer check above
exists as a separate guard.

### Internal listener (`SESSION_INTERNAL_ADDR`)

The Allocator's end-of-match callback (LB-4, doc 14 §4.1, §4.4), the Matchmaker's three
routes (design/19-milestone-2-plan.md) and the battle-point award that follows
a match. Compose sets `ALLOCATOR_SESSION_URL=http://session:8081`, publishes no port for it,
and no gateway points at it.

| Route | Behaviour |
|---|---|
| `POST /internal/session/allocations/{allocation_id}/ended` `{party_id, reason}` | `204` whether or not the party still exists or is still in a match on that allocation (idempotent); `400 invalid_request` / `invalid_body` for a body outside the contract; `500` when the store fails, so the Allocator retries |
| `GET /internal/session/parties/{party_id}` (Matchmaker) | `200 {party_id, leader_id, state, revision, settings, members:[{player_id, status}], match_id}`; `404 not_found` |
| `GET /internal/session/parties/{party_id}/roster` (Matchmaker, chat) | `200 {party_id, leader_id, players, size, revision}` — the party's leader, every member's player id in the party's own order (longest-standing first, the order `GET /party` shows), how many there are, and the revision they were read at. One Postgres statement and no presence, so a roster never depends on who is online; this is the read a matchmaker fills a match's roster from (design/19 §3). `400 invalid_request` for an id that is not a UUID, `404 not_found` for a party that does not exist, `500` for a party whose stored membership contradicts itself — a leader who is not one of its members, or a player listed twice — rather than a roster with a member invented or dropped |
| `POST /internal/session/parties/{party_id}/state` (Matchmaker) `{from, to, revision?, match_id?, placement?}` | `204`; the moves are `forming -> queued` (at `revision` when given), `queued -> matched` (with `match_id` and the placement), `queued -> forming` and `matched -> forming`, conditional on `from` under the party row lock, so of two concurrent moves exactly one wins. `409 state_conflict` with `details.current`, `409 revision_mismatch`, `404 not_found`, `400 invalid_request`. The placement is stored without its `credential` (the schema refuses one too). Members get `party.updated` only after the commit |
| `POST /internal/session/events` (Matchmaker) `{player_id, type, payload}` | `200 {"seq"}`, written by the same producer as every other event; only `match.found`, `match.failed` and `match.returned`, anything else `400 unknown_type` |
| `POST /internal/session/rank/awards` (Matchmaker) `{player_id, rule_type, key, delta}` **or** `{player_id, rule_type, key, outcome}` | `200 {player_id, rule_type, points, tier, applied, outcome?}`, the row after the award; `outcome` echoes the name when one was used. Give **exactly one** of `delta` (points the caller computed) and `outcome` (a name the rule type's `session.rank` policy declares; the delta is the policy's) — both or neither is `400 validation_failed`, an undeclared name `400 unknown_outcome`. `key` is the caller's name for the award — a match id — and it makes the call idempotent: the same key for the same player and rule type awards once, and a replay answers `200` with `applied: false`, so a retried match result cannot pay twice. `400 invalid_player_id` / `missing_key` / `invalid_key` (over 200 characters) / `invalid_delta` (outside ±1,000,000) / `unknown_rule_type` (not one the `session.rank` policy names) / `unknown_outcome`; `404 player_not_found` for a player with no profile, which is a caller mistake and not something a retry fixes; `500` when the store fails. A first award adds to `start_points`, and the result is clamped to `[floor, ceiling]` (0 and no ceiling by default); the tier is recomputed under the row lock in the same transaction |
| `GET /internal/session/rank/board?rule_type=&limit=&offset=&named_only=` (Matchmaker) | `200 {rule_type, limit, offset, named_only, scope: "all", rows: [{player_id, points, tier, display_name, discriminator, position}]}` — the same page the player route answers, without `you`: a service key names a service, not a player, so there is nobody to place. Same ordering (points descending, `player_id` ascending between ties) and same paging. `named_only` defaults to **false** here, unlike the player route: a service reading the board for its own bookkeeping sees every player. `scope=following` is `400 validation_failed` here (a service key names no player to follow from). `400 validation_failed` / `400 unknown_rule_type` as above |
| `GET /internal/session/rank/players/{player_id}` (Matchmaker) | `200 {player_id, ranks: [{rule_type, points, tier, updated_at?}]}` — one named player's standing in **every** rule type the ladder in force names, in its `rule_types` order, for a game server drawing another player's profile card (the player plane never names another player). A rule type the player has no row for is `points: <start_points>`, the tier those fall in and no `updated_at`; the tier is derived from the ladder in force, as on `GET /rank`. A rule type the ladder has since dropped but the player still has a row for follows the named ones. `400 invalid_player_id`, `404 player_not_found` (no profile for the id) |
| `GET /internal/session/players/{player_id}` (Matchmaker, economy) | `200 {player_id, display_name, discriminator, named, ext, display, created_at}` — one player's profile (`created_at` is when the profile was made, UTC; the economy keeps an `existing_players_only` gift campaign to players made before it started), for a game server drawing another player's card (the player plane never names another player). `named` is true once the player has set their own name (`name_changed_at` is set, the fact the board's `named_only` uses); until then `display_name` is the server's placeholder. `ext` is the stored object exactly as `GET /me` serves it, `{}` when nothing is written. `display` is the player's equipped display map `{slot: item_id}` exactly as `GET /api/player/session/display` serves the caller, so a game server can draw another player's equipped cosmetics; `{}` when nothing is equipped. A read; it changes nothing, and its key admission is unchanged. `400 invalid_player_id` (malformed or nil), `404 player_not_found` (no profile for the id) |
| `GET /internal/session/players/{player_id}/loadout` (Matchmaker) | `200` the player's loadout exactly as their own `GET /api/player/session/loadout` answers it: the document in the current schema version, which carries `schema_version` and `revision`, with the revision repeated in `ETag`; a loadout older than the game's `lifetime_seconds` reads as absent (and is not deleted). For a game server drawing another player's card or forming a team in its own lobby. A read. `400 invalid_player_id`, `404 player_not_found` (no profile), `404 loadout_not_found` (none saved, or expired), `404 loadout_not_enabled`, `503 rules_unavailable`. Matchmaker's key only: economy and chat have no use for equipment |
| `POST /internal/session/players/loadouts` (Matchmaker) | body `{player_ids: [1 to 100 UUIDs]}` → `200 {loadouts: {player_id: <document>\|null}}`, each value what the single read returns, read through the same store and cache and the same lifetime. `null` for a player with none saved, an expired one, or no profile (the batch does not tell those apart; ask singly to). Repeated ids answer once. `400 invalid_player_id`, `400 invalid_player_ids` (empty or over 100) |
| `GET /internal/session/players/{player_id}/age` (chat, economy, Matchmaker) | `200 {schema_version, player_id, age_state, consent:{granted, by, at}, restricted, set_by, updated_at}`; a player with no state is `unknown` (never 404). `400 invalid_player_id`. |
| `PUT /internal/session/players/{player_id}/age` (Matchmaker: the game server) `{age_state, consent?:{granted, by?}}` | `200` the state as stored; any state; `consent.by` defaults to `game_server`. |
| anything else | `404` |

The board read is the one route on this listener that answers other players' numbers rather
than one player's own. It is on the Matchmaker's key because the caller is the same game
server that awards the points and reads them back — a second key would grant
the same caller nothing and cost another secret.


The roster has two readers and the lobby has one. Chat asks the roster for one reason: a party
channel's audience is Session's answer at the moment of the read, so a party that gained or lost a
member cannot leave chat holding a stale allow-list. Chat cannot read the lobby, cannot move a
party's state and cannot write a match event — the row for the roster names both keys, and every
other row names the Matchmaker's alone.

The two party reads are not one route with a flag. `GET /internal/session/parties/{party_id}`
is the lobby as the Matchmaker sees it — state, settings and each member's presence, which
is what its state changes need. The roster is membership only, and it exists because a
match's players must not depend on presence: a member whose heartbeat lapsed is still in
the party, and still in the match it was formed into. Nothing else is on the roster route,
so no field on it can drift from what a roster means.

Every path needs `Authorization: Bearer <session_allocator.key>`, compared in constant time
(`internal/servicekey`). A missing, malformed or unknown key is `401 unauthorized` on every
path, the fallback included, so a caller without the key cannot learn which paths exist.
Without `SESSION_CALLBACK_KEY_PATH` every call is `401`. Each route needs a key its row names: the Allocator's
key on a Matchmaker route, the Matchmaker's (`session_matchmaker.key`) on the callback, or
chat's (`session_chat.key`) on a Matchmaker route it does not read, or the economy's (`session_economy.key`) on anything but the per-player profile read, is `403 forbidden`. The listener has the same request
ID, access log and metrics as the public one.

### Metrics listener (`SESSION_METRICS_ADDR`)

| Route | Behaviour |
|---|---|
| `GET /healthz` | Always `200 ok` once the process is listening. |
| `GET /readyz` | `200` once startup finished **and** Postgres, Valkey and both JWKS are healthy; `503` otherwise, with **every** failing reason in the body. |
| `GET /metrics` | Prometheus. |
| `/debug/pprof/*` | Runtime profiles. |

None of these exist on the public listener. The Postgres probe behind `/readyz` is cached for
10 s so that probes do not become database load; the Valkey probe is a single `PING` on a
multiplexed connection; the JWKS checks read in-memory maps.

The checks run on their own context with a 2 s deadline, not on the request's. The deploy
probe (`deploy/scripts/lib.sh`) sends its request through `nc`, which half-closes the
connection, and Go cancels the request context when it sees that. A probe that gives up is
never cached as a Postgres failure.

### Error shape (COM-5)

Every 4xx and 5xx from the public listener, including `404` and `405`:

```json
{ "error": { "code": "invalid_signature", "message": "...", "request_id": "..." } }
```

`request_id` echoes the inbound `X-Request-Id`, or mints a UUIDv7 if Gateway did not supply
one; the same value is returned in the `X-Request-Id` response header. `api.WriteError` is
the only thing that writes an error status.

### Metrics and logs (COM-10)

Metric names are `session_<thing>_<unit>`; labels are limited to `route`, `method`, `status`,
`domain`, `reason`, `result` and `source`, each with a fixed set of values:

- `session_http_requests_total{route,method,status}`
- `session_http_request_duration_seconds{route,method}`
- `session_token_rejected_total{domain,reason}`
- `session_build_info{version}`
- `session_rules_polls_total{result}` and `session_rules_release_id` (LB-1)
- `session_release_checks_total{result}`: `current`, `outdated`, `missing`, `invalid`,
  `unchecked` (SE-8)
- `session_launch_total{result}`: `in_game`, `no_capacity`, `allocator_unavailable`,
  `superseded` (LB-3)
- `session_return_total{source}`: lobbies returned from a match, by `callback` or `repair`
  (LB-4)
- `otomo_online_players`: players whose last heartbeat is under 60 s old, set every 15 s
  (SE-3). The one metric without the `session_` prefix, because the Dashboard overview
  queries `max(otomo_online_players)`. Every Session copy exports the same global count, so
  the max over copies is the truth and a sum would over-count (design/38-replica-audit.md).

`route` is the path part of the **ServeMux pattern** that matched (`/api/player/session/me`,
or `/api/player/session/friends/requests/{player_id}/accept`), never the raw URL, so it stays
bounded and cannot leak identifiers; the method is its own label, and the catch-all is
`route="unmatched"`. One JSON access-log line per request carries `method`, `route`, `status`,
`duration_ms` and `request_id`. Player ids, staff ids, raw URLs and request IDs are never
metric labels.

---

## Data model (SES-A2)

Seven tables in `migrations/00001_init.sql`. The constraints are the point: each one is an
invariant a handler would otherwise have to remember.

| Table | Key | Holds |
|---|---|---|
| `player_profile` | `player_id` | `display_name`, `discriminator`. Unique on `(lower(display_name), discriminator)`, so "add by the name you see" is unambiguous; plain index `player_name_key_idx` on `lower(normalize(display_name, NFC))` serves the `names.unique` lookup; name non-empty, discriminator `1..9999`. |
| `friendship` | `(player_lo, player_hi)` | `state` in `('pending','accepted')`. **Stored with the lower uuid first and `CHECK (player_lo < player_hi)`**, so A→B and B→A cannot become two rows. |
| `block` | `(blocker, blocked)` | `CHECK (blocker <> blocked)`. No extra index: the primary key is the only lookup. |
| `party` | `party_id` | `leader_id`. |
| `party_member` | `player_id` | `party_id` with `ON DELETE CASCADE`. **The primary key is the rule "one party per player"** — joining a second party fails rather than needing a check. |
| `party_invite` | `invite_id` | `UNIQUE (party_id, to_player)`: re-inviting refreshes `expires_at` instead of creating a second live row. Indexed on `expires_at` for SES-D5's per-minute cleanup. |
| `friend_invite` | `invite_id` | A player's one shareable friend code (migration `00012`): unique on `owner_id` (one invite) and on `code` (the redeem lookup), `code` checked against the alphabet and length, `redemptions >= 0`, cascades with the profile. |
| `audit_log` | `id` | Staff actions (SES-A5), and a row for each saved loadout (`loadout.save`), whose actor is the player. |
| `player_rank` | `(player_id, rule_type)` | Battle points per battle rule type (migration `00007`), `points >= 0`, and `tier`, the step those points fell in at the last write. A row exists only once something has been awarded; no row reads as the rule type's `start_points` (`session.rank`, 0 by default). The column's `CHECK (points >= 0)` is the lowest a floor can be. Migration `00010` adds `player_rank_board_idx (rule_type, points DESC, player_id)`, the index the ranking board reads one page with — equality on the rule type, then the board's own order, `player_id` included so the tie-break is part of the index and the order is total. |
| `player_rank_award` | `(award_key, player_id, rule_type)` | The awards already applied, keyed by the caller's name for them (a match id). **The primary key is the idempotency rule** — a replayed key inserts nothing — and it is written in the same transaction as the points it causes. |
| `player_follow` | `(follower_id, followee_id)` | The asymmetric relation (migration `00008`): one row per direction, so "X follows Y" and "Y follows X" are separate rows, with `CHECK (follower_id <> followee_id)`. The primary key is the idempotency rule — following twice inserts nothing — and each direction has its own ordering index, because a composite key serves only a prefix of itself. |

`audit_log` uses **text**, not `uuid`, for `actor_id`: the actor is a staff account id from
PHP Admin Auth, which this service does not own and must not assume has any particular shape.
Nothing in the log is a foreign key, because the log is read long after the rows it names may
be gone.

`audit_log` rows are written **in the caller's transaction** — `store.WriteAudit` takes a
`pgx.Tx` — so an action and its record commit or roll back together. There is no queue and no
background writer, because a staff action that happened without a log line is worse than one
that failed.

The rank tables carry no foreign key to `player_profile` either, for the same reason: the
player id is Auth's and this service never mints one. `player_rank.tier` has no `CHECK` on its
values, because the set of tiers is the `session.rank` policy's and adding one must not need a
migration; it is the tier at the last write, and a read derives the tier from the ladder in
force instead.

### Battle points and rank (`session.rank`)

A player's battle points per battle rule type, and the tier they earn. There is **no rating**:
`design/19-milestone-2-plan.md` puts skill- or rating-based matching out of scope ("there is no
rating anywhere in otomo, and inventing one is a design of its own"), so Session stores points a
match reports and derives a tier from them. Nothing decays, resets or compares players.

- The policy comes from the `session.rank` Config namespace (`internal/rank`), and **every number in
  it is the game's, not Session's**:

  ```json
  {
    "rule_types": ["ranked", "casual"],
    "start_points": 1000,
    "floor": 0,
    "ceiling": 5000,
    "outcomes": { "win": 25, "loss": -15, "draw": 0 },
    "rules": {
      "casual": { "start_points": 0, "floor": 0, "ceiling": 1500, "outcomes": { "win": 10, "loss": -5 } }
    },
    "tiers": [
      { "key": "bronze", "min_points": 0 },
      { "key": "silver", "min_points": 500 }
    ]
  }
  ```

  | key | default | meaning |
  |---|---|---|
  | `rule_types` | `["ranked"]` | The closed set Session accepts an award for and lists on a read. |
  | `start_points` | `0` | Integer >= 0. The points a player holds in a rule type before any award. A player with no row reads as this on `GET /rank`, `GET /rank/{rule_type}`, the board (listed at it, and `you`), the internal per-player read and `RankStanding`; a first award adds to it. |
  | `floor` | `0` | Integer >= 0. An award's result is raised to it. |
  | `ceiling` | none | Integer. An award's result is lowered to it; absent means unbounded. |
  | `outcomes` | `{}` | Name -> integer delta (names `^[a-z][a-z0-9_]{0,31}$`, at most 32, each within +-1,000,000). Lets a game server report *what happened* (`outcome: "win"`) instead of computing points. |
  | `rules` | `{}` | Per-rule-type overrides, keyed by a rule type that is in `rule_types`. An entry may state any of `start_points`, `floor`, `ceiling`, `outcomes`; a key it states **replaces** the top-level key whole (`outcomes` maps are not merged — an empty `{}` clears them), a key it leaves out keeps the top level's. An entry cannot remove a ceiling the top level sets. |
  | `tiers` | one tier at 0 | Lowest first; each begins after the one before it. |

  Validation, applied to the top level and to every rule type's *effective* policy, all problems
  reported together: `floor <= start_points <= ceiling` (when a ceiling is set), start, floor and
  ceiling within 0 to 1,000,000,000, `tiers[0].min_points <= floor` (every reachable total has a
  tier; with the default floor of 0 that is the old "first tier begins at 0"), outcome names and
  deltas as above, and a field the document does not define is an error. A document without any of
  the new keys behaves exactly as before them. The tier of a point total is the last tier that
  begins at or below it, so a floor above 0 simply never reaches the tiers beneath it.
- `rank.Defaults()` is deliberately **one tier**: with no `session.rank` published, Session
  invents no thresholds, every player is in the lowest tier and points accumulate against it. A
  game that wants tiers publishes them.
- `rank.Loader` follows the document the way `rules.Loader` follows `session.rules`: the server
  manifest every `SESSION_RULES_POLL`, the blob by its SHA-256, the last good ladder through any
  failure, and the defaults when a release stops carrying the namespace.
  `session_rank_polls_total{result}` and `session_rank_release_id` are its metrics.
- A write (`POST /internal/session/rank/awards`) is one transaction: check the player has a
  profile, claim the award key, `SELECT ... FOR UPDATE` the row (a first award inserts it at the
  rule type's `start_points`), add the delta clamped to `[floor, ceiling]`, recompute the tier. The
  delta is the body's `delta`, or the policy's value for the body's `outcome` — never both. The award key's primary key is what makes a retry a no-op.
- A read is answered from the ladder in force, so a published change re-tiers a player on their
  next read; the stored `tier` column catches up on their next award and is what a query would
  order a leaderboard by without Session's policy in hand.
- The ranking board (`GET /api/player/session/rank/board`, and the same page on the Matchmaker's
  key at `GET /internal/session/rank/board`) is the one read that compares players: one page for
  one rule type, ordered by `points` descending and then by `player_id` ascending. The tie-break
  is part of the answer, not a detail: without it two requests could walk the same tied rows in
  different orders and LIMIT/OFFSET paging would show one player twice and skip another. It is
  also why `player_id` is in `player_rank_board_idx` (migration `00010`) — the order the database
  walks is the order the handler answers, on every request.
- A player with no awards has no `player_rank` row and holds `start_points`, so the board is three
  ranges read one after another: the rows **above** the start (`player_rank_board_idx`), the
  **unranked band** — every listed player at the start, with no row or a row sitting exactly there, in
  `player_id` order, read from `player_profile` — and the rows **below** the start (nothing, unless
  the start is above the floor). With `start_points` 0 that is the scored players followed by the
  zero-point tail, as before. A **named** player who has never played is listed, at `start_points` in
  its tier. "Named" is `player_profile.name_changed_at` — the player has chosen a name rather
  than keeping the server's `Player4417` placeholder — because that is the only thing in the
  schema that tells the two apart. The player route lists named players only (`named_only`
  defaults to true, so players who have chosen a name are listed by default and placeholder names do not fill a public list; pass `named_only=false` for every player); the internal route lists everyone.
- The caller's own line is the player route's second half: `you: {position, points, tier}`,
  whether or not their row is on the page they asked for. When the row is on the page the
  position is the page's offset and costs no second read; when it is not,
  `store.RankStanding` (given the rule type's `start_points`) counts the rows ahead (more points, or the same points and a lower
  `player_id`) and, since a player with no row holds `start_points`, the players with no row when the
  start is above the caller's points, or level with it and of a lower id (
  with a start of 0). A position is a count, not a stored column: a column holding one would have to
  be rewritten for every award behind it.

---

## The event stream (SES-A3, SES-A4)

Per-player, in Valkey:

| Key | Holds |
|---|---|
| `events:{player}` | The last `EventCap` events, as a list of JSON documents. |
| `events:seq:{player}` | The sequence counter. |
| `notify:{player}` | The pub/sub channel a long-poll waits on. |

`Publish` is **one Lua script** (`internal/events/publish.lua`): `INCR` the counter → build
the document → `RPUSH` → `LTRIM` to the cap → `EXPIRE` both keys → `PUBLISH`. That atomicity
is the whole reason the script exists: a read-modify-write built from separate commands would
let two producers take the same sequence number, and the test that proves it races 8 producers
against one stream and asserts the exact set of numbers rather than a count.

The oldest retained sequence is **derived, not stored**: `seq - LLEN + 1`. `Read` gets the
counter and the list from one script (`internal/events/read.lua`), so a publish cannot land
between the two reads. `events.NeedsResync` asks for a resync when `after < seq - length`
(events were trimmed away) or when `after > seq` (the stream expired and started again from 1,
so the client's cursor belongs to a stream that no longer exists).

`Read` tolerates a missing counter (a stream nothing has been sent to yet, or one whose keys
have expired) and reads it as 0. The counter's absence is the ordinary state of a brand-new
player, not a failure.

### The long-poll (SE-4)

`GET /events?after=` is served by `internal/api/events.go` with an `events.Hub`:

- Each instance holds **one** pattern subscription, `PSUBSCRIBE notify:*`
  (`events.Client.Subscribe`), and passes each wake-up to the poll waiting for that player on
  this instance. The hand-off never blocks: each poll has a wake channel with room for one.
- A poll registers with the hub **before** its first read, so a publish between the read and
  the wait is not missed. It answers at once when events wait, and otherwise when woken, when
  `SESSION_EVENT_HOLD` ends (`[]`), or when the client leaves.
- One poll per player per instance: a newer poll ends the older one, which answers `[]`.
- Every (re)subscription wakes every waiting poll, since wake-ups sent while unsubscribed are
  lost.
- On shutdown the hub is closed, so held polls answer `[]` at once and the server's shutdown
  does not wait out a hold.

### Game rules (LB-1)

Party size, name rules (including `names.unique`), the rename cooldown, lobby settings and the friend-invitation limits come from the `session.rules`
Config namespace (`internal/rules`). Handlers read them from a `rules.Source` on every
request, so a new release changes behaviour on the next request.

- `rules.Defaults()` equals the seeded document (`TestDefaultsEqualTheSeed`), and is what
  applies until a release carries `session.rules`, or when the loader is off.
- `rules.Loader` polls `GET {SESSION_PATCH_URL}/internal/patch/server-manifest/{channel}`
  every `SESSION_RULES_POLL` with `If-None-Match`. On a new manifest it fetches the
  `session.rules` blob from `/internal/patch/blob/{sha256}`, checks its SHA-256, and parses
  it over the defaults: a field the document leaves out keeps its default, and
  `lobby.settings` replaces the default settings as a whole.
- `Rules.Validate` applies the schema's ranges and the two checks the schema cannot state:
  `names.max_length >= names.min_length`, and each lobby setting's `default` is one of its
  `allowed` values.
- Anything that fails (Patch unreachable, a hash mismatch, a bad document) keeps the last
  good rules. `session_rules_polls_total{result}` counts `not_modified`, `loaded`,
  `rejected` and `error`; `session_rules_release_id` is the release in force (0 on the
  defaults). The loader never affects readiness.

### Renaming from the game

`PATCH /me` is the whole rename; the rules (`names.min_length`, `max_length`, `allowed_pattern`, `reserved`, `rename_cooldown_hours`, `unique`) are `session.rules`, read on every request.

- **Which rule failed.** A refused name keeps the stable code `invalid_display_name`. `error.details.rule` names the rule (`required`, `encoding`, `length`, `characters`, `reserved`), and `min_length` and `max_length` are the limits in force, so a game can explain it in its own words.
- **The cooldown.** `429 rate_limit_exceeded`, as before, with `Retry-After`. `error.details` carries `retry_after_seconds` (the same number), `retry_at` and `cooldown_hours`. The code is unchanged so M2 clients keep working.
- **When the next rename is allowed.** `GET /me` and the `PATCH /me` answer carry `next_rename_at`: the last rename plus the cooldown in force, or `null` when a rename is allowed now (never renamed, cooldown over, or no cooldown). It is worked out with Session's clock and is advisory; the rename itself checks with the database clock.
- **The number.** The player keeps their discriminator unless the new name already has it, and otherwise gets a free one, retried on a unique clash (up to 10 tries, then `409 name_unavailable`).
- **Races.** The rename locks the player's row first, so several renames by one player at once give exactly one rename and the rest meet the cooldown it started. Players taking the same name at once all succeed with different numbers (`names.unique` off), or exactly one wins (`names.unique` on, see below).
- **The event.** A saved rename sends `profile.renamed {player_id, display_name, discriminator}` once to each accepted friend (online or not; the stream keeps it for its 10 minute TTL) and to each other member of the player's current party. A rename to the current name changes nothing, starts no cooldown and sends nothing. Like every event it is a hint. A friend list or party that cannot be read is logged, and the rest are still told.

### Display names and `names.unique`

A display name is `display_name` plus a `discriminator` ("Name#1234"), unique together (case-insensitively), so by default two players may share a bare name. A game whose UI draws no discriminator can declare the bare name unique instead, in `session.rules`:

```json
{ "names": { "unique": true } }
```

`names.unique` is a boolean; absent or `false` keeps the behaviour above exactly. When `true`, `PATCH /me` to a name another player already holds is refused `409 name_taken`.

- **Comparison.** Names compare by `lower(normalize(display_name, NFC))`, computed by Postgres on both sides: Unicode composed form, then lower case. "Name", "name" and a decomposed spelling of the same accents are one name. `lower` is the simple case mapping, not full case folding ("ss" and "ß" differ), like the reserved list's `strings.EqualFold`. The reserved list itself is unchanged (no normalisation). The discriminator takes no part.
- **Not a clash.** The caller keeping their own name, or changing only its case or form, is allowed (the check excludes the caller's own row). A case-only change is still a rename and still waits out the cooldown.
- **Race safety.** A unique index cannot depend on a policy flag, so the rename transaction serialises on the name: once it holds the player's row lock and has passed the cooldown, it takes `pg_advisory_xact_lock(<name class>, hashtext(key))` for the normalised key, then looks for another holder. Two renames to one name queue on the lock; the second looks only after the first has committed, so it sees the first's row and is refused. Renames to different names never wait on each other, nothing is locked when the policy is off, and a hash collision only makes two different names wait. The lock ends with the transaction. The lookup uses `player_name_key_idx` (migration `00013`, an expression index on the same key; not unique).
- **Existing data.** Turning `unique` on renames nobody. Duplicates already in the table stay, keep working, and may keep their name; only later renames are checked. Turning it off again allows duplicates again.
- **Checking first.** `GET /names/check?name=` answers `{available, reason?}` under the same rules, so a client can validate as the player types. It is rate-limited per player (30 a minute, `NameCheckLimit`) with the same limiter as friend requests, answers `429 rate_limit_exceeded` beyond it, and is classed `session.read`.

### Content release enforcement (SE-8)

Every player route, after the token check, compares the client's `X-Otomo-Release` with the
`release_id` of the live head of `SESSION_RULES_CHANNEL` (decision D5 in doc 13). Staff routes
are exempt. Implemented in `internal/server/release.go`.

| Request | Answer |
|---|---|
| `X-Otomo-Release` equals the head | passes |
| any other release, older or newer (a rollback moves the head down) | `409 release_outdated`; the client re-runs Patch and retries once |
| not a positive integer | `400 invalid_release` |
| no header | passes while `SESSION_REQUIRE_RELEASE_HEADER=false`; `409 release_outdated` once it is `true` |
| the head is not known (no Patch key, or Patch has not answered since start-up) | passes |

The head comes from the rules loader's poll of the server manifest, which Patch answers
with `X-Otomo-Release` (CF-3); it does not add a second poll. It is updated on every `200`,
even when the release carries the same rules. Because the poll runs every 60 s, a client
that patched to a release published since the last poll would otherwise be refused, so a
mismatch first asks Patch again (`Loader.Refresh`): at most one poll per 5 s, never waiting
for a poll already running, and giving up after 2 s. `session_release_checks_total{result}`
counts `current`, `outdated`, `missing`, `invalid` and `unchecked`.

### Ops gates

Every player route runs the gate (design/25-ops-gates.md), inside the token
guard and before the release check, so an outdated build is told to update before it is
told to re-patch (R38). Staff routes are not gated. Session enforces even though the
gateway already did, so a request that skips the gateway gets the same answer. The
decision is `gatepolicy.Evaluate` over ops's snapshot, and each route's class is in
`internal/api/routes.go`. `internal/server/gate.go` is the middleware, and
`services/gatepolicy/enforcer` holds the snapshot.

Until the first snapshot the gate is unarmed and passes everyone. A failed fetch keeps
what is held, so an ops outage never lifts a gate.

With `GATE_ENFORCE_MAINTENANCE=enforce`, inside a hard window a class that is not exempt
gets `503 maintenance` with `Retry-After: 60`, and an exempt class, or any class in a
warning window, passes with `X-Otomo-Maintenance`, `X-Otomo-Notice-Id` and
`X-Otomo-Notice-Title`. With `GATE_ENFORCE_CLIENT_VERSION=enforce`:

| Request | Answer |
|---|---|
| `X-Otomo-Client-Version` at or above the platform's minimum | passes |
| below it, or not `MAJOR.MINOR.PATCH` | `426 client_outdated`, `details.reason` `below_minimum` |
| no header | `426 client_outdated`, `details.reason` `missing_version` (passes in `warn`) |
| the release has no gate and no `min_client_version` | passes |

Hard maintenance is answered first, and a warning notice is never put on a 426 (R32).

`X-Otomo-Platform` picks the minimum (`windows`, `linux`, `macos`, `ios`, `android`,
`web`, `other`; anything else is `default`). The minimum is the release's or an enforcing
operator gate's, whichever is higher. The 426 body carries the block in
`error.details.client_update`, its message rendered for `Accept-Language`, and is the
same body Config's preview shows. Metrics: `gate_decisions_total{service,decision,reason,class}`,
`session_client_version_checks_total{result}`,
`gate_client_outdated_total{service,platform,launcher}` and
`gate_update_platform_unmapped_total{platform}`; the client's version is logged, never a
label.

### Launch (LB-3)

`POST /party/launch {"revision"}` is the leader's call from `forming` with every member
ready (doc 14 §2, §3). It runs in three steps, and the Allocator is never called inside a
transaction:

1. `store.StartLaunch` locks the party, checks leader, revision, ready flags and that the
   settings still fit the rules in force, and commits `launching`. The handler answers
   `202` with the party and sends `party.updated`. A second press finds `launching` and
   answers `202` without starting anything, so two presses start one allocation.
2. `launch.Launcher` asks the Allocator (`POST /internal/allocations`, 5 s deadline,
   `allocator_session.key`) in the background.
3. On success `store.FinishLaunch` commits `in_game` with the allocation's id, address and
   port, and each member gets their own `party.launching` carrying only their own ticket.
   On failure `store.FailLaunch` commits `forming` again, ready flags kept so the leader can
   retry, and every member gets `party.launch_failed{reason}`: `no_capacity` when the
   Allocator has no free game server, `allocator_unavailable` for anything else.

Both finishers act only while the party is still `launching`, so a duplicate finisher
changes nothing. Every 10 s a sweep repeats the Allocator call for parties `launching` for
more than 15 s (a restart mid-launch); the Allocator is idempotent per party, so this never
reserves a second server. `session_launch_total{result}` counts the outcomes, with
`superseded` for a finisher that found the work already done.

`POST /party/launch/ticket` asks the Allocator for a fresh ticket for the caller while the
party is `in_game`, for a client that missed `party.launching`, resynced, crashed or held
an expired ticket. Session never stores a ticket, and `GET /party` never shows one.

### Return from a match (LB-4)

A match ends when the Allocator calls back (above), or, if that callback is lost, when the
repair poll finds out:

- **Callback.** `store.ReturnFromGame` runs one conditional update,
  `WHERE party_id = $1 AND state = 'in_game' AND allocation_id = $2`, to `forming`, clears
  the allocation, address and port and every `ready`, and bumps `revision`. Every member
  gets `party.updated` and `party.returned{party_id, revision, reason}`. A party that is
  gone (disbanded mid-match) or already back, or one on another allocation, matches no row,
  and the callback still answers `204`.
- **Repair poll** (`launch.Returner`, doc 14 §6). Every 30 s, for each party `in_game` for
  more than 30 s, Session reads the allocation back (`GET /internal/allocations/{id}`). If
  it is not live (`reserved` or `active`), the party is returned the same way with the
  allocation's `end_reason`; an allocation the Allocator does not know is returned as
  `ended`. Any other error stops the round, and the next round asks again. The poll needs
  `SESSION_ALLOCATOR_KEY_PATH`.

Both paths go through the same update, so a callback racing the poll returns the party
once. `session_return_total{source}` counts returns by `callback` and `repair`.

During `launching` and `in_game` only leaving is allowed (doc 14 §2): a leaver does not
cancel the match for the others, a leader who leaves hands over as usual, and the last one
out disbands the party. Kick and promote answer `409 party_locked`.

### The Valkey instance

SES-A3's settings, as run locally:

```conf
bind 127.0.0.1
port 6379
maxmemory 256mb
maxmemory-policy noeviction     # evicting from the stream drops events a client has not read
save ""                         # it is a rolling window with its own TTL; not a source of truth
appendonly no

user default off                       # the service must authenticate
user session on >CHANGE_ME ~events:* ~notify:* ~presence:* ~ratelimit:* &notify:* +@all
```

The ACL is least-privilege: the service may touch only the four key families and the one
channel it uses. `SESSION_VALKEY_URL` carries that username and password, so it is a secret
and belongs in the credential-backed env file (COM-9), not in a compose file.

The deployed Valkey (`deploy/valkey/valkey.conf.example`, rendered by
`generate-secrets.sh`) sets `requirepass` on the default user instead, which Session uses.

### Presence (SE-3)

| Key | Holds |
|---|---|
| `presence:{player}` | Hash: `status`, `updated_at` (unix ms of the last beat). Expires 60 s after the last beat. |
| `presence:online` | Sorted set: every player, scored by their last beat (unix ms). |

- `POST /presence/heartbeat` is **one Lua script** (`internal/presence/heartbeat.lua`): if
  the last beat was under 10 s ago it answers with the wait (`429` and `Retry-After`) and
  changes nothing; otherwise `HSET`, `EXPIRE 60`, `ZADD`, and it returns the previous
  status. Two beats racing from one player cannot both pass the limit.
- A status change, including coming online, sends `presence.changed{player_id, status}` to
  each accepted friend who is online (doc 04 §4: friends only).
- Every 15 s each instance trims the set (`trim.lua`: `ZRANGEBYSCORE` then
  `ZREMRANGEBYSCORE` below now minus 60 s, in one script, so each player who went offline
  is returned to exactly one instance), tells their online friends they are `offline`, and
  sets `otomo_online_players` from `ZCOUNT presence:online (now-60s +inf`.
- A player is offline 60 s after the last beat: the hash has expired, so `GET /party`
  shows `offline`, and the count no longer includes them whether or not the trim has run.
- `GET /party` reads every member's status in one pipeline of `HGETALL`s. If Valkey cannot
  answer, the party is returned without statuses rather than failing.
- Presence shares the event stream's Valkey connection (`events.Client.Conn`).

### Offline party members

A player who stays offline (no presence lease) for 5 minutes leaves their party (`internal/reaper`): every instance checks party members' presence once a minute and removes them the way `POST /party/leave` does, so the leader hands over, the rest get `party.updated`, and the last one out disbands it. A party is not held by someone who left, and a player who comes back later starts at a table of their own. Each instance remembers since when it has seen a player offline, so a restart only delays a removal.

### Friends and blocks (SE-5)

A player is found by `display_name` (without case, as the unique index compares) and
`discriminator`, a JSON number. A friendship is one `friendship` row, lower id first, in
`pending` or `accepted`; `requested_by` says who asked.

- **One lock order.** Every friend change first locks both players' `player_profile` rows,
  lower id first. So two players asking each other at the same moment end as one accepted
  friendship (the second request finds the first and accepts it), and two accepts cannot
  take a player past `session.rules` `friends.max_friends`.
- **Events**, after commit: `friend.request{player_id, display_name, discriminator}` to the
  one asked, `friend.accepted{...}` to the one who asked (also on an auto-accept), and
  `friend.removed{player_id}` on a decline, a removal, or a block that ended a friendship.
- **Block** (`store.Block`) is one transaction: insert the block, delete the friendship or
  request, and delete every party invite between the two, in either direction. After it,
  neither player can send the other a friend request or a party invite (`403 blocked`), and
  `AcceptInvite` refuses an invite between them that raced the block. Nothing tells the
  blocked player they were blocked.
- **`GET /friends`** is one SQL query (friendships joined to profiles), then one Valkey
  pipeline of `HGETALL presence:{friend}` for every accepted friend (SES-C4). If Valkey
  cannot answer, friends are listed without a status.
- **Rate limit** (SES-C5): at most 20 `POST /friends/requests` per player per hour, a
  fixed window in Valkey (`internal/ratelimit`, key `ratelimit:friend_request:{player}`),
  so it holds across instances. Past it: `429 rate_limit_exceeded` with `Retry-After`.

### Friend invitations

A player has one invite code to share (a link, a QR code, a typed string). Whoever redeems it
and the player who shared it become friends at once, because both consented: one by sharing,
one by redeeming. It is a generic social primitive; the platform knows nothing about what a
friendship is for.

- **The code** is 12 characters of `23456789ABCDEFGHJKMNPQRSTUVWXYZ` (no `0 O 1 I L`, so it
  survives being read aloud or typed from a screenshot; about 59 bits), drawn from
  `crypto/rand` without modulo bias. Redeeming ignores case, spaces and hyphens. It is
  **stored as shown, not hashed**: the owner reads it back on every `GET`, which a hash cannot
  do. What it grants is the ability to become the owner's friend, which the owner can hand to
  anyone anyway and revoke by rotating, and guessing is bounded by the redeem rate below. It
  is never logged and never in an event.
- **One row per player** (`friend_invite`, migration `00012`): the unique index on `owner_id` is
  the "one active invite" rule, the unique index on `code` is what redeem looks up by. Rotating
  deletes the row and inserts another, so the table does not grow with rotations and a revoked
  code is simply unknown. Expiry is not a column: `created_at` plus the policy's ttl is checked
  at redeem time against the database clock, so a policy change applies to codes already out.
- **Redeem** is one transaction taking the friend-change lock order (both profile rows, lower id
  first) and then the invite row. So redeems of one code are serialised with each other, with a
  rotate, and with friend requests between the same two players: two concurrent redeems of a
  `max_redemptions: 1` code make exactly one friendship. The friendship is the single
  `friendship` row, so a request pending in either direction becomes the accepted friendship.
  Decided in this order: unknown or revoked code `404`; your own `400`; **already friends `200`**
  (before the cap and the expiry, so a retried redeem succeeds however many redemptions the code
  had left; it counts nothing and publishes nothing); expired or used up `404`; blocked `403`;
  over `friends.max_friends` for either side `409 friend_limit`.
- **Events**, after commit, the same `friend.accepted{player_id, display_name, discriminator}` an
  accept sends, but to **both** players, each about the other.
- **Redeem rate**: every attempt counts (a wrong code as much as a right one, a malformed one
  too) in the `ratelimit` counter `invite_redeem:{player}`, per redeeming player, across
  instances. Reading and rotating are not attempts.
- **Policy** is the `invites` section of `session.rules`, every field optional:

  | Field | Default | Meaning |
  |---|---|---|
  | `enabled` | `true` | `false` answers all three routes `403 invites_disabled`. |
  | `ttl_seconds` | absent: never expires | Seconds a code is redeemable after it was issued (1 to 31536000). |
  | `max_redemptions` | absent: unlimited | Times one code may make a friendship (1 to 1000000); the owner rotates a used-up code. |
  | `redeem_rate` | `{count: 20, window_seconds: 3600}` | Redeem attempts per player per window (count 1 to 1000, window 1 to 86400). |

  The seed (`services/config/internal/seed/seed/session.rules`) carries `enabled` and
  `redeem_rate` and a schema with titles and descriptions; a release without the section behaves
  the same. Durations are whole seconds, as in `chat.rules` and `matchmaking.rules`.

### Follows (asymmetric, added on top of SE-5)

A player *follows* another without their consent: one `player_follow` row from `follower_id`
to `followee_id`, with `created_at`. It is not friendship and does not touch it — "X follows
Y" and "Y follows X" are two rows and either exists alone, so a player's followers and the
players they follow are different lists. There is no request, no accept, no decline, no state
and no limit; following is a write the follower makes on their own.

- **Idempotent both ways.** The primary key is `(follower_id, followee_id)`, so following
  twice is one row (`ON CONFLICT DO NOTHING`) and following someone already followed answers
  `200`, not `409`; unfollowing deletes and answers `204` whether or not there was a row. A
  client that retries a tap needs neither outcome to be an error.
- **No self-follow** is `CHECK (follower_id <> followee_id)` in the migration, not only a
  handler check: a self-follow that got in would put a player in their own follower list, and
  the database can hold that rule for every writer including one added later.
- **Addressed by tag, unfollowed by id.** `POST /follows` takes `{display_name,
  discriminator}` — the same tag and the same `store.FindPlayer` lookup `POST /friends/requests`
  uses, because that is what a social screen has in hand: the search result it just showed,
  "Tanuki#4417". `DELETE /follows/{player_id}` takes the id that search and both lists answer
  with, the split friends already use (request by tag, remove by id).
- **The token is the subject.** No follow path or body names the follower; `{player_id}` is
  only ever the player being acted on. One player's token cannot follow or unfollow for
  another, and a body that carries a `player_id` is refused as `400 invalid_body` before the
  store is reached.
- **Blocks win.** `store.Follow` checks `blockedEither` in the same transaction as the write,
  under both players' profile locks (the friend lock order), so a block in either direction
  answers `403 blocked` and no row is written. Both lists and both counts apply the same
  predicate as a `NOT EXISTS` filter, so a blocked player appears in neither direction's list
  and is in neither count.
- **A block hides, it does not delete.** An existing follow survives a block and reappears
  when the block is lifted. A block is a visibility rule, and deleting would forget a choice
  the follower made with no way to undo it — unblocking would restore nothing. The friend
  model deletes because a friendship is mutual, so a block is a statement about both sides'
  consent; a one-way follow was never mutual.
- **Ordering.** Both lists are most recent first, then by `player_id`, so a page is stable.
  The primary key serves "does A follow B" and the following side; one ordering index per
  direction serves the two lists and the two counts.
- **No events, no presence, no fan-out.** Following publishes nothing to Valkey: a list is
  read, not pushed. A `follow.created` event, fan-out to a player's followers, the followed
  player's presence in a list, and a follower limit are not in this change.

---

## Player data: age, export, erasure, retention

design/41-player-data-rights.md is the design; docs/guide/privacy-and-player-data.md is the
operator's data map. In short:

- **Age and consent** (`player_age`): `unknown` (no row, the default), `minor` or
  `verified_adult`, with consent granted by a guardian, a platform, staff or a game server.
  `GET /internal/session/players/{player_id}/age` answers chat, the economy and the
  Matchmaker's key with `restricted` (a minor nobody has consented for); chat and the economy
  apply their own configured limits. `PUT` on the same path is the game server's write;
  `PUT /api/admin/session/players/{id}/age` is the audited staff correction (live_ops).
- **Requests** (`data_request`, `data_request_step`): `POST /api/player/session/me/data-requests`
  (the player's own, with a cool-down on both kinds and the export interval) and
  `POST /api/admin/session/players/{id}/data-requests` (admin, audited, due at once). The worker
  in `internal/privacy` claims a due request under a lease, calls
  `GET`/`DELETE /internal/<service>/subjects/{player_id}` on each service in order (an erasure
  ends with Session's own data and then Auth's account), and records each answer as that step's
  outcome. A failed step is retried after `SESSION_PRIVACY_BACKOFF` and later steps wait; after
  `SESSION_PRIVACY_FAIL_AFTER` attempts the request fails and staff retry it. A crash leaves the
  request to whichever copy claims it when the lease runs out; finished steps are not repeated.
- **Session's own subject**: every table that names the player (profile, age, friendships both
  sides, blocks either way, follows either way, party membership through the ordinary leave, party
  invitations, friend invite, loadouts, ranks and awards, extension writes, display slots) is
  exported and deleted, and so are the event stream and presence in Valkey. Staff audit rows are
  kept under the player id, which no longer resolves; the request records are kept for
  `SESSION_RETENTION_DATA_REQUESTS`.
- **Retention**: see the `SESSION_RETENTION_*` rows above. Party invitations expire and are swept
  every minute; offline party members are removed by the reaper; everything else is the player's
  current state and lives as long as the account.

## Tests

```sh
go test -race ./...          # everything that needs no infrastructure
```

Three suites are gated on the environment and **skip** with a message when it is absent, so a
machine without Postgres or Valkey still runs the rest:

| Suite | Gate | Covers |
|---|---|---|
| `internal/store` | `SESSION_TEST_DATABASE_URL` | The migrations (twice, cleanly), every constraint above, and that `WriteAudit` lives in the caller's transaction — proved by rolling back and counting rows. |
| `internal/store` (invites), `internal/api` (invites) | `SESSION_TEST_DATABASE_URL`, and for the handlers `SESSION_TEST_VALKEY_URL` too | Friend invitations end to end: both directions and both events, pending requests cleared, idempotent retry, self, blocks either way, the friend cap, rotate revoking, `ttl_seconds`, `max_redemptions` and the race on a one-use code (store and over HTTP), the redeem rate against a real Valkey, `enabled: false`, and the index plans. The handler tests migrate a schema of their own, so they run beside the store tests. |
| `internal/events` | `SESSION_TEST_VALKEY_URL` | The producer script: contiguous sequence numbers, the cap, the derived resync, both TTLs, and 8 concurrent producers never sharing a number. The subscription: an event produced through one client wakes a poll held on another instance's hub within 100 ms, only the addressed player is woken, and shutdown closes the hub. The hub, the resync rule and the long-poll handler are also tested without Valkey. |
| `internal/presence` | `SESSION_TEST_VALKEY_URL` | The heartbeat script: the lease and its 60 s TTL, the online score, one beat per 10 s (and one of ten racing beats written), offline without a lease, and a player trimmed once, 60 s after the last beat, and no longer counted. The announcements and the gauge are also tested without Valkey. |

The store tests refuse a database whose name does not contain `test`, as insurance against a
typo pointing destructive tests at a real one. They create the schema themselves and leave
rows behind; point them at a database you do not care about.

Everything else — the verification reasons, the route table against §5, the HTTP boundary,
the metrics — needs no infrastructure and runs anywhere.

### CI levels, gateway smoke and load (SE-9)

`ci/services/otomo-session/unit_test.sh <sanity|functional|integration|security|scaling>`
runs a selection of these Go tests per Jenkins stage, and fails any level but sanity when
either test URL is missing. `smoke/session.hurl` walks two new players through every player
feature through the player gateway, and `load/presence-longpoll.js` is the k6 run of 2,000
clients heartbeating and long-polling. Both need the deployed stack; how to run them is in
[`load/README.md`](load/README.md).

### End-to-end smoke test

`smoke.sh` builds the binaries from the working tree and runs a real service against real
Postgres, real Valkey and two real JWKS endpoints, then checks the two-domain boundary in
every direction, the role bar on force-disband, `405`/`Allow`, the internal listener being
unreachable from the public one, request-id echo, the metric series, and a clean `SIGTERM`
exit. `smoke/keygen` is the stand-in for Auth and PHP Admin Auth: it generates one Ed25519
key pair per domain, serves their JWKS, and mints tokens.

It needs `go`, `curl`, a Postgres it may migrate and a Valkey — **not** Docker, so it runs on
a workstation:

```sh
go run ./smoke/keygen init /tmp/keys          # one key pair per domain
SESSION_DATABASE_URL='postgres://user:pw@127.0.0.1:5432/session_smoke' \
SESSION_VALKEY_URL='valkey://session:pw@127.0.0.1:6379/0' \
  sh smoke.sh
```

A local Postgres and Valkey, no Docker:

```sh
initdb -D /tmp/pgdata && pg_ctl -D /tmp/pgdata -o '-p 5433' start
createdb -h 127.0.0.1 -p 5433 session_smoke

valkey-server --port 6379 --maxmemory 256mb --maxmemory-policy noeviction \
  --user default off --user 'session on >pw ~events:* ~notify:* ~presence:* ~ratelimit:* &notify:* +@all' &
```

---

## Deploying

- The image runs on distroless `nonroot` (uid `65532`) and writes nothing to disk — its state
  is in Postgres and Valkey — so there is no volume to create or own.
- All three ports are `EXPOSE`d (8080 public, 8081 internal, 9090 metrics); none is
  published in compose, and only 8080 is ever a gateway upstream.
- An unavailable JWKS does **not** stop startup, unlike Postgres and Valkey. The service
  starts, rejects every token on that domain, and reports itself unready until keys arrive.
  That keeps a Session deploy decoupled from a deploy of Auth or PHP Admin Auth; the
  alternative would make every Session restart depend on both being up first.
- **Jenkins note:** `ci/services/Jenkinsfile` runs the container with no environment. With
  fail-fast config it exits immediately on the missing `SESSION_DATABASE_URL`, which is
  correct and intentional — wiring env and secrets into the deploy is COM-9. Do not add
  placeholder defaults to make the staging container stay up; it would come up "healthy"
  without a database.

---

## Decisions worth not re-litigating

1. **Two verifiers, chosen by the route's group, applied as per-route middleware** — not one
   wrapper around the mux. A single outer middleware would have to re-derive the group from
   the path, duplicating what ServeMux already resolved, or check only the lowest bar and
   leave every per-route boundary to the handlers.
2. **The guard re-verifies issuer and audience even though Gateway already did**
   (00-common-stack.md §1a). Gateway's check protects the network; this one protects the data,
   and it is the only one that holds if the service is ever called from inside the compose
   network or a Gateway route is misconfigured to a lower group.
3. **A route with no verifier answers `500`, never "no authentication required."** The only
   way to reach it is a wiring mistake, and it is logged as one.
4. **The reason string is both the response `code` and the metric label.** One vocabulary
   means the 401 a client sees and the spike on a dashboard name the same thing. No separate
   log line: the access log already records the reason, and logging twice would put two lines
   at different levels for one event without either being more true.
5. **`friendship` stores the pair ordered and rejects the reversed insert** rather than
   normalising on write: the constraint is what makes "one row per friendship" true regardless
   of which handler inserted it.
6. **`party_member`'s primary key is the "one party per player" rule.** No check, no lock —
   the database is the rule.
7. **The event stream's oldest retained sequence is derived from `LLEN` and the counter**, not
   stored. One fewer key to keep in step inside the script.
8. **`Read` treats a missing counter as an empty stream, and a missing list as an error.** The
   first is the state of every player nothing has been sent to; the second cannot happen
   without a real fault.
9. **`audit_log.actor_id` is text, not uuid**, because the actor is a staff account id this
   service does not own. Nothing in the log is a foreign key.
10. **Migrations are a separate command**, so several replicas can start at once and a schema
    change is an observable act with its own exit code.
11. **`migrate` opens its own `database/sql` handle** rather than the pgx pool, because goose
    wants a `*sql.DB` and the command never runs alongside `serve`.
12. **Gated tests, not testcontainers.** A hard dependency on Docker would turn CI red for
    environmental reasons.
13. **Module path is `github.com/otomo-live/otomo/services/session`**, and this service
    imports nothing outside its own directory: Jenkins sparse-checks out
    `services/${params.SERVICE}` alone, so a shared module (COM-13) would be absent in CI.
14. **Prometheus uses a private registry**, so a second `Server` in a test cannot panic on
    duplicate registration.
15. **The smoke test runs binaries, not an image.** Auth's smoke test needs Docker; this one
    needs only Go, curl and the two dependencies, so it runs on a workstation with no Docker
    and still exercises a real process, real Postgres and real Valkey.
16. **Points and a tier, not a rating.** design/19 puts skill- or rating-based matching out of
    scope and says inventing a rating is a design of its own. An ELO-style number would have to
    pick an opponent strength, a K-factor and a decay rule, none of which any document states.
    Points a match reports, and thresholds Config publishes, are the whole of it.
17. **The tier is stored and also derived.** The row holds the tier at the last write, so a
    query can ask "who is gold" without Session's policy; a read derives the tier from the
    ladder in force, so a publish re-tiers every player at once instead of at their next award.
    The two can differ between a publish and a player's next award, which is the cost of having
    both, and it is the read that a client sees.
18. **A follow is its own table, not a friendship in another state.** A follow has no second
    side: it is one player's decision, needs no accept, and is not ended by the other player
    declining anything. Folding it into `friendship` would either lose one-way follows (the
    pair is stored once, ordered) or invent a state that means "half a friendship", and it
    would put a "they have not accepted yet" rule in front of a Follow button that never
    asked. `player_follow` is additive and independent: the friendship table, its routes and
    every block rule are untouched, and a block is read by both.
19. **A block hides a follow rather than deleting it.** The rows survive, and the lists and
    counts filter them with the same `blockedEither` predicate the store already uses for
    requests and invites. Deleting would make unblocking pointless — the relation the player
    chose would be gone with nothing to restore — whereas hiding is exactly what a block is:
    the player is removed from view for as long as the block lasts.

---

## Scope

**In:** config, HTTP server and middleware, the COM-5 error shape, COM-10 metrics, graceful
shutdown, the two-domain token guard with per-route role minimums (SES-A1), the schema and
migrations (SES-A2), the Valkey event producer (SES-A4), the audit writer (SES-A5), and the
full route table of §5 with every route registered and guarded. Profiles (SE-2):
`POST /me/init`, `GET /me` and `PATCH /me` with the name rules and the rename cooldown,
read per request from a `rules.Source`. The rules loader (LB-1) follows the
live `session.rules` (see "Game rules (LB-1)" above). The event long-poll (SE-4):
`GET /events` with one pub/sub subscription per instance, one poll per player, and resync.
Parties (SE-6) and the lobby model (LB-2): create, get, invite (any member), accept, decline, leave, kick,
promote, settings and ready. The party has a `state` (`forming`, `launching`, `in_game`, and for a matchmade party `queued` and `matched`), `settings` and per-member `ready`; outside `forming` only leaving is allowed (`409 party_locked`), and while `queued` not even that until the queue entry can be withdrawn. Every change locks the party row first and bumps `revision`; kick, promote and settings need
the current `revision`; events are published only after the transaction commits; expired
invites are swept every minute (`sweepInvites` in `session.go`). Launch (LB-3) and
the return from a match (LB-4): see "Launch (LB-3)" and "Return from a match
(LB-4)" above. Presence (SE-3): see "Presence (SE-3)" above. Content release enforcement (SE-8): see "Content release enforcement (SE-8)" above. Friends and blocks (SE-5): see "Friends and blocks (SE-5)" above. Follows: the asymmetric
relation, its five player routes and both lists (see "Follows" above). The staff routes (SE-7, described in `openapi/admin-players.yaml`): player
list, detail and timeline, force-disband audited in the same transaction, and the audit feed
the Dashboard merges as source `session`. Every route in the table is implemented.
Battle points and rank: per-player, per-battle-rule-type points and the tier they derive,
written by the Matchmaker's award, read on the player's two rank routes, and ranked across
players on the board (`GET /api/player/session/rank/board`, one page plus the caller's own
position; `GET /internal/session/rank/board` on the Matchmaker's key) — see "Battle points and
rank (`session.rank`)" above.

**Out: do not assume it exists:**

- **Party metrics (SES-D7)** are not exported yet.
- **`SESSION_EVENT_HOLD`-dependent Gateway wiring.** §5a's 35 s read timeout on `/events` is
  a Gateway-side setting; changing it is part of that service's deploy.
- **COM-7's compose file and SES-A3's settings inside it** — `deploy/` is empty. The Valkey
  settings are documented above instead.
- **Rate limiting** anywhere except the rename cooldown on `PATCH /me`, the heartbeat
  limit and the friend request limit.
- **Rank beyond a player's own points and the board**: the board pages players for one rule
  type, but there is no season reset, no decay and no rating — a season is a reset policy
  nothing here decides, and design/19 puts a rating out of scope. The board also has no
  cached snapshot: a page is a query, and a player's position is a count of the rows ahead,
  so a board deep in a large population costs a count rather than a stored rank.
- **The shared `platform` module (COM-13).** Deliberate: see decision 13.
- **Follow features beyond the relation itself.** Following sends no event and fans out to
  nobody, the follower and following lists carry no presence status, and there is no cap on
  how many players one player may follow or be followed by.
