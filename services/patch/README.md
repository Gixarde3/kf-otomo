# Patch

Release-manifest, blob and recorded-content service. Tells the Godot client what the
current release is for a channel and points it at the content-addressed blobs that release
names; separately, it stores the recordings (replays, demos) a game server produces at
runtime and serves each one back to the players who were in it.

It holds no authoring logic — that lives in Config — and it reads Config's Postgres
database as the read-only role `patch_ro`, so a compromised Patch container cannot change a
release. The one thing it does own is the recording index, in a database of its own under
its own writable role, because a recording arrives after the fact and has to be inserted
and deleted. Two stores, two privileges, and neither weakens the other.

Source of truth: `design/03-patch-minimal.md` (§3 architecture, §4 API, §4a Go notes) and
`design/00-common-stack.md` (COM-1…COM-14).

---

## What exists today

PAT-B1 through PAT-B5 and PAT-A2′:

- Two commands: `serve` (the default) and `migrate`, which applies the recording index's
  schema to `PATCH_RECORDINGS_DATABASE_URL` and touches nothing else. Config's schema is
  Config's; Patch never migrates it.
- Rule-driven curated lists (`patch.curation`) and the staff routes behind the admin page's "Curated recordings" screen: see "Rule-driven lists".
- Both HTTP listeners, structured JSON logging, Prometheus metrics (`patch_` prefix),
  request IDs, panic recovery and graceful shutdown.
- A read-only Postgres pool (`patch_ro`) with a cached readiness ping; `/readyz` is 503
  until the first full manifest load.
- The manifest set: `channel_head` joined to `release`, loaded into an immutable,
  lock-free in-memory set with the canonical body re-derived and hash-checked
  (`patch_current_release_id{channel}` gauge).
- Reload on `LISTEN config_release` with a fallback poll (`PATCH_POLL_INTERVAL`,
  default 60 s) and a full reload after a reconnect.
- `GET /patch/v1/{channel}/manifest`: ETag, `If-None-Match` (list and `*`), 304 with
  no body, `X-Min-Client-Version`; `dev` and `staging` require a staff token verified
  in the service, `live` is public. When the release carries an update gate, the manifest
  has a `client_update` member (design/25-ops-gates.md); a release without one
  has no such member and its bytes are unchanged. Without a query the stored (format 1)
  manifest is served byte for byte; `?platform=<p>` serves format 2 with only the assets
  for `p` and `any`, and `?format=2` every asset (design/03-patch-minimal.md §4b). The
  format-2 documents are derived when a release is loaded, each with its own ETag.
- `GET /patch/v1/{channel}/client` (02-ops-gates R50): the launcher document,
  `{"channel","release_id","published_at","min_client_version","client_update"}`, where
  `client_update` is the manifest's block byte for byte or `null` for no gate. Same
  channel rules and caching as the manifest (strong `ETag`, `no-cache`, 304), and
  `patch_client_doc_requests_total{channel,result}`. Auth and Session poll the `live`
  document to enforce the gate; the server manifest never carries it.
- `GET /patch/v1/blob/{sha256}`: `http.ServeContent` over the read-only blob mount,
  the hash checked before any filesystem access, immutable cache headers, `Range`.
  The player gateway exposes it at `/patch/v1/blob/` as a `Stream` route.
- The server manifest (CF-3) on a third listener, `PATCH_INTERNAL_ADDR`
  (`:8081`), that no gateway routes to and no port publishes. Every route on it needs
  the D4 key Session presents (`Authorization: Bearer <patch_session.key>`); a missing,
  malformed or unknown key is `401`, another role's key `403`:
  - `GET /internal/patch/server-manifest/{channel}`: the channel's current server
    manifest, loaded and hash-checked from the same `release` row as the client
    manifest (a row where either fails keeps the channel's last good release). ETag,
    `If-None-Match` and 304 as for the client manifest, plus `X-Otomo-Release` with the
    release id. A release whose `server_manifest` is NULL serves an empty manifest: the
    client manifest's fields with `"config":{}` and `"packs":[]`, which is what Config
    writes for a release with no server namespaces.
  - `GET /internal/patch/blob/{sha256}`: the same blob handler as the public route.
  - `PUT /internal/patch/recording/{id}` and `DELETE /internal/patch/recording/{id}`: one
    recording's bytes and metadata, uploaded and removed by a game server (see "Recorded
    content" below). A peer-hosted match's host uploads through the **public** `PUT
    /patch/v1/recordings/{id}` instead, with a player token (see "Player recordings").
  - `DELETE /internal/patch/player/{id}/recordings`: the account-erasure hook, with Auth's key
    (`patch_auth.key`, role `auth`).
  - `GET /internal/patch/recording/{id}/blob`: the producer's read of one recording's
    bytes, with the game server's key. See "Recorded content" below.
  - `GET /internal/patch/client/{channel}`: the channel's update policy for ops, with
    ops's key (`patch_ops.key`) rather than Session's: `{channel, release_id, manifest_etag,
    min_client_version, client_update}`, derived from the loaded release, never the database
    (02-ops-gates R42). `ETag`, `If-None-Match` and 304 as above, and `404 no_release` for a
    channel with nothing published. With `?wait=<seconds>` (at most 25) and a matching
    `If-None-Match`, the request is held until Patch loads a different policy. That long poll
    is how a release reaches ops, which cannot `LISTEN` on Config's database.


---

## Recorded content

A **recording** is one opaque blob a game produces at runtime — a match replay, a demo, a
log bundle — plus the metadata that lets a client find it again: an id the producer chose
(typically the match id), a kind/format string, the byte size, the SHA-256 of the bytes, the
players who were in it, the tags it is filed under, and an opaque JSON `meta` object that
Patch stores and never interprets. Recordings are never part of a release manifest.

The routes, on the two listeners:

| Method & path | Listener | Caller | Behavior |
|---|---|---|---|
| `PUT /internal/patch/recording/{id}` | internal | D4 key `patch_gameserver.key` (`gameserver`) | `multipart/form-data`: `kind`, `sha256`, `size`, one `players` part per player, one `tags` part per tag (optional, at most 16), optional `meta`, and the bytes in a **final** `file` part. `201` on create, `200` when the identical upload is repeated, `409 recording_conflict` when the id already holds different bytes or metadata |
| `DELETE /internal/patch/recording/{id}` | internal | same key | `204`, always. Idempotent: deleting an id that is not there is the success a retry is after |
| `GET /internal/patch/recording/{id}/blob` | internal | same key (`gameserver`) | The bytes of any recording, whoever was in it. Same body and headers as the player blob route (`Content-Type`, `Content-Length`, `ETag` = digest, `X-Otomo-Recording-*`, `Range` → `206`, bad range → `416`). `404 recording_not_found` for an unknown or deleted id; `401` without a key, `403` with another role's key (chat, ops, session). A read: it changes nothing |
| `GET /patch/v1/recordings` | public | player token (Auth) | `{"recordings":[…]}` — the recordings **the caller was in**, newest first. `?limit=` 1…200, default 50 |
| `GET /patch/v1/recordings?tag=<t>` | public | player token (Auth) | `{"recordings":[…]}` — the newest N tagged `t`, newest first, ties broken on id. `[]` when nobody used the tag. `?limit=` 1…200, default 50 |
| `GET /patch/v1/recordings?list=<name>` | public | player token (Auth) | `{"recordings":[…]}` — one curated list, **in the published order** (a manual list, `patch.curated`) or **in its snapshot order** (a rule, `patch.curation`; see "Rule-driven lists"). `?limit=` truncates it; no limit serves all of it. `404 not_found` for a name that was never published, or a rule that is disabled, removed, broken or not yet computed |
| `GET /api/admin/patch/curation`, `POST …/curation/preview`, `GET /api/admin/patch/recordings`, `GET …/recordings/keys` | public | staff token (admin-auth), `viewer` | The rule status, a rule preview and the recordings browse behind the admin page. See "Rule-driven lists" |
| `GET /patch/v1/recordings/{id}/blob` | public | player token (Auth) | The bytes. `ETag` is the digest, `X-Otomo-Recording-Sha256` and `X-Otomo-Recording-Kind` repeat the metadata, `Cache-Control: private, no-cache`, `Range` supported |

Why it is shaped this way:

- **Two stores, two roles.** The index is Patch's own database (`patch_rw`, `PATCH_RECORDINGS_DATABASE_URL`), and
  the bytes are Patch's own volume (`PATCH_RECORDING_ROOT`, mounted read-write). Config's
  release database and blob tree stay read-only to Patch, which is what keeps "a compromised
  Patch cannot change a release" true.
- **One volume for every copy.** The index is shared by every copy of Patch, but a recording's
  bytes are a file on the volume of the copy that stored it. **All copies must mount the same
  recording volume**: several copies on one host sharing one volume, or copies on several hosts
  sharing one filesystem. With a volume per copy, a recording one copy stored is a `404` on the
  others (design/38-replica-audit.md). Each copy writes a marker file under
  `<PATCH_RECORDING_ROOT>/copies/` and records its id in `recording_copy`; a copy that cannot
  see the marker of another live copy logs an error every 15 minutes ("the recording volume is
  not shared with other running copies of Patch"). It only reports: it does not take a copy
  out of service, since it cannot tell which volume is the right one.
- **The producer can read back what it stored, for recordings it shows to others.** The
  list routes (`?tag=`, `?list=`) name recordings to any player, but the player blob route
  serves only participants, so a featured or tagged row could be listed and never played. A
  game server shows those to players itself, so it fetches the bytes with
  `GET /internal/patch/recording/{id}/blob` and hands them to its client in its own
  transport. There is no participant check on that route: the key holder is the producer.
  It shares its streaming with the player route, so the two cannot drift, and the player
  route is unchanged and still participants-only.
- **The producer is a service key, the reader is a player.** Upload and delete are on the
  internal listener behind the same D4 scheme as the server manifest, with a role of their
  own (`gameserver`); a player token cannot reach them. The two read routes verify an
  Auth-issued player token **in the service**, against Auth's exported JWKS file — the same
  file the gateway, session and economy read — so a player token, and only a player token,
  opens a list. The gateway's route policy puts both read routes in the player group.
- **A recording is the producer's, addressed by its id.** The id is text in a conservative
  alphabet (letters, digits, `_.:-`, at most 128 characters) rather than a uuid, because a
  game's match id is not always one, and because the id becomes a URL path segment and a
  primary key.
- **Idempotent, and never overwritten.** The same bytes with the same kind and meta are
  accepted again; a different digest for an existing id is refused. `meta` is compared as
  `jsonb`, so re-sending the same object with different key order is not a conflict. A
  repeated upload unions the player list rather than replacing it.
- **The digest is verified on upload.** The bytes are hashed as they stream; a body that does
  not hash to the declared digest is `400 digest_mismatch` and nothing is stored. A declared
  size that does not match is `400 size_mismatch`. `http.MaxBytesReader` bounds the whole
  request and `PATCH_RECORDING_MAX_BYTES` bounds the file.
- **Over the cap is refused, not chunked.** `413 recording_too_large`, stable code. There is
  no chunked-upload mechanism in this service to reuse, and a replay is hundreds of KB to a
  few MB: an ordered-chunk protocol would be new surface with no caller. The cap is the only
  thing bounding one request's disk and memory, so it is enforced while streaming rather than
  after the fact.
- **Bytes are content-addressed, so two recordings can share a digest.** Delete removes the
  blob only when no other recording still names it.
- **Cache-Control is private.** The same URL answers a different player with a `404`, so a
  shared cache must never store it; the strong `ETag` still lets a client cache its own copy
  and revalidate.

### Tags, and the list a client renders as tabs

A replay screen is usually two different questions at once: *everything filed under this
subject* (one tab per subject, newest first) and *the rotation somebody chose* (one tab,
in a deliberate order). They are two mechanisms here, and neither is a feature of the
game's.

**Tags are the open index.** A tag is an opaque string the producer supplies at upload —
letters, digits, `_.:-`, 1–64 characters, at most 16 per recording. Patch stores it in
`recording.tags` (`text[]`, GIN-indexed), answers `?tag=` with that tag's newest N, and
never interprets the value: which subjects exist, and what they mean, belongs to the
instance. A tag that nobody used is `[]`, not a 404, because the vocabulary is open — there
is no list of tags to be absent from. A *malformed* tag is a `400 validation_failed`, on
upload and on the read: the budget is a length and an alphabet, not a meaning.

Uploading the same id again unions the tags (as it unions players), so a producer that
discovers one more subject later can add it without restating the rest.

**A curated list is a document, not a computation.** `patch.curated` is a Config
namespace of the shape

```json
{"featured": ["match-1", "match-2"], "staff.picks": ["match-9"]}
```

seeded from `services/config/internal/seed/seed/patch.curated/`. Patch reads the version the
**live release** pins in its server manifest, hash-checks that version's body exactly as it
hash-checks a manifest, and serves `?list=<name>` in the published order. Nothing about a
*manual* list ranks, scores, samples or refreshes it: the platform's part is to serve an order
somebody published (a list that should be computed is a rule, see "Rule-driven lists"); who fills it — an operator editing
the draft, or a scheduled job that opens a pull request against it — is outside this
service. The document is reloaded on the poll interval and keeps its last good publication
when a read, a hash or the shape fails, so a bad publish cannot empty a client's tab.

**Retention, and what happens to a list entry.** A recording is deleted by its producer, by an
operator, or by the retention sweep (`PATCH_RECORDING_RETENTION`, 30 days by default; see "Player
recordings"), which spares anything a curated list names. When a published entry's recording is gone,
`?list=` **omits** it — the answer is the published order with the survivors, never a hole
and never an empty row where a recording used to be. An emptied list is `[]` with a `200`,
not an error: a list outliving the recordings it names is normal, and a client that asked
for it gets what is left of it.

**A list name that was never published is a 404**, unlike a tag nobody used. The asymmetry
is intended: tags are an open vocabulary where absence is ordinary, while a published order
is a closed set of names the operator chose, and a client asking for one that does not exist
should learn it rather than render an empty tab forever.

A client asking for both `?tag=` and `?list=` is refused with `400`, rather than being served
one of the two.

### Rule-driven lists (`patch.curation`)

A manual list is an order somebody published. A **rule** is the other way to get one: the
operator says *what* belongs in a list and how often to redo it, and Patch computes it from
the recordings it holds. It is opt-in and generic. Nothing in the service names a game's
concept: a tag is an opaque string, a metadata path is a dotted key into the opaque `meta`
object, and an order is "this path, read as a number". Which tags, which keys and which
window mean anything is assigned by the operator in the admin UI ("Curated recordings") and
published in the `patch.curation` Config namespace, which is seeded **empty**
(`{"lists": []}`): until someone adds an enabled rule, nothing runs and `?list=` behaves as
before.

```json
{"lists": [
  {
    "name":    "highlights",
    "enabled": true,
    "window":  "6h",
    "refresh": "3h",
    "limit":   20,
    "filters": [
      {"tag":  {"equals": "featured"}},
      {"tag":  {"prefix": "mode:"}},
      {"meta": {"path": "players", "op": "gte", "value": 4}}
    ],
    "order": {"meta": "score", "direction": "desc"}
  }
]}
```

"The highest-scoring featured recordings of the last 6 hours, recomputed every 3 hours."

| Field | Meaning |
|---|---|
| `name` | The list name clients pass as `?list=`. `^[a-z][a-z0-9_.-]{0,63}$`. A name that is also a list in `patch.curated` is a load error: a list has one owner, and the manual list keeps serving |
| `enabled` | `false` keeps the rule but computes and serves nothing |
| `window` | Lookback on `created_at`. One unit: `<n>m`, `<n>h` or `<n>d`; 1m to 366d |
| `refresh` | How often the list is recomputed, then **held stable** until the next time. Same spelling; 1m to 7d |
| `limit` | 1 to 500 |
| `filters` | Up to 16, **all must hold**. `{"tag":{"equals":"x"}}`, `{"tag":{"prefix":"x:"}}`, or `{"meta":{"path":"a.b","op":…,"value":…}}` |
| `order` | Optional `{"meta":"path","direction":"desc"\|"asc"}`, on a numeric meta value. Records without a number there sort last either way. Without it the list is newest first. The tie-break is always `created_at DESC`, then `recording_id` |

Meta filters: `path` is dot notation into objects (1 to 8 segments of `[A-Za-z0-9_-]`).
`eq` and `ne` take a string, number or boolean (type-strict: `4` is not `"4"`); `gt`, `gte`,
`lt`, `lte` take a number and compare **numbers only** (a string at the path fails);
`in` takes 1 to 64 such values; `exists` takes `true` or `false`. A missing path fails the
filter, except `exists: false`, which is true exactly when the path is missing.

**Validation.** Patch re-validates the document it loads, strictly (unknown fields are
refused) and with a precise path for every fault (`lists[2].filters[0].meta.op: …`). A fault
in the document itself (not JSON, more than 32 rules) keeps the last good rules; a fault in
one rule marks only that rule as an error and the rest keep running. The staff API shows
both.

**The engine.** Every replica runs a worker that looks, every 15 s, for rules that are
*due*: never computed, computed by a different definition (the stored rule hash differs), or
older than their `refresh`. A due rule is evaluated in SQL (tags with array containment or
`starts_with`, meta with jsonb path lookups, the order with a numeric cast guarded by
`jsonb_typeof`), bounded by `LIMIT` and a 10 s `statement_timeout`, and the ordered ids are
stored in `curation_snapshot` with `computed_at` and the hash of what the rule selects
(name, window, limit, filters, order; not `enabled` or `refresh`). A newly published release
nudges the worker, so an edited rule is recomputed within a poll plus a pass instead of
waiting out the old `refresh`. A disabled or removed rule is no longer served, and its
snapshot is deleted on the next pass.

- *Stable between refreshes.* A due check, not a timer, decides: inside `refresh` nothing is
  evaluated, so new recordings enter at the next refresh and a list never reorders under a
  reader.
- *Replicas.* Each evaluation runs in one transaction that first takes
  `pg_try_advisory_xact_lock` on the list name; a replica that does not get it does nothing.
  The due check is made after the lock, so the loser's next pass finds a fresh snapshot, and
  the upsert is conditional on `computed_at` not going backwards.
- *Copies with different rules.* During a rollout (of the code, or of a release that copies
  have not all polled yet) two copies can hold different rules. Each snapshot records the
  rules that wrote it: the engine version (`curation.EngineVersion`, bumped by any change
  that makes the same document select differently) and when the channel head they came from
  last moved (Config sets it on a publish and on a rollback alike). Every pass checks in to
  `curation_worker`; a copy that sees a live copy with newer rules leaves refresh and prune to
  it, and the snapshot upsert and the prune refuse, row by row, to touch what newer rules
  wrote while such a copy is live. A copy that cannot run a rule (it fails to validate there)
  keeps that rule's snapshot rather than pruning it. The guard lapses 10 minutes after the
  newer copy was last seen, so a copy that went away cannot freeze the lists.
- *Query plan.* Every rule is bounded by the window, so migration `00003` adds a btree on
  `(created_at DESC, recording_id)`. Unordered, the executor walks it newest-first, applies
  the filters as it goes and stops at `limit`. With a meta `order` it must see the whole
  window, so it range-scans the index and keeps a top-N heap; the cost is the number of
  recordings inside the window. A rule with a rare `tag.equals` is better served by the GIN
  index on `tags`, which the planner picks from statistics (the predicate is written as
  containment for that). `tag.prefix` and meta filters cannot use an index; they run over the
  rows the window already bounds. A rule that still cannot finish in 10 s fails with an error
  in the log and in a preview (`422 rule_too_expensive`), and keeps the previous snapshot.
- *Serving.* `?list=` answers from the stored snapshot, in snapshot order, dropping deleted
  recordings exactly as a manual list does. Replicas load the snapshots each pass, so another
  replica's recompute is visible within one pass. Until a rule's first snapshot exists it is a
  404; after an edit the previous snapshot is served until the recompute lands.

**Staff API** (on the public listener; the dev/staging gateway forwards `/api/admin/patch/`;
every route re-verifies the admin-auth token and requires at least `viewer`: `401` without a
valid staff token, `403 insufficient_role` below it. There is no write route: editing rules is
the existing Config draft, version and publish flow):

| Route | Answer |
|---|---|
| `GET /api/admin/patch/curation` | `{loaded, version, load_error, rules:[{name, enabled, state, rule, errors, computed_at, size, next_refresh_at}]}` for the live release's document. `state` is `serving`, `pending`, `disabled` or `error` |
| `POST /api/admin/patch/curation/preview` | Body: one rule. Evaluates it **now**, stores nothing, answers `{count, recordings:[{recording_id, created_at, tags, meta}]}` in rule order. `meta` is an excerpt (top-level scalars plus the values at the paths the rule reads). An invalid rule is `400 validation_failed` with `error.details.fields:[{path, message}]` |
| `GET /api/admin/patch/recordings?tag=&limit=` | The newest recordings (limit 1 to 200, default 50), same row shape |
| `GET /api/admin/patch/recordings/keys?last=` | `{sampled, tag_prefixes, tags, meta_keys}` over the newest `last` recordings (default 500, at most 2000): what the rule editor offers as suggestions. Not a list of allowed values |

**Deferred, deliberately:** no transcoding or packing, no listing cursor beyond `?limit=`, and
no per-player or per-request ranking (a rule's output is one list for everybody). Retention, the
per-player quota and the disk cap arrived with player uploads: see "Player recordings".


---

## Player recordings: host upload, visibility, moderation, retention

Dedicated game servers are gone from staging: a match is **peer-hosted** (`p2p_host`) and the
host player's client is the only place its replay exists. The host records it, and uploads it
here after the match. The rest of this section is the contract. The client side is in
`docs/guide/replays.md` ("Replay format contract for clients").

Patch stores the bytes and **never interprets them**. That is the whole security stance: a
replay is data from a player, and the only thing between a hostile replay and another player's
game is that game's own parser, so the format contract is a requirement on clients, not
something this service can enforce. What Patch does enforce is everything around the bytes.

### The routes

| Method & path | Listener | Caller | Behavior |
|---|---|---|---|
| `PUT /patch/v1/recordings/{id}` | public | player token (Auth), **the host of match `{id}`** | The host's upload. `{id}` is the match id (a lowercase UUID). `multipart/form-data`: `kind`, `sha256`, `size`, `release_id` (all required), optional `visibility` (`participants` or `public_pending`), optional `meta`, one `players` part per player, up to 6 `tags` parts, and the bytes in a **final** `file` part. `201` created, `200` for an identical repeat (stores nothing, charges nothing), `409 recording_conflict` when the match already holds different bytes or came from elsewhere |
| `PUT /patch/v1/recordings/{id}/visibility` | public | player token, **the uploader** | `{"visibility":"public_pending"}` asks staff to review it for the public lists; `{"visibility":"participants"}` withdraws it. A player can never set `public`. `404` for anyone else |
| `POST /patch/v1/recordings/{id}/report` | public | player token, a player who **can see** the recording | `{"reason": "cheating\|abuse\|inappropriate\|spam\|other", "note": "optional, 280 bytes"}`. `201` new report, `200` repeat, `404` when the caller cannot see it, `429 report_limit` over the daily budget |
| `GET /patch/v1/recordings/{id}/blob` | public | player token | Unchanged route; the rule is now: not hidden, and the caller is a participant **or** the recording is `public` |
| `DELETE /internal/patch/player/{id}/recordings` | internal | D4 key `patch_auth.key` (`auth`) | The account-erasure hook. Deletes the player's uploads, their membership of other recordings (and any recording left with no member), their reports and quota rows. Idempotent: `200 {"recordings_deleted":n,"memberships_removed":n}` |
| `GET /internal/patch/subjects/{player_id}` | internal | D4 key `patch_session.key` (`session`) | A player's export (design/41): `200 {"schema_version":1,"service":"patch","player_id","data":{"recordings","reports_filed","upload_quota","moderation"}}`. See "Player data". |
| `DELETE /internal/patch/subjects/{player_id}` | internal | D4 key `patch_session.key` (`session`) | A player's erasure: the hook's work, answered per table (`actions: [{table, rule, rows, note}]`). Idempotent. |

The internal listener's service-key middleware is unchanged: a player token on any
`/internal/…` route is `401`, and a game server's key does not open the erase hook (`403`).

### Who may upload, and what is checked first

All of this happens before a byte of the body is read:

1. The token is an Auth-issued player token, verified here.
2. The id is a match id (lowercase UUID). One replay per match; a retry is idempotent.
3. A per-player minimum interval (`PATCH_PLAYER_UPLOAD_MIN_INTERVAL`) and a bound on uploads in
   flight (`PATCH_PLAYER_UPLOAD_CONCURRENCY`): `429 rate_limited` / `503 busy`, both with `Retry-After`.
4. **The caller must be the host.** Patch asks the **Allocator** (`GET /internal/matches/{id}/host`,
   key `allocator_patch.key`) who hosted that match. `403 not_host`; `404 no_match`;
   `409 not_p2p` (a dedicated match has no player host); `403 upload_window_closed` when the
   match ended more than `PATCH_PLAYER_UPLOAD_WINDOW` ago.
5. If the Allocator or the Matchmaker cannot answer, or answers something that is not the
   contract: `503 host_check_unavailable` with `Retry-After`. **An upload is never accepted
   unchecked.**

Then, when the final part arrives and the whole form is known:

6. A match holds **one** recording. If the match already has one, the retry must be identical in
   everything the uploader controls (bytes, `kind`, `meta`, the player's own tags, the players) and is
   then a free `200`; **anything different is `409 recording_conflict` before a byte of the body is
   read**, so it can neither spend disk nor change a row staff may already have approved. If staff
   deleted the recording, the id stays refused (`403 recording_removed`), see "Retention".
   Then the form: `kind` (and the optional `PATCH_PLAYER_RECORDING_KINDS` allow-list), `release_id`,
   `size` against the cap (`413 recording_too_large` before any byte), `sha256`, `meta` (below),
   `tags`, `visibility`. Unknown fields, repeated fields and a `file` that is not last are `400`.
7. **The `players` parts must be a subset of the match roster**, which Patch reads from the
   **Matchmaker** (`GET /internal/matchmaker/matches/{id}/players`, key `matchmaker_patch.key`),
   and the host must be on it. The host is added when the client omits it. `403 players_not_in_match`.
8. The disk cap (`PATCH_RECORDING_DISK_CAP`): `503 storage_full` with `Retry-After`.
9. The **daily quota** is reserved in one statement (`PATCH_PLAYER_DAILY_UPLOADS`,
   `PATCH_PLAYER_DAILY_BYTES`, UTC day): `429 quota_exceeded` with `Retry-After` set to the next
   UTC midnight. If the upload fails **before** the body is read the reservation is given back in
   full; once the body has been read, only the upload count comes back and the bytes stay charged,
   because they were spent.
10. The bytes stream into the volume's own `tmp/` with a hard byte cap and are hashed as they go
    (`400 digest_mismatch`, `400 size_mismatch`). **The index row is written first and the file is
    renamed to `blobs/<ab>/<cd>/<sha256>` second**, so an upload the index refuses is discarded
    without ever being a blob (no orphan), and the retention sweep, which moves a file aside before
    it asks the index whether it is still named, cannot delete bytes a concurrent upload has just
    indexed. Nothing else decides a path.
11. A **slow client** does not hold a slot: the form fields get `PATCH_PLAYER_UPLOAD_FIELD_TIMEOUT`
    (20 s), and the file gets 10 s plus size / `PATCH_PLAYER_UPLOAD_MIN_RATE` (128 KiB/s), never more
    than `PATCH_PLAYER_UPLOAD_TIMEOUT`.

The upload window is measured from the end of the match. For a match with no end time yet it is
the allocation start plus `PATCH_PLAYER_MAX_MATCH_DURATION` (6 h), then `PATCH_PLAYER_UPLOAD_WINDOW`,
so it is never unbounded. The Allocator's answer must name the match that was asked for and a
`p2p_host` room, or the upload is refused as `host_check_unavailable`.

The index database is Postgres only; Patch has no Valkey, so the quota is a counter table and the
interval and concurrency limits are per replica, in memory. With several Patch replicas the
interval is per replica; the daily quota and the disk cap are shared.

### What is stored, and who can see it

Each recording gains `origin` (`server` or `player`), `uploader` (the player, for a player
upload), `release_id` (the uploading client's release, a **claim**, never used for access),
`visibility`, and two staff switches, `hidden` and `pinned`.

| `visibility` | Meaning | Who sees the row in lists | Who reads the bytes |
|---|---|---|---|
| `participants` (default) | Private | its participants (own list) | its participants |
| `public_pending` | The uploader asked for review | its participants; **staff see it in the queue** | its participants |
| `public` | Staff approved | every player (`?tag=`, `?list=`, rules) | every player |

A **public** player recording is listed to non-participants **without its `players` and `uploader`**:
a public listing exists to be watched, and the ids of the people in it are not needed for that. Its
participants (and staff) see the full row. This is kept as an explicit design choice: the
participant ids still exist inside the replay bytes (the format carries the roster slots), and
nothing here can remove them (see "Account erasure").

Only a **participant** can report a game server's recording (a stranger could otherwise keep one alive
by reporting something they never saw); a public player recording can be reported by anyone who can
see it.

Rows from a game server keep the behaviour they always had (listed to every player, bytes
participants-only), so nothing existing moves. `hidden` withdraws a recording from every player
route, participants included; staff still see it. **Unapproved player recordings are filtered
out of the tag list, of curated lists and of `patch.curation` rules**, whatever their tags or
meta say, so a host cannot publish itself by naming an id or a tag.

### Untrusted values: `meta`, tags, ids

`meta` and tags come from a player's machine.

- **meta**: a JSON object, at most 4 KiB, 3 levels deep, 48 keys in all; keys match
  `[A-Za-z0-9_-]{1,32}` and do not repeat; values are strings (valid UTF-8, no control
  characters, at most 200 bytes), finite numbers below 1e15, booleans, or arrays (at most 16) of
  those. No `null`. It is validated token by token, so a deep or huge document is refused after a
  few bytes, and stored compacted.
- **tags**: at most 6, each in the existing tag alphabet. Patch stores them as `u:<tag>`. A tag a
  staff member or a server assigns never starts with `u:`, so a rule that selects `featured`
  cannot be satisfied by a player typing `featured`.
- **ids** use the existing id alphabet; the recording id of a player upload is a UUID.

**`meta` feeds curation rules, and host-claimed values are untrusted.** A host can claim any
score, player count or duration. Use them to sort and filter a list that staff have already
approved; **never use them to decide a reward, a rank or an achievement.** Rewards for a
peer-hosted match come from the economy's own `match` record, not from a replay.

### Serving

Every recording download (player, internal and staff) is an opaque attachment:
`Content-Type: application/octet-stream`, `X-Content-Type-Options: nosniff`,
`Content-Disposition: attachment; filename="recording-<12 hex of the digest>.bin"`,
`Content-Security-Policy: default-src 'none'; sandbox`, `Cache-Control: private, no-cache`. The
file name comes from the digest, never from the id or any client text. Recordings are **private to
a player token** and are served by Patch only, by id; they are never addressed by public hash and
never mirrored. The CDN mirror (`docs/guide/cdn.md`, PR #288) mirrors only public content-addressed
release blobs and must stay that way.

### Reports and the moderation queue (staff)

Staff routes are on the public listener; the admin gateway forwards `/api/admin/patch/`, and every
route re-verifies the admin-auth token and its role here. **viewer** reads; **live_ops** decides and
downloads the bytes to inspect them; **admin** deletes. Every decision writes a row to
`recording_moderation_log` (staff account id, action, note, time); that table has no foreign key
so a deletion is still on record.

| Route | Role | Answer |
|---|---|---|
| `GET /api/admin/patch/moderation?state=&origin=&uploader=&limit=&offset=` | viewer | `{recordings:[row], count, state}`. `state`: `needs_review` (default: has an unresolved report, or waiting for approval), `reported`, `pending`, `hidden`, `all`. `limit` 1…200 (50), `offset` 0…10000. Newest activity first |
| `GET /api/admin/patch/moderation-summary` | viewer | `{recordings, bytes, reported, pending}` for a badge and a storage gauge |
| `GET /api/admin/patch/moderation/{id}` | viewer | the row plus `meta`, `player_ids`, `reports:[{reporter, reason, note, created_at, resolved_at, resolved_by}]` and `history:[{actor, action, note, created_at}]` |
| `GET /api/admin/patch/moderation/{id}/blob` | live_ops | the bytes, as an attachment |
| `POST /api/admin/patch/moderation/{id}/hide` | live_ops | withdraw from every player; resolves its open reports |
| `POST …/unhide` | live_ops | |
| `POST …/unpublish` | live_ops | `public` or `public_pending` back to `participants` |
| `POST …/approve` | live_ops | `visibility=public`, un-hide, resolve reports, add `tags`, and `pin` (default **true**: the retention sweep spares it) |
| `POST …/dismiss` | live_ops | resolve the reports with no change |
| `DELETE /api/admin/patch/moderation/{id}?note=` | admin | delete the recording and its reports, drop the bytes when nothing else names them, keep the history row |

A decision's body is optional JSON `{"note": "…", "pin": true, "tags": ["featured"]}` (`pin` and `tags` apply to
`approve` only; 4 KiB max; unknown fields are `400`). Every decision answers the recording's new row.

A **row** is `{id, kind, size, sha256, origin, uploader, release_id, visibility, hidden, pinned, tags,
players, open_reports, report_reasons: {reason: count}, created_at, moderated_by, moderated_at}`.

`approve` is how a player recording enters the existing curated lists: once `public`, a manual
list (`patch.curated`) can name its id and a rule (`patch.curation`) can select it by a staff `tags`
value. Nothing is added to a list automatically.

**Screens the designer needs** (the admin site, role-gated as above; a separate designer builds them):

1. **Moderation queue** (viewer). A table over `GET …/moderation`. Columns: created, kind,
   size, origin, uploader (link to the Players page), release, visibility, **open reports** with the
   reason counts, players, tags. Filters: a state tab (Needs review, Reported, Pending, Hidden, All),
   origin, uploader. Sorted by latest activity. A badge from `moderation-summary` (reported + pending)
   on the navigation entry. Pagination by `limit`/`offset`.
2. **Recording detail** (viewer; actions need live_ops or admin and are disabled with the reason
   below that role). The row, the reports list with reporter links and notes, the players, the history,
   and **`meta` rendered as plain text** (it is host-claimed; never as HTML, never trusted). Buttons:
   Hide / Unhide, Approve (with a tag picker and a Pin checkbox, default on), Unpublish, Dismiss
   reports, Download (live_ops), Delete (admin, with a confirm and a required note). A banner when
   it is hidden or already public.
3. **A storage widget** on the existing recordings or Curated recordings page: bytes and count
   from `moderation-summary`, next to the configured disk cap and retention.

### Retention, the disk cap and metrics

`PATCH_RECORDING_RETENTION` (default **30 days**; `30d`, `720h` or `0` for never) deletes **player**
recordings older than that on every replica, every `PATCH_RECORDING_SWEEP_INTERVAL`, in batches.
**Anything under 24 hours is refused at start-up** (`30m` typed for `30d` is an error, not a purge).
Recordings a **game server** uploaded have never expired and still do not: their retention is a separate
setting, `PATCH_RECORDING_RETENTION_SERVER`, **off (`0`) by default**, with the same 24 h floor, so the
first deploy cannot mass-delete existing recordings. Set it only when you mean to.

**Exempt:** pinned recordings; recordings with an unresolved report **raised in the last 90 days** (at
most 50 unresolved reports are kept per recording, and the exemption lapses unless staff resolve or
pin it); and recordings a curated list (manual, or a rule's stored snapshot) names. The stored
snapshots are checked in the delete statement itself, so a snapshot another copy wrote (with rules
this copy may not have yet) protects its recordings at once; an advisory lock keeps a snapshot being
written at that moment from slipping between the check and the delete.

**The sweep fails closed.** It waits two minutes after start-up, and it does nothing until the curated
lists and the rules have loaded at least once (`ProtectionReady`): an empty protected set at boot, or a
release database that is unreachable, would otherwise read as "nothing is curated". A skipped pass is
logged and counted (`patch_recording_sweep_runs_total{result="skipped"}`).

An entry a swept recording leaves in a list is omitted, as before.

**A staff delete of a player recording leaves a tombstone** (`recording_tombstone`: the id, the time, the
staff account; no player data) so the host's client cannot upload it again. It is kept **30 days** (the
upload window is 24 hours by default) and pruned by the sweep.

**History rows** are pruned by the same pass: resolved reports after `PATCH_RETENTION_RESOLVED_REPORTS`
(default **180 days**; an unresolved report is open work and goes only with its recording), past days'
upload counters after `PATCH_RETENTION_UPLOAD_QUOTA` (default **30 days**; today's row is the live
counter and is never pruned), and the staff moderation log after `PATCH_RETENTION_MODERATION_LOG`
(default **`0`, kept**: it names a recording and a staff account, not a player). Same format and 24 h
floor as the recording retention.

**Several replicas.** Every replica runs the sweep. Its deletes skip rows another replica holds,
the volume walk (below) runs on one replica at a time, and so does the prune of the history rows
above, under a Postgres advisory lock (`ptsweep`, on the recordings database): a replica that finds
it held skips that prune.

**Orphan blobs.** Normally none exist (the index row is written before the file is renamed into place).
A crash between a sweep's row delete and its file delete can leave one, so an hourly pass removes blob
files that no row names once they are older than an hour (`patch_recording_orphan_blobs_removed_total`),
clears stale temp files, and measures the volume. **The disk cap compares against the larger of the
index's distinct total and that measured size**, so orphans count against it. With several copies the
walk runs on one at a time (an advisory lock on Patch's database) and about once an hour for all of
them: the walker records the size and the time in `recording_volume`, and a copy whose turn comes
within the hour takes the figure from there instead of walking. The hour of grace also covers a game
server's upload, whose bytes are in place a moment before its row commits, on any copy.

`PATCH_RECORDING_DISK_CAP` (default 10 GiB; `0` for none) is checked before an upload is accepted.
Concurrent uploads can overshoot it by at most the upload concurrency of all copies together times the
player cap; it is a guard rail, not a quota system. The daily report budget, by contrast, is counted
and spent under one lock per player, so parallel reports cannot overshoot it.

| Metric | Meaning |
|---|---|
| `patch_recording_requests_total{operation,result}` | adds `player_upload`, `report`, `visibility`, `moderate`, `staff_blob`, `erase` |
| `patch_recording_player_uploaded_bytes_total` | bytes stored from host uploads |
| `patch_recording_sweep_runs_total{result}`, `patch_recording_swept_total` | the sweep (`result` is `ok`, `error` or `skipped`) |
| `patch_recording_orphan_blobs_removed_total` | blob files removed because no row names them |
| `patch_recording_stored_bytes`, `patch_recording_stored_count` | what the index holds |
| `patch_recording_reported_open`, `patch_recording_pending_review` | the moderation backlog |

### Player data: export and erasure

A player's export and erasure (design/41-player-data-rights.md) reach Patch from Session's privacy
worker, with the key Session already presents here (`patch_session.key`, role `session`):

- **Export, `GET /internal/patch/subjects/{player_id}`**: the recordings the player uploaded
  (`role: uploader`) or is a member of (`role: participant`) with their ids, kind, size, digest,
  `meta`, tags, origin, visibility, hidden flag and time, **never the bytes** (the player downloads
  their own recordings by id on the player routes); the reports they filed; their daily upload
  counters; and the staff actions on what they uploaded (action, note, time; the staff account is
  withheld). At most 10 000 rows a section, newest first.
- **Erasure, `DELETE /internal/patch/subjects/{player_id}`**: the same work as the hook below, with its
  counts per table. `recording` (their uploads, and any recording left with no member) **deleted**,
  with its bytes unless another recording names the same digest; `recording_player` (their membership
  of other recordings) **deleted**; `recording_report` (reports they filed) **deleted**;
  `recording_upload_quota` **deleted**; `recording_moderation_log` **kept** (staff actions, no player
  id). A second call deletes nothing and answers zeros.

The player id is the UUID in lower case, which is how the recording tables store it. The older hook
(`DELETE /internal/patch/player/{id}/recordings`, key `patch_auth.key`) stays for an operator or a
caller that already uses it; Auth does not call it, and Session's worker is what propagates an erasure.

Two things neither route can do, and a reader should know:

- **Other participants' ids live inside the replay bytes** (the format carries the roster slots), and
  Patch never opens the bytes. Erasing one player removes the recordings they uploaded and their
  membership of others (and a recording left with no member is deleted), but a recording another
  player uploaded still contains the erased player's id in its payload until it expires.
- A replay is host-authored data about other people; it is not erased by anyone else's erasure.

### Configuration for the player upload

| Variable | Default | Meaning |
|---|---|---|
| `PATCH_ALLOCATOR_URL`, `PATCH_ALLOCATOR_KEY_FILE` | none | The Allocator's internal listener and `allocator_patch.key`. |
| `PATCH_MATCHMAKER_URL`, `PATCH_MATCHMAKER_KEY_FILE` | none | The Matchmaker's internal listener and `matchmaker_patch.key`. **All four together turn the upload on**; some but not all is a start-up error; missing key *files* leave it off with a warning. |
| `PATCH_PLAYER_RECORDING_MAX_BYTES` | `8388608` | Per-upload cap; must not exceed `PATCH_RECORDING_MAX_BYTES`. |
| `PATCH_PLAYER_RECORDING_KINDS` | any | Comma-separated allow-list of formats, e.g. `replay.v1`. |
| `PATCH_PLAYER_DAILY_UPLOADS` / `PATCH_PLAYER_DAILY_BYTES` | `20` / `67108864` | Per player, per UTC day. |
| `PATCH_PLAYER_UPLOAD_MIN_INTERVAL` | `10s` | Shortest gap between two attempts by one player (per replica). |
| `PATCH_PLAYER_UPLOAD_CONCURRENCY` | `8` | Uploads in flight on this replica. |
| `PATCH_PLAYER_UPLOAD_TIMEOUT` | `2m` | Body read budget (replaces the 10 s read timeout for this route only). |
| `PATCH_PLAYER_UPLOAD_WINDOW` | `24h` | How long after a match ended its host may still upload. |
| `PATCH_PLAYER_REPORTS_PER_DAY` | `20` | Reports one player may file in 24 hours. |
| `PATCH_RECORDING_RETENTION` | `30d` | Player recordings; minimum 24h, `0` keeps everything. See above. |
| `PATCH_RECORDING_RETENTION_SERVER` | `0` (off) | Game-server recordings; same floor. Off so a first deploy cannot delete what never expired. |
| `PATCH_RETENTION_RESOLVED_REPORTS` | `180d` | Resolved reports; same floor, `0` keeps. |
| `PATCH_RETENTION_UPLOAD_QUOTA` | `30d` | Past days' upload counters; same floor, `0` keeps. |
| `PATCH_RETENTION_MODERATION_LOG` | `0` (keep) | The staff moderation log; same floor. |
| `PATCH_PLAYER_UPLOAD_FIELD_TIMEOUT` | `20s` | Time allowed for the form fields before the file. |
| `PATCH_PLAYER_UPLOAD_MIN_RATE` | `131072` | Slowest accepted body speed (bytes/s): the file gets 10 s plus size/rate. |
| `PATCH_PLAYER_MAX_MATCH_DURATION` | `6h` | Assumed length of a match that has no end time, for the upload window. |
| `PATCH_RECORDING_SWEEP_INTERVAL` | `10m` | |
| `PATCH_RECORDING_DISK_CAP` | `10737418240` | See above. |
| `PATCH_AUTH_KEY_PATH` | none | `patch_auth.key`; unset: the erase hook answers `401`. |

Three keys are new: `allocator_patch` and `matchmaker_patch` (Patch presents them) and
`patch_auth` (Auth presents it). `deploy/scripts/generate-secrets.sh` creates them and
`check-compose.sh` checks both ends. The Allocator reads its key from `ALLOCATOR_PATCH_KEY_PATH`
and the Matchmaker from `MATCHMAKER_PATCH_REPLAY_KEY_PATH`; both are optional, so a host with older
secrets still starts, with Patch's upload answering `503 host_check_unavailable` until the file exists.

`id` is the **match id** and `release_id` is the number from the Patch manifest the client ran.
`kind` is the replay format string (for example `replay.v1`).

### Not done

- Auth does not call the erase hook yet (above), and other participants' ids stay inside replay bytes.
- No automatic hiding on a report threshold: reports queue for staff.
- The per-player interval and the concurrency bound are per replica (no Valkey here).
- The gateway has no per-route rate limit on uploads beyond its general one; Patch's own limits apply.

---

## Running it

```sh
export PATCH_DATABASE_URL='postgres://patch_ro:pw@localhost:5432/config'
export PATCH_BLOB_ROOT=./.blobs
export PATCH_STAFF_JWKS_URL=http://localhost:8081/.well-known/jwks.json

go run . serve     # or just: go run .
```

`serve` refuses to start if Postgres is unreachable, the blob root is not a directory,
or the configuration is invalid. An unavailable JWKS does **not** stop start-up; the
service reports itself unready until a key arrives, which is what keeps a Patch deploy
from being coupled to an Admin Auth deploy.

### Tests

```sh
go test -count=1 ./...
PATCH_TEST_DATABASE_URL='postgres://patch_ro:pw@localhost:5432/config_test' \
PATCH_TEST_RECORDINGS_DATABASE_URL='postgres://patch_rw:pw@localhost:5432/patch_test' \
  go test -race -count=1 ./...
```

The recording and curation tests (engine selection, ordering, snapshots, the replica lock) run
the real SQL and skip unless `PATCH_TEST_RECORDINGS_DATABASE_URL` is set. The store and manifest tests skip unless `PATCH_TEST_DATABASE_URL` is set, and the
manifest database test skips too when Config's migrations have not been applied, so CI
stays green without a database.

---

## Configuration

Every variable is read once at start-up. `PATCH_DATABASE_URL`, `PATCH_BLOB_ROOT` and
`PATCH_STAFF_JWKS_URL` are required; the rest have defaults. A configuration error
prints **every** problem at once and exits `1`.

| Variable | Required | Default | Meaning |
|---|---|---|---|
| `PATCH_LISTEN_ADDR` | no | `:8080` | Public listener. Gateway proxies `/patch/v1/*` here. |
| `PATCH_METRICS_ADDR` | no | `:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/`. Never exposed publicly. |
| `PATCH_INTERNAL_ADDR` | no | `:8081` | Internal callers only: the server manifest and its blobs (CF-3). No gateway routes here. |
| `PATCH_OPS_KEY_PATH` | no | none | Ops's D4 key file (`deploy/secrets/service_keys/patch_ops.key`). Unset: `GET /internal/patch/client/{channel}` answers `401`. Unusable: start-up fails. |
| `PATCH_MATCHMAKER_KEY_PATH` | no | none | The Matchmaker's D4 key file (`deploy/secrets/service_keys/patch_matchmaker.key`). It reads the same server manifest and blobs as Session, for `matchmaking.rules`. Unset: the Matchmaker gets `401`. Unusable: start-up fails. |
| `PATCH_CHAT_KEY_PATH` | no | none | Chat's D4 key file (`deploy/secrets/service_keys/patch_chat.key`). It reads the same server manifest and blobs as Session, for `chat.rules`, and nothing else. Unset: chat gets `401` and keeps its last good rules. Unusable: start-up fails. |
| `PATCH_SESSION_KEY_PATH` | no | none | Session's D4 key file (`deploy/secrets/service_keys/patch_session.key`). Unset: every internal route answers `401`. Set but unreadable, not base64url or under 32 bytes: start-up fails. |
| `PATCH_DATABASE_URL` | **yes** | — | `postgres://patch_ro:...@postgres:5432/config`. Read-only. |
| `PATCH_DB_MAX_CONNS` | no | `4` | See the connection budget. |
| `PATCH_BLOB_ROOT` | **yes** | — | Config's blob volume, mounted read-only. Must be a directory. |
| `PATCH_STAFF_JWKS_URL` | **yes** | — | PHP Admin Auth's JWKS. Validated as an absolute URL at boot. |
| `PATCH_STAFF_ISSUER` | no | `https://admin-auth.otomo.internal` | Checked against the token's own `iss`. |
| `PATCH_STAFF_AUDIENCE` | no | `otomo:staff` | Checked against the token's own `aud`. |
| `PATCH_STAFF_JWKS_REFRESH` | no | `30s` | How often the key set is re-fetched. |
| `PATCH_JWT_CLOCK_SKEW` | no | `30s` | Leeway on `exp`/`nbf`. **`0` is accepted.** |
| `PATCH_POLL_INTERVAL` | no | `60s` | Fallback manifest poll (PAT-B4). |
| `PATCH_READ_TIMEOUT` | no | `10s` | `ReadHeaderTimeout` is fixed at `5s`. |
| `PATCH_WRITE_TIMEOUT` | no | `30s` | |
| `PATCH_IDLE_TIMEOUT` | no | `120s` | |
| `PATCH_SHUTDOWN_TIMEOUT` | no | `15s` | Bound on `http.Server.Shutdown`, shared by all three listeners. |
| `PATCH_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error`. |
| `PATCH_RECORDINGS_DATABASE_URL` | no | — | Patch's own database (`patch_rw`). With `PATCH_RECORDING_ROOT`, enables the recording routes. |
| `PATCH_RECORDINGS_DB_MAX_CONNS` | no | `4` | The recordings pool's share of the connection budget. |
| `PATCH_RECORDING_ROOT` | no | — | The writable volume recordings are stored on. Must be writable, or start-up fails. |
| `PATCH_RECORDING_MAX_BYTES` | no | `67108864` (64 MiB) | Per-recording cap; larger uploads are `413 recording_too_large`. |
| `PATCH_GAMESERVER_KEY_PATH` | no | none | The key a game server presents (`patch_gameserver.key`). Unset: the recording upload and delete routes answer `401`. |
| *player upload, retention, disk cap, new keys* | no | see "Player recordings" | `PATCH_PLAYER_*`, `PATCH_ALLOCATOR_*`, `PATCH_MATCHMAKER_URL`, `PATCH_MATCHMAKER_KEY_FILE`, `PATCH_RECORDING_RETENTION`, `PATCH_RECORDING_SWEEP_INTERVAL`, `PATCH_RECORDING_DISK_CAP`, `PATCH_AUTH_KEY_PATH`: tabulated in "Player recordings". |
| `PATCH_PLAYER_JWKS_FILE` | no | none | Auth's exported player JWKS file. Required with the two below when recordings are enabled. |
| `PATCH_PLAYER_ISSUER` | no | none | Checked against the token's own `iss` (`https://auth.otomo.internal`). |
| `PATCH_PLAYER_AUDIENCE` | no | none | Checked against the token's own `aud` (`otomo:player`). |
| `PATCH_TEST_DATABASE_URL` | no | — | Read by the `internal/store` and `internal/manifest` tests. Never set in a deployment. |
| `PATCH_TEST_RECORDINGS_DATABASE_URL` | no | — | Read by the `internal/recording` tests. Never set in a deployment. |

Keep the sum of every service's `PATCH_DB_MAX_CONNS` / `CONFIG_DB_MAX_CONNS` below
Postgres `max_connections` (COM-14).

### Readiness

`/readyz` is 200 only when **all** of these hold:

1. `store.DB.Ready` — Postgres reachable (ping cached for 10 s).
2. `blob.Root.Ready` — `PATCH_BLOB_ROOT` is still a directory.
3. `auth.Verifier.Ready` — Admin Auth's JWKS has at least one key.
4. `Deps.Manifests` — at least one manifest Set has been loaded.

With recordings enabled, three more are joined into the same answer: the recordings
database is reachable, `PATCH_RECORDING_ROOT` is still a directory, and the player JWKS file
has yielded at least one key. A service that cannot index an upload or verify a player has
no business being sent recording traffic.

The first three are joined and reported together. The fourth is
`manifest.Holder.Ready`, which returns `manifests not loaded` until the first
`LoadAll` publishes a set. A Config database with no channel heads yet therefore
leaves a fresh Patch at 503 without crash-looping it; PAT-B4's poll retries until
it succeeds.
