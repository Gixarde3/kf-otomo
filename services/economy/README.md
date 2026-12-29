# economy

The economy service: the ledger, the items a player owns, the shop, the gacha, the progress
counters, and the rules that decide what all of it is worth.

Source of truth: `design/24-economy-and-session-behaviours.md`. This service is EC-B1 (the
skeleton), EC-B2 (the ledger, with its idempotent grant and spend primitives), EC-B3 (inventory),
EC-B4 (the config loader), EC-B5…EC-B7 (the player surface) and the staff half of EC-B8. What is
**not** here is the admin UI page in front of those staff routes, and reconciliation *repair*: the
route reports a corrupted balance cache, an operator decides what to do about it.

## The one idea

**Mechanism here, nouns in data.** This service knows currencies, items, reward classes, ceilings,
inventory, offers, pools, counters, tracks and keys. It does not know what an item is *for*, what a
currency is called, or that a game has ranks. A game expresses all of that by publishing four documents through
Config; the service validates them, enforces them and records what it did.

That is what makes the same service fit a second game with no code change: "an item unlocks at
a milestone", "a pool pays out only items of one kind" and "event currency carries over" are statements about
documents, not about this code.

## Tuning the economy from the WebUI

The numbers live in four server-audience config namespaces (plus the optional `economy.trust`), each with its own schema and its own
page in the admin UI's table editor:

| Namespace | Holds | Changed by |
|---|---|---|
| `economy.rules` | currencies, the item catalogue, reward classes, faucet ceilings | live_ops (draft), admin (live) |
| `economy.shop` | offers: cost, grants, per-player limit, window | live_ops (draft), admin (live) |
| `economy.gacha` | pools: cost, weighted entries, pity, max draw count, duplicate policy, window | live_ops (draft), admin (live) |
| `economy.tasks` | facts (typed field schemas) and tracks: `on`/`when`/`measure` (count, sum, max or streak) or a legacy counter and its mode (cumulative or gauge), term, steps (target + reward class) | live_ops (draft), admin (live) |
| `economy.trust` | optional: which classes `/grants` may pay, what one reported match may hold, per-player reward budgets, and the `observe`/`enforce` switch ([design 32 R0](#reward-trust-match-reports-and-economytrust-design-32-phase-r0)) | live_ops (draft), admin (live) |

The loop is the ordinary Config one: edit the draft, publish a release, and this service picks it up
on its next refresh (`ECONOMY_CONFIG_REFRESH`, 60 s by default) without a restart and without
dropping a call. A release is applied **whole or not at all** — a shop whose offers name a class the
rules document no longer has is a broken release, not a half-working shop — and a malformed release
keeps the rules already in force while `economy_config_loads_total{result="failed"}` climbs.

Every roll stores the release it was made under, so "what were the odds when this happened" is
answerable after the pool has been republished.

### What a document looks like

`economy.rules`:

```json
{
  "currencies": ["gold", "gems", "shard"],
  "items": [
    {"id": "item:sample", "stackable": false},
    {"id": "item:1001", "stackable": false},
    {"id": "item:1002", "stackable": false},
    {"id": "item:1003", "stackable": false},
    {"id": "fragment", "stackable": true, "max_stack": 999}
  ],
  "classes": {
    "match.casual": [{"currency": "gold", "amount": 120}],
    "milestone.b": [{"currency": "gold", "amount": 500},
                 {"item": "item:sample", "amount": 1}],
    "daily.win.1": [{"currency": "gold", "amount": 150}],
    "daily.win.3": [{"currency": "gold", "amount": 400}],
    "lifetime.win.10": [{"currency": "gems", "amount": 1}]
  },
  "ceilings": [
    {"faucet": "match.casual", "currency": "gold", "amount": 2000, "window": "24h"},
    {"faucet": "*", "currency": "gold", "amount": 20000, "window": "24h"}
  ],
  "entitlements": {
    "daily.box": {
      "max_open": 3,
      "description": "one a day",
      "classes": ["match.casual"],
      "mint_limit": {"count": 1, "window": "24h"},
      "delay": {"min": "0s", "max": "24h"},
      "early_claim": {"cost": [{"currency": "gold", "amount": 50}], "per": "1h"}
    },
    "event.mail": {"description": "unlimited: a mail is whatever the event sends"}
  },
  "entitlement_triggers": [
    {"on": "match.ended",
     "when": {"field": "won", "eq": true},
     "kind": "daily.box",
     "pick": [{"when": {"field": "score", "gte": 1000}, "class": "daily.win.3", "delay": "1h"},
              {"class": "daily.win.1", "delay": "0s"}]}
  ]
}
```

`entitlement_triggers` name facts that `economy.tasks` declares (below), so the two documents are
validated together when a release loads.

`economy.shop`:

```json
{"offers": [{
  "id": "offer.sample.1001",
  "cost": [{"currency": "gold", "amount": 900}],
  "grants": [{"item": "item:1001", "amount": 1}],
  "limit": {"count": 1, "window": "168h"},
  "window": {"start": "", "end": ""}
}]}
```

`economy.gacha`:

```json
{"pools": [{
  "id": "pool.standard",
  "cost": [{"currency": "gems", "amount": 1}],
  "entries": [
    {"item": "item:1001", "weight": 60, "rarity": "common"},
    {"item": "item:1002", "weight": 30, "rarity": "rare"},
    {"item": "item:1003", "weight": 10, "rarity": "legendary"}
  ],
  "pity": {"after": 80, "rarity": "legendary"},
  "duplicates": {"policy": "currency", "currency": "shard", "amount": 5},
  "window": {}
}]}
```

`economy.tasks`:

```json
{
  "facts": {
    "match.ended": {"fields": {"won": "boolean", "mode": "text", "score": "integer"}}
  },
  "tracks": [
    {"id": "daily.win", "counter": "match.win",
     "term": {"kind": "daily", "reset_hour": 4},
     "steps": [{"target": 1, "class": "daily.win.1"},
               {"target": 3, "class": "daily.win.3"}]},
    {"id": "lifetime.win", "counter": "match.win",
     "term": {"kind": "lifetime"},
     "steps": [{"target": 10, "class": "lifetime.win.10"}],
     "repeat": true},
    {"id": "flag.wins.5", "on": "match.ended",
     "when": {"all": [{"field": "won", "eq": true}, {"field": "mode", "eq": "flag"}]},
     "measure": {"count": 1},
     "term": {"kind": "lifetime"},
     "steps": [{"target": 5, "class": "lifetime.win.10"}]},
    {"id": "weekly_goal", "on": "match.ended",
     "measure": {"sum": "score"}, "term": {"kind": "weekly", "reset_hour": 4},
     "steps": [{"target": 1000, "class": "daily.win.3"}]},
    {"id": "weekly_wins", "on": "match.ended", "when": {"field": "won", "eq": true},
     "auto_claim": true, "term": {"kind": "weekly", "reset_hour": 4},
     "steps": [{"target": 5, "class": "daily.win.1"}]}
  ]
}
```

A **fact** is what the game server reports: a declared name with a closed, typed field schema
(`boolean|text|integer|number|timestamp`). A track listens with `on`, gates the report with `when`
(`all`/`any`/`not` over `eq|neq|lt|lte|gt|gte|in|contains`, depth ≤ 8 and ≤ 32 leaves), and says what
one matching report adds with `measure` (`{"count": 1}`, `{"sum": "field"}`, `{"max": "field"}` or `{"streak": {...}}`).
A `counter` track is sugar over the same machinery: it is the fact `counter.<name>.advanced` with
`measure: {"sum": "value"}`, so a document written before facts existed keeps working unchanged.

**Expressions.** Where the grammar cannot say it, a condition may be a CEL expression and a measure a
CEL formula (design/44 §2):

```json
{"id": "big_wins", "on": "match.ended",
 "when": {"expr": "fact.won && fact.score > 1000 && fact.mode in ['flag', 'duel']"},
 "measure": {"expr": "fact.score / 100"},
 "term": {"kind": "lifetime"}, "steps": [{"target": 50, "class": "lifetime.win.10"}]}
```

An expression names `fact.<field>` (each declared field in its type: `bool`, `string`, `int`,
`double`, `timestamp`), `player.id` and `now`; `{"expr": ...}` is a leaf, so it nests inside
`all`/`any`/`not`, a streak's `continue`/`reset` and an entitlement trigger's `when` and picks. It is
compiled against the fact when the release loads: an undeclared field, a type error, a condition that
does not answer `bool` or a formula that does not answer `int`, a source over 1024 bytes or a static
cost estimate over 10,000 units refuses the release with the track and the reason. At evaluation the
cost limit is enforced again and one evaluation is stopped after 5 ms. A condition that fails at
runtime (a division by zero) is false; a formula that fails refuses the report (422), never counts it
as zero. Config compiles the tasks document's expressions when a draft is saved, and parses the
trigger expressions in economy.rules.

A track may also declare `"auto_claim": true` (a bool; absent or `false` is the ordinary player-claimed
track). See "Auto-claimed steps" under Progress and claims.

Before publishing a set, load it against the real validator:

```sh
ECONOMY_DOCS_DIR=/path/to/docs go test -run LoadsADirectory -v ./internal/rules/
```

Validation is strict on purpose: an unknown field, a class that grants nothing, a cost that is an
item, a limit with no window, a pity rarity no entry carries, or a step paying an unknown class all
refuse the release. A typo becomes a failed refresh with a named cause, not a payout of nothing.

Two pool fields shape the guarantee and the purchase size:

- `pity` names its target either as `rarity` (one label, the shorthand) or as `rarities` (a
  non-empty set of labels), never both. After `after` consecutive draws that dropped nothing whose
  rarity is in the target set, the next draw is forced to an entry whose rarity is in the set,
  chosen by the entries' relative weights among that subset. A draw of any rarity in the set resets
  the counter; `after: 0` disables pity. The counter is one number per player per pool, so
  choosing between the two forms needs no migration. Duplicate or empty labels, and a label no
  entry carries, refuse the release.
- `max_count` is how many draws one purchase may ask for on the pool, besides an exact declared
  `bundle`. Absent or 0 means the default of 10; otherwise 1 to 100. A pool with `max_count: 1`
  sells single draws only.
- `bundle` (optional) is the multi-pull the pool sells: `{"count": 11}` lets one purchase ask for
  exactly 11 draws even above `max_count`. Its optional `cost` is what that whole purchase costs
  (`{"count": 11, "cost": [{"currency": "coin", "amount": 3000}]}` sells eleven draws for the price
  of ten); without one, the bundle costs the pool's `cost` times `count`. A bundle cost follows the
  rules of a pool cost below. Any other count is still single draws at the pool's cost. The pool
  list shows each pool's `bundle` with the price of one purchase of it.

Three more pool fields let a cost include items, hide a pool, and let a caller roll by naming what
it pays:

- `cost` entries are `{"currency": ..., "amount": n}` or `{"item": ..., "amount": n}`, and one cost
  may mix both. Every amount is positive, no currency or item repeats, every currency is declared,
  and every item is declared in `economy.rules` and `stackable` (a possession cannot be spent as a
  cost). A roll charges the cost multiplied by `count` (or the bundle's own cost, for exactly the
  declared bundle) in the same transaction as the draws:
  currencies through the ledger, items removed from the inventory the way the consume route removes
  them (same item journal rows, reason `gacha_roll`, ref the pool id). If any one is short the roll
  is refused as `insufficient_funds` or `insufficient_items`, nothing is spent or drawn, and the
  idempotency key is free to retry. The result lists the removed items under `consumed`. (Offer
  costs are still currencies only.)
- `listed` (default `true`) controls whether the pool is in a player's pool list before that
  player has rolled it. A pool with `listed: false` is left out of
  `GET /api/player/economy/gacha/pools` until that player has rolled it once. It is not closed: it
  can still be rolled by `pool_id`. Each pool in the list carries `listed`, `discovered` (this
  player has rolled it at least once) and `payment_match`. "Rolled at least once" is read from the
  `gacha_pity` row, which the roll transaction creates for every pool the player rolls, so it needs
  no extra table.
- `payment_match` (default `false`) lets the pool be rolled by naming its exact cost instead of
  its id (see the roll route). A payment-matched pool sells single draws only, so it declares
  neither a `bundle` nor a `max_count` above 1, and no two `payment_match` pools may have the same
  cost multiset; either refuses the release.

Rolling by payment: `POST /api/player/economy/gacha/roll` takes `{"pool_id": ...}` or
`{"payment": [{"item"|"currency": ..., "amount": n}, ...]}`, exactly one of them (both, neither or an
empty `payment` is `400 invalid_request`). With `payment`, `count` is absent or 1. The service
finds the open `payment_match` pool whose cost equals the payment exactly as a multiset (order
does not matter; same ids and amounts, nothing extra or missing) and rolls it as if by id: same
charge, pity, duplicates and idempotency. The result names the `pool_id` rolled. When no open pool
matches, including when the only match is outside its window, the answer is `422 no_match` and
nothing is spent.

Duplicates: `duplicates.policy` is `ignore` (the default), `currency`, `reroll` or `copy_currency`.
Only a possession (`stackable: false`) is ever a duplicate; a stackable drop is stacked.

- `currency` pays `currency` by `amount` for each duplicate.
- `copy_currency` does that **and** grants one of `copy_item`: `{"policy": "copy_currency",
  "currency": "disc_force", "amount": 50, "copy_item": "disc_copy:{id}"}`. `{id}` is the drawn
  item's id after its first `:`, so a duplicate `disc:3010001` grants one `disc_copy:3010001`;
  a `copy_item` without `{id}` is one item for every entry, and an absent one is the drawn item
  itself. Load refuses the pool unless every possession entry's copy is a declared, `stackable`
  item that the pool does not cost — which means a pool of possessions has to name a `copy_item`,
  because a possession cannot be granted twice. The currency is validated exactly as `currency`'s
  is (declared, positive, not the pool's own cost, and part of the cross-document loop check
  below). A `copy_item` under any other policy is refused.

  The copy goes out through the roll's own item grant (same transaction, item journal reason
  `gacha_roll`, idempotency key), the draw reports it as `copy_item` beside `paid_currency` and
  `paid_amount`, and the roll's `items` carry the move with the total held. A copy the item's
  `max_stack` has no room for is not granted and the draw's `copy_item` is left empty, but the
  currency is still paid and the roll commits: a full stack must not stop a player pulling. When a
  ceiling refuses the currency, the copy is still granted (see below).

## Running it

```sh
export ECONOMY_DATABASE_URL='postgres://economy_rw:***@localhost:5432/economy?sslmode=disable'
export ECONOMY_PLAYER_JWKS_URL='http://auth:8080/.well-known/jwks.json'   # local only
export ECONOMY_PLAYER_ISSUER='https://auth.otomo.internal'
export ECONOMY_PLAYER_AUDIENCE='otomo:player'
export ECONOMY_STAFF_JWKS_URL='http://admin-auth:8080/.well-known/jwks.json'  # local only
export ECONOMY_STAFF_ISSUER='https://admin-auth.otomo.internal'
export ECONOMY_STAFF_AUDIENCE='otomo:staff'
export ECONOMY_SERVICE_KEY_PATHS='gameserver=./economy_gameserver.key,matchmaker=./economy_matchmaker.key,chat=./economy_chat.key'
export ECONOMY_CURRENCIES='coin'
export ECONOMY_ITEMS='[{"id":"item:1","stackable":false}]'
export ECONOMY_REWARD_CLASSES='{"match.default":[{"currency":"coin","amount":100}]}'
export ECONOMY_BUDGET_CEILINGS='[{"faucet":"*","currency":"coin","amount":250,"window":"24h"}]'
export ECONOMY_ENTITLEMENTS='{"daily.box":{"max_open":3,"description":"one a day"}}'

go run . migrate     # create the schema; a second run is a no-op
go run . serve       # or just: go run .
```

A deployment instead sets `ECONOMY_CONFIG_URL`, `ECONOMY_CONFIG_CHANNEL` and
`ECONOMY_CONFIG_KEY_PATH` and no rule variables at all: the rules then come from Config. Setting both
sources is refused at start-up, because a service whose money rules can come from two places is one
whose balances nobody can explain.

`serve` exits 1 at start-up when the configuration is wrong, a rule is invalid, a key file is
missing or short, the config bundle cannot be read or fails validation, Postgres does not answer, or
the schema was never migrated.

## Listeners

| Env | Default | Serves |
|---|---|---|
| `ECONOMY_LISTEN_ADDR` | `:8080` | `/api/player/economy/*` behind an Auth player token, and `/api/admin/economy/*` behind an admin-auth staff token |
| `ECONOMY_INTERNAL_ADDR` | `:8081` | `/internal/economy/*` behind a D4 service key |
| `ECONOMY_METRICS_ADDR` | `:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/` |

No port is published. Gateway forwards `/api/player/economy/*` and Gateway_dev forwards
`/api/admin/economy/*`, both with the prefix intact; nothing routes to `:8081`, and
`deploy/scripts/check-compose.sh` asserts the internal-only properties.

`/readyz` waits on Postgres, on the player key set **and** on the staff key set. A refresh that
fails afterwards keeps the last good keys and stays ready.

## Routes

| Method | Path | Who | Purpose |
|---|---|---|---|
| GET | `/api/player/economy/wallet` | player token | the caller's own balances |
| GET | `/api/player/economy/inventory` | player token | the caller's own items; every row carries `unique_ref` (`""` for a plain row, the copy's ref for a copy of an instanced item) and the list is sorted by item, then ref |
| GET | `/api/player/economy/shop` | player token | offers on the shelf now |
| POST | `/api/player/economy/shop/purchase` | player token | `{offer_id, quantity, idempotency_key}` |
| GET | `/api/player/economy/gacha/pools` | player token | pools, disclosed weights, pity (`rarity` or `rarities`), `max_count`, `listed`, `discovered`, `payment_match`, this player's pity; an unlisted pool appears once the player has rolled it |
| POST | `/api/player/economy/gacha/roll` | player token | `{pool_id, count, idempotency_key}`, or `{payment, idempotency_key}` to roll the `payment_match` pool whose cost is exactly that payment; a draw of an instanced item carries `instance: {unique_ref, attrs}` |
| GET | `/api/player/economy/instances/rules` | player token | `{release, item_attrs, instances}`: the `instances` block as this release reads it, every weight included, and the declaration of the attributes a copy is stored in; `instances: null` when none is published |
| POST | `/api/player/economy/instances/upgrade` | player token | `{item, unique_ref, materials: [{item, amount}], idempotency_key, release?}`: spend a pot on one of the caller's copies; the answer lists every level's odds and outcome. With `release` (the one the caller read the rules under) it is refused `409 release_changed`, spending nothing, when another is in force |
| POST | `/api/player/economy/instances/dismantle` | player token | `{item, unique_ref, idempotency_key}`: destroy one of the caller's copies for the item's declared grants |
| GET | `/api/player/economy/tasks` | player token | each track's progress and claimable rung; a step an `auto_claim` track paid reads `claimed`, and the track carries `auto_claim: true` |
| POST | `/api/player/economy/tasks/claim` | player token | `{track_id, idempotency_key}` |
| GET | `/api/player/economy/entitlements` | player token | the caller's own unclaimed rewards, for a client to render |
| GET | `/api/player/economy/gifts` | player token | the caller's gift box: unopened, unexpired rows of a kind that declares `player_claim`, newest first (at most 100), each with `title`, `message`, `contents` (what the class pays now) and `expires_at`. The read first delivers every open gift campaign the caller is in the audience of and has not received (see [Gifts and gift campaigns](#gifts-and-gift-campaigns)) |
| POST | `/api/player/economy/gifts/{id}/open` | player token | open one of the caller's gifts: pays its class once and answers `{gift, applied, balances, items, duplicates?, instances?}`; an already-open gift answers `200` with `applied: false` and the first open's payment, replayed. `410 entitlement_expired` after `expires_at` or a cancelled campaign; another player's gift, or a kind without `player_claim`, is `404 entitlement_not_found` |
| POST | `/internal/economy/grants` | `gameserver` | pay a class under a caller-chosen key |
| POST | `/internal/economy/loot` | `gameserver` | the match reward, keyed by `match_id`, only against an observed match |
| POST | `/internal/economy/match-reports` | `gameserver` | a finished match reported once, keyed by `match_id`: per player the classes and counts earned; paid only against an observed `dedicated` match, inside `economy.trust` (see "Reward trust") |
| POST | `/internal/economy/progress` | `gameserver` | advance a counter, keyed so a retry counts once (sugar over facts); the answer adds `auto_claims` when an `auto_claim` track paid or was refused |
| POST | `/internal/economy/progress/gauge` | `gameserver` | set a gauge counter's present value; the answer carries its high-water mark, and `auto_claims` when an `auto_claim` track paid or was refused |
| POST | `/internal/economy/facts` | `gameserver` | report a declared fact with its typed fields, keyed so a retry counts once. The answer adds `triggers` (what each `entitlement_triggers` entry listening to the fact did: `minted` with `entitlement_id`, `skipped`, or `refused` with `code`) when any listens, and `auto_claims` (the steps of `auto_claim` tracks this report paid or had refused) when there are any |
| POST | `/internal/economy/matches` | `matchmaker` | record that a match happened (the write side of T1); optional `origin` (`dedicated` default, `p2p_host`) |
| GET | `/internal/economy/items/{id}[?player_id=]` | `session` | the catalogue entry: `{item, stackable, max_stack, display_slot, attrs}`, and with `player_id` also `owned` and the attrs on that player's plain row (none for an item held only as copies of an instanced item: a copy's attrs are read per copy); `404 item_unknown` for an id the rules do not declare |
| POST | `/internal/economy/consume` | `gameserver` | items and money out, and optionally one item's attrs changed: an upgrade in one call |
| POST | `/internal/economy/items/attrs` | `gameserver` | set the declared attrs keys a patch names on one possession the player holds; `422 attr_unknown` for a key the instance's `item_attrs` does not declare |
| POST | `/internal/economy/items/advance` | `gameserver` | advance any declared integer attribute by a positive amount, with an optional ceiling (also held to the field's `max`) |
| POST | `/internal/economy/entitlements` | `gameserver` | record a reward owed to a player: `{player_id, kind, rule, available_at, source, meta, key}` |
| GET | `/internal/economy/entitlements` | `gameserver` | one player's rows, newest first: `?player_id=&include_claimed=` |
| POST | `/internal/economy/entitlements/{id}/claim` | `gameserver` | pay that row's reward class once: `{player_id, key, early?}`. With `"early": true` a row not yet due is charged the kind's `early_claim` price first, in the same transaction; the answer adds `{early, charged: [{currency, amount}], replayed}` |
| GET | `/internal/economy/entitlements/{id}/early_claim` | `gameserver` | what claiming that row now would cost: `?player_id=` → `{cost: [{currency, amount}], available_at}`; `cost` is empty once the row is due; `404 early_claim_not_offered` for a kind with no `early_claim` |

| GET | `/internal/economy/players/{player_id}/items/{item_id}` | `chat`, `gameserver` | does this player hold this item — `{player_id, item_id, owned}`, so a chat attachment can be refused when it is not owned, and a game server can refuse an equip of something the player does not hold |
| GET | `/internal/economy/players/{player_id}/instances?prefix=` | `gameserver` | `{player_id, held: [item ids], instances: [{item, unique_ref, attrs}]}`: what a player holds under an id prefix and every copy of the instanced ones, in one read at join |
| POST | `/internal/economy/players/owned` | `matchmaker` | `{player_ids, prefix}` → per player the held item ids, each once; after the id of an instanced item, one descriptor string per copy (`<item>:<unique_ref>:<level>.<kind>.<value>…`), for a peer-hosted match's signed roster. The lists share a byte budget that fits the Allocator's roster; a list that had to leave descriptors out ends with `OMITTED:<n>`, and the answer carries `omitted` per player |
| GET | `/internal/economy/subjects/{player_id}` | `session` | everything the economy holds about one player, for Session's privacy export (design/41): `{schema_version: 1, service: "economy", player_id, data: {ledger_accounts, ledger_entries, inventory_items, inventory_events, inventory_attr_events, instance_rolls, offer_purchases, gacha_rolls, gacha_pity, progress_counters, progress_claims, progress_facts, entitlements, match_claims, match_reports, p2p_reports, faucet_budget, reward_budget, idempotency}, truncated?}`; each section is the newest 10 000 rows, and a section cut there is `true` in `truncated`. `400 validation_failed` for an id that is not a UUID |
| DELETE | `/internal/economy/subjects/{player_id}` | `session` | erase that player by the rule in [Player data](#player-data-export-erasure-retention): `{schema_version: 1, service, player_id, actions: [{table, rule, rows, note}]}`, `rule` one of `deleted`, `anonymised`, `kept`. One transaction; a repeat is a `200` with zero rows |
| GET | `/api/admin/economy/players/{id}` | staff `viewer` | wallet, inventory, tracks and the declared `item_attrs`, in one call |
| GET | `/api/admin/economy/players/{id}/entitlements` | staff `viewer` | the player's rewards owed, newest first (`?include_claimed=`); an open row of a kind with an early claim carries `early_claim_price` |
| GET | `/api/admin/economy/players/{id}/ledger` | staff `viewer` | the money journal, newest first |
| GET | `/api/admin/economy/reconciliation` | staff `viewer` | accounts whose cache disagrees with the journal |
| POST | `/api/admin/economy/grants` | staff `live_ops` | grant a class by hand; a reason is required |
| GET | `/api/admin/economy/gift-options` | staff `viewer` | `{kinds: [{kind, description, classes: [{class, contents}]}]}`: the gift kinds declared and the classes each may pay, for the campaign form |
| GET | `/api/admin/economy/gift-campaigns` | staff `viewer` | `{campaigns}` newest first: the scheduled and open ones, every one with `?include_ended=true` (`limit` 1-500, default 100); each carries `status` (`scheduled`, `open`, `ended`, `cancelled`) and the counts `delivered`, `opened`, `withdrawn` |
| GET | `/api/admin/economy/gift-campaigns/{id}` | staff `viewer` | `{campaign, player_ids}`: one campaign and, for audience `players`, its players |
| POST | `/api/admin/economy/gift-campaigns` | staff `live_ops` | send a gift campaign: `{title, message?, kind, class, audience: "all"\|"players", player_ids?, existing_players_only?, starts_at?, ends_at, reason, idempotency_key}`. A repeated key answers its campaign with `replayed: true`; the same key with a changed campaign is `409 idempotency_key_reused`. `422 unknown_players` lists the ids identity does not know, and nothing is stored |
| POST | `/api/admin/economy/gift-campaigns/{id}/cancel` | staff `live_ops` | `{reason}`: nobody else receives it and its unopened gifts expire now; opened gifts stay paid. `409 campaign_cancelled`, `409 campaign_ended` |

The identity domains never mix: a player token on a staff route is 401 (different key set, issuer and
audience, so it fails before any role is read), a staff token below the route's minimum is 403
`insufficient_role`, a service key on either is 401, and a player token on an internal route is 401.

Grant bodies carry no numbers. `{"player_id", "idempotency_key", "reason", "ref", "class"}` (the
staff route; the internal grant route names its key `key`) — an `amount` field is rejected as unknown
rather than ignored.

Errors are the COM-5 envelope:

| Status | Code | When |
|---|---|---|
| 400 | `invalid_body`, `invalid_request`, `missing_reason` | a malformed field, or a staff grant with no reason |
| 401 | `missing_token`, `expired`, `iss_mismatch`, `aud_mismatch`, `invalid_signature`, `invalid_token` | the wrong credential for the door |
| 403 | `insufficient_role` | a staff token below the route's minimum |
| 404 | `unknown_offer`, `unknown_pool`, `unknown_track` | a name this service does not sell, roll or track |
| 404 | `entitlement_not_found` | no such entitlement for that player |
| 409 | `match_not_observed` | T1: the platform has no record of this player in this match |
| 409 | `budget_exceeded` | T3: the grant would pass the faucet's ceiling for this player |
| 409 | `insufficient_funds`, `insufficient_items` | a debit, a consume or a roll's cost (currencies or items) the player cannot pay |
| 409 | `item_not_held` | attrs for an item this player has no possession row for |
| 404 | `instance_not_found` | the caller holds no copy of that item under that `unique_ref`; the same answer for a ref that is somebody else's |
| 409 | `instance_limit` | a grant or a roll that would give a player more copies of an instanced item than `instances.max_per_item`; nothing is charged |
| 409 | `instance_max_level` | an upgrade of a copy at `max_level`, or with a pot that would carry it past |
| 409 | `release_changed` | an upgrade that named the `release` its odds were worked out under, when another is in force; nothing is spent |
| 422 | `not_instanced`, `material_unknown` | an item that is not under `instances.items`; something in the pot that is not a declared material |
| 422 | `pot_not_exact` | a pot whose total is not the cost of a whole number of levels (an empty pot totals 0); the body carries `valid_totals` beside `error` |
| 409 | `attrs_above_max` | an attribute advance past the ceiling the caller set or the field's declared `max` |
| 409 | `stack_overflow` | a grant that would take a stack past its `max_stack` |
| 409 | `offer_closed`, `pool_closed`, `offer_limit_reached`, `not_claimable` | the window, the limit or the ladder says no |
| 409 | `entitlement_cap`, `entitlement_not_ready`, `entitlement_claimed` | a kind's `max_open` is full, the timer has not elapsed, or the reward is already paid |
| 404 | `early_claim_not_offered` | the price read for a kind that declares no `early_claim` |
| 429 | `mint_limited` | the player has already been given the kind's `mint_limit` inside its rolling window (claimed rows count) |
| 404 | `player_not_found` | an entitlement mint for a player id identity does not know; nothing is recorded |
| 503 | `identity_unavailable` | Session could not be asked, or answered something other than a yes or its own `player_not_found`; nothing is minted, retry |
| 409 | `idempotency_key_reused` | the key was already used for a different operation |
| 400 | `unknown_fact_field`, `missing_fact_field`, `invalid_fact_field` | a fact report naming a field the fact does not declare, omitting one it does, or sending the wrong type |
| 422 | `unknown_reward_class`, `unknown_currency`, `unknown_item`, `unknown_counter`, `unknown_fact` | a name that is not configured |
| 422 | `no_match` | a roll by `payment` that no open `payment_match` pool's cost equals exactly; nothing is spent |
| 422 | `attr_unknown` | an item attribute the instance's `item_attrs` does not declare (or, with none declared, one outside the default three) |
| 422 | `kind_unknown`, `class_unknown` | an entitlement kind the instance does not declare, or a `rule` that names no class |
| 422 | `class_not_allowed` | a `rule` the kind's `classes` list does not include |
| 422 | `available_at_out_of_range` | `available_at - now` falls outside the kind's `delay` bounds (an omitted `available_at` is "now") |
| 410 | `entitlement_expired` | a claim or a gift open after the row's `expires_at`, or of a gift whose campaign was cancelled |
| 422 | `kind_not_gift`, `unknown_players` | a campaign whose kind does not declare `player_claim`; a named audience with ids identity does not know (the message lists them) |
| 404 | `campaign_not_found` | no gift campaign with that id |
| 409 | `campaign_cancelled`, `campaign_ended` | a cancel of a campaign already cancelled, or already over |

## Upgrading a running deployment

The order matters, because each step makes the next one work:

1. **Secrets first.** `deploy/scripts/generate-secrets.sh` (or the deploy that runs it) must create
   `config_service.key` before the stack comes up: Config refuses to start when a key path it was
   given is unreadable, and a Config that is down takes every game server's bundle with it.
2. **Publish the four namespaces**, on the channel economy follows (`ECONOMY_CONFIG_CHANNEL`).
   Economy refuses to start until the head release carries `economy.rules` — a service that can hold
   no currency would answer every call with "unknown currency", which reads as a data problem rather
   than a deployment one. Validate the set first:
   `ECONOMY_DOCS_DIR=… go test -run LoadsADirectory -v ./internal/rules/`.
3. **Migrate**, then deploy economy. Migration 00002 rewrites the `idempotency` op constraint, which
   locks that table while it runs; a quiet minute is enough, and a busy one is not a correctness
   problem. Migration 00003 adds `inventory_item.attrs` with a constant default, which Postgres
   applies as a catalogue change without rewriting the table, plus one empty append-only table.
   Migration 00004 adds `entitlement` and its indexes — new tables only, so it takes no lock on
   anything a running release reads. Migration 00007 adds one index on `entitlement` (for
   `mint_limit`'s rolling count); a plain `CREATE INDEX`, which blocks writes to that one table for
   the moment it takes, and it is written only by a mint. Migration 00008 rewrites the
   `idempotency` op constraint to admit `entitlement_claim`, which locks that table while it runs
   (as 00002 and 00006 did). Migration 00012 adds a defaulted `unique_ref` column to the two item
   journals (a catalogue change), one new append-only table, and replaces the `idempotency` op
   constraint `NOT VALID`, with no scan; 00013 validates it without blocking reads or writes. It must be in place, with the new economy running, **before** an
   `economy.rules` with an `instances` block is published: see "Instanced items".
4. **Session's side of the player check.** Create `session_economy.key` (`generate-secrets.sh`
   does) and give Session `SESSION_ECONOMY_CALLER_KEY_PATH`; give economy `ECONOMY_SESSION_URL` and
   `ECONOMY_SESSION_KEY_PATH`. A deployment that reads its rules from Config refuses to start
   without the latter two, and a Session that does not hold the key answers economy 401, which is
   `503 identity_unavailable` on every mint.
5. **Only then** remove the old `ECONOMY_CURRENCIES`/`…_ITEMS`/`…_REWARD_CLASSES`/`…_BUDGET_CEILINGS`/
   `…_ENTITLEMENTS` variables anywhere they outlive the deploy. A container carrying both sources
   refuses to start, by design, and says which variable is left over.

## The ledger

`migrations/00001_init.sql` is design/24 §2.2 verbatim plus the three tables T1–T3 need;
`migrations/00002_items_shop_gacha_tasks.sql` adds the item journal, the purchase and roll records,
pity and progress.

```sql
ledger_account (id, owner_kind, owner_id, currency, created_at)
  -- owner_kind: player | system:faucet | system:sink | system:escrow
ledger_entry   (id, txn_id, account_id, delta, reason, ref, created_at)   -- append-only
ledger_balance (account_id, balance)                                      -- same-transaction cache
idempotency    (player_id, key, op, result, created_at)     primary key (player_id, key)
match_claim    (match_id, player_id, ended_at, source, created_at)
ledger_budget  (id, player_id, currency, faucet, amount, granted_at)

inventory_item  (id, player_id, item_id, qty, unique_ref, source, ref, acquired_at, updated_at, attrs)
inventory_event (id, player_id, item_id, delta, reason, ref, created_at)  -- append-only
inventory_attr_event (id, player_id, item_id, attrs, reason, ref, created_at)  -- append-only
offer_purchase  (id, player_id, offer_id, qty, key, release, purchased_at)
gacha_roll      (id, player_id, pool_id, count, release, results, created_at)
gacha_pity      (player_id, pool_id, misses, updated_at)
progress_counter(player_id, counter, period, value, best, updated_at)
progress_fact   (player_id, track_id, period, value, updated_at)
progress_claim  (player_id, track_id, period, repetition, step_index, step_target, class, claimed_at)
```

Amounts are `bigint` minor units. There is no float, numeric or real column in the schema and no
float in the Go code.

Four invariants are the database's, not the application's:

- **Both journals are append-only.** A trigger raises on `UPDATE` or `DELETE` of `ledger_entry` and
  of `inventory_event`. A privilege would not do: `economy_rw` owns the schema and could grant
  itself the write back.
- **A player account is never negative.** A trigger on `ledger_balance` refuses it; a *system*
  account may go negative, because a faucet's balance is minus everything it has paid out.
- **A possession is one row.** The unique key `(player_id, item_id, unique_ref)` is what makes a
  second grant of the same item an observable duplicate rather than a second row.
- **A claim is one row.** `progress_claim`'s primary key is what makes a second claim of a rung a
  refusal rather than a second payout, even when the caller sends a fresh idempotency key.

The third money invariant — **the cache equals the sum of the entries** — cannot be a constraint. It
is maintained by writing both in one transaction, and checked by reconciliation.

### One payout, five doors

A grant, a match reward, a task claim, a shop offer and a gacha roll all move value through
`store.Ledger.payout`. The differences are the class they pay and the key they claim; the ceiling
applies to all of them:

1. **Claim the idempotency key.** `INSERT … ON CONFLICT DO NOTHING`. A concurrent call with the same
   key blocks on the unique index until the winner commits and then reads its result; a call whose
   winner rolled back inserts its own, so a failure never burns the key.
2. **Validate the match claim** when the op is `loot`, before any row is written.
3. **Resolve both accounts** of every money pair and make sure their balance rows exist.
4. **Lock the balance rows**, in id order, with `SELECT … FOR UPDATE` — one lock order for every
   call, so two calls sharing an account cannot deadlock.
5. **Check every ceiling that applies** over the rolling window (T3): the class's own and the
   platform's wildcard. Both bind, and the stricter wins — a class with a generous ceiling of its own
   cannot carry a payout past what one player may receive in a day.
6. **Append the entries, move the cache, record the budget rows, move the items.**
7. **Store the result and commit.** A refusal anywhere rolls all of it back.

### Idempotency, and what a replay answers

`idempotency.result` holds the body the first call answered — balances as of *then*, the entries it
appended, the items it moved — so a replay returns that body rather than a recomputation, and the
money moves once. Each operation stores its own response type, so a purchase replay answers a
`PurchaseResult` and a claim replay a `ClaimResult`; decoding them all into one struct would silently
drop fields. The wire response adds `"replayed": true`; the stored result does not.

A player-route call that carries no `idempotency_key` is given a fresh one. That makes it safe
against a transport retry of the same request, and it does **not** make a second *decision* a replay
— a player who presses "buy" again means to buy again. A client that wants its own retries to be
free sends the key it sent before.

### What a ceiling refuses, and what it does not

A ceiling refuses a payout; it never destroys a call the player already paid for. The one place that
needed care is a gacha duplicate: when the conversion into shards would breach the ceiling, the draw
is recorded as an *unpaid duplicate* and the roll still commits. Rolling the whole thing back would
refund the pull, hand the player a free reroll and leave the pity counter where it was, so a player
near their cap could retry until the drop they wanted.

Two shapes are refused at load rather than at run time, because a published document is the one way
past a ceiling that no caller has: an offer that grants a currency it also costs, and a pool whose
duplicate payout is the currency it charges. A loop *between* two documents — coin buys a ticket, the
ticket buys coin — is refused too: a cycle of currency payouts in a shop is a mint with a click in the
middle, whatever each step's rate is.

A wildcard ceiling is **one** allowance per player per currency, summed across every class, and a
class's own ceiling is a second, separate promise. Raising the wildcard is a platform decision, not a
game's: that is T4 in its strongest form.

### Spending

The no-negative guarantee is the guarded statement, not a read followed by a write:

```sql
UPDATE ledger_balance SET balance = balance - $2
WHERE account_id = $1::uuid AND balance - $2 >= 0
```

Zero rows updated means insufficient funds, which rolls the whole call back. A multi-currency spend
therefore moves all of it or none of it.

#### Spending caps for minors

`ECONOMY_MINOR_SPEND_CAPS` (`currency=amount,...`, minor units) caps what a player whose age state is
`minor` may spend of each named currency inside a rolling `ECONOMY_MINOR_SPEND_WINDOW` (default
`720h`). The age state is Session's (`GET /internal/session/players/{player_id}/age`, with
`session_economy.key`, cached for `ECONOMY_AGE_STATE_CACHE_TTL`); the game sets it there (design/41).

- Every debit of a player's currency is capped, whichever route makes it: a shop purchase and a gacha
  roll on the player plane, and a game server's consume and early entitlement claim on the internal
  listener, all go through the same spend body. Items are not money and are not capped (an instance
  upgrade spends materials only). Grants and rewards are never capped.
- The check runs after the player's balance row is locked and sums the account's debits in the
  window from the journal, so two concurrent spends cannot both pass the cap.
- A spend past the cap is `403 minor_spend_limit`, with nothing moved. Session not answering while
  caps are configured is `503 age_state_unavailable`, also with nothing moved: a cap that cannot be
  checked is not skipped.
- Consent does not lift a cap: consent to play is not consent to spend without a limit. A player whose
  state is `unknown` is capped only with `ECONOMY_AGE_UNKNOWN_CAPPED=true`.
- Empty (the default) caps nothing and never asks Session: the behaviour before caps existed.

### Progress and claims

A fact is what a game server reports (`POST /internal/economy/facts`): a declared name, its typed
fields, and a key so a retry contributes once. A track listens to one fact with `on`, decides with
`when` whether this report counts, and accumulates it with `measure` — count, sum or max. A counter
(`POST /internal/economy/progress`) is the degenerate case of a fact: it is
`counter.<name>.advanced` carrying `value`, and every counter track measures `sum(value)`, so the two
routes share one evaluator and one storage rule.

A track is a ladder of targets with a reward class at each rung. The **period** is computed from the
track's term and the clock, so a daily reset needs no job and no table of periods: a new day is a new
period, and a period with no rows is a value at zero. Counter progress accumulates in
`progress_counter` (one row per player, counter and period, shared by every track on that counter);
fact progress accumulates in `progress_fact` (one row per player, track and period, because two tracks
may measure the same fact differently).

The server decides which rung a claim takes — a client names a track, never a step, so it cannot skip
ahead. A repeating track restarts at its first step after the last one, and each repetition costs the
ladder's *final* target in counter value, which is what stops a mission chain from becoming an
infinite faucet.

**A lifetime term never resets.** `{"kind": "lifetime"}` gives the track the constant period `all`, so
its row accumulates for as long as the player exists and its steps are claimed once, ever — which is
what an achievement is. A lifetime track on a counter that already has a daily one is the ordinary
case, not a conflict: "3 wins today" and "500 wins ever" are two ladders over one counter, one period
each, and one report moves both.

**A counter can be a gauge.** `counter_mode` on the track is `cumulative` (the default: each report
adds a delta) or `gauge` (each report *sets* the present value). A gauge row keeps two numbers: `value`,
which may fall to zero, and `best`, a high-water mark that never decreases. A gauge step's target is
compared against **`best`**, so a "reach 5" rung stays earned after the value falls back — the
peak is the fact the achievement records, and the present value is only where the player is now. A
gauge is set with `POST /internal/economy/progress/gauge {player_id, counter, value, key}`; sending a
delta to a gauge, or a value to a cumulative counter, is refused with `counter_mode_mismatch` rather
than coerced.

```json
{"tracks": [
  {"id": "run.peak", "counter": "match.run", "counter_mode": "gauge",
   "term": {"kind": "lifetime"},
   "steps": [{"target": 5, "class": "run.5"}]}
]}
```

**A fact track can measure a streak.** `{"streak": {"continue": <condition>, "reset": <condition>}}` is
evaluated on the track's `on` fact, after its `when`, with the same condition grammar and validator
(against the fact's declared fields). Both conditions are required. If `continue` holds the run grows by
1; otherwise, if `reset` holds it goes to 0; otherwise it is unchanged (a report meeting both continues).
The row keeps `value` (the present run) and `best` (this period's high-water mark, never decreasing),
and a step is measured against **`best`** exactly as a gauge's is, so a streak once reached stays
earned. The update is one upsert on the player's row, so it is atomic under the row lock: 20 concurrent
reports of a continuing condition reach 20, which a game server reading the run and setting the next
value (the gauge route) cannot promise. It is keyed like every fact report, so a replay changes nothing.
`value` and `best` are in the answer's `tracks` and in `GET /tasks`.

```json
{"id": "win_run", "on": "match_end",
 "when": {"field": "score", "lt": 1000},
 "measure": {"streak": {"continue": {"field": "won", "eq": true},
                        "reset": {"all": [{"field": "won", "eq": false}, {"field": "score", "gt": 0}]}}},
 "term": {"kind": "lifetime"},
 "steps": [{"target": 5, "class": "run_reward"}]}
```

A streak composes with `auto_claim`: the step pays on the report that first brings the run to 5.

**A track can pay its own steps.** Normally a reward is paid only when the player claims
(`POST /api/player/economy/tasks/claim`), which makes a game server claim on a player's behalf to award
an achievement. A track that declares `"auto_claim": true` pays instead: when a fact report, a progress
report or a gauge write moves the track past a step's target, that step's reward class is paid **in the
same transaction**, once, and the step is recorded in `progress_claim` exactly as a claim records it, so
`GET /tasks` shows it `claimed` and a later player claim finds nothing to take.

- The report's own key covers the payment: a replayed report answers the stored result and pays nothing.
- A report that jumps several targets pays each crossed step once, in ladder order. One report pays at
  most 64 steps of one track; the rest stay claimable and are paid by the next report that moves it.
- A refusal never fails the report. If a ceiling, the item catalogue or a stack limit refuses the
  payment, the fact or progress is still recorded, the step is not recorded as claimed and stays
  claimable by the player, and the refusal is logged (`auto-claimed step refused`), counted in
  `economy_auto_claims_total{result="refused",code}` and returned in the answer. A database fault is not
  a refusal: it fails the report, nothing is recorded, and a retry under the same key is safe.
- The answer lists one entry per step: `{track_id, period, step, target, class, result, code?, balances?,
  items?, duplicates?}` with `result` `claimed` or `refused`; `code` is the refusal's reason, using the
  claim route's words (`budget_exceeded`, `unknown_reward_class`, `unknown_item`, `stack_overflow`).
  The key `auto_claims` is absent when nothing was paid or refused, so a deployment that declares no
  `auto_claim` track answers exactly what it always did.

```json
{"id": "weekly_goal", "on": "match_end", "when": {"field": "won", "eq": true},
 "auto_claim": true, "term": {"kind": "weekly", "reset_hour": 4},
 "steps": [{"target": 5, "class": "weekly_goal_reward"}]}
```

```json
{"player_id": "…", "fact": "match_end", "key": "m-17",
 "tracks": [{"track_id": "weekly_goal", "period": "w04:2026-11-02", "value": 5, "best": 5}],
 "auto_claims": [{"track_id": "weekly_goal", "period": "w04:2026-11-02", "step": 0, "target": 5,
                  "class": "weekly_goal_reward", "result": "claimed",
                  "balances": [{"currency": "coin", "balance": 250}]}]}
```

### Item attrs: the state a game hangs on a possession

Possession was all the inventory recorded: one row per player and item, and a quantity. A game's
item also carries state of its own — a level, an attempt counter, the time it is next usable — and that state used to live in the game adapter's save document, where the ledger
could not read it, a save that failed to land lost it, and no row explained how it got its value.

`inventory_item.attrs` holds it now: a `jsonb` object whose keys the **instance declares** in
`economy.rules`, the way `ext.session.player` declares a player's fields. The platform has no opinion
about what an item's state is called or how many numbers it has.

#### The declaration: `item_attrs`

```json
"item_attrs": {
  "level":          {"type": "integer",   "min": 0, "max": 50, "description": "how far the item has been raised"},
  "durability":     {"type": "integer",   "min": 0, "max": 100},
  "xp":             {"type": "integer"},
  "cooldown_until": {"type": "timestamp"}
}
```

| Part | Rule |
|---|---|
| name | `^[a-z][a-z0-9_]{0,31}$` |
| count | at most 16 fields |
| `type` | required: `integer` or `timestamp` |
| `min`, `max` | integers only; optional; each within ±1e9 (the sanity bound an unbounded integer is held to); `min` not above `max` |
| `description` | optional, at most 280 characters, documentation only |

Anything else in a field (an unknown member, a `min` on a timestamp, a type of `text`) fails the load
of the whole document with every problem named by field, like any other `economy.rules` mistake, and
the service keeps the last good rules.

**When `item_attrs` is absent the declared set is exactly the three this service had before the set
was a declaration**, so no existing deployment changes: `level` and `counter` (integers, 0 … 1e9)
and `available_at` (a timestamp). Reads under that default keep their old shape too, including a `0`
for a `level` or `counter` nobody set. **When it is present it is the whole set**: closed, and
nothing else is accepted. `"item_attrs": {}` declares no attributes at all, and `null` is the same as
absent. A declared set reports only what a possession holds; it invents no zeros.

Values are stored as JSON: a number for an integer, an RFC 3339 string for a timestamp (normalised
to UTC, to the second). `internal/attrs` owns the declaration and is the only thing that validates a
write.

| A write that... | Gets |
|---|---|
| names a field the declaration does not (a typo, a removed field) in `attrs`, `advance.field` or a consume's patch | `422 attr_unknown`, naming the field and listing what is declared |
| gives an integer outside `min`/`max`, a non-integer, a timestamp that is not RFC 3339 or is outside 1970-3000, `null` for an integer, a patch that names nothing, or advances a timestamp | `400 invalid_request`, naming the field |
| advances an integer past the caller's `max` **or** the field's own `max` (whichever is lower) | `409 attrs_above_max`; nothing is written |

`null` clears a timestamp (the item is usable now) and is refused for an integer.

**Reads return whatever a possession holds.** A field that was declared and later removed from the
declaration is still returned as stored by the player route and by `GET /internal/economy/items/{id}`,
and is carried through writes to its neighbours untouched, but it can no longer be written or
advanced (`422 attr_unknown`). Re-declaring it makes it writable again with its stored value intact;
the economy never rewrites a row to match a declaration.

**Independent of entitlements.** An entitlement's `available_at` is a column of the `entitlement`
table, governed by its kind's `delay` and `early_claim`. It does not read, write or share a name
with an item attribute of the same name; an instance may declare either, both or neither.

The player route reports what it finds:

```json
{"player_id": "…", "items": [
  {"item": "item:sample", "qty": 1, "stackable": false,
   "attrs": {"level": 7, "durability": 80, "cooldown_until": "2026-11-05T09:30:00Z"},
   "acquired_at": "…", "updated_at": "…"}
]}
```

`attrs` is additive and always an object, so a client that ignores it is unaffected and a new one
needs no nil check.

**Storage is unchanged.** The column was already `jsonb`, so declaring attributes needs no migration
and every existing row reads as before. The journal (`inventory_attr_event`) records the whole
state after each write, whatever its keys.

**A column, not a side table.** The state is read with the row it describes — one query, one table,
no join. A side table would be mostly NULL (one item type has a level, another has a time, a third has
neither), would add a second way for a possession to be "missing", and would need its own lock in
transactions that already hold the possession row. The cost of the choice is that Postgres cannot
type-check the contents; the validation therefore lives in Go, and the column carries the one check
the database can make cheaply — that the value is an object.

**Attrs belong to the row.** They survive a partial consume (`qty` 3 → 1 keeps the state) and are
gone with the row when the last copy is, because a possession the player no longer holds has
nothing for a level to belong to. A call that spends an item's last copy and asks to raise its level
is refused and rolls back whole. So an upgrade spends a *separate* item id for its duplicate copies
(`item:sample:dup` or whatever the documents call it): a possession is one row per item id, and
therefore so is its level.

**Three ways to write it**, all keyed and all one transaction:

- `POST /internal/economy/items/attrs` — set the keys a patch names; the others stay.
- `POST /internal/economy/items/advance` — read-under-lock then `+by`, refused past `max`, so two
  concurrent presses both land and a max level is a rule rather than a hope.
- `POST /internal/economy/consume` — the level-up as one call. Items out, currency out, level up:

```json
{"player_id": "…", "key": "upgrade:item:sample:7", "reason": "item.upgrade",
 "item_id": "item:sample",
 "items": [{"item": "item:sample:dup", "qty": 3}],
 "currencies": [{"currency": "gems", "amount": 500}],
 "advance": {"field": "level", "by": 1, "max": 10},
 "attrs": {"counter": 0, "available_at": "2026-11-05T10:00:00Z"}}
```

(The names are the default set; an instance that declares `item_attrs` uses its own.)

The order inside that transaction is price, then items, then attrs — the same order a purchase takes
its locks in, so a consume and a purchase that touch one balance and one item cannot deadlock. A
refusal in any leg rolls back the money as well as the level: the store tests prove it by counting
`ledger_entry` rows, not by trusting the error code. Consume's numbers are prices and every one is
bounded by what the player holds, which is why this body may carry an amount where a grant may not
(T4): a grant pays out and its amount comes from a document; a consume only takes.

**What is deferred, on purpose.** The economy stores a timestamp attribute and does not enforce it:
no worker spends the day unlocking things, and nothing sweeps an item that expired. A cooldown is
therefore a timestamp a game reads and acts on; turning it into an enforced rule is a job (a
`sweeper` that clears it and journals the change) and a schema question (what an expiry *does*), and
both belong to whoever owns the game's timers. An integer likewise means whatever the declaring
instance says it means — the economy will not invent a strike rule.

This is what replaces four state maps in a game adapter's save document: per-item levels, next-available
timers, equipment slots (an equipped item is a possession with attrs) and the upgrade request guard (which is now
the idempotency key on the consume call, with a declared timestamp attribute for a cooldown if the game wants one).

### Instanced items: copies with rolled attributes (design 33)

A possession is one row per player and item. An **instanced item** is one row per *copy*: each
grant of it makes a new `inventory_item` row with its own `unique_ref` and with `attrs` the economy
rolled, and a player may hold several. It exists for things a game wants collected in several
copies and improved one by one. The service learns no game word for it: a kind is a number and a
group is a label.

An item is instanced when it is listed under `instances.items` in `economy.rules`. The block
declares which `item_attrs` hold a copy's state (`fields`), the kinds a copy may roll with their
bands, steps and caps (`kinds`), the materials an upgrade spends and what each pulls the odds
towards (`materials`), the cost curve and the weight formula (`upgrade`), and per item its weighted
kinds, a per-mille scale per group and what dismantling gives back. `testdata/economy.rules.json`
is a complete example for nine items; `design/33-instanced-items.md` §3 and §4 are the reference
for the block and the arithmetic. A release whose block has a problem is refused whole, with the
field named, like a bad pool.

What it changes, and what it does not:

- **A grant makes copies.** A class, a purchase, a claim or a roll that grants an instanced item
  makes one copy per unit, never a duplicate, and lists them as `instances` in its answer (a roll
  puts each on its draw). A pool's `duplicates` policy is not consulted for an instanced item.
- **`instances.max_per_item` bounds them, and the limit never fails unrelated work.** A grant, a
  loot class, a staff grant, a purchase, a task claim or an entitlement claim past it is refused
  whole (`409 instance_limit`) before a single entry is written: nothing is paid or charged and
  no key or claim is used up. A match report is not refused: the line that would pass the limit
  is cut to the copies that fit before anything of it is written (`reason: instance_limit`), the
  rest of the report is paid, and what is withheld becomes nothing. An `auto_claim` step is
  refused with `code: instance_limit` and stays claimable; the report that reached it still
  counts. A roll checks before it charges, and again under a lock before it draws: a pool is not
  rolled while the player could not hold `count` more copies of every instanced item it can
  drop. The refusal is decided before the draw so that it cannot depend on what would have come
  out, which would refund exactly the rolls a player did not want.
- **A player upgrades and dismantles their own copies.** `instances/upgrade` takes a pot of
  materials whose total is the exact cost of a whole number of levels. Each level raises the
  primary by a fixed step and rolls one secondary; the pot's affinities weight that roll. The
  answer carries, per level, the weights used, and they are the weights `instances/rules` lets a
  client compute beforehand. `instances/dismantle` deletes a copy and grants the item's
  `dismantle` list. Both are one transaction keyed by `idempotency_key`; a refusal spends
  nothing, and a replay answers the stored result, rolls included, even after the rules were
  republished without that item or material: only the request's shape is checked before the key.
  An upgrade validates only the attributes it changes, so a copy holding a value above a `max`
  that was lowered since still levels up.
- **Nothing else can write a copy.** `/items/attrs`, `/items/advance` and `/consume` act on the
  plain row of an item (an empty `unique_ref`), as before, so a game server's key cannot set a
  copy's numbers.
- **Plain items are untouched.** Their rows keep `unique_ref = ''`. A plain row of an item that
  later becomes instanced stays: the player still holds the item, and no copy is invented for it.
- **Every roll is recorded.** `instance_roll` is append-only: one row per copy made and per
  upgrade, with the config release, the pot, and each level's weights and outcome, as `gacha_roll`
  is for pools. `inventory_event` and `inventory_attr_event` name the copy in `unique_ref`.

The rules themselves are a pure package, `internal/instances`: no database, and every random choice
through an injected draw in a fixed order. `testdata/instance_vectors.json` at the repository root
pins the arithmetic and the order of the draws; this service's tests replay it, and so do the
SDK's C# port and the game, so the chances a client shows cannot drift from the ones rolled here.
Its `vectors` are what every implementation passes; `pending` holds the same shape for the rules
the game's implementation does not follow yet (`unlock_every` 0, and a stored kind that is not a
kind), with each rule and the side that changes written in the file's `about`; `descriptors` is a
copy's roster string, rendered and read back, and the strings that are not one (a negative or
signed number among them).
After a deliberate change to the rules, rewrite its expectations with
`go test ./internal/instances -run TestVectors -update` and review the diff.

**Deploying it, in this order.** A release whose `economy.rules` carries a member the running
service does not know is refused, so the block must not be published before the service that
reads it is running:

1. deploy economy with migrations 00012 and 00013 (additive: the previous image keeps working
   against them; the `idempotency` CHECK is swapped `NOT VALID` and validated separately, so no
   scan runs under `ACCESS EXCLUSIVE`);
2. give Config's `economy.rules` namespace the schema that admits `instances`
   (`services/config/internal/seed/seed/economy.rules/schema.json`; seeding never changes a
   namespace that already exists, and the schema it holds closes the document);
3. publish `economy.rules` with the copy's `item_attrs` and the `instances` block;
4. release the game.

**Rolling the image back, in this order.** The previous image refuses a release whose
`economy.rules` has the block, and a service started against such a release has no last good
rules to fall back on. So: first publish `economy.rules` without `instances` and see the running
economy load it, then roll the image back. The migrations stay (the previous image runs against
them). Copies remain as rows the previous image lists without their ref; they are copies again
when the new image and the block return. To switch the feature off without a deploy, publish
without the block: that alone is enough.

**Locks.** One order for every path, written at the top of `internal/store/db.go`: balances, then
the copy-count lock of every instanced item the call may grant, then plain item rows, then one
copy's row.

### One counter-account row per currency, and what that costs

Every grant credits the single `system:faucet` account of its currency and every spend debits the
single `system:sink` account, in the same transaction as the player's row. Both are correct
double-entry, and both mean that two payouts in one currency — to *different* players — serialise on
that row. The ceiling is one grant at a time per currency: comfortable for a game's match rate, and a
limit worth knowing before an event pays a hundred thousand players in a minute. Sharding the
counter accounts (per faucet class, or per transaction shard) is the change to make then; the ledger
does not depend on there being one row.

### Reconciliation

`store.DB.Reconcile` compares every account's cache with the sum of its entries. A background pass
runs at start-up and then every `ECONOMY_RECONCILE_INTERVAL`, sets `economy_ledger_imbalance` to the
number of disagreements — a zero, not a missing series — and logs each one by account. It repairs
nothing on purpose: the journal and the cache are not equivalent when one is broken, so the repair is
an operator's decision, taken with the numbers from
`GET /api/admin/economy/reconciliation` in front of them.

The response is `{"imbalances": [...], "count": n}`; each row is

```json
{"account_id": "…", "player_id": "…", "owner_kind": "player", "currency": "coin",
 "cached": 125, "entries": 100, "reason": "cached balance does not equal the sum of entries"}
```

`player_id` is the account's `owner_id` when `owner_kind` is `player`, read in the same query, and
`null` for a system account (`system:faucet`, `system:sink`, `system:escrow`), which no player owns.

## Entitlements

An entitlement is a reward owed to a player: claimable once, not before `available_at`, paid through
a reward class when claimed. It is the general form of the shape the ledger already has for a match
reward, and it is deliberately not one game's mechanic — a box that opens after a timer, a
compensation grant, an event mail, a pre-registration reward and a daily box are one row with
different `kind`, `rule` and `available_at`, so a game stops needing a table of its own for each.

```
entitlement(id, player_id, kind, rule, source, available_at, claimed_at, meta, created_at, idempotency)
```

- **`kind` is declared, not labelled.** The instance declares its kinds in the `entitlements` member
  of `economy.rules` (`ECONOMY_ENTITLEMENTS` when the rules come from the environment):
  `{"daily.box": {"max_open": 3, "description": "one a day"}}`. A kind that is not there is refused
  at creation with `kind_unknown`. That is the closed-by-default rule this platform applies to
  extensions, and it is what stops a game server's typo from minting a reward.
- **A kind may carry guards, all optional.** Absent, a kind behaves exactly as it always has.
  - `classes`: the reward classes the kind may pay (non-empty, each a declared class). A mint with
    another class is `422 class_not_allowed`. It is what stops a cheap kind being minted with an
    expensive class by a caller that can name any.
  - `mint_limit: {count, window}`: how many rows of the kind one player may be *given* inside a
    rolling window (`window` is a Go duration such as `"24h"`). Every row counts, claimed ones too,
    which is the difference from `max_open` (that counts what is still owed, so a claim makes room;
    this counts what was handed out, so only time does). Over it is `429 mint_limited`. The count
    is taken under the same `(player, kind)` advisory lock as `max_open`, in the inserting
    transaction, so two mints racing for the last slot cannot both win; a replayed key is answered
    before the count and is not counted twice.
  - `delay: {min, max}`: bounds on `available_at - now` at mint, either optional. Outside is
    `422 available_at_out_of_range`. With `min` set a mint that omits `available_at` ("now") is
    refused, which is how a kind meant to wait cannot be minted ready. A replayed key is not
    re-judged against a window that has moved on.
  - `max_open` is unchanged, and so is its error: `409 entitlement_cap`.
- **`early_claim: {cost, per?}` lets a claim happen before `available_at`, for a price.** `cost` is
  one or more `{currency, amount}` (declared currencies, no duplicates). Absent, claiming early
  stays `409 entitlement_not_ready`, as it always was. Present, a claim with `"early": true`
  charges `cost x ceil(remaining / per)` when `per` is set (`remaining = available_at - now`, `per`
  at least `1s`), or `cost` once when it is not, and then pays the row as a plain claim would.
  - The charge is from the player's wallet through the ledger's own spend, and the charge, the
    payout and `claimed_at` are **one transaction recorded under the claim `key`**. A replay of the
    key answers the stored result (`replayed: true`, the same `charged`) and moves nothing; the key
    on another row is `409 idempotency_key_reused`. Any refusal after the charge (a budget ceiling
    on the payout) takes the charge back with the rest.
  - Not enough money is the ledger's `insufficient_funds` (`409`, the status that code has on every
    other route), with the wallet, the journal and the row untouched.
  - `early: true` on a row that is already due charges nothing (`charged: []`).
  - The payout still uses the key `entitlement:<id>` a plain claim uses, and the row is locked
    `FOR UPDATE`, so an early claim racing a plain one, or another early claim under a different
    key, pays once.
  - `GET .../early_claim?player_id=` prices it without charging, so a game can show the number.
- **`entitlement_triggers` mint on a fact.** Top level of `economy.rules`, a list of
  `{on, when?, kind, meta?, pick: [{when?, class, delay, weight?}]}`:
  - When a fact is reported (`POST /internal/economy/facts`), every trigger whose `on` is that fact
    and whose `when` holds (the same condition grammar and validator the tracks use, over the
    fact's declared fields) mints one entitlement of `kind`. The **first** `pick` whose `when`
    holds (or that has none) decides the `class` and `available_at = now + delay` (`delay`
    optional, default `0s`). No pick matching is a skip.
  - **Weighted picks.** Give every pick an integer `weight` (>= 1) and the choice is no longer
    first-match: one of the picks whose `when` holds is drawn with probability proportional to its
    weight. `[{"class":"reward.small","weight":60},{"class":"reward.big","weight":10}]` is 6 in 7 and
    1 in 7 when both match, and a pick whose `when` fails is not in the draw. Weights are all or
    none (some picks weighted, some not, is refused at load), and one trigger's weights total at most
    1,000,000. Without any weight, behaviour is exactly the first match above.
    The draw is a function of the report, not of a process RNG: the first 8 bytes of SHA-256 over
    the trigger index (8 bytes, big-endian) then the fact key, modulo the total weight of the
    matching picks. A replayed fact key therefore picks the same class (the stored answer is
    replayed anyway, and mints nothing new). The result is uniform over the hash, but the hash is
    **not secret**: a game server that chooses its own fact keys could in principle try keys until one
    draws the pick it wants. The mitigation is the kind's guards (`mint_limit`, `max_open`), which
    bound how many rows any keys can mint; also prefer keys the server cannot freely choose, such as
    an id the matchmaker issued, over keys it composes.
  - **Fact fields in `meta`.** `"meta": ["score","won"]` names fields declared on the trigger's
    fact; their reported values are copied into the minted entitlement's `meta` beside `fact` and
    `trigger` (`{"fact":"match_end","trigger":0,"score":1200,"won":true}`). It is a list of names, not
    a `{name: field}` map, because the key is then the field's own declared name and there is no
    second vocabulary to keep in step; `fact` and `trigger` are reserved and refused as names. A
    timestamp is written as RFC 3339 UTC text. Absent, `meta` is `{fact, trigger}` as before. At most
    16 names, each declared on the fact. The 8 KiB meta limit still applies: a copy that would pass
    it is that trigger's `refused` outcome with code `meta_too_large`, not a failed report.
  - **Every guard applies**, because a trigger mints through the same code the create route does
    (`mintTx`): `classes`, `delay`, `max_open`, `mint_limit`, and the player check. A refusal does
    not fail the report: the fact is recorded, the refusal is returned in the answer, logged
    (`entitlement trigger refused`) and counted in `economy_entitlement_triggers_total{result,code}`.
    Mint and fact are one transaction, so a database fault rolls both back.
  - **Idempotency.** The mint key is `trg:<trigger index>:<fact key>` (the fact key hashed when
    that would pass 128 characters), so a re-reported fact mints nothing new twice over: the stored
    fact result is replayed, and under it the derived key would answer the same row. The index is
    the trigger's position in the document, so reordering triggers in a release changes the keys
    later reports derive; append instead.
  - **Identity.** If a trigger would mint, the player is checked once before the transaction opens
    (and not at all for a replayed key or a report whose triggers all skip). `player_not_found`
    is a per-trigger refusal; identity unreachable fails the report `503 identity_unavailable`
    with nothing recorded, and the same key can be retried.
  - **Validated at load**, with the tasks document: `on` is an explicitly declared fact (a counter's
    implicit fact is not), `kind` is declared, each pick's class is declared and in the kind's
    `classes`, every condition names declared fields with literals of their type, a pick's `delay`
    is non-negative and inside the kind's `delay` bounds (otherwise the mint could never succeed),
    and there are at most 64 triggers of at most 16 picks. A release that fails any of it is
    refused whole and the service keeps the last good rules.
  - Triggers fire on `POST /internal/economy/facts` only; `/progress` and its implicit counter
    facts do not mint.
- **A mint is for a player that exists.** Before anything is recorded the economy asks Session
  `GET /internal/session/players/{player_id}` (with `session_economy.key`): `404 player_not_found`
  for an unknown id, `503 identity_unavailable` when Session cannot be asked or answers anything
  but a 200 or its own `player_not_found`. Only the status is used; the profile in the body is
  never read. The call is made before the transaction opens, after the cheap refusals
  (`kind_unknown`, `class_unknown`), so a typo costs no call.
- **`rule` names a reward class.** There is no amount column: the value comes from the class, inside
  the ledger's transaction, exactly as a grant does (T2). A `rule` that names no class is
  `class_unknown`, refused at creation rather than at claim time, so a row that can never be paid is
  never stored.
- **`max_open` caps the unclaimed rows of that kind per player.** Absent means no cap, and a declared
  `0` is refused at start-up rather than guessed at — "no cap" and "none allowed" are both plausible
  readings and one of them is a bug. The count is taken inside the creating transaction under an
  advisory lock scoped to `(player, kind)`, so two creates cannot both see the last slot. A claim
  frees a slot, because the cap counts what is still owed.
- **`meta` is opaque.** It is jsonb, bounded by size (8 KiB) and by nothing else: the service never
  decodes it, never requires a shape and never inspects a key, so an instance can carry a box's
  flavour text or an event id without a migration. It never carries value — a field named `amount`
  in `meta` pays nothing.
- **A claim pays through the ledger**, under a key derived from the entitlement id
  (`entitlement:<id>`) rather than from the caller's key. That is what makes two concurrent claims
  pay once: the second blocks on the ledger's idempotency row, replays the first one's result and
  answers `applied: false`. There is no second lock, and the money never depends on the
  `claimed_at` flag — if the process dies between the payout and the flag, the retry replays the
  payout instead of repeating it.
- **A claim of a row that is already claimed is `409 entitlement_claimed`**, not a second success.
  The caller's key cannot be the payout's key (two keys for one entitlement must still pay once), so
  there is nothing for a repeat key to match; a caller that retries after a lost response learns from
  the conflict that the reward is paid.
- **`items` in the claim answer is always an empty list today.** It is there so a client's claim
  renderer does not change shape when a reward class starts paying one.

What an adapter still holds: the kinds it declares (a new kind is a rules-document change and a
publish, not a route), the `rule` it pays through, and the fact that a reward is *owed* only because
something the platform trusts said so — this service records what it is told, and a caller that can
create an entitlement can create a reward.

## Gifts and gift campaigns

A **gift** is an entitlement the player opens themselves. A kind becomes a gift kind by declaring
`"player_claim": true` in `economy.rules`:

```json
"entitlements": {
  "gift": {"description": "staff gifts and compensation", "player_claim": true,
           "classes": ["gift.compensation.small", "gift.compensation.large"]}
}
```

Rows of that kind appear in the player's gift box (`GET /api/player/economy/gifts`) and the player
opens them with `POST /api/player/economy/gifts/{id}/open`, which is `Entitlements.Claim` with the
token's player: it pays through the class and the ledger under the key `entitlement:<id>`, so the
faucet ceilings hold, the journal records it, and two opens pay once. A kind without `player_claim`
is never listed and never opened by a player; a game server still claims those, as before. Keep
`classes` on a gift kind: it is the list of what staff may send.

Rows carry two columns since migration 00020: `expires_at` (after it the row cannot be claimed by
anyone, `410 entitlement_expired`; null is never) and `campaign_id`. Expired rows stop counting
toward `max_open`.

A **gift campaign** is how staff send gifts, from the admin website (**Economy > Gifts**) or
`POST /api/admin/economy/gift-campaigns`. It names a gift kind and one of its classes (never an
amount), a title and an optional message the player reads, a window (`starts_at`, default now, to
`ends_at`, at most 90 days) and an audience:

- `all`: every player who opens their gift box while the campaign is open. This is the maintenance
  compensation. With `existing_players_only: true` (the admin website's default) only accounts whose
  Session profile was made before `starts_at` receive it (`eligible_before`), so it cannot be farmed
  with new accounts; the account's age is asked from Session once per process and player, and a
  player whose age cannot be asked waits for a later read.
- `players`: the listed ids (at most 5000, each checked with Session before anything is stored).

Creating a campaign writes one row (and the recipients of a named one); nothing is written per
player. A player's gift is minted by their next gift box read inside the window, under the
entitlement key `gift:<campaign id>`, so it is minted once however many reads race, by `mintTx`
like every other mint (the kind's `max_open` and `mint_limit` apply; a campaign a guard refuses is
logged as `gift campaign not delivered` and tried on the next read). The gift expires at `ends_at`.
Cancelling stops delivery and expires every unopened gift of the campaign at once; opened gifts stay
paid (an open already in flight when the cancel commits still pays). A delivery re-reads its
campaign under a share lock, so one racing a cancel is either withdrawn by it or not made. Opening an
opened gift again answers the stored payment read-only, and pays nothing even after retention has
swept the payment's idempotency row. A campaign's counts (`delivered`, `opened`, `withdrawn`) are read from the entitlement rows
through `entitlement_campaign_idx`.

Every create and cancel writes a `staff gift campaign` / `staff gift campaign cancelled` log line
with the actor (from the token, never the body), the class, the audience and the reason. Agent
tokens cannot reach these routes (gateway_dev allows agents no economy route but two reads).

## Reward trust: match reports and `economy.trust` (design 32, phase R0)

The game server holds the `gameserver` key, so a key holder (or a modified server) can call `/grants`
under any key it composes and pay any class any number of times. R0 closes that for dedicated
matches without breaking the game that exists today.

**The match report.** `POST /internal/economy/match-reports` (`gameserver`) takes one finished match,
once, keyed by the match id. Per player it names reward *classes and counts*, never an amount:

```json
{"match_id": "018f…", "players": [
  {"player_id": "018f…", "rewards": [
    {"class": "mission.reward.water.single", "count": 1},
    {"class": "loot.resource.water", "count": 17}]}]}
```

```json
{"match_id": "018f…", "mode": "observe", "players": [
  {"player_id": "018f…", "status": "applied", "replayed": false,
   "rewards": [{"class": "loot.resource.water", "requested": 17, "paid": 17, "outcome": "paid"}],
   "violations": ["budget_item:item:resource.water_essence"],
   "balances": [], "items": [{"item": "resource.water_essence", "qty": 32, "total": 32}]}]}
```

* Each player is its own transaction, keyed `(player, match_id)` with op `match_report`. The same
  body again answers the stored result (`replayed: true`); a different body for the same match is
  `refused / idempotency_key_reused`. The key space is shared with `/loot`, so a match is paid by one
  of them, once.
* The platform must have observed the player in the match (T1: `match_claim`, written by the
  matchmaker), and as a `dedicated` one (`match_claim.origin`, default `dedicated`; `p2p_host` is
  refused `origin_not_supported` until design 32 R3). A refused player writes nothing; `retryable:
  true` (`match_not_observed`) means the report may be sent again once the record exists.
* A line ends `paid`, `clamped` (fewer than asked) or `dropped`, with the first limit that cut it in
  `reason`: `class_unlisted`, `class_count`, `max_classes`, `unit_cap`, `budget`, `stack_full`
  (a stack is filled, never overflowed), `unique_item` (a possession is granted once),
  `money_ceiling` (T3 still binds, and drops only that line).
* HTTP errors are for the request, not the player: `400 invalid_body | invalid_request`,
  `422 unknown_reward_class` (nothing is written for any player), `401/403` for the key.

**The document.** `economy.trust` is optional, a fifth server-audience namespace loaded and swapped
with the other four (all or nothing; a refused release keeps the last good set). Without it nothing
below applies and nothing is counted.

```json
{
  "mode": "observe",
  "classes": {
    "mission.reward.water.single": {"max_per_match": 1},
    "loot.resource.water":         {"max_per_match": 150},
    "starter.kit":                 {"grant_route": true}
  },
  "match": {"max_classes": 8, "max_units": {"item:resource.water_essence": 170}},
  "budgets": [
    {"tier": "dedicated", "unit": "item:resource.water_essence", "amount": 400, "window": "24h"},
    {"unit": "matches", "amount": 24, "window": "24h"}
  ]
}
```

| Field | Meaning |
|---|---|
| `mode` | `observe` (default) or `enforce`. In `observe` every limit below is evaluated and counted in `economy_trust_violations_total{mode="observe"}`, and the call proceeds exactly as before; in `enforce` it is refused (`/grants`, `/loot`) or clamped/dropped (match report). |
| `classes.<name>.grant_route` | the class may be paid by `/grants`. Default `false`: a class is a match reward that reaches players only through a report. Enforce refuses the rest `409 grant_route_closed`. |
| `classes.<name>.max_per_match` | most times one player may be reported earning the class in a match. A class with none (or `0`) cannot be reported. |
| `match.max_classes`, `match.max_units` | per player per match: distinct classes, and total of a unit (`item:<id>` or `currency:<id>`). |
| `budgets[]` | `tier` (`dedicated`, the default, or `*`), `unit` (`item:<id>`, `currency:<id>` or `matches`), `amount`, `window` (≤ 31 days). Per player, rolling, in `reward_budget`; the stricter of a tier's and the `*` budget wins. Money keeps its own `ceilings` (T3) and still binds; a `currency:` budget is a second, per-tier bound on money. |

A budget is checked and recorded **inside the transaction that pays**, under a per-player advisory lock
taken before any balance row (an item-only class has no balance row to serialise on). `/grants` and
`/loot` (`Gated` payouts) and the report all spend the same rows, so splitting a reward across the
routes buys nothing. Entitlement claims, staff grants, tasks, purchases and rolls are not gated: they
are bounded by `mint_limit`/`max_open`, a role and a reason, the price of what they sell, and the
steps of a track. `/progress`, `/facts`, `/consume`, `/items/*` mint no value by themselves.

Metrics (no player, match or class label): `economy_trust_violations_total{route,check,mode}` with
`route` in `grants`, `loot`, `match_report` and `check` in `grant_route`, `budget_item`,
`budget_currency`, `budget_matches`, `class_unlisted`, `class_count`, `max_classes`, `unit_cap`,
`match_not_observed`; and `economy_match_reports_total{tier,result}` (`applied`, `replayed`,
`refused`).

**Rollout.** Deploy this economy with no `economy.trust` document (nothing changes); publish a
document with `mode: observe`; ship the game server that reports; read the would-be refusals; fix the
numbers; flip `mode` to `enforce`. Rolling the binary back is safe: migration 00010 only adds a column
with a default, two tables and one more allowed `idempotency.op`.

## The rules this service owns (T4)

`internal/rules` holds the four documents. **The economy owns them**: a caller names a class and a
match; it never names an amount and it cannot raise a ceiling. The enforcement point is the
transaction in `internal/store`, not the caller's good behaviour — the class lookup and the ceiling
check happen inside it, so there is no window in which a caller's number could win.

For local development and the unit tests the same values arrive as
`ECONOMY_CURRENCIES`, `ECONOMY_ITEMS`, `ECONOMY_REWARD_CLASSES`, `ECONOMY_BUDGET_CEILINGS` and
`ECONOMY_ENTITLEMENTS` (`rules.LoadEnv`, `rules.LoadEnvWithEntitlements`). A deployment sets the config
address instead, and `config.Load` refuses both.

## Decisions T1–T4, as implemented

| ID | Decision | Where |
|---|---|---|
| **T1** | A match reward is paid only against a match the platform observed. The game server's word is not enough. | `store.MatchOracle` (`internal/store/claims.go`), read by the payout inside the grant's transaction |
| **T2** | The idempotency key of a match reward is the `match_id`; amounts come from configuration per reward class, never from the caller; an unknown class is refused at the ledger boundary | `internal/api` (key derived from `match_id`, no `amount` field) and `rules.Set.Class` |
| **T3** | Budgets are a ledger-level primitive: per player, per faucet, rolling window, enforced in the same transaction as the grant | `store.budgetUsed` / `store.recordBudget`, and the `ledger_budget` table |
| **T4** | Enforced always in the economy service, from documents the economy owns; a game cannot raise its own ceiling | `internal/rules`, this README, and the package comment of `economy.go` |

### The MatchOracle seam

`match_claim` is economy's own record of who was in which match. Nothing in this service writes it
from a payout request: `store.DB.ObserveMatch` is the write side, and its producer is whatever
creates matches — the matchmaker, reporting a match it created and finished.
`POST /internal/economy/matches` admits `RoleMatchmaker` and nothing else, so the caller that asks
for a payout cannot author the fact that authorises it (T1).

`MatchOracle` is one method, `Observed(ctx, q, matchID, playerID)`, where `q` is the transaction the
check runs in. Replacing `ClaimTable` with an implementation backed by another source is one line in
`economy.go` (`WithMatchOracle`); no route, table or transaction changes.


## Player data: export, erasure, retention

Session's privacy orchestrator (design/41-player-data-rights.md) exports and erases a player through
the two `subjects` routes above. This is the economy's part.

### What is held, and for how long

| Table | What | Why | Retention | Export section | Erase |
|---|---|---|---|---|---|
| `ledger_account` | the player's wallet accounts, one per currency | money is owned by an account | life of the deployment | `ledger_accounts` (with the balance) | anonymised: owner replaced |
| `ledger_entry`, `ledger_balance` | every money movement and the cached balance | append-only books; reconciliation | life of the deployment | `ledger_entries` | anonymised through the account; a `ref` naming the player has the id replaced |
| `inventory_item` | held items and copies | game state | life of the account | `inventory_items` | anonymised |
| `inventory_event`, `inventory_attr_event`, `instance_roll` | item journals | append-only history of holdings | life of the deployment | `inventory_events`, `inventory_attr_events`, `instance_rolls` | anonymised |
| `offer_purchase`, `gacha_roll` | what the player bought and rolled | purchase limits; a record of what a payment bought | life of the account | `offer_purchases`, `gacha_rolls` | anonymised |
| `entitlement` | rewards owed and claimed | the reward box | life of the account | `entitlements` | unclaimed deleted, claimed anonymised |
| `gacha_pity`, `progress_counter`, `progress_claim`, `progress_fact` | pity and task progress | game state | life of the account | `gacha_pity`, `progress_counters`, `progress_claims`, `progress_facts` | deleted |
| `idempotency` | replay records of keyed calls | a retry answers the first result | `ECONOMY_RETENTION_IDEMPOTENCY`, default `8760h` | `idempotency` | deleted |
| `ledger_budget`, `reward_budget` | rows behind faucet ceilings and reward budgets | rolling-window caps | `ECONOMY_RETENTION_BUDGETS`, default `2160h`, never shorter than the longest configured window | `faucet_budget`, `reward_budget` | deleted |
| `match_claim`, `match_report` | the platform's record of a match, and what a report asked for and was paid | match trust and reward trust | `ECONOMY_RETENTION_MATCH_RECORDS`, default `8760h` | `match_claims`, `match_reports` | anonymised |
| `p2p_report` | a peer-hosted match's reports | settlement | 7 days when no roster ever arrived (unchanged); `ECONOMY_RETENTION_MATCH_RECORDS` once the match is settled | `p2p_reports` | the player's own deleted; another's body naming the player has the id replaced |
| `p2p_settlement` | a settled peer-hosted match's result | settlement happens once | life of the deployment | (no section: keyed by match) | the id replaced where the result names the player |
| `store_purchase`, `store_purchase_event` | store and web purchases and their history (grants, refunds, staff actions) | a payment's record; refund matching; the minors' purchase cap | life of the deployment | `store_purchases`, `store_purchase_events` | anonymised; the store transaction id is kept so a later refund still finds it (design/47 §8) |
| `payment_checkout` | web checkouts | find the player and product a payment is for | completed: life of the deployment; unfinished: `ECONOMY_RETENTION_OPEN_CHECKOUTS`, default `720h` | `payment_checkouts` | anonymised |
| `store_debt` | what a `debt`-policy refund could not take back | collected from the player's next purchases | until paid off | `store_debts` | deleted |
| `payment_notification` | the store and processor notifications already applied (no player id) | a redelivery is applied once | `ECONOMY_RETENTION_PAYMENT_NOTIFICATIONS`, default `720h` | (no player id) | not applicable |

### The erasure rule

The economy's books must add up after a player is erased, so nothing that records value is deleted.
The erase draws one fresh random UUID, replaces the player's id with it everywhere it appears (the
`owner_id` of the player's ledger accounts, `player_id` of every journal and record, the
`host_player` of a match claim, and any `ref`, `key` or JSON body that contains the id as text), and
keeps that UUID nowhere. Amounts, times, items and balances stay as they were: the ledger reconciles,
every system account's total is unchanged, and the item journal still matches the holdings, which now
belong to an owner nobody can be linked to. What only serves the living player is deleted: replay
records, budget rows, pity, progress, unclaimed rewards and the player's own peer-hosted reports.

The append-only journals still refuse every UPDATE and DELETE (migration 00014), with one exception:
inside a transaction that set `economy.subject_erase` (which only the erase does), an UPDATE that
changes nothing but `player_id` and `ref` is let through. The erase is one transaction, and a second
erase of the same player finds nothing and reports zero rows.

### Retention sweeps

Every copy runs a sweep a minute after start-up and then every `ECONOMY_RETENTION_INTERVAL`; a
Postgres advisory lock (`pg_try_advisory_lock`) lets one copy sweep at a time and the others skip.
Deletes run in batches of 5 000. A retention of `0` keeps the rows. `ECONOMY_RETENTION_IDEMPOTENCY`
must be `0` or at least `ECONOMY_RETENTION_MATCH_RECORDS`: a match report replayed after its replay
record is gone, with its match claim still there, would pay again, so start-up refuses that pair.

## Store purchases and web payments

design/47 and docs/guide/store-purchases-and-payments.md are the reference; this is the summary.

- `internal/payments/appstore` verifies App Store signed transactions and Server Notifications v2
  offline against `ECONOMY_APPLE_ROOT_CERTS`; `internal/payments/play` asks the Play Developer API as
  a service account and authenticates Pub/Sub pushes; `internal/payments/stripe` is the card
  processor's `payments.Driver`. `internal/purchases` maps a store's product id to an
  `economy.store_products` product and drives the ledger.
- A store transaction is one `store_purchase` row, unique per `(store, transaction_id)`, granted
  through the shared payout under `store:<store>:<hash>` (op `store_purchase`). A payout the rules
  refuse, or one over `ECONOMY_MINOR_PURCHASE_CAP`, is recorded `held` and flagged for staff.
- A refund or revocation is a compensating entry back to the faucet, never below zero; what was
  spent is handled by the product's `refund_policy`: `flag` (default), `clawback` or `debt`.
- The webhooks (`/webhooks/economy/apple`, `/google`, `/payments/{driver}`) are `GroupWebhook`
  routes: no token, the sender's signature verified in the handler, each notification applied once
  (`payment_notification`).
- Staff read a player's purchases and refund or regrant one with a reason
  (`/api/admin/economy/players/{id}/purchases`, `/purchases/{id}/refund|regrant`).

## Hooks and replay

design/44 and docs/guide/economy-scripting.md are the reference; this is the summary.

**Hooks.** The optional `economy.hooks` document binds the studio's HTTPS services to four points:
`before_grant` (allow, deny or lower the class's amounts), `before_purchase` and `before_spend`
(allow or deny), and `after_match_result` (allow, deny or lower each line's count, per player). The
request is a JSON `POST` signed `Otomo-Hook-Signature: v1=<hex HMAC-SHA256(key, "<ts>." + body)>`
with `Otomo-Hook-Timestamp`, sent before the operation's transaction with the binding's timeout
(default 500 ms, at most 2 s). A modify only lowers; the lowered payout still meets every ceiling,
trust budget and copy limit. An error, a timeout or an out-of-bounds answer follows the binding's
`on_error`: `allow` proceeds, `block` refuses with `503 hook_unavailable`. A studio's deny is
`409 hook_denied`; for a match report it is the player's refusal code. The decision is recorded per
(hook, point, player, idempotency key), and a retry reuses it rather than asking again
(`internal/hooks`, `internal/store/hooks.go`).

Every run is a `hook_run` row (input hash, status, decision, what was applied, latency, error) and
counts in `economy_hook_runs_total{hook,point,status,applied}` and
`economy_hook_duration_seconds{hook}`. The kill switch is `hook_switch`: a switched-off hook is not
called and the operation proceeds as if it had allowed, on every copy within two seconds. Staff
routes: `GET /api/admin/economy/hooks` (bindings and switches), `GET /api/admin/economy/hooks/runs`
(the audit), `PUT /api/admin/economy/hooks/{name}/switch` with `{"disabled": true, "reason": ...}`
(`live_ops`). Hook runs are kept as long as `ECONOMY_RETENTION_IDEMPOTENCY`, exported with a
player's data and anonymised by an erase.

**Replay.** Each accepted fact report is kept in `fact_report` for 30 days (deleted by an erase).
`POST /api/admin/economy/replay` with `{"draft": {"<namespace>": <document>, ...}, "since": ...,
"limit": ..., "player_id": ...}` loads the draft over the running documents and runs both over the
recorded fact reports, grants and match loot, and match reports, answering totals per currency,
item, `progress:<track>` and `entitlement:<class>` and up to 100 records that differ.
`/replay/summary` answers totals only and names no player. Nothing is written and no hook is called:
recorded decisions are applied, other hooks are stubbed as allow; ceilings, budgets and limits are
not applied; rolls and purchases are not replayed (`internal/store/replay.go`).

## Configuration

| Variable | Required | Default | Notes |
|---|---|---|---|
| `ECONOMY_DATABASE_URL` | yes | none | `postgres://economy_rw:***@postgres:5432/economy` |
| `ECONOMY_DB_MAX_CONNS` | no | `8` | Counts towards the COM-14 connection budget |
| `ECONOMY_CONFIG_URL` | for a deployment | none | Config's internal listener; sets the rules' source |
| `ECONOMY_CONFIG_CHANNEL` | with the URL | `staging` | Which channel's head release to follow |
| `ECONOMY_CONFIG_KEY_PATH` | with the URL | none | Config's `service` role key: `config_service.key` |
| `ECONOMY_CONFIG_REFRESH` | no | `60s` | How often the channel head is re-checked (ETag) |
| `ECONOMY_CURRENCIES`, `ECONOMY_ITEMS`, `ECONOMY_REWARD_CLASSES`, `ECONOMY_BUDGET_CEILINGS`, `ECONOMY_ENTITLEMENTS` | instead of the URL | none | The same documents as environment values, for local development |
| `ECONOMY_PLAYER_JWKS_FILE` | yes (`serve`) | none | Auth's exported JWKS; `ECONOMY_PLAYER_JWKS_URL` instead for local development, never both |
| `ECONOMY_PLAYER_ISSUER`, `ECONOMY_PLAYER_AUDIENCE` | yes (`serve`) | none | Pinned in `check-compose.sh` |
| `ECONOMY_STAFF_JWKS_FILE` | one of the two (`serve`) | none | admin-auth's exported JWKS. `ECONOMY_STAFF_JWKS_URL` instead; a deployment uses the URL today, as Session's admin surface does, because admin-auth has one key set and many consumers |
| `ECONOMY_STAFF_ISSUER`, `ECONOMY_STAFF_AUDIENCE` | yes (`serve`) | none | `https://admin-auth.otomo.internal`, `otomo:staff` |
| `ECONOMY_SESSION_URL`, `ECONOMY_SESSION_KEY_PATH` | with the config URL | none | Session's internal listener and `session_economy.key`: every mint asks `GET /internal/session/players/{player_id}` whether the player exists. Required together, and required whenever the rules come from Config; on environment rules both may be left out and the check is skipped (start-up warns) |
| `ECONOMY_SESSION_TIMEOUT` | no | `2s` | One identity question. A timeout is `503 identity_unavailable`, never a mint |
| `ECONOMY_SERVICE_KEY_PATHS` | yes (`serve`) | none | `gameserver=<path>,matchmaker=<path>,session=<path>,chat=<path>`; every role in `servicekey.Roles` and no other |
| `ECONOMY_RECONCILE_INTERVAL` | no | `24h` | |
| `ECONOMY_HOOK_SECRETS_DIR` | when `economy.hooks` binds a hook | none | A directory holding one file per hook secret name (at least 32 bytes each; surrounding whitespace is trimmed). Unset, every bound hook fails and its `on_error` decides; start-up warns. See [Hooks](#hooks-and-replay) |
| `ECONOMY_MINOR_SPEND_CAPS` | no | empty | `currency=amount,...` in minor units: the most a minor may spend of each currency in the window ([Spending caps for minors](#spending-caps-for-minors)). Empty caps nothing and never asks Session. Needs `ECONOMY_SESSION_URL` and `ECONOMY_SESSION_KEY_PATH` |
| `ECONOMY_MINOR_SPEND_WINDOW` | no | `720h` | The rolling window a cap is measured over |
| `ECONOMY_AGE_UNKNOWN_CAPPED` | no | `false` | `true` holds a player whose age state is `unknown` to the caps too |
| `ECONOMY_AGE_STATE_CACHE_TTL` | no | `30s` | How long Session's answer about one player is reused |
| `ECONOMY_RETENTION_IDEMPOTENCY` | no | `8760h` | Replay records older than this are swept; `0` keeps them. `0` or at least `ECONOMY_RETENTION_MATCH_RECORDS` |
| `ECONOMY_RETENTION_BUDGETS` | no | `2160h` | Ceiling and reward-budget rows; never shorter than the longest configured window; `0` keeps them |
| `ECONOMY_RETENTION_MATCH_RECORDS` | no | `8760h` | Match claims, match reports and settled peer-hosted reports; `0` keeps them |
| `ECONOMY_RETENTION_INTERVAL` | no | `1h` | How often the sweep runs |
| `ECONOMY_RETENTION_PAYMENT_NOTIFICATIONS` | no | `720h` | Records of applied store and processor notifications; `0` keeps them |
| `ECONOMY_RETENTION_OPEN_CHECKOUTS` | no | `720h` | Web checkouts that never completed; `0` keeps them |
| `ECONOMY_MINOR_PURCHASE_CAP` | no | `0` | The most `value` of store and web purchases a minor may make in `ECONOMY_MINOR_SPEND_WINDOW`; `0` caps none. Needs `ECONOMY_SESSION_URL` and `ECONOMY_SESSION_KEY_PATH` |
| `ECONOMY_APPLE_BUNDLE_ID`, `ECONOMY_APPLE_ROOT_CERTS` | together | empty | App Store verification: the bundle id and a PEM or DER file of the trusted root certificates. Empty: the App Store is not configured |
| `ECONOMY_APPLE_ALLOW_SANDBOX` | no | `false` | Admit sandbox transactions (a test deployment) |
| `ECONOMY_GOOGLE_PACKAGE_NAME`, `ECONOMY_GOOGLE_SERVICE_ACCOUNT_FILE` | together | empty | Play verification: the package and the service account's JSON key file |
| `ECONOMY_GOOGLE_API_URL` | no | the Play Developer API | |
| `ECONOMY_GOOGLE_ALLOW_TEST` | no | `false` | Admit licence testers' purchases |
| `ECONOMY_GOOGLE_PUSH_AUDIENCE`, `ECONOMY_GOOGLE_PUSH_SERVICE_ACCOUNT` | together | empty | Real-time Developer Notifications: the push subscription's audience and service account |
| `ECONOMY_GOOGLE_PUSH_JWKS_URL` | no | Google's | The key set push tokens are verified with |
| `ECONOMY_STRIPE_SECRET_KEY_FILE`, `ECONOMY_STRIPE_WEBHOOK_SECRET_FILE`, `ECONOMY_CHECKOUT_SUCCESS_URL`, `ECONOMY_CHECKOUT_CANCEL_URL` | together | empty | The card processor: key files and where its hosted page returns the player |
| `ECONOMY_STRIPE_API_URL` | no | the processor's | |
| `ECONOMY_JWKS_REFRESH`, `ECONOMY_JWT_CLOCK_SKEW` | no | `30s`, `30s` | |
| `ECONOMY_READ_TIMEOUT`, `ECONOMY_WRITE_TIMEOUT`, `ECONOMY_IDLE_TIMEOUT`, `ECONOMY_SHUTDOWN_TIMEOUT` | no | `10s`, `30s`, `120s`, `15s` | |
| `ECONOMY_LOG_LEVEL` | no | `info` | |

## Metrics

`economy_ledger_entries_total{op}`, `economy_grants_total{result}` (`applied`, `replayed`,
`refused`), `economy_insufficient_total{currency}`,
`economy_entitlement_triggers_total{result,code}`, `economy_auto_claims_total{result,code}` (`claimed`
or `refused`, and the refusal's reason), `economy_ledger_imbalance`,
`economy_config_loads_total{result}` (`applied`, `unchanged`, `failed`), `economy_config_release`
(the release in force, 0 for the environment), `economy_http_requests_total{listener,route,method,status}`,
`economy_trust_violations_total{route,check,mode}`, `economy_match_reports_total{tier,result}`,
`economy_instance_ops_total{op,result}` (`grant`, `upgrade` or `dismantle`; `applied`, `replayed` or
`refused`),
`economy_token_rejected_total{reason}`, `economy_build_info{version}`.

No label carries a player id, a match id, a key or a request id, and no label value comes from a
request body: currency labels come from the validated rule set.

## Tests

`go test -race ./...` runs everything; the store tests skip unless `ECONOMY_TEST_DATABASE_URL`
points at a throwaway Postgres (they truncate the ledger tables between cases). The ones that matter:

| Test | What it proves |
|---|---|
| `TestGrantIsIdempotent`, `TestGrantStormOnOneKey` | the same key twice moves money once, under a storm |
| `TestSpendStormNeverGoesNegative`, `TestSpendRefusesWithoutPartialWrite` | a guarded debit, and a refusal with nothing written |
| `TestBudgetCeilingRefuses` | a grant over the ceiling writes nothing (T3) |
| `TestLootRequiresAnObservedMatch` | T1, and the retry that pays once |
| `TestGrantOfAPossessionIsADuplicate` | a second copy of a possession is reported, not stored twice |
| `TestStackOverflowRefusesTheWholeCall` | a purchase that would overflow a stack moves nothing at all |
| `TestItemJournalIsAppendOnly` | the item journal is a journal |
| `TestItemAttrsRoundTrip` | attrs are written, read by the player route beside the quantity, and journalled |
| `TestUndeclaredKindIsRefusedAndCreatesNothing` | a kind the instance does not declare cannot mint a reward, and writes nothing |
| `TestEntitlementCapHoldsAndClaimFreesASlot` | `max_open` counts what is still owed, and a claim makes room again |
| `TestClassesGuardRefusesAClassTheKindDoesNotPay`, `TestDelayGuardBoundsAvailableAt`, `TestDelayGuardDoesNotRefuseAReplay` | the `classes` and `delay` guards, and that a retry is not re-judged |
| `TestMintLimitCountsClaimedRowsAndReplaysOnce`, `TestMintLimitConcurrentMintsAtTheLimit` | `mint_limit` counts claimed rows, not a replay, and eight racers for one slot yield exactly one row |
| `TestMintRequiresAPlayerIdentityKnows`, `TestMintOverRealStoreAndRealSessionClient` | unknown player is `player_not_found` and unreachable identity is `identity_unavailable`, nothing recorded; the latter through the real HTTP client |
| `TestEarlyClaimChargesPerStepAndPaysInOneCommit`, `TestEarlyClaimWithoutPerChargesOnce`, `TestEarlyClaimOfADueRowChargesNothing` | the price with and without `per`, at the step boundary, and a due row costing nothing |
| `TestEarlyClaimInsufficientFundsChangesNothing`, `TestEarlyClaimReplayChargesAndPaysOnce`, `TestEarlyClaimRacesPayOnce` | a refusal leaves wallet, journal and row alone; the claim key makes the charge idempotent; races pay once |
| `TestTriggerFirstMatchingPickDecidesClassAndTime`, `TestTriggerWhenNotMetAndNoPickAreSkippedNotMinted` | first-match pick, `now + delay`, skips with their reason |
| `TestTriggerGuardRefusalDoesNotFailTheFact`, `TestTriggerReReportMintsNothingNew`, `TestTriggerPlayerValidity` | a guard refusal is an outcome and the fact still counts; a re-report and a lost fact key both mint nothing new; identity down fails the report with nothing written |
| `TestLoadRefusesBadTriggers`, `TestTriggersLoadAndChooseTheFirstMatchingPick` (rules) | every load-time rule above |
| `TestClaimGrantsTheClassOnce`, `TestConcurrentClaimsGrantOnce` | the payout is the ledger's, so a race pays once |
| `TestClaimBeforeAvailableAtIsRefused` | the timer, with the balance untouched |
| `TestMetaIsOpaqueAndSurvivesTheRoundTrip` | `meta` is stored and returned without the service interpreting it |
| `TestCreateIsIdempotentOnItsKey` | a retried create answers the row it already made, not a second reward |
| `TestItemAttrsRefusedForAnItemThePlayerDoesNotHold` | attrs cannot create a possession, and a refused key is not burnt |
| `TestItemAttrsReplayAppliesOnce` | one key advances a level once; a new key advances it again |
| `TestItemLevelUpIsOneCall` | copies, currency and a level land in one commit |
| `TestItemLevelUpRollsBackThePriceWhenACopyIsMissing` | the debit runs first, and a refused copy takes it back |
| `TestItemLevelUpRefusedAtTheCeilingRollsBackThePrice` | a level-up at the ceiling charges nothing |
| `TestItemAttrsBelongToThePossession` | attrs survive a partial consume and go with the row |
| `TestItemAttrsJournalIsAppendOnly` | the attrs journal is a journal |
| `TestDeclaredIntegerIsWrittenAdvancedAndHeldToItsMax` | a declared custom integer is set, advanced, and refused past its own `max` even with a looser caller ceiling; a refused call writes nothing |
| `TestUndeclaredFieldIsRefusedOnEveryWritePath` | set, advance and consume all refuse a name the declaration lacks (`attr_unknown`) and write nothing |
| `TestTimestampFieldIsNormalisedAndCleared` | a declared timestamp is stored in UTC, a bad one refused, `null` clears |
| `TestRemovedFieldIsStillReadButNotWritten` | a field dropped from the declaration is still read and carried through writes, but cannot be written |
| `TestItemReadShowsDeclaredAttrs` | the item read and the inventory report what is held, as an object, with no invented zeros |
| `TestItemAdvanceStormOnOneKey` | eight identical requests under one key advance once |
| `TestPurchaseIsIdempotentLimitedAndPaid` | price from the document, replay free, limit a rolling count |
| `TestConcurrentPurchasesRespectTheLimit` | eight concurrent buys of a limited offer let exactly the limit through |
| `TestRollPaysThePriceAndDropsAnEntry`, `TestRollConvertsADuplicate` | the pool decides the drop, the pool's policy decides the duplicate |
| `TestRollCopyCurrencyDuplicateGrantsACopyAndPays`, `TestRollCopyCurrencyFullStackStillPaysAndDoesNotRefuse` | `copy_currency` grants one copy item and pays; a replay moves nothing; a full stack pays without the copy and still commits |
| `TestPityForcesTheRareRarity` | pity is a rule, not a hope |
| `TestLoadRefusals`, `TestInstancesLoadRefusesTheWholeRelease` | every rule the `instances` block is held to, each reported by field, and a bad block refusing the release |
| `TestVectors`, `TestOddsTable`, `TestGrantDrawOrder`, `TestUpgradeUnlockThenRaise` | the shared vectors replay exactly; the design's odds table, the order and range of every draw, and its worked answer |
| `TestInstanceGrantMakesOneRowPerCopy`, `TestRollOfAnInstancedItemReturnsTheCopy` | a grant and a roll make rolled copies, journalled in all three places; a replay makes none |
| `TestRollAtTheCopyLimitSpendsNothing`, `TestConcurrentRollsCannotPassTheCopyLimit` | a roll at `max_per_item` charges and journals nothing and does not burn its key; eight racers for the last slot yield one copy |
| `TestInstanceUpgradeIsOneCommit`, `TestInstanceUpgradeRefusalsChangeNothing` | materials, attrs, both journals and the roll record land together and the answered odds are the disclosed ones; every refusal leaves all of them as they were |
| `TestConcurrentUpgradesOfOneCopySerialise`, `TestInstanceUpgradeStormOnOneKey` | upgrades of one copy serialise on its row; one key upgrades once and answers the same rolls eight times |
| `TestInstanceDismantle`, `TestConcurrentDismantlesPayOnce` | a copy is deleted for its declared grants once, and only by its holder |
| `TestInstanceReads`, `TestDescriptorFitsARosterEntry` | refs in the inventory, the game server's read, and descriptors inside the Allocator's roster limits |
| `TestInternalAttrRoutesCannotReachACopy` | attrs, advance and consume act on the plain row only |
| `TestMatchReportWithholdsALineAtTheCopyLimit`, `TestP2PSettlementWithholdsALineAtTheCopyLimit` | one player at the copy limit does not fail a report: the line is cut with `instance_limit` before anything of it is written, and everything else is paid |
| `TestAutoClaimAtTheCopyLimitDoesNotFailTheReport`, `TestEveryGrantPathAtTheCopyLimit` | an auto-claim at the limit is a refusal that stays claimable; a grant, loot, purchase, task claim and entitlement claim at the limit write nothing, burn no key and work once there is room |
| `TestAReplayIsAnsweredWhateverTheRulesBecame`, `TestUpgradeUnderAnotherReleaseIsRefused` | a retry of a committed upgrade or dismantle is answered after the rules lost the item, the material or the block; an upgrade naming another release spends nothing |
| `TestRollAndGrantDoNotDeadlock` | a roll and a grant for one player, in a loop: one lock order |
| `TestACopyAboveARetunedMaximumStillUpgrades` | a copy holding a value above a lowered `max` still levels up, and the value is not raised |
| `TestOwnedListStaysInsideTheRosterAndSaysWhatItLeftOut` | 64 full collections fit the roster's byte budget, ids are never left out, and what is left out is counted in the list and beside it |
| `TestProgressCountsOnceAndClaimsOnce` | a retried report counts once; a rung pays once |
| `TestRepeatTrackConsumesProgress` | a repeating ladder cannot be claimed faster than it is earned |
| `TestDailyPeriodRollsOver` | a daily reset needs no job |
| `TestGuardsStaffRoles` | the staff boundary: role ladder, and a player token refused on a staff route |
| `TestRefreshLoadsTheBundle`, `TestRefreshKeepsTheLastGoodSet` | the config loader, and a bad release not taking the economy down |
| `TestLedgerEntryIsAppendOnly`, `TestPlayerBalanceCannotGoNegativeEvenDirectly` | the schema's own invariants |
| `TestReconcileDetectsCorruption`, `TestMigrationRoundTrip` | reconciliation, and the migrations up/down/up |

`ci/services/otomo-economy/unit_test.sh <level>` selects the same tests per pre-deploy level.
