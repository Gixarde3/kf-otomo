# Route policy: admin/dev gateway

This is the admin-edge counterpart of `services/gateway/ROUTE-POLICY.md`
(GATE-5). The policy is the admin half of techspec §9; the player
half lives on the other binary, which is the whole reason this service exists. `route_policy_test.go` keeps the table in
`internal/router/dev.go` matching this sheet.

## Policy (techspec §9)

The policy is per route, not per service. On this edge the full list is:

| Group | Prefixes |
|---|---|
| Public | `/admin-auth/*` (the staff login/refresh/logout surface), `/admin/*` (static SPA assets only) |
| Staff | `/api/admin/*` |
| Never routed | `/api/player/*`, `/auth/*`, `/patch/v1/live/*` (player paths, answered 404 here), `/.well-known/jwks.json` (Auth and PHP JWKS are fetched east-west, never proxied) |

Every protected route here is `GroupStaff`: verified against admin-auth's JWKS,
issuer and audience, never against the player Auth service. `GroupPlayer`
survives only as a constant for the cross-domain middleware tests; no route
uses it.

Role bars are the coarse edge check; every upstream re-checks per route.
`/api/admin/config/` is gated at `viewer` because Config's own table is the
finer one (reads viewer, writes live_ops or admin); a stricter edge would 403 a
viewer before Config ever saw the read. The Config routes the edge holds
higher are the live publish, the boundary between rehearsal and what players
receive, and archive/unarchive of a namespace (admin in Config's own table too),
which decides what a release may contain.

## Routes as implemented

`services/gateway_dev` (`internal/router/dev.go`, `BuildRoutes`):

| Method | Pattern | Upstream | Group | MinRole | Stream | Rate limit | Body cap | Upload | SetForwarded | ForwardCookies |
|---|---|---|---|---|---|---|---|---|---|---|
| * | `/admin-auth/` | adminauth | Public | - | | login | 1 MiB | | yes | yes |
| * | `/admin/` | adminui | Public | - | | none | 1 MiB | | | |
| * | `/api/admin/config/` | config | Staff | viewer | | general | 1 MiB | | | |
| POST | `/api/admin/config/channels/live/releases` | config | Staff | admin | | general | 1 MiB | | | |
| GET | `/api/admin/config/releases/suggest` | config | Staff | viewer | | general | 1 MiB | | | |
| POST | `/api/admin/config/namespaces/{ns}/archive` | config | Staff | admin | | general | 1 MiB | | | |
| POST | `/api/admin/config/namespaces/{ns}/unarchive` | config | Staff | admin | | general | 1 MiB | | | |
| GET | `/api/admin/config/images/{sha256}` | config | Staff | viewer | | general | 1 MiB | | | |
| POST | `/api/admin/config/assets` | config | Staff | live_ops | | general | 512 MiB | yes | | |
| POST | `/api/admin/config/packs` | config | Staff | live_ops | | general | 512 MiB | yes | | |
| POST | `/api/admin/config/assets/uploads` | config | Staff | live_ops | | general | 1 MiB | | | |
| PUT | `/api/admin/config/assets/uploads/{id}` | config | Staff | live_ops | | general | 64 MiB | yes | | |
| POST | `/api/admin/config/assets/uploads/{id}/complete` | config | Staff | live_ops | | general | 1 MiB | | | |
| POST | `/api/admin/config/proposals` | config | Staff | live_ops | | general | 1 MiB | | | |
| POST | `/api/admin/config/proposals/{id}/withdraw` | config | Staff | live_ops | | general | 1 MiB | | | |
| POST | `/api/admin/config/proposals/{id}/approve` | config | Staff | admin | | general | 1 MiB | | | |
| POST | `/api/admin/config/proposals/{id}/reject` | config | Staff | admin | | general | 1 MiB | | | |
| * | `/api/admin/dashboard/logs/tail` | dashboard | Staff | viewer | yes | general | 1 MiB | | | |
| * | `/api/admin/dashboard/` | dashboard | Staff | viewer | | general | 1 MiB | | | |
| * | `/api/admin/ops/` | ops | Staff | viewer | | general | 1 MiB | | | |
| PUT | `/api/admin/ops/maintenance` | ops | Staff | live_ops | | general | 1 MiB | | | |
| PUT | `/api/admin/ops/update-gate` | ops | Staff | live_ops | | general | 1 MiB | | | |
| * | `/api/admin/session/` | session | Staff | viewer | | general | 1 MiB | | | |
| POST | `/api/admin/session/players/{id}/data-requests` | session | Staff | admin | | general | 1 MiB | | | |
| GET | `/api/admin/session/data-requests/{request_id}/bundle` | session | Staff | admin | | general | 1 MiB | | | |
| POST | `/api/admin/session/data-requests/{request_id}/cancel` | session | Staff | admin | | general | 1 MiB | | | |
| POST | `/api/admin/session/data-requests/{request_id}/retry` | session | Staff | admin | | general | 1 MiB | | | |
| PUT | `/api/admin/session/players/{id}/age` | session | Staff | live_ops | | general | 1 MiB | | | |
| POST | `/api/admin/economy/grants` | economy | Staff | live_ops | | general | 1 MiB | | | |
| * | `/api/admin/economy/` | economy | Staff | viewer | | general | 1 MiB | | | |
| POST | `/api/admin/economy/purchases/{id}/refund` | economy | Staff | live_ops | | general | 1 MiB | | | |
| POST | `/api/admin/economy/purchases/{id}/regrant` | economy | Staff | live_ops | | general | 1 MiB | | | |
| * | `/api/admin/telemetry/` | telemetry | Staff | viewer | | general | 1 MiB | | | |
| POST | `/api/admin/telemetry/crashes/{id}/resolve` | telemetry | Staff | live_ops | | general | 1 MiB | | | |
| POST | `/api/admin/telemetry/crashes/{id}/ignore` | telemetry | Staff | live_ops | | general | 1 MiB | | | |
| POST | `/api/admin/telemetry/crashes/{id}/reopen` | telemetry | Staff | live_ops | | general | 1 MiB | | | |
| GET | `/api/admin/fleet` | fleet | Staff | viewer | | general | 1 MiB | | | |
| * | `/api/admin/fleet/` | fleet | Staff | admin | | general | 1 MiB | | | |
| * | `/api/admin/ai/` | ai_egress | Staff | viewer | | general | 1 MiB | | | |
| POST | `/api/admin/ai/kill` | ai_egress | Staff | admin | | general | 1 MiB | | | |
| POST | `/api/admin/ai/resume` | ai_egress | Staff | admin | | general | 1 MiB | | | |
| * | `/api/admin/patch/` | patch | Staff | viewer | | general | 1 MiB | | | |
| GET | `/api/admin/patch/moderation/{id}/blob` | patch | Staff | live_ops | yes | general | 1 MiB | | | |
| POST | `/api/admin/patch/moderation/{id}/{action}` | patch | Staff | live_ops | | general | 1 MiB | | | |
| DELETE | `/api/admin/patch/moderation/{id}` | patch | Staff | admin | | general | 1 MiB | | | |
| * | `/api/admin/users` | adminauth | Staff | admin | | general | 1 MiB | | yes | yes |
| * | `/api/admin/users/` | adminauth | Staff | admin | | general | 1 MiB | | yes | yes |
| * | `/api/admin/auth/cli-tokens` | adminauth | Staff | viewer | | general | 1 MiB | | yes | yes |
| * | `/api/admin/auth/cli-tokens/` | adminauth | Staff | viewer | | general | 1 MiB | | yes | yes |
| * | `/api/admin/auth/service-accounts` | adminauth | Staff | admin | | general | 1 MiB | | yes | yes |
| * | `/api/admin/auth/service-accounts/` | adminauth | Staff | admin | | general | 1 MiB | | yes | yes |

The `/api/admin/dashboard/` subtree row also carries `GET /api/admin/dashboard/gameservers` (the
game-server release view, viewer), so that route has no row of its own;
`TestRoutePolicy_DashboardGameServersIsViewer` pins it.

Rate limits (techspec §6.4): the general limit is 20 rps / burst 40 per client
IP (`GATEWAY_DEV_RATE_LIMIT_*`); the login limit is 5 rps / burst 10
(`GATEWAY_DEV_LOGIN_RATE_LIMIT_*`). `/admin/` is unlimited because one SPA page
load fetches dozens of hashed assets at once, and a per-IP bucket there breaks
the UI rather than stopping abuse; the catch-all 404 is unlimited too.

The body cap defaults to 1 MiB (`router.DefaultMaxBody`) and is 512 MiB on the
asset upload only (`/assets`, and `/packs`, its deprecated name). `Upload` clears
both server-wide deadlines on those two routes because 512 MiB cannot fit in the
read or write timeout.

`SetForwarded` is set on exactly the admin-auth-served routes, because
admin-auth rate-limits and logs per client and must not trust a client-built
`X-Forwarded-For` chain. It drops `X-Forwarded-For`, `Forwarded` and
`X-Real-Ip` and records the peer IP and scheme instead.

`ForwardCookies` is also set on exactly the admin-auth-served routes.
Every other route drops the `Cookie` header before proxying. admin-auth's refresh
cookie is `__Host-otomo_refresh` with `Path=/`, so browsers send it on every staff
request, and it has to reach admin-auth alone. The parent domain is shared with
other teams, so foreign parent-domain cookies arrive too, and they reach no upstream.

The `/api/admin/users` collection root is registered alongside the subtree: with
the subtree alone, ServeMux would answer the collection itself with a 307 before
any auth ran, confirming the route to an anonymous caller.

Every row has a route class (design/25-ops-gates.md): `/admin/` is
`admin.read` and every other row is `admin.write`, because a row that takes any
method carries its upstream's writes. Neither class is ever gated, so no
maintenance window closes the staff plane. A row without a class, or with one the
registry in `services/gatepolicy` does not hold, stops the process at start-up.

## Self-description routes

Answered by this gateway itself (`router.LocalRoutes`), not proxied, so they have no upstream.
Both are `viewer`: any signed-in staff member may read them.

| Method | Pattern | Upstream | Group | MinRole |
|---|---|---|---|---|
| GET | `/api/admin/env` | self | staff | viewer |
| GET | `/api/admin/environments` | self | staff | viewer |

`GET /api/admin/env` returns `{name, kind, label}` from the build profile
(`GATEWAY_DEV_ENVIRONMENT`, the profile's `OTOMO_ENVIRONMENT`; the registry file may rename
the local environment). The admin UI trusts this answer, not the registry entry it picked the
environment by, and refuses to operate when they disagree. With no `GATEWAY_DEV_ENVIRONMENT` the
kind is `unknown`, which the UI treats as production.

`GET /api/admin/environments` lists this gateway plus every environment in
`GATEWAY_DEV_ENVIRONMENTS_FILE`, each with a reachability probe cached for 15 seconds. With no
file it lists only itself.

## Environment relay routes

Registered only when `GATEWAY_DEV_ENVIRONMENTS_FILE` names at least one remote environment
(`router.RelayRoutes`). With no file, `/env/...` is the plain catch-all 404.

| Method | Pattern | Upstream | Group | MinRole |
|---|---|---|---|---|
| * | `/env/{env}/admin-auth/` | env:{env} | public | per upstream row |
| * | `/env/{env}/api/admin/` | env:{env} | public | per upstream row |

The relay verifies no token. A remote environment has its own staff accounts and signing keys,
so its tokens would not verify against this gateway's JWKS, and this gateway's would be refused
there. Authorisation is the remote gateway_dev's: it receives the request with the prefix removed
and the caller's `Authorization` untouched, and applies the row of the tables above that the
stripped path matches. So the role bar for `/env/<x>/api/admin/ops/maintenance` is the bar for
`/api/admin/ops/maintenance`: `live_ops`, enforced on the far side. The relay itself only
forwards a path that matches an `admin-auth` row or a `Staff` row of those tables, using that
row's body cap, streaming and cookie behaviour; the remote's static UI, its catch-all and
anything else are answered 404 here and never forwarded.

`TestRelay_RoleMatrixIsTheUpstreamsMatrix` holds this: every staff row, for every kind of token,
answers through `/env/<x>` exactly as it does when asked of the remote directly, and a refusal
never reaches a service.

Relay behaviour that is not a role decision:

- Only environments named in the registry; `{env}` is never a host. The local environment is
  reached without a prefix and is not a relay target.
- Loop guard: each forwarded request carries `X-Otomo-Relay-Via: <this process's id>`; a request
  that arrives carrying this process's own id is refused with 508 `relay_loop`, on any route.
  An upstream that is loopback at this gateway's own listen port is refused at start-up.
- The refresh cookie `__Host-otomo_refresh` set by a remote admin-auth is renamed to
  `__Host-otomo_refresh_<env>` (Path `/`, no Domain, other attributes kept); on the way in only
  that environment's cookie is sent, renamed back. Other Set-Cookie headers from the remote are
  dropped, and the local routes drop the per-environment cookies.
- Request bodies use the matched row's cap; non-streaming responses are capped per environment
  (`max_response_bytes`, default 16 MiB); the log tail is passed through unbuffered and uncapped.
- `timeout` bounds a whole non-streaming exchange (504 `env_timeout`); a stream is bounded by
  its caller and by the wait for response headers.
- A remote that cannot be reached is 502 `env_unreachable` with a `hint`, and the body never
  carries the upstream address or the transport error (those go to the log).
- `Location` headers are kept inside `/env/<name>`; a redirect to a foreign host is dropped.

## Federation routes

Console federation (design/48, `internal/federation`), registered only when
`GATEWAY_DEV_FEDERATION_CONSOLE_DIR` is set (`router.FederationRoutes`). Without it
`/api/admin/federation` answers 404 `not_available` and `/fed/...` is the plain catch-all 404.

| Method | Pattern | Upstream | Group | MinRole |
|---|---|---|---|---|
| GET | `/api/admin/federation` | self | staff | viewer |
| * | `/fed/{member}/api/admin/` | federation:{member} | staff | viewer, then a role in the member's jurisdiction |

Unlike the environment relay, the token is verified here and never leaves: the console's staff
have no accounts on a member. The relay takes the caller's role in the member's jurisdiction
from the `jr` claim (admin-auth's `staff_jurisdiction_role`; none is 403 `no_jurisdiction_role`),
then holds the stripped path to the **data boundary**: an allow-list of exact routes, each with a
data class (health, versions, capacity, releases, alerts, metrics, operations), in
`federation.Rules`. Anything else, every route that returns a player, a ledger, chat, a crash
report, a recording, a log line, a staff account or an audit trail among it, is 403
`outside_data_boundary` and is never sent. A request that passes goes over mutual TLS with the
console's client certificate, naming the staff member and role in headers; the member's own
federation listener checks the certificate, the boundary and its role cap again, and runs the
request through this table with a five-minute token its own admin-auth minted.

On a member, `GATEWAY_DEV_FEDERATION_LISTEN_ADDR` starts that listener, and every route of the
public listener refuses a token carrying the `fed` claim (401 `federated_token`).

## Agent hand-off tokens

`/api/admin/auth/cli-tokens` (and its subtree) is admin-auth's mint/list/revoke
surface for agent tokens: a person signed in to the admin UI mints a short-lived token
for a coding agent or the `otomo` CLI. The edge bar is `viewer` because every role may
hold one at its own role; admin-auth refuses a mint above the caller's current role,
a mint made with a CLI token, and a mint without a fresh TOTP code. `SetForwarded` is
and so is `ForwardCookies`, as on every admin-auth route (admin-auth records the
client address on the token row; no handler here reads a cookie).

A CLI token (claim `cli: true`) is the same staff token as a browser one — same JWKS,
issuer, audience, and the same `MinRole` check against its `roles` claim on every
route in the table above — so **role enforcement is identical**. It differs only in
liveness: after local verification the edge asks admin-auth's `GET /admin-auth/me`
with the token (`internal/authn/clicheck.go`), which re-reads its `cli_token` row and
its owner, and admits it only on a `200`. Answers are cached per token for 30 s, so a
revocation, a disabled owner or a demotion below the minted role stops the token at
this edge within 30 s (`401 token_revoked` / `invalid_token` / `role_changed`). If
admin-auth cannot be asked the token is refused with `503 token_check_unavailable`
(fail closed); with no `adminauth` upstream configured every CLI token is refused.
Browser tokens never trigger the check.

## The ops admin API: a key, not a token

`/api/admin/ops/*` is the one route family whose upstream does not read a staff
token. `ops` serves the maintenance and update gate APIs on its internal listener
(`:8081`) and admits a static key whose role states the caller's bar (`viewer`,
`live_ops`, `admin`); its own comment says the holder is "whatever sits between the
console and this service". The browser holds no such key, so these routes set
`UpstreamKeySet`: after the token and role are verified here exactly as on every
other staff route, the edge replaces `Authorization` with the key for the role the
token proved and forwards the subject as `X-Otomo-Actor-Id`, which is what the
audit row names. The key follows the caller's role, never a fixed higher one, so
ops's role check still refuses a viewer's PUT on its own.

The keys are `GATEWAY_DEV_OPS_ADMIN_KEY_PATHS` (`viewer=<path>,live_ops=<path>,
admin=<path>`), the same three files ops reads under `OPS_ADMIN_KEY_PATHS`. Unset
means the routes are registered and refuse every caller with 503 rather than
forward a token the upstream cannot decode.

`design/25-ops-gates.md` (G7) has the admin API verifying staff tokens itself.
When that lands, `UpstreamKeySet`, this key set and the swap go away and the
token is forwarded; the actor header stays.

## What the tests hold

`route_policy_test.go`, package `main`, and `ops_route_test.go`, package `main`:

- `TestRoutePolicy_MatchesSpec`: every route's Method, Pattern, Upstream, Group,
  MinRole, Stream, SetForwarded, MaxBody and Upload equals the literal table in
  the test. Any table change must edit that test.
- `TestRoutePolicy_FieldsConsistentWithGroup`: public routes have `MinRole` 0,
  staff routes are at least `viewer`, and no `GroupPlayer` route exists.
- `TestRoutePolicy_FailClosedMatrix`: every staff route × {none, garbage,
  expired staff, player-domain token, staff with no roles, viewer, live_ops,
  admin} through `buildPublicMux` and a stub upstream. The first four are 401
  (never 403, never 2xx); no-roles is 403; role tokens are 2xx iff role ≥
  MinRole, else 403. A rejection never reaches the upstream.
- `TestRoutePolicy_PlayerPathsNotServed`: `/api/player/session/me`,
  `/auth/anonymous` and `/patch/v1/live/manifest` are COM-5 404s.
- `TestRoutePolicy_JWKSEndpointsNeverProxied`: no route mentions `.well-known`,
  and `/.well-known/jwks.json` is a COM-5 404 that never reaches an upstream.

`env_relay_test.go` and `internal/envrelay` hold the environment relay: the role matrix through `/env/<x>`,
the self-description routes, single-environment mode, start-up refusal of a bad registry, and the relay's
header, cookie, streaming, timeout, size and loop behaviour against stub upstreams.

`ops_route_test.go` holds the ops family end to end against a stub ops: no staff
credential or a garbage one is a 401 that never reaches the upstream; a viewer
reads and is refused a write at the edge; `live_ops` and `admin` write; the
`Authorization` ops receives is the key for the caller's own role, never the
staff token; and with no key set configured an authenticated caller gets a 503
instead of a proxied request.

`cli_token_route_test.go` holds agent tokens end to end: a CLI viewer token gets exactly the
browser viewer's status on every staff route (one `/admin-auth/me` check, cached); a
`token_revoked`, `role_changed` or `invalid_token` answer is a 401 that never reaches the
upstream; an admin-auth that cannot answer is a `503 token_check_unavailable` that is not
cached. `internal/authn/clicheck_test.go` holds the cache window.

`ratelimit_test.go` holds the rate-limit guards (login pattern exists, `/admin/`
is unlimited, login bucket is stricter than general). `gateway_dev_test.go`
holds the body-cap, forwarding and ServeMux-specificity cases.

## Open points

1. `/api/admin/config/assets`, its deprecated alias `/api/admin/config/packs`
   and the chunk route `PUT /api/admin/config/assets/uploads/{id}` are the only
   upload routes; if Config ever adds another upload path, the edge must add a
   matching route or that upload will be cut off at 1 MiB. The chunk route's
   64 MiB cap must stay at least Config's `CONFIG_UPLOAD_CHUNK_MAX_BYTES`. When the
   `/packs` alias is retired, remove its row here and in `router/dev.go` together.
