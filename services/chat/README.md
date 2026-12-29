# chat

Channels, messages and the policy that decides what may be posted in them. Chat is the platform's
own chat domain: a message survives a restart, two instances agree about it, and a channel's
readers are whoever the platform says they are — never a list this service keeps.

It has two kinds of caller, on two listeners. **Adapters** hold a client's socket and speak that
client's own protocol; they reach the internal listener behind `chat_adapter.key`. **Players** reach
an optional player listener, the built-in player adapter, through the gateway with their own access
token: it is off unless `CHAT_PLAYER_ADDR` is set, and with it unset nothing about chat changes. The
player listener calls the same domain code in-process, so membership, the rules, the rate limit and
idempotent send, and every refusal code below, are the same on both.

## The model

```
chat_channel
  id          text primary key        "global", "party:<party id>", "match:<match id>"
  kind        global | party | match
  scope_ref   the party or match id; null for global
  title       a display name; a party's own, when the adapter has it
  created_at
  expires_at  every scoped channel has one; the global channel has none
  next_seq    the per-channel sequence counter

chat_message
  channel_id, seq                     primary key (channel_id, seq)
  sender_id   uuid                    the player, as otomo knows them
  body        text                    empty for an attachment-only message
  attachment  text                    the item id the message carries, when it does
  sent_at
  send_key    the sender's idempotency key, unique per (channel, sender)
```

The id is derived from the kind and the scope, so two adapters resolving the same party's channel
cannot create two of them, and the id is also the fan-out topic.

**Kinds and lifetimes.** `global` is one per instance, created at first use and never expiring.
`party` is scoped to a party id and `match` to a match id; both are created when an adapter first
resolves them and both carry an expiry, which every accepted send pushes out again — a party that
is still talking keeps its channel, one that has gone is swept, messages and all. There is no
lifetime a document can configure as "forever": the expiry exists from creation, and the sweep is
what makes it real.

**The sequence is per channel.** It is a counter on the channel row, incremented in the same
statement that takes the number, so writers to one channel serialise with each other and never with
another channel. It is strictly increasing and never reused: a client's cursor is this number and
its "drop anything at or before my last fetch" rule is why.

**Retention is bounded.** The last `retention_messages` (10 to 5000, the platform's bound) are kept; the trim runs in
the same transaction as the insert, and deletes everything older than the newest *N* rows rather
than by a sequence window, so a trimmed history or an idempotent replay cannot make it delete one
message too many.

## Membership is asked, never stored

A party or match channel has no membership column. For each read and each send, chat asks the
service that owns the fact, and caches the answer for `CHAT_MEMBERSHIP_CACHE_TTL` (five seconds). A
party that changes its members therefore cannot leave a stale allow-list behind, and a player who
was in a party for one match does not keep reading it after leaving.

Two services own the two answers, because they are two different facts:

| channel | asked | route | key |
|---|---|---|---|
| `party` | Session | `GET /internal/session/parties/{party_id}/roster` | `session_chat.key` |
| `match` | the Matchmaker | `GET /internal/matchmaker/matches/{match_id}/players` | `matchmaker_chat.key` |

A match's roster is the Matchmaker's and not Session's on purpose: `match_player` is written when
the match is formed and survives it, while a party's membership is cleared the moment the party
returns to forming. A match channel that asked Session would lose its audience exactly when the
match it belongs to ended.

Three states, three answers, and they are not the same:

| the answer | chat's answer |
|---|---|
| yes | authorised |
| no (including a party or match that no longer exists: `404`) | `403 not_a_member` |
| did not answer (transport, 401/403, 5xx, a body that is not the contract) | `503 membership_unavailable` — never "yes" |

The global channel admits any authenticated player: it is the one channel a new player can use.

## Attachments are items, and ownership is Economy's

A message may carry an `attachment`: an item id. Two checks, in this order, and both refusals are
final:

1. **Declared.** `chat.rules`' `attachments.items` is a closed list. An id that is not in it is
   `attachment_unknown`, refused before any other service is asked — it is not an item this
   instance declares, so no inventory could hold it.
2. **Owned.** Economy is asked whether the sender owns it. No is `attachment_not_owned`; an Economy
   that cannot answer is `ownership_unavailable` (503), which is not the same thing and must not be
   reported as one.

Whether an attachment may be sent without any text is `attachments.without_text`; when it is false,
an attachment-only send is `text_required`.

## Policy, in `chat.rules`

Length, the permitted attachments, retention, the rate limit, the NG list and the channel lifetimes
are in the `chat.rules` namespace of the live release, read from Patch's manifest with an ETag poll
(`internal/rules`). Nothing is a compiled-in default: with no document loaded, every send is
`503 not_configured` and `/readyz` says so, while reads still work — a policy document has nothing
to do with reading what is already stored.

A send is checked in cost order: the local rules (length, NG list, whether the attachment is
declared at all) before anything leaves the process, then the rate limit so an abusive client
cannot turn its own flood into one call per message on Economy, then ownership, then the row, then
the fan-out. A refused message is never stored, which is what makes the NG rule a storage rule
rather than a display rule.

The rate limiter is a token bucket per player per channel, in this process. Two chat instances
therefore each allow the burst; the limit is a spam guard, not an accounting rule, and nothing
accrues or is refunded.

**Muting** is not implemented. A mute belongs to Session's player state, and Session exposes no
read for it today, so the check is absent rather than invented — see the gaps below.

## The API

All three routes are on `CHAT_INTERNAL_ADDR` (`:8081`) and require `Authorization: Bearer
<chat_adapter.key>`. The player the call is for goes in `X-Otomo-Player`, because an adapter has
already authenticated the client it holds a socket for; the key identifies the adapter, the header
names the player.

```
POST /internal/chat/channels                    {"kind":"global|party|match","scope":"…","title":"…"}
GET  /internal/chat/channels/{id}/messages      ?after=<seq>&limit=<n>   (ascending, `after` exclusive)
POST /internal/chat/channels/{id}/messages      {"body":"…","attachment":"…","key":"…"}
```

Resolve is idempotent: the same kind and scope is the same channel, and a title the caller supplies
replaces the stored one. Send is idempotent on `key`: a retried send answers `200` with the message
it already stored (`"replayed": true`) rather than storing a second one; a first send answers `201`.

Error codes are the machine-readable half of the COM-5 envelope, and an adapter switches on them:

| status | code | when |
|---|---|---|
| 400 | `invalid_request` | a malformed body, a bad `after`/`limit`, or no `X-Otomo-Player` |
| 400 | `empty_message` | neither text nor an attachment |
| 403 | `not_a_member` | the player is not in the party or match the channel is scoped to |
| 404 | `not_found` | no such channel |
| 410 | `channel_expired` | the channel's lifetime has passed, even before the sweep deletes it |
| 422 | `too_long` | longer than `max_length` characters |
| 422 | `refused_words` | an NG word; nothing is stored |
| 422 | `text_required` | an attachment with no text, where the instance requires text |
| 422 | `attachment_unknown` | an item id `chat.rules` does not declare |
| 422 | `attachment_not_owned` | the sender does not own it |
| 429 | `rate_limited` | over the bucket; `Retry-After` says how long |
| 503 | `membership_unavailable` | Session could not answer |
| 503 | `ownership_unavailable` | Economy could not answer |
| 503 | `not_configured` | `chat.rules` has not loaded yet |
| 403 | `chat_restricted` | the minor policy keeps this player from the channel (refuse) or from writing (read_only) |
| 503 | `age_state_unavailable` | the minor policy is on and Session could not answer |

## Minors and consent

`CHAT_MINOR_POLICY` decides what a *restricted* player may do: a minor without consent, as the game
recorded it in Session (design/41-player-data-rights.md). The answer comes from Session's
`GET /internal/session/players/{player_id}/age` with `session_chat.key`, cached for
`CHAT_AGE_CACHE_TTL` (30s), and applies to the adapter routes and the player API alike:

| policy | restricted player |
|---|---|
| `off` (default) | nothing changes, and Session is never asked |
| `read_only` | may resolve and read channels; a send or a typing update is `403 chat_restricted` |
| `refuse` | every channel is `403 chat_restricted`, reading included |

`CHAT_AGE_UNKNOWN_RESTRICTED=true` treats a player whose age the game never recorded as restricted
too. With the policy on, an unanswerable Session fails closed: `503 age_state_unavailable`.

## Player data: export, erase, retention

Session's privacy orchestrator calls two routes on the internal listener with `chat_session.key`
(`CHAT_PRIVACY_KEY_PATH`; unset leaves them refusing every caller with 401):

```
GET    /internal/chat/subjects/{player_id}    the player's messages, newest first (at most 10000)
DELETE /internal/chat/subjects/{player_id}    erase them; idempotent
```

**What chat holds about a player**: `chat_message` rows they sent (`sender_id`, body, attachment
item id, translations, send time, the send's idempotency key). Channels are keyed by party, match
or the instance and hold nothing about a player. Typing state is Valkey-only and lives seconds.

**Erase rule: delete.** Every message the player sent is deleted, in every channel. Other
players' messages stay; the channel's sequence simply has gaps, which every reader already
tolerates because the per-channel count trim makes the same gaps. A message is not a ledger, so
nothing has to survive with the sender anonymised, and a stub "erased" line would still tell other
players who had spoken. Messages by other players that *mention* the erased player are their
authors' data and are not searched for.

**Retention**: a message is deleted at the earliest of (a) its channel expiring (party and match
channels, `chat.rules` expiry), (b) the per-channel count trim (`chat.rules` retention), and (c)
`CHAT_RETENTION_MESSAGES` (default `8760h`, 365 days; `0` disables the time limit). The time limit is
applied by the sweep every `CHAT_SWEEP_INTERVAL`, in batches of 1000, each under the advisory lock
`store.RetentionLockKey`, so of several copies one sweeps and the others skip.

## The player API

Enabled by `CHAT_PLAYER_ADDR` (`:8080` in compose). Every route is under `/api/player/chat/v1` and
needs the player's access token (`Authorization: Bearer`), verified here the way Session and Economy
verify it (COM-4): Auth's Ed25519 key set from the JWKS file Auth exports
(`CHAT_PLAYER_JWKS_FILE`; `CHAT_PLAYER_JWKS_URL` for local development only), the player issuer
(`CHAT_PLAYER_ISSUER`) and audience (`CHAT_PLAYER_AUDIENCE`), `sub` a player UUID. The player is
whoever the token says; no header, path or body names one. A bad token is a `401` whose code is the
rejection reason (`missing_token`, `expired`, `invalid_signature`...).

`kind` is `party`, `match` or `global`, and for `global` the scope segment is `-`. Only the kinds in
`CHAT_PLAYER_KINDS` are served (default `party,match`); any other is `404 not_found` on all three
routes. `global` is opt-in because it is open to every signed-in player, its typing list shows every
typer's id, and translating it is a paid call per message. Every route first opens the channel:
membership is checked, then the channel is looked up and created only if it does not exist, so a
request for an existing channel writes nothing. A non-member is `403 not_a_member` on all three.

```
GET  /api/player/chat/v1/channels/{kind}/{scope}/messages
       ?after=<seq>&limit=<1..100, 50>&wait=<0..25 s, 0>&lang=<code>&typing_tag=<opaque>
POST /api/player/chat/v1/channels/{kind}/{scope}/messages   {"body":"…","key":"…","attachment":""}
POST /api/player/chat/v1/channels/{kind}/{scope}/typing     {"typing": true|false}
```

**Read** answers

```json
{"channel":"party:<id>",
 "messages":[{"seq":41,"sender":"<player uuid>","body":"boa partida","text":"good game","lang":"en",
              "translated":true,"attachment":"","sent_at":"2026-11-20T10:00:00Z"}],
 "typing":["<player uuid>"], "typing_tag":"<changes when the typing set changes>", "cursor":41}
```

With **no `after` at all**, a read answers the *latest* `limit` messages (ascending, the same
hold-back rules, `cursor` the highest seq returned or 0), so a client joining a busy channel gets the
recent lines; `after=0` means from the beginning, and any other `after` is exclusive as before.

`text` is what a client displays: the stored translation for the reader's `lang` when the message's
translation is `done`, has that language and differs from `body`; otherwise `body`. `translated` is
true only in the first case and `lang` then echoes the language of `text` (else `""`). `lang` is
normalised to its lowercase primary subtag (`en-US` is `en`, `zh-Hans-CN` is `zh`; a declared `pt-BR`
is found by `pt`); an unknown or missing one means `text = body`. `cursor` is the `after` to send
next: the highest seq delivered, or the request's `after` when nothing was.

**Hold-back.** A message whose translation is still `pending`, written by someone else, is not
delivered — and neither is anything after it, so order is kept — until it settles or
`CHAT_PLAYER_HOLD` (2.5 s) has passed since its `sent_at`; then it goes out translated or as written.
The reader's own messages are never held, and nothing is held for a reader whose language is not one
of the translation block's languages (nothing is coming for them). A message delivered after the
hold, still untranslated, is not updated later: a reader who joins after it settles gets the
translation, one who read it as written keeps what they read. While a message is held its sender is in
`typing`, so a client's "..." bubble stays up until the text arrives.

**Long poll.** With `wait>0`, a read that has nothing to deliver *and* whose `typing_tag` equals the
current typing set's tag blocks until something becomes deliverable, the typing set changes, a held
message's hold ends, or `wait` seconds pass, and then answers (possibly with no `messages`). Chat
wakes on the fan-out topic `chat.<channel id>` and on `chat.typing.<channel id>` (one pattern
subscription, `chat.*`, feeds every waiter in the process) and re-reads on its own every 5 s in case a
notification was lost. A player may hold `CHAT_PLAYER_MAX_WAITERS` (4) long polls; the next is
`429 too_many_waiters`. A client that goes away releases its slot at once.

**Typing** is the one piece of state chat keeps in Valkey: a sorted set per channel
(`chat:typing:<channel id>`, member the player, score the millisecond their typing expires), the key
itself given a TTL so an idle channel leaves nothing behind. `typing:true` lasts
`CHAT_PLAYER_TYPING_TTL` (5 s) and clients refresh it; `typing:false` and a successful send clear it.
Each change of the set is announced on `chat.typing.<channel id>`. At most about two typing updates a
second per player; the next is `429 rate_limited`. Losing all of it (a flush, a restart, Valkey down)
costs a few "..." indicators and nothing else: reads answer with nobody typing, and messages never
depend on it.

**Send** answers `201` with `{"message": {...}}` in the same shape (`text` is `body`, `translated`
false), or `200` with the stored message when `key` was already used. The refusals are the table
above.

The listener has no write timeout (a long poll outlives it); each handler bounds itself. The
gateway routes `GET .../messages` as a streaming route for the same reason.

## Translation

Optional, and off by default. When it is on, every accepted text message is translated into the
languages the instance declares, after the send has been answered, and stored beside the original.
Chat never picks a reader's language: it stores every target, and the adapter — which holds the
reader's socket and knows their locale — chooses one, falling back to `body`.

It takes two things, owned by two different people:

| what | where | who |
|---|---|---|
| the target languages, how much channel context the engine sees, the game's own instructions (what the game is, which proper nouns to keep), which channel kinds are translated | `chat.rules` `translation` block | the game, by release |
| which engine runs, and its credentials | `CHAT_TRANSLATION_*` | the deployment |

Either one missing means messages are stored as written and carry no translation state at all.

**The engine.** `CHAT_TRANSLATION_PROVIDER=egress` sends each message to the AI egress service
(`CHAT_AI_EGRESS_URL`, with the `ai_chat` service key), which holds the provider key, the daily cap
(the `chat_translation` feature's budget), the allowed models and the kill switch, and removes
personal details before the text leaves (design/45-ai-features.md). A refusal there (AI off, killed,
the cap reached) settles the message `failed` without a retry. The direct engines `gemini`,
`anthropic` and `http`, which keep a provider key in this container, are deprecated.

**Consent.** A message goes to the engine only with its sender's consent: the player's own setting
(`GET`/`PUT /api/player/chat/v1/settings`, `{"translate_messages": true|false}`, stored in
`chat_player_setting`). An opt-out is always honoured; a player who has not chosen is translated
unless the block sets `"require_opt_in": true`. A choice that cannot be read counts as a refusal.

```json
"translation": {
  "languages": ["en", "es", "ja"],
  "context_messages": 20,
  "instructions": "Players call the ball an orb; keep character names unchanged.",
  "kinds": ["global"]
}
```

**State.** A message chat will translate is stored `pending` in the same `INSERT` as the message,
so a reader can never see it without seeing that a translation is coming. The worker then settles it
`done` (with `translations`), or `failed`. A message with no letters (emoji, digits) is stored
`skipped` and never sent to an engine. On the wire:

```json
{"seq": 41, "body": "boa partida", "translation": "done",
 "translations": {"en": "good game", "es": "buena partida", "ja": "ナイスゲーム"}}
```

**Delivery.** A pending message is published when it is stored and again when it settles, with the
whole row both times; a subscriber keys on `(channel_id, seq)` and replaces what it holds. An adapter
that wants readers to see the translation first may hold a pending message back for a bounded time
(it has `sent_at`), and must deliver it as written when that time passes or the state is `failed`.

**Engines.** `gemini` (the Interactions API, JSON output constrained to the languages), `anthropic`
(Claude, below) and `http`, a webhook to any translator the operator runs: chat POSTs
`{"languages", "text", "author", "context", "instructions", "system_instruction", "user_text"}` and
reads `{"translations": {"<lang>": "<text>"}}`. Senders are labelled `p1`, `p2`… inside a request:
chat knows players by id only, and an engine needs to tell who answers whom, not who they are.

**The `anthropic` engine** calls the Messages API through the official Go SDK
(`github.com/anthropics/anthropic-sdk-go/v2`; its own retries are off, so the worker's policy below is
the only one). It sends the platform's system prompt with the game's `instructions` first (the stable
part, so it can be cached; a top-level `cache_control` is set and takes effect once the prefix is
long enough), the context and the new message as the one user turn, structured output
(`output_config.format`, a JSON schema whose properties are exactly the target languages, all
required, no others) and `output_config.effort: "low"`, because chat translation is short and latency
is what a player feels. It sends no `temperature`, `top_p` or `top_k`, no `thinking`, no prefill and
no forced tool choice, which the models it is meant for refuse or do not need. It enables the
server-side refusal fallback (beta `server-side-fallback-2026-07-01`, `fallbacks: "default"`). The
reply's `stop_reason` is read before its content: `refusal` and `max_tokens` fail the attempt cleanly
and the message settles `failed` — delivered as written, never lost, never half-parsed. The model is
required (`CHAT_TRANSLATION_MODEL`, e.g. `claude-sonnet-5-5`; there is no default), the key is read
from `CHAT_TRANSLATION_KEY_FILE`, and `CHAT_TRANSLATION_URL` overrides the base URL (tests point it at
a stub). A 429, a 5xx (529 included) or a transport error is retried once; anything else is final.

**Queue.** The queue is the `pending` rows of `chat_message`, shared by every chat copy, so a
killed or restarted copy loses no work. A copy claims a pending message by stamping a lease
(`translation_claimed_at`) and a fresh claim token on it, with `FOR UPDATE SKIP LOCKED`, so two copies
never take the same message. A message whose lease (`CHAT_TRANSLATION_LEASE`, 30 s) has run out, because
its copy died or hung, is claimed again by any copy, and the answer is written only by the copy holding
the current token: one result per message, and the engine is asked twice only after a lease ran out. A
copy stopped gracefully mid-call gives its claims back at once. A copy claims only as many messages as
it has free engine slots (`CHAT_TRANSLATION_CONCURRENCY`), and looks for them when a send on it stores
one, when one of its calls finishes, and every `CHAT_TRANSLATION_POLL_INTERVAL` (2 s) for other copies'
leftovers, so a live send is translated at once. A message still pending after
`CHAT_TRANSLATION_STALE_AFTER` (2 m) is settled `failed` by whichever copy sweeps it first. A copy whose
`chat.rules` has not loaded claims and fails nothing; one whose rules have no translation block claims
nothing and only settles stale messages. The claimer translates with its own `chat.rules` translation
block (design/38-replica-audit.md, risk 1).

**Limits.** One attempt is `CHAT_TRANSLATION_TIMEOUT`; a 429, a 5xx or a transport error gets one retry
after `CHAT_TRANSLATION_RETRY_DELAY` (or the engine's `Retry-After`, when shorter than 5 s). The lease
must be longer than two attempts and the retry delay, or chat refuses to start. A slow engine backs the
queue up in the table rather than in memory; what waits past `CHAT_TRANSLATION_STALE_AFTER` is failed.

**Privacy.** With an engine configured, message text and the channel's recent messages (without
player ids or names) leave the instance for the engine's operator. Say so in the game's privacy text.

## Fan-out

One stored message is one publish on Valkey, topic `chat.<channel id>`, carrying the message. The
publish is a notification, so a flush or a restart costs the pushes in flight and nothing else, and a
subscriber that missed one can read after its last `seq`. The one piece of state chat does keep in
Valkey is who is typing (see the player API): ephemeral, with a TTL, announced on
`chat.typing.<channel id>`, and losing it costs nothing. A publish
that fails loses no message — the row is committed — so it is logged and counted, not returned to
the sender.

## Configuration

| variable | meaning |
|---|---|
| `CHAT_INTERNAL_ADDR` | the API, `:8081` |
| `CHAT_METRICS_ADDR` | health, readiness, metrics, pprof, `:9090`; never routed to |
| `CHAT_DATABASE_URL` | chat's own database, as `chat_rw` |
| `CHAT_VALKEY_URL` | the fan-out transport and the typing sets (database 3) |
| `CHAT_ADAPTER_KEY_PATH` | `chat_adapter.key`, the only key the internal listener accepts |
| `CHAT_PLAYER_ADDR` | the player listener, `:8080`; unset (default) runs none |
| `CHAT_PLAYER_JWKS_FILE` / `CHAT_PLAYER_ISSUER` / `CHAT_PLAYER_AUDIENCE` | player token verification, required with `CHAT_PLAYER_ADDR`: the JWKS file Auth exports, `https://auth.otomo.internal`, `otomo:player` (`CHAT_PLAYER_JWKS_URL` instead of the file, for local development only) |
| `CHAT_JWKS_REFRESH` / `CHAT_JWT_CLOCK_SKEW` | the URL source's refresh (30s) and the token clock leeway (30s) |
| `CHAT_PLAYER_HOLD` | how long another player's message waits for its translation, from its `sent_at` (2500ms) |
| `CHAT_PLAYER_TYPING_TTL` | how long one `typing:true` lasts unless refreshed (5s) |
| `CHAT_PLAYER_MAX_WAITERS` | long polls one player may hold open at once (4) |
| `CHAT_PLAYER_KINDS` | channel kinds the player listener serves, a comma list (`party,match`; `global` is opt-in) |
| `CHAT_SESSION_URL` / `CHAT_SESSION_KEY_FILE` | Session's internal listener, for a party's roster, and `session_chat.key` |
| `CHAT_MATCHMAKER_URL` / `CHAT_MATCHMAKER_KEY_FILE` | the Matchmaker's internal listener, for a match's roster, and `matchmaker_chat.key` |
| `CHAT_ECONOMY_URL` / `CHAT_ECONOMY_KEY_FILE` | Economy's internal listener and `economy_chat.key` |
| `CHAT_PATCH_URL` / `CHAT_PATCH_KEY_FILE` | Patch's internal listener and `patch_chat.key` |
| `CHAT_SESSION_TIMEOUT` / `CHAT_MATCHMAKER_TIMEOUT` / `CHAT_ECONOMY_TIMEOUT` | how long one membership or ownership read may take |
| `CHAT_RULES_CHANNEL` / `CHAT_RULES_POLL_INTERVAL` | which release's `chat.rules` to follow, and how often |
| `CHAT_MEMBERSHIP_CACHE_TTL` | how long one membership answer is reused |
| `CHAT_SWEEP_INTERVAL` | how often expired channels are deleted and the retention sweep runs |
| `CHAT_RETENTION_MESSAGES` | messages older than this are deleted (`8760h`; `0` keeps them until their channel expires or is trimmed) |
| `CHAT_PRIVACY_KEY_PATH` | `chat_session.key`, the key Session presents on the subject routes; unset leaves them refusing |
| `CHAT_MINOR_POLICY` | `off` (default), `read_only` or `refuse`: what a minor without consent may do |
| `CHAT_AGE_UNKNOWN_RESTRICTED` | `true` treats an unrecorded age as a restricted minor (`false`) |
| `CHAT_AGE_CACHE_TTL` | how long Session's age answer is reused (30s) |
| `CHAT_TRANSLATION_PROVIDER` | `none` (default), `gemini`, `anthropic` or `http` |
| `CHAT_TRANSLATION_KEY_FILE` | the gemini or anthropic API key, or the http engine's bearer token (optional for http) |
| `CHAT_TRANSLATION_MODEL` | the model id (required for gemini and anthropic, e.g. `claude-sonnet-5-5`) |
| `CHAT_TRANSLATION_URL` | the gemini or anthropic base URL override, or the http engine's endpoint (required for http) |
| `CHAT_TRANSLATION_API_REVISION` / `CHAT_TRANSLATION_THINKING` | gemini's `Api-Revision` header and `thinking_level` |
| `CHAT_TRANSLATION_TIMEOUT` / `CHAT_TRANSLATION_RETRY_DELAY` | one attempt (8s), and the wait before the single retry (500ms) |
| `CHAT_TRANSLATION_CONCURRENCY` | engine calls in flight on one copy, and so the most messages it holds claims on (4). `CHAT_TRANSLATION_QUEUE` is no longer read: the queue is the table |
| `CHAT_TRANSLATION_LEASE` / `CHAT_TRANSLATION_POLL_INTERVAL` | how long a copy's claim on a message lasts, the delay a killed copy costs its messages (30s; longer than two attempts and the retry delay), and how often a copy looks for messages nobody holds (2s) |
| `CHAT_TRANSLATION_MAX_OUTPUT_TOKENS` | the engine's output bound, where it has one (1024). The anthropic engine never sends less than 4096: thinking tokens count toward `max_tokens` on `claude-sonnet-5-5` even at low effort |
| `CHAT_TRANSLATION_STALE_AFTER` | how old a pending message may be and still be translated; older ones are settled `failed` (2m) |

## Tests

```
ci/services/otomo-chat/unit_test.sh <sanity|functional|integration|security|scaling>
```

`internal/chat` is where the decisions live, so it is where the refusal tests are: a non-member's
read of a party or match channel, an attachment the sender does not own, an undeclared attachment,
an NG word that must not be stored, the sixth message in a window, and a replayed key. Most of them
drive the domain with a fake Session and a fake Economy — no database, no socket.

`internal/chat/wire_test.go` is the other half: the real clients against stub internal listeners,
so a test says which route a match channel asks, with which key, and what a 5xx from the Matchmaker
becomes (`503 membership_unavailable`, never `403 not_a_member`). `internal/session` and
`internal/economy` carry the per-status contract tests for the two reads, one table each.

`internal/store` covers what only Postgres can say: the per-channel sequence and its independence,
retention at 500, the sender-key idempotency of a committed row, the cascading expiry sweep, and
the two constraints that keep a scoped channel from existing without a lifetime and the global one
from existing twice. Those tests need `CHAT_TEST_DATABASE_URL` and skip without it.

`internal/server` covers the wire: the key, the player header, the round trip, and every refusal's
status and code, and that the player listener serves its three routes and the internal one serves
none of them.

`internal/playerapi` covers the player API with the real domain over an in-memory store, a fake
membership, a fake verifier and an in-memory fan-out (`fanout.Hub`, `fanout.Memory`): the token on
every route, `not_a_member`, the send and read round trip, `text` and `translated` per language,
hold-back and its release (on settle, on the timeout, with the order kept; own messages and other
languages never held), typing and its tag, the long poll waking on a message, on typing, on a settle
and on a hold ending, timing out, stopping when the client goes, and its per-player bound. The Valkey
implementation of typing has one test, `TestValkeyTyping`, which needs `CHAT_TEST_VALKEY_URL` and skips
without it.

## What is deferred

**Mute is not implemented.** A mute would be a moderation state per player per channel, and Session
— which owns moderation — has no surface that records one, so a `muted_until` column here would be a
field nobody can set: a seam rather than a feature. It stays deferred until the platform has a
moderation surface chat can read, at which point it is a check beside `authorize` and a column
beside `chat_channel`.

Everything else on chat's side is wired: party membership through Session, match membership through
the Matchmaker and attachment ownership through Economy, each with its own key and its own timeout,
and each failing closed when the answer is missing rather than assuming a yes.
