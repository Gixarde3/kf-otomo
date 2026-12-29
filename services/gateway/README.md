# gateway

The public player gateway: the HTTP front door for the player surfaces
(`/auth/*`, the Patch manifests and blobs, and `/api/player/session/*`).

It is a **separate service from `services/gateway_dev`**, not a second instance
of it. `services/gateway` serves players and knows only the player identity
domain (plus the staff domain for the two dev/staging patch manifests);
`gateway_dev` serves staff. Neither can reach the other's routes, and neither
can be configured into the other's identity provider.

Source of truth: `design/05-gateway-techspec.md` (routing, config, middleware),
`design/06-auth-identity-contract.md` (the claim shape and issuer),
`design/00-common-stack.md` (service conventions). The route table is recorded in
`ROUTE-POLICY.md`.

**What exists today:** config, both listeners, request ID, structured logging,
metrics, JWKS fetching with readiness, the auth middleware, per-client-IP rate
limiting, upstream proxying with streaming, and client-IP resolution behind a
trusted reverse proxy.

---

## Running it

```sh
set -a; . ./.env; set +a   # or export the vars yourself
go run .
```

`.env.example` lists every variable with a working local value. The process
exits `1` at boot rather than starting half-configured: a missing upstream for
any route, a protected route whose domain has no JWKS URL or no expected
issuer/audience, or an unparseable address is exit-worthy.

---

## Configuration

Every variable is read once at startup into `internal/config.Config`. See
`.env.example`.

| Variable | Required | Default | Notes |
|---|---|---|---|
| `GATEWAY_LISTEN_ADDR` | **yes** | — | Public listener. |
| `GATEWAY_METRICS_ADDR` | **yes** | — | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/`. Never exposed. |
| `GATEWAY_PLAYER_JWKS_FILE` | **yes** in a deployment | none | The JWKS file Auth exports (`AUTH_JWKS_EXPORT_PATH`), mounted read-only. The player domain's trust root: read at boot, re-stat'ed every 30 s and reloaded when its mtime or size changes. A missing or unparseable file keeps the last good set with one warning; until a set has loaded every player token is refused and `/readyz` is 503 naming the path. Keys that are not `kty` OKP, `crv` Ed25519, `alg` EdDSA are ignored and logged (01-auth §5.2). |
| `GATEWAY_PLAYER_JWKS_URL` | local development only | none | Auth's JWKS over HTTP. Must be an absolute URL, checked at boot. Ignored, with a startup warning, when `GATEWAY_PLAYER_JWKS_FILE` is set; one of the two is required. |
| `GATEWAY_PLAYER_ISSUER` / `GATEWAY_PLAYER_AUDIENCE` | **yes** | — | `https://auth.otomo.internal` / `otomo:player`. |
| `GATEWAY_STAFF_JWKS_URL` | **yes** | — | admin-auth's JWKS, for the two dev/staging patch manifest routes. |
| `GATEWAY_STAFF_ISSUER` / `GATEWAY_STAFF_AUDIENCE` | **yes** | — | `https://admin-auth.otomo.internal` / `otomo:staff`. |
| `GATEWAY_UPSTREAM_<NAME>_URL` | **yes**, per route | — | `AUTH`, `PATCH`, `SESSION`, `ECONOMY`, `CHAT`, `MATCHMAKER`. `CHAT` is optional: without it the `/api/player/chat/` routes are not registered and answer the COM-5 `404 not_found`, and every other route is unchanged. The name is lowercased into the route's `Upstream` key. |
| `GATEWAY_TRUSTED_PROXIES` | no | empty | Comma-separated CIDRs or bare IPs (a bare IP becomes a `/32` or `/128`); whitespace-tolerant. Peers in the list may name their client in `X-Forwarded-For`. See below. |
| `GATEWAY_TLS_CERT_FILE` / `GATEWAY_TLS_KEY_FILE` | no | — | Both or neither. |
| `GATEWAY_READ_TIMEOUT` | no | `10s` | |
| `GATEWAY_WRITE_TIMEOUT` | no | `30s` | Superseded per-request on the `Stream` routes. |
| `GATEWAY_IDLE_TIMEOUT` | no | `120s` | |
| `GATEWAY_JWT_CLOCK_SKEW` | no | `30s` | Leeway on `exp`/`nbf`. |
| `GATEWAY_RATE_LIMIT_RPS` / `GATEWAY_RATE_LIMIT_BURST` | no | `20` / `40` | General per-client-IP limit. |
| `GATEWAY_LOGIN_RATE_LIMIT_RPS` / `GATEWAY_LOGIN_RATE_LIMIT_BURST` | no | `5` / `10` | Stricter per-client-IP limit for `/auth/`. |
| `GATEWAY_PROVIDER_RATE_LIMIT_RPS` / `GATEWAY_PROVIDER_RATE_LIMIT_BURST` | no | `3` / `30` | Per-client-IP limit for `POST /auth/steam` and `POST /auth/identities/steam`, a bucket of its own instead of the login one: each costs Auth a call to Steam, and the burst lets thirty players behind one address sign in at the same moment (design/21 §7). |
| `GATEWAY_TELEMETRY_RATE_LIMIT_RPS` / `GATEWAY_TELEMETRY_RATE_LIMIT_BURST` | no | `2` / `10` | Per-client-IP limit for the two POST routes under `/api/player/telemetry/` (design/36), a bucket of its own so a client flushing an offline queue never spends the budget a session needs. The per-player limit and daily quota are the telemetry service's. |
| `GATEWAY_MATCH_RATE_LIMIT_RPS` / `GATEWAY_MATCH_RATE_LIMIT_BURST` | no | `10` / `40` | Per-client-IP limit for `/api/player/match` and its subtree, a bucket of its own so queue polls never spend the budget `/events` and heartbeats need (03-matchmaker §8.4). It is per address, and players behind one router (a school, a shared flat) share it: each queued client polls its match, and when the match forms every member asks for a ticket at once, so the old `2` / `5` refused the host's claim or a member's ticket for two players on one address and the match expired. `10` / `40` covers a handful of players behind one address. |
| `GATEWAY_SWEEP_INTERVAL` | no | `5m` | How often idle per-client-IP buckets are evicted. |
| `GATEWAY_MAX_IDLE_AGE` | no | `10m` | Buckets idle longer than this are evicted. |
| `GATEWAY_VALKEY_URL` | no | — | `valkey://user:pass@host:6379/db` for the per-client-IP buckets above. Unset keeps the buckets in process, as on a single host. Set, the buckets are kept in Valkey so the limits hold across every copy; while Valkey cannot answer each copy falls back to its own in-process bucket (design/38 §4). |
| `GATEWAY_MODULE_ROUTES` | no | off | `1`/`true`/`on` serves the route groups a module manifest in `modules/` declares (today `modules/telemetry/module.json`) from the manifest instead of the compiled table. The manifests are embedded in the binary and validated at boot (services/gatepolicy/modmanifest); a manifest that fails validation, or whose `rate_limit` is not the bucket this gateway gives the route, fails the boot. The resulting table is identical to the compiled one (`TestModuleRoutesMatchCompiled`), so turning it on changes nothing a client sees. Any other value fails the boot. |
| `GATEWAY_LOG_PRETTY` | no | — | `1` for human-readable text. Local development only. |
| `GATE_SNAPSHOT_URL` / `GATE_SERVICE_KEY_PATH` | no | empty | The ops gates: ops's snapshot (`http://ops:8081/internal/ops/snapshot` in compose) and `ops_gateway.key`. Empty leaves the gate unarmed. |
| `GATE_SNAPSHOT_REFRESH` / `GATE_SNAPSHOT_MAX_AGE` / `GATE_CLOCK_OFFSET_MAX` | no | `30s` / `300s` / `300s` | How often the snapshot is fetched (conditional GET), when a held one counts as stale, and the clamp on the clock offset. |
| `GATE_ENFORCE_CLIENT_VERSION` / `GATE_ENFORCE_MAINTENANCE` | no | `off` / `off` | `off`, `warn` or `enforce`; `off` or `enforce`. One `.env` value shared with Auth and Session. |

An invalid `GATEWAY_TRUSTED_PROXIES` entry fails the boot with the offending
entry named in the error.

---

## Client IPs behind the edge

TLS is terminated by a reverse proxy (the edge) at a fixed address. Without
configuration the gateway keys its per-IP rate limit on `r.RemoteAddr`, which
is the edge for every player, so the whole game would share one bucket.

Set `GATEWAY_TRUSTED_PROXIES` to the edge's address (for example its compose
service IP or the docker subnet). The `internal/clientip` middleware runs
outermost, before request ID, logging and recover:

- The peer IP is parsed from `r.RemoteAddr`. If it is **not** inside a trusted
  prefix, nothing changes: a client-supplied `X-Forwarded-For` is ignored,
  exactly as when the setting is empty.
- If the peer is trusted and `X-Forwarded-For` is present, the **rightmost**
  non-empty entry is parsed as the client. The request continues with
  `RemoteAddr` set to that client and the header **deleted**, so the rate
  limiter, the access log's `client_ip` field and the proxy's forwarding logic
  all use the resolved client and nothing downstream re-trusts the inbound
  header. The rightmost entry is the one written by the nearest trusted hop;
  entries to its left may have been supplied by the client.
- If the entry does not parse, the peer address is kept and the header is still
  deleted.

The edge is expected to **overwrite** `X-Forwarded-For` with exactly the client
address, but the rightmost rule stays correct if the header is a chain. Leave
`GATEWAY_TRUSTED_PROXIES` empty when the gateway is reached directly (an SSH
tunnel, a local run): trust nobody, and every request is keyed on its true peer.

---

## HTTP surface

| Method | Pattern | Upstream | Group | Rate limit |
|---|---|---|---|---|
| `*` | `/auth/` | auth | public | login |
| `GET` | `/patch/v1/live/manifest` | patch | public | general |
| `GET` | `/patch/v1/blob/` | patch | public | general, streaming |
| `GET` | `/patch/v1/dev/manifest` | patch | staff | general |
| `GET` | `/patch/v1/staging/manifest` | patch | staff | general |
| `GET` | `/patch/v1/recordings` | patch | player | general |
| `GET` | `/patch/v1/recordings/` | patch | player | general, streaming |
| `PUT` | `/patch/v1/recordings/{id}` | patch | player | general, 16 MiB upload |
| `PUT` | `/patch/v1/recordings/{id}/visibility` | patch | player | general |
| `POST` | `/patch/v1/recordings/{id}/report` | patch | player | general |
| `GET` | `/api/player/chat/v1/channels/{kind}/{scope}/messages` | chat | player | general, streaming |
| `POST` | `/api/player/chat/v1/channels/{kind}/{scope}/messages` | chat | player | general |
| `POST` | `/api/player/chat/v1/channels/{kind}/{scope}/typing` | chat | player | general |
| `*` | `/api/player/chat/` | chat | player | general |
| `*` | `/api/player/session/events` | session | player | general, streaming |
| `*` | `/api/player/session/` | session | player | general |
| `*` | `/api/player/match` | matchmaker | player | general |
| `*` | `/api/player/match/` | matchmaker | player | general |
| anything else | — | — | — | COM-5 `404` |

Middleware, outermost first: client IP → request ID → access log → recover →
per-route rate limit → auth → mux. The limiter runs before auth so a flood of
bad tokens is turned away before any signature check.

Request bodies are capped at 1 MiB (`router.DefaultMaxBody`); an over-cap body
is answered `413 body_too_large` and never proxied. The `/patch/v1/blob/` and
`/api/player/session/events` and chat's messages GET (its long poll, up to 25 s) routes clear the
write deadline per request so a slow download or a long poll is not cut off by
`GATEWAY_WRITE_TIMEOUT`.

### Errors (COM-5)

```json
{ "error": { "code": "not_found", "message": "...", "request_id": "..." } }
```

---

## Observability

One JSON access log line per request, including `method`, `client_ip` (the
resolved client, not the edge), `route` (the ServeMux pattern path, never the
raw URL), `status`, `duration`, `group`, `reason` and `request_id`.

- `gateway_http_request_duration_seconds{route,method,status}`
- `gateway_token_rejected_total{reason,group}`

The `reason`/`group` labels are outside COM-10's allowed set and techspec §8
requires them; the TODO in `internal/obslog/metrics.go` records the conflict.

---

## Internal listener

| Route | Behaviour |
|---|---|
| `GET /healthz` | Always `200`. |
| `GET /readyz` | `200` once every JWKS source the route table uses has been fetched and parsed; `503` until then. |
| `GET /metrics` | Prometheus. |
| `/debug/pprof/*` | Runtime profiles. |

None of these exist on the public listener.

---

## Scope

**In:** config, both listeners, request ID, structured logs with `client_ip`,
metrics, JWKS fetching with readiness, the auth middleware, per-client-IP rate
limiting, client-IP resolution behind a trusted proxy, request-body caps,
upstream proxying with streaming, the route table.

**Out (do not assume it exists):** upstream reachability in `/readyz`, retries
or circuit breaking, audit logging, CORS (the Godot client is not a browser),
and the shared `platform` module (COM-13).
