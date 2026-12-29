# Route policy (GATE-5): player gateway

This sheet records the route policy and this service's route table as
implemented. `route_policy_test.go` keeps the table matching the policy. The
admin and dev table is `services/gateway_dev` and is not in this
binary: every admin path is a 404 here.

## Policy (techspec §9)

The policy is per route, not per service, so the full list is kept here.

| Group | Prefixes |
|---|---|
| Public | `/auth/*`, `/admin-auth/*`, `/admin/*` (static assets only), `/patch/v1/live/*`, `/patch/v1/blob/*` |
| Player | `/api/player/session/*`, `/api/player/match` (exact path and subtree) |
| Staff | `/api/admin/*`, `/patch/v1/dev/*`, `/patch/v1/staging/*` |
| Never routed | `/.well-known/jwks.json` (Auth and PHP JWKS are fetched east-west, never proxied) |

## Routes as implemented

`services/gateway` (`internal/router/player.go`, `BuildRoutes`):

| Method | Pattern | Upstream | Group | MinRole | Stream | Rate limit | Class |
|---|---|---|---|---|---|---|---|
| POST | `/auth/anonymous`, `/auth/prototype` | auth | Public | - | | login | `auth.login` |
| DELETE | `/auth/account` | auth | Public | - | | login | `session.write` |
| * | `/auth/` | auth | Public | - | | login (5 rps / burst 10) | `auth.refresh` |
| GET | `/patch/v1/live/manifest`, `/patch/v1/live/client` | patch | Public | - | | general | `patch.read` |
| GET | `/patch/v1/blob/` | patch | Public | - | yes | general | `patch.read` |
| GET | `/patch/v1/dev/manifest`, `/patch/v1/dev/client` | patch | Staff | any staff | | general | `patch.read` |
| GET | `/patch/v1/staging/manifest`, `/patch/v1/staging/client` | patch | Staff | any staff | | general | `patch.read` |
| GET | `/patch/v1/recordings` | patch | Player | - | | general | `patch.read` |
| GET | `/patch/v1/recordings/` | patch | Player | - | yes | general | `patch.read` |
| PUT | `/patch/v1/recordings/{id}` | patch | Player | - | | general, 16 MiB upload | `session.write` |
| PUT | `/patch/v1/recordings/{id}/visibility` | patch | Player | - | | general | `session.write` |
| POST | `/patch/v1/recordings/{id}/report` | patch | Player | - | | general | `session.write` |
| POST, GET, PATCH | `/api/player/session/me`, `/me/init`, `/presence/heartbeat` | session | Player | - | | general | `session.boot` |
| GET | `/api/player/session/friends`, `/blocks`, `/party`, `/loadout`, `/party/loadouts`, `/rank`, `/rank/{rule_type}` | session | Player | - | | general | `session.read` |
| * | `/api/player/session/events` | session | Player | - | yes | general | `session.read` |
| POST, PATCH, PUT, DELETE | every other row of Session's table | session | Player | - | | general | `session.write` |
| POST | `/api/player/session/party/launch`, `/party/launch/ticket` | session | Player | - | | general | `match.start` |
| * | `/api/player/session/` | session | Player | - | | general | `session.write` |
| GET | `/api/player/chat/v1/channels/{kind}/{scope}/messages` | chat | Player | - | yes | general | `session.read` |
| POST | `/api/player/chat/v1/channels/{kind}/{scope}/messages`, `/typing` | chat | Player | - | | general | `session.write` |
| GET | `/api/player/chat/v1/settings` | chat | Player | - | | general | `session.read` |
| PUT | `/api/player/chat/v1/settings` | chat | Player | - | | general | `session.write` |
| * | `/api/player/chat/` | chat | Player | - | | general | `session.write` |
| * | `/api/player/match` | matchmaker | Player | - | | general | `match.start` |
| * | `/api/player/match/` | matchmaker | Player | - | | general | `match.start` |
| GET | `/api/player/economy/` | economy | Player | - | | general | `economy.read` |
| * | `/api/player/economy/` | economy | Player | - | | general | `economy.write` |
| POST | `/webhooks/economy/apple` | economy | Public | - | | general | `internal` |
| POST | `/webhooks/economy/google` | economy | Public | - | | general | `internal` |
| POST | `/webhooks/economy/payments/{driver}` | economy | Public | - | | general | `internal` |
| POST | `/api/player/telemetry/batch` | telemetry | Player | - | | telemetry | `telemetry.write` |
| POST | `/api/player/telemetry/crash` | telemetry | Player | - | | telemetry | `diagnostics.upload` |

The class decides what the ops gates do (design/25-ops-gates.md). `internal/router/player.go`
writes Session's table out row by row for that reason, and the `/api/player/session/` prefix stays for
what is not listed, so a route added to Session and not here is gated like a write. `patch.read` and
`auth.refresh` are not wrapped by the gate: Auth runs R37's update check on a refresh itself.

The chat rows exist only when `GATEWAY_UPSTREAM_CHAT_URL` is set (chat is the one optional upstream);
without it the paths answer the catch-all `404 not_found`. Chat's player API (team chat) takes Session's classes: reading a channel is a `session.read` and sending
or updating typing a `session.write`. The messages GET is the long poll, so it streams like `/events`.
Chat verifies the player token itself; the gateway row is the network boundary.

A row with no class, or a class the registry does not hold, stops the gateway at start-up (R26).
`ci/scripts/route-classes.sh` holds this table to Session's and Auth's own: each of their routes
that resolves here must resolve to a row of the same class, because both sides enforce (R38).

The general limit is 20 rps / burst 40 per client IP (`GATEWAY_RATE_LIMIT_*`).
The login limit is `GATEWAY_LOGIN_RATE_LIMIT_*` (techspec §6.4).

Why two staff routes are here: the dev and staging manifests carry unshipped
builds, so they need a staff token, but they are Patch traffic and stay on
the player gateway. That is why this service loads the staff JWKS as well.

## What the tests hold

- Every route matches exactly one §9 prefix and has that prefix's group.
- No public route under `/api/`, and no public or player route with a
  `MinRole`.
- Every route, tried with no token, a player token and a staff token, is
  either served (right domain or public) or a COM-5 401 that never reaches
  the upstream.
- A player token never reaches `/api/admin/*` or `/patch/v1/{dev,staging}/*`,
  and a staff token never reaches `/api/player/*`, including unregistered
  paths under those prefixes.
- Every admin path and every `/.well-known/` path is a COM-5 404.

## CORS

Not on this service. Techspec §3 applies `GATEWAY_CORS_ALLOWED_ORIGINS` to
`gateway_dev` only, because the Godot client is not a browser.

## Open points

1. `/patch/v1/{dev,staging}` carry manifest routes only, no blob route.
   Common-stack §1 says prefix, techspec §5.2 lists two exact paths. Awaiting
   the tech lead; no route added.
