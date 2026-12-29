# Auth

Player identity service. Owns player accounts, the Ed25519 signing keys, access-token
issuance and refresh tokens. The login response carries tokens only (no `services` hand-off, D2).

**What exists today:** config, HTTP server, structured logging, metrics, graceful
shutdown, the AUTH-1 schema, signing-key management (AUTH-2), token issuance (AUTH-3),
device login (AUTH-4, `POST /auth/anonymous`), refresh-token rotation with family
revocation (AUTH-5, `POST /auth/refresh`, `POST /auth/logout`). The AUTH-8
`services` hand-off payload was removed on 2026-09-29 (D2). See "Scope" at the
bottom.

Source of truth for this service: `design/06-auth-identity-contract.md` (claim shape, JWKS
format), `design/07-auth-techspec.md` (data model, key management), `design/00-common-stack.md`
(service conventions). `design/08-auth-skeleton-plan.md` is the plan this skeleton was built
from and records the decisions listed below. Steam and Google sign-in and account linking are
specified in `design/21-sign-in-and-linking.md` (M3); migration `00004_provider_identities.sql`
adds what they store, and the reaper also sweeps expired Steam ticket records
(`provider_credential_seen`).

---

## Running it

Key generation and migrations are separate one-shot steps. The service never generates a
key at startup: doing so would invalidate every outstanding token on every restart.

```sh
export AUTH_DATABASE_URL='postgres://auth_rw:pw@localhost:5432/auth'
export AUTH_SIGNING_KEY_PATH=./auth_signing_key.pem
export AUTH_DEVICE_PEPPER_FILE=./device_pepper

go run . migrate                             # create the AUTH-1 tables and the AUTH-5 indexes
go run . genkey                              # writes the key, inserts the signing_key row, writes the pepper
go run . serve                               # or just: go run .
```

`genkey` refuses to overwrite an existing `-out` file. If the database insert fails it
deletes the file it just wrote, so you can rerun with the same `-kid` — but it never
touches a pre-existing file. After the key it writes the device pepper (32 bytes from
`crypto/rand`, mode `0400`) at `AUTH_DEVICE_PEPPER_FILE` when that variable is set and the
file does not exist yet. A host that already has its key gets a pepper with
`genkey -pepper`, which writes the pepper alone. Neither ever overwrites a pepper:
a replaced pepper strands every device binding.

The same commands work in the container, because the entrypoint is the binary:

```sh
mkdir -p keys && chown 65532 keys        # the image runs as uid 65532 and must be able to write here
docker run --rm --env-file auth.env -v "$PWD/keys:/keys" otomo-auth:staging genkey -out /keys/auth.pem
docker run --rm --env-file auth.env otomo-auth:staging migrate
docker run --rm --env-file auth.env -p 8080:8080 otomo-auth:staging serve
```

### Commands

| Command | Does |
|---|---|
| `serve` (default) | Runs both listeners until `SIGTERM`/`SIGINT`, then shuts down gracefully. |
| `migrate` | Applies the embedded goose migrations. Idempotent. |
| `genkey` | Generates an Ed25519 key, writes it as PKCS#8 PEM (`0600`), inserts the `signing_key` row. Flags: `-kid`, `-out`. |
| `key rotate` | Generates another signing key, writes it (default `$AUTH_SIGNING_KEY_PATH.new`) and registers it, leaving every other key active. Refuses to overwrite a file. Flags: `-kid`, `-out`. |
| `key retire -kid <kid>` | Deactivates a key. Refuses the only active key and the key at `AUTH_SIGNING_KEY_PATH`. |
| `reap` | Runs one retention sweep (the same one `serve` runs every `AUTH_REAPER_INTERVAL`) and logs what it deleted. Needs only `AUTH_DATABASE_URL`. |

`key rotate` and `key retire` change the database only. Every `serve` copy rebuilds the JWKS from
the active `signing_key` rows once a minute and swaps and exports it when it changed, so the change
reaches every copy within a minute without a signal to each (design/38-replica-audit.md); `SIGHUP`
rebuilds and exports at once. `deploy/README.md`, "Rotating the signing key", has the order of the steps.

Unknown commands print usage and exit `2`. A configuration error prints **every** problem
at once and exits `1`.

---

## Configuration

Every variable is read once at startup. `AUTH_DATABASE_URL` is required by every
command; `AUTH_SIGNING_KEY_PATH` and `AUTH_DEVICE_PEPPER_FILE` are required by `serve`
only (for `genkey` the key path is just the default for `-out`).
`serve` also exits `1` when the pepper file is missing, shorter than 32 bytes, or (on Unix)
readable by anyone but its owner. The process exits `1` at boot rather than starting in a half-working
state — including when Postgres is unreachable. Compose's restart policy is the retry loop;
a service that cannot reach its database has nothing useful to serve.

See `.env.example` for a copy-pasteable template.

| Variable | Required | Default | Notes |
|---|---|---|---|
| `AUTH_LISTEN_ADDR` | no | `:8080` | Public listener. Gateway proxies `/auth/*` here. |
| `AUTH_METRICS_ADDR` | no | `:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/`. Never exposed publicly. |
| `AUTH_DATABASE_URL` | **yes** | — | `postgres://auth_rw:...@postgres:5432/auth` |
| `AUTH_DB_MAX_CONNS` | no | `8` | See the connection budget below. |
| `AUTH_SIGNING_KEY_PATH` | **yes** (`serve`) | — | PKCS#8 PEM, mounted read-only. |
| `AUTH_DEVICE_PEPPER_FILE` | **yes** (`serve`) | none | 32 random bytes, mode `0400`. Every device `external_id` is an HMAC under it. Write-once: it cannot be rotated, and losing it strands every device binding (01-auth §5.4). |
| `AUTH_JWKS_EXPORT_PATH` | in production | empty (off) | Where `serve` writes the JWKS the verifiers trust (`/run/secrets/jwks/player_jwks.json` in compose). Written atomically (temporary file, then rename) before the service reports ready, again whenever the minute's rebuild from the active `signing_key` rows produces a different document, and on every `SIGHUP`. Byte-identical to `/.well-known/jwks.json`, keys sorted by `kid` (01-auth §5.2, R33). |
| `AUTH_DEVICE_LEGACY_LOOKUP` | no | `true` | While true, a login whose `hmac2:` binding is missing also looks up the pre-pepper SHA-256 form and rewrites that row. Turn off once no row lacks the `hmac2:` prefix for a week. |
| `AUTH_ISSUER` | no | `https://auth.otomo.internal` | Must equal Gateway's `GATEWAY_PLAYER_ISSUER` exactly. |
| `AUTH_AUDIENCE` | no | `otomo:player` | Must equal Gateway's `GATEWAY_PLAYER_AUDIENCE`. |
| `AUTH_ACCESS_TOKEN_TTL` | no | `15m` | Contract §6. |
| `AUTH_REFRESH_TOKEN_TTL` | no | `720h` | 30 days, sliding: every refresh issues a successor with a fresh TTL. No absolute cap in M1. |
| `AUTH_READ_TIMEOUT` | no | `10s` | `ReadHeaderTimeout` is fixed at `5s`. |
| `AUTH_WRITE_TIMEOUT` | no | `30s` | |
| `AUTH_IDLE_TIMEOUT` | no | `120s` | |
| `AUTH_SHUTDOWN_TIMEOUT` | no | `15s` | Bound on `http.Server.Shutdown`, shared by both listeners. |
| `AUTH_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error`. |
| `AUTH_REFRESH_REUSE_GRACE` | no | `30s` | How long after a rotation the spent token is a race between two installs rather than a theft: `401 invalid_token`, nothing written, family kept, counted as `raced`. `0` turns it off; above `5m` is refused at startup (01-auth §5.5). |
| `AUTH_CREATE_QUOTA_PER_IP_HOUR` | no | `5` | New accounts per client address per one-hour window; the next is `429 quota_exceeded` with `Retry-After`. A find is never charged. `0` turns it off, with a startup warning (01-auth R24 to R26). |
| `GATE_SNAPSHOT_URL` / `GATE_SERVICE_KEY_PATH` | no | empty | The ops gates: ops's snapshot (`http://ops:8081/internal/ops/snapshot` in compose) and `ops_auth.key`. Empty leaves the gate unarmed. Login, the prototype login and account erasure run the gate; refresh runs the update check only; logout and the session routes run neither. |
| `GATE_SNAPSHOT_REFRESH` / `GATE_SNAPSHOT_MAX_AGE` / `GATE_CLOCK_OFFSET_MAX` | no | `30s` / `300s` / `300s` | How often the snapshot is fetched (conditional GET), when a held one counts as stale, and the clamp on the clock offset. |
| `GATE_ENFORCE_CLIENT_VERSION` / `GATE_ENFORCE_MAINTENANCE` | no | `off` / `off` | `off`, `warn` or `enforce`; `off` or `enforce`. One `.env` value shared with Gateway and Session. |
| `GATE_ENFORCE_CLIENT_VERSION` | no | `off` | The update gate at `POST /auth/anonymous`, `/auth/prototype` and `/auth/refresh`, one value shared with Session (design/25-ops-gates.md): `off`, `warn` (count and log, let through) or `enforce` (`426 client_outdated` before any account or token is made). Same decision and body as Session; see `services/session/README.md` "Update gate". |
| `AUTH_TRUSTED_PROXIES` | in production | empty | CIDRs or addresses whose `X-Forwarded-For` names the client: in compose, `172.31.252.128/25`, the dynamic range of `otomo-gateway`, the network only the gateway's copies and auth join (so the gateway can run as several copies; the gateway reaches auth there as `auth-via-gateway`). Empty means the socket peer is the client, which behind the gateway puts every player in one creation budget (a startup warning says so). |
| `AUTH_RETENTION_REFRESH_TOKENS` | no | `168h` | The reaper deletes refresh rows revoked or expired for longer than this. A spent row inside the grace window is always kept. `0` keeps them. The older name `AUTH_REFRESH_RETENTION` is still read; both set to different values is refused. |
| `AUTH_RETENTION_LOGIN_EVENTS` | no | `2160h` | 90 days of `auth_login_event` (sign-in audit: time, method, outcome, keyed hashes of the address and User-Agent). `0` keeps them. Older name `AUTH_LOGIN_EVENT_RETENTION`. |
| `AUTH_RETENTION_CREATE_BUDGET` | no | `2h` | How long an account-creation budget window (`create_budget`, keyed by a hash of the address) is kept; at least `2h`, since the quota reads the current and the previous hour. |
| `AUTH_REAPER_INTERVAL` | no | `1h` | Time between sweeps inside `serve`. Replicas take turns through a Postgres advisory lock. |
| `AUTH_ENV` | no | `production` | `dev`, `staging` or `production`. Gates the prototype provider below; anything else is refused. |
| `AUTH_PROTOTYPE_ENABLED` | no | `false` | Serves `POST /auth/prototype`, the fixture provider that proves the identity boundary (design/26). `serve` exits `1` when this is `true` with any `AUTH_ENV` but `dev`. |
| `AUTH_STEAM_APP_ID` | no | empty | The game's Steam app id. Steam sign-in is on only with this and a non-empty key file; otherwise its routes answer `503 provider_not_configured` and readiness is unaffected (design/21 §3.4). |
| `AUTH_STEAM_WEBAPI_KEY_FILE` | no | empty | Path to the Steamworks **publisher** Web API key (`/run/secrets/auth_steam_webapi.key` in compose, created empty by `generate-secrets.sh`). A missing or empty file is "not configured". The key is never logged. |
| `AUTH_STEAM_IDENTITY` | no | `otomo-auth` | The string the game passes to `GetAuthTicketForWebApi`; Steam refuses a ticket minted for another. |
| `AUTH_STEAM_API_URL` | no | `https://partner.steam-api.com` | Steam's publisher host; tests point it at a fake. `https` is required outside `AUTH_ENV=dev`. |
| `AUTH_STEAM_TIMEOUT` | no | `3s` | The outbound deadline, at most `10s`; past it the answer is `503 provider_unavailable`. |
| `AUTH_STEAM_TICKET_REPLAY_WINDOW` | no | `1h` | How long an accepted ticket is remembered (`provider_credential_seen`); the reaper deletes it afterwards. |
| `AUTH_STEAM_REFUSE_VAC_BANNED` | no | `false` | Also refuse VAC-banned players. Publisher bans are always refused. |
| `AUTH_GOOGLE_CLIENT_ID` | no | empty | The Google OAuth **Desktop app** client id (not a secret). Google sign-in is on only with this and a non-empty secret file (design/21 §3.2, §3.4). |
| `AUTH_GOOGLE_CLIENT_SECRET_FILE` | no | empty | Path to that client's secret (`/run/secrets/auth_google_client.secret` in compose, created empty by `generate-secrets.sh`). Never logged. |
| `AUTH_GOOGLE_TOKEN_URL` / `AUTH_GOOGLE_JWKS_URL` | no | Google's | Tests point these at a fake. `https` is required outside `AUTH_ENV=dev`. |
| `AUTH_GOOGLE_TIMEOUT` | no | `5s` | The outbound deadline for each call to Google, at most `10s`. |
| `AUTH_OAUTH_PROVIDERS` | no | empty | Generic OAuth 2.0 / OIDC providers, by name (comma separated, at most 8; 2 to 16 lower-case letters and digits, not `device`, `steam`, `google`, `apple`, `fixture`, `other`, `oauth` or `anonymous`). Each name is the binding method and a metric label. Empty leaves them all off. |
| `AUTH_OAUTH_<NAME>_CLIENT_ID` / `_CLIENT_SECRET_FILE` | per provider | empty | The client id and the path to its secret. Either missing leaves that provider off (503 `provider_not_configured`). |
| `AUTH_OAUTH_<NAME>_TOKEN_URL` | per provider | none | The token endpoint. `https` outside dev. A provider with this, its verification settings, a redirect rule, or its client id or secret missing is **off** (a startup warning names what), not a startup error. |
| `AUTH_OAUTH_<NAME>_TOKEN_AUTH` | no | `post` | How the client id and secret are presented at the token endpoint: `post` (form body) or `basic` (HTTP Basic, RFC 6749 §2.3.1; Epic Account Services requires it). Anything else stops `serve`. |
| `AUTH_OAUTH_<NAME>_USERINFO_URL` / `_SUBJECT_FIELD` | one of two | `id` | Plain OAuth 2.0: Auth presents the access token once to this endpoint and takes the subject from that field, which must be the provider's **immutable id**. Mutable names (`username`, `login`, `email`, `name`, `global_name`, `display_name`, ...) are refused at startup. |
| `AUTH_OAUTH_<NAME>_ALLOW_MUTABLE_SUBJECT` | no | `false` | Accept a mutable `_SUBJECT_FIELD` anyway. Risky: a released and re-claimed username would sign in to the old holder's account. |
| `AUTH_OAUTH_<NAME>_JWKS_URL` / `_ISSUERS` | one of two | none | OIDC: the ID token must be RS256, signed by a key in this JWKS, with one of these issuers, this client id as audience (and `azp`), and a live `exp`. Exactly one of this pair or `USERINFO_URL`. |
| `AUTH_OAUTH_<NAME>_REDIRECT_URIS` / `_ALLOW_LOOPBACK` | at least one | empty / `false` | The exact-match `redirect_uri` allow-list, and whether an RFC 8252 loopback (`http://127.0.0.1:<port>/`) is also accepted. Google accepts the loopback only. |
| `AUTH_OAUTH_<NAME>_LABEL` / `_TIMEOUT` | no | name / `5s` | The provider's display name in messages, and its outbound deadline (at most `10s`). |
| `AUTH_APPLE_CLIENT_IDS` | no | empty | Sign in with Apple: the audiences accepted (the app's bundle id, and a services id for the web flow), comma separated. Empty leaves Apple off (`503 provider_not_configured`). Not secrets. |
| `AUTH_APPLE_JWKS_URL` | no | `https://appleid.apple.com/auth/keys` | Apple's key set, fetched and cached (an unknown `kid` refetches at most once a minute). Tests point it at a fake. `https` outside dev. |
| `AUTH_APPLE_REQUIRE_NONCE` | no | `true` | Refuse a sign-in that sends no nonce. A nonce that is sent must always match (the token's `nonce` is the hex SHA-256 of it). |
| `AUTH_APPLE_TIMEOUT` | no | `5s` | The deadline of one key-set fetch, at most `10s`. |
| `AUTH_INTERNAL_ADDR` | no | `:8081` | The internal API listener (below). It starts only with `AUTH_SESSION_KEY_FILE` set. |
| `AUTH_SESSION_KEY_FILE` | no | empty | `auth_session.key`, the key Session presents to read linked accounts (`/run/secrets/service_keys/auth_session.key` in compose). Empty leaves the internal API off; named but missing, short or not base64url, `serve` exits `1`. |
| `AUTH_PROVIDER_RATE_PER_MINUTE` / `AUTH_PROVIDER_RATE_BURST` | no | `300` / `60` | Per client address on the Steam and Google sign-in and link routes, before any outbound call; `429 rate_limit_exceeded` past it, with no audit row. `0` turns it off. Looser than the gateway's on purpose (design/21 §7). |
| `AUTH_VALKEY_URL` | no | — | `valkey://user:pass@host:6379/db` for the provider limit above. Unset keeps the buckets in process, as on a single host. Set, the buckets are kept in Valkey so the limits hold across every copy; while Valkey cannot answer each copy falls back to its own in-process bucket (design/38 §4). |
| `AUTH_TEST_DATABASE_URL` | no | — | Read only by the `internal/store` tests. Never set in a deployment. |

### Connection budget (COM-14)

`AUTH_DB_MAX_CONNS` defaults to `8`. Keep the sum of every service's `MaxConns` below
Postgres's `max_connections`, minus a margin for admin sessions and the one-shot `migrate`
container. Raise it only alongside the Postgres setting.

---

## HTTP surface

### Public listener (`AUTH_LISTEN_ADDR`)

| Route | Status |
|---|---|
| `GET /.well-known/jwks.json` | Live. Pre-serialized bytes behind an `atomic.Pointer`, `Cache-Control: no-store`. |
| `POST /auth/anonymous` | Live. `{"device_id"}` → `200 {"schema_version":1,"access_token","expires_in","refresh_token"}` (design/07 §7; tokens only), each login a new refresh family; a body without a `device_id` string is `400 validation_failed`, and a `device_id` outside the admission rules is `400 invalid_device_id`. `device_id` must be 43 base64url characters, or `v1_` plus 43, with at least 12 distinct characters and none repeated more than 16 times (01-auth §5.3); a refusal logs the length and the failed check, never the value. It is stored only as `hmac2:` plus the hex HMAC-SHA256 of `"device:" || device_id` under the deployment pepper (`identity_binding.external_id`, method `device`); a row written before the pepper holds the bare hex SHA-256 and is rewritten on its next login while `AUTH_DEVICE_LEGACY_LOOKUP` is on. The same `device_id` always yields the same `sub`. |
| `POST /auth/refresh` | Live. `{"refresh_token"}` → `200` in the login shape with a new `refresh_token` (a fresh 720 h expiry each time). Any unusable token — missing, malformed, unknown, expired, revoked or reused — is `401 invalid_token`; malformed JSON is `400 validation_failed`. Presenting an already-exchanged token revokes its whole family. |
| `POST /auth/logout` | Live. `{"refresh_token"}` → revokes that token's family; always `204`, whatever the body, except a database failure (`500`). |
| `GET /auth/sessions` | Player bearer. `200 {"schema_version":1,"sessions":[{"family_id","created_at","last_used_at","expires_at","current"}]}`: the caller's live refresh families, newest first, `current` on the token's `sid`. No token, hash or address. |
| `DELETE /auth/sessions/{family_id}` | Player bearer. Revokes that family if it is the caller's; `204` either way. A `family_id` that is not a UUID is `400 validation_failed`. |
| `DELETE /auth/sessions` | Player bearer. Revokes every family of the caller, its own included; `204`. Access tokens live out their 15 minutes. |
| `POST /auth/prototype` | Only with `AUTH_PROTOTYPE_ENABLED=true` and `AUTH_ENV=dev`, otherwise `404`. `{"credential"}` → the login body, for the one published fixture credential, as the account bound to `("fixture", "subject-1")`; any other credential is `401 invalid_credential`. The same login path as `/auth/anonymous` with another identity provider (design/26 §8). |
| `DELETE /auth/account` | Player bearer. Erases the account in one transaction (families, bindings, account) and leaves an HMAC tombstone; `204`, also when already gone. A later login with the same `device_id` gets a new `sub`. The support procedure, and what stays in Session, is "Erasing a player" in `deploy/README.md`. |
| `POST /auth/steam` | `{"ticket"}`, the hex Steam Web API ticket → the login body (design/21 §3.1). Auth verifies it with `AuthenticateUserTicket` and its own app id, identity and publisher key; the account is bound to `("steam", steamid)`. A ticket is single use. `401 invalid_credential` for any failed check (the check is only in the log line), `403 provider_banned`, `429 quota_exceeded` on a create, `429 rate_limit_exceeded`, `503 provider_unavailable` (with `Retry-After`) when Steam cannot be asked, `503 provider_not_configured` when Steam is off. |
| `POST /auth/google` | `{"code","code_verifier","redirect_uri"}` → the login body (design/21 §3.2). Auth exchanges the code at Google's token endpoint with its own client secret, then verifies the RS256 ID token against Google's cached JWKS (issuer, audience, `azp`, `exp`); the account is bound to `("google", sub)`. The redirect URI must be `http://127.0.0.1:<port>/` (never `localhost`); otherwise `400 invalid_redirect_uri` before any outbound call. Same errors as Steam. |
| `POST /auth/apple` | `{"identity_token","nonce"}` → the login body. Sign in with Apple: the identity token is verified offline against Apple's cached key set (RS256, issuer `https://appleid.apple.com`, audience one of `AUTH_APPLE_CLIENT_IDS`, `exp`, `iat`, and `nonce` equal to the hex SHA-256 of the raw nonce sent). The account is bound to `("apple", sub)`; the email claim is never read. A token is single use (its hash is kept until it expires). `400 validation_failed` without a token (or without a nonce while `AUTH_APPLE_REQUIRE_NONCE`), `401 invalid_credential`, `429`, `503 provider_unavailable` when the key set cannot be fetched, `503 provider_not_configured` when Apple is off. |
| `POST /auth/oauth/{provider}` | The same body for a configured generic provider (design/21 §15). An unknown name is `404 not_found`; one without its client id or secret is `503 provider_not_configured`. The account is bound to `({provider}, subject)`. |
| `GET /auth/identities` | Player bearer. `200 {"schema_version":1,"identities":[{"method","linked_at","last_login_at","display_hint"}]}`, oldest first. The hint is null for a device and the SteamID for Steam; no hash or credential ever. |
| `POST /auth/identities/steam` | Player bearer. Links a Steam identity: the sign-in body, the same checks, then `200` and the list. `409 identity_taken` when another account has it, `409 method_already_linked` when this account has another Steam identity, and a failed ticket is **`422`** `invalid_credential`, so the SDK never signs the player out over it (design/21 §4). Never creates an account or a session. |
| `POST /auth/identities/google`, `POST /auth/identities/apple`, `POST /auth/identities/oauth/{provider}` | Player bearer. Link: the sign-in body and the same checks, then `200` and the list, with the same refusals as the Steam link (`422` for a failed credential). |
| `GET /auth/providers` | No token. `200 {"schema_version":1,"providers":[{"method","label","kind","sign_in","link","sign_in_path","link_path"}]}`: the sign-in methods this deployment offers, exactly the configured set: the device login always, then Steam, Google, Apple and each `AUTH_OAUTH_PROVIDERS` name that is configured. `kind` is `device`, `ticket`, `oauth_code` or `identity_token`. `Cache-Control: public, max-age=60`. Class `auth.refresh`. |
| `DELETE /auth/identities/{method}` | Player bearer. Any sign-in method name (2 to 16 lower-case letters and digits, so a provider since removed from configuration can still be unlinked); anything else is `400 invalid_method`. Removes the account's bindings of that method and revokes every other session, keeping the caller's (design/21 §5.5); `204`, also when the method was not linked. `409 last_identity` when it is the only way left to sign in. |
| anything else | `404` or `405`, in the error shape below. |

Paths under `/auth/` are illustrative (contract §8). Gateway proxies `/auth/` as a wildcard
prefix, so they can change without a Gateway change. `/.well-known/jwks.json` is **not**
proxied — Gateway fetches it directly (contract §1).

The player-bearer routes verify the token inside Auth against its own JWKS, with the gateway's options and error codes (`missing_token`, `invalid_signature`, `expired`, `iss_mismatch`, `aud_mismatch`, `invalid_token`). Every login attempt writes one `auth_login_event` row with HMACs of the client address and User-Agent (01-auth §5.6).

Middleware, outermost first: client address → request ID → access log → metrics → `recover` → mux. `recover`
sits innermost so a panicking handler still produces its access-log line, its metrics sample
and a `500` body carrying the request ID, instead of unwinding past them.

### Internal listener (`AUTH_METRICS_ADDR`)

| Route | Behaviour |
|---|---|
| `GET /healthz` | Always `200 ok` once the process is listening. |
| `GET /readyz` | `200` once startup finished and the cached Postgres ping is healthy; `503` otherwise. |
| `GET /metrics` | Prometheus. |
| `/debug/pprof/*` | Runtime profiles. |

The Postgres ping behind `/readyz` is cached for 10s, so probes do not become database load.
None of these routes exist on the public listener — they return the `404` body below.

### Internal API listener (`AUTH_INTERNAL_ADDR`)

Service-key routes for other otomo services, on a listener of its own because the metrics
listener has no authentication (design/21 §9). It starts only when `AUTH_SESSION_KEY_FILE` is
set; otherwise startup logs that it is off.

| Route | Behaviour |
|---|---|
| `GET /internal/auth/subjects/{player_id}` | `auth_session.key` only. The privacy export of one player (design/41): `200 {"schema_version":1,"service":"auth","player_id","data":{"account","identities","sessions","sign_in_events"},"withheld":[...]}`. External ids, token hashes and address and User-Agent hashes are withheld; each section holds at most the newest 10000 rows (`truncated` names a cut one). An unknown or erased account is empty sections. Class `internal`. |
| `DELETE /internal/auth/subjects/{player_id}` | `auth_session.key` only. The privacy erasure of one player: the `DELETE /auth/account` erasure (account, bindings, refresh tokens deleted; tombstone written) plus every earlier `auth_login_event` row of the account, in one transaction. One erase event naming the erased id stays as the record and ages out with `AUTH_RETENTION_LOGIN_EVENTS`. `200 {"schema_version":1,"service":"auth","player_id","actions":[{"table","rule","rows","note"}]}`; a repeat erases nothing and answers the same shape. Class `internal`. |
| `GET /internal/auth/accounts/{account_id}/identities` | `auth_session.key` only (`401` for none or an unknown key, `403` for another role's). `200 {"schema_version":1,"account_id","identities":[{"method","linked_at","last_login_at","display_hint"}]}`, the player route's view; an unknown or erased account is an empty list; a malformed id is `400 validation_failed`. Session uses it for `linked_accounts` on the staff player detail. Class `internal`. |

### Error shape (COM-5)

Every 4xx and 5xx from the public listener, including `404` and `405`:

```json
{ "error": { "code": "not_found", "message": "...", "request_id": "..." } }
```

`request_id` echoes an inbound `X-Request-Id` of 8 to 64 characters of `[A-Za-z0-9-]`, or is
a fresh UUIDv4 when there is none or it is anything else; the same value is returned in the `X-Request-Id` response header. `api.WriteError` is
the only thing that writes an error status.

### Metrics and logs (COM-10)

Metric names are `auth_<thing>_<unit>`, labels are limited to `route`, `method`, `status`,
`result` and `new_account`, each with a fixed set of values:

- `auth_http_requests_total{route,method,status}`
- `auth_http_request_duration_seconds{route,method}`
- `auth_jwks_keys_active` (updated on every rebuild that changed the document, and on `SIGHUP`)
- `auth_build_info{version}`
- `auth_logins_total{result,new_account}` (AU-6): `POST /auth/anonymous`, `result` is
  `ok`, `invalid` (a bad body) or `error` (a 500); `new_account` is `true` for the login
  that created the account
- `auth_refresh_total{result}` (AU-6): `POST /auth/refresh`, `result` is `ok`, `invalid`
  (a bad body, or an unknown or expired token), `revoked` (a logged-out family),
  `reuse_detected` (an exchanged token came back, so its family was revoked) or `error`
- Steam (and later Google) sign-ins are counted in `auth_logins_total` with the same
  labels, because they run through the same handler, and in
  `auth_accounts_created_total{method}` with their own method. Three series are new
  (design/21 §12), so no existing label set changed:
  `auth_provider_checks_total{method,result}` (`ok`, `invalid`, `replayed`, `banned`,
  `key_refused`, `unavailable`, `not_configured`, `rate_limited`),
  `auth_provider_request_seconds{method}` (the outbound call) and
  `auth_identity_changes_total{action,method,result}` (link and unlink). The alerts
  `AuthProviderUnavailable` and `AuthProviderKeyRefused` read the first.

Every series exists from start-up at 0, so an alert on `reuse_detected` has a baseline.

**Secrets never reach a log.** No log call takes the request body. The device ID is only
ever HMAC'd under the pepper before the store sees it, the pepper is never formatted, and refresh tokens are only ever hashed;
the one warn line, `refresh_token_reuse`, carries the account and family IDs, never a
token. `TestLogsNeverCarryDeviceIDsOrTokens` (end to end, Postgres) and
`TestHandlerLogsCarryNoSecrets` / `TestAFailedLoginIsCountedAndLogsNoSecret` (handlers)
log in with a known device ID, refresh, replay a spent token, log out and fail, then
search every log line for the device ID and every token.
`TestLogsNeverCarrySteamTicketsKeysOrIDs` does the same for Steam: sign-in, replay,
refusal, Steam down, link, refused link and unlink, then searches the logs, `/metrics`
and every error body for each ticket, the publisher key, the SteamIDs and the tokens.
The Steam client logs an outbound failure by kind only (`timeout`, `network`, a status),
because Go's `*url.Error` prints the request URL, which carries the key.

`route` is the path part of the **ServeMux pattern** that matched (`/auth/anonymous`), never
the raw URL, so it stays bounded in cardinality and cannot leak identifiers. The method is
already its own label, so the pattern's `POST ` prefix is stripped; the catch-all fallback
is `route="/"`. One JSON access-log line per request carries `method`, `route`, `status`,
`duration_ms` and `request_id`.
Player IDs, staff IDs, raw URLs and request IDs are never metric labels.

---

## Tests

```sh
go test -race ./...
```

The DB-backed tests — `internal/store` and the end-to-end tests in `internal/server` —
need a throwaway Postgres; without it they skip with `AUTH_TEST_DATABASE_URL not set`, so
a plain `go test ./...` stays green. To run them:

```sh
docker run --rm -d -p 5432:5432 -e POSTGRES_PASSWORD=pw -e POSTGRES_USER=auth_rw \
  -e POSTGRES_DB=auth_test postgres:17
AUTH_TEST_DATABASE_URL='postgres://auth_rw:pw@localhost:5432/auth_test' go test -race ./...
```

They migrate the schema themselves (`internal/testdb`, under a Postgres advisory lock,
because `go test ./...` runs packages in parallel and two packages migrating one fresh
database race) and leave rows behind; point them at a database you do not care about.
Every test uses fresh random keys and IDs, so rerunning against the same database is
fine.

What covers what:

| Test | Covers |
|---|---|
| `internal/server` `TestPlayerLoginEndToEnd` | The whole contract against Postgres: device login and a stable `sub`, the refresh chain, reuse revoking the family, logout, the tokens-only login body (no `services`, D2), every error code and the `405 Allow: POST`s. Access tokens are verified through `MicahParks/keyfunc/v3` (Gateway's JWKS client) against the JWKS the server itself serves, with Gateway's exact parser options. |
| `internal/store` | Queries against the real schema, including 10 concurrent first logins → one account, 8 concurrent refreshes of one token → one rotation, and both races forced deterministically. |
| `internal/api` | Each handler against in-memory fakes: validation, the one-401 rule, log hygiene (no `device_id` or refresh token in logs), opaque 500s, the exact response key set. |
| `internal/token` | Key files, the JWKS shape, and issuance: UUID-only `sub`, the 30 s leeway, a wrong audience refused. |

In CI, `ci/scripts/go-checks.sh` runs the whole suite against the CI Postgres, and the
pre-deploy levels in `ci/services/otomo-auth/unit_test.sh` (sanity, functional,
integration, security, scaling) each run a named slice of it. The DB-backed levels fail
rather than skip when `AUTH_TEST_DATABASE_URL` is unset.

### End-to-end smoke test

For a player login through the gateway and Session, against the compose stack, use
`deploy/scripts/smoke-player-login.sh` (see `deploy/README.md`). The script below
exercises this service's image on its own.

`smoke.sh` exercises the whole lifecycle against the built image: `migrate` twice, `genkey`
(including the refuse-to-overwrite and duplicate-`kid` paths), `serve` with every endpoint,
header and metric checked, a `docker stop` for graceful shutdown, and finally a deactivated
key row to prove `serve` refuses to start. It expects the image `otomo-auth:skeleton`, a
Postgres container named `otomo-pg` on a Docker network named `otomo-test` (user `auth_rw`,
password `pw`, database `auth`), `curl`, and Docker access:

```sh
docker network create otomo-test
docker run -d --name otomo-pg --network otomo-test -e POSTGRES_USER=auth_rw \
  -e POSTGRES_PASSWORD=pw -e POSTGRES_DB=auth postgres:17
docker build -t otomo-auth:skeleton .
sudo sh smoke.sh
```

It binds the service to `127.0.0.1:18080` and `127.0.0.1:19090` while it runs and removes
its own container afterwards; the `otomo-pg` data is left in place.

---

## Deploying

- The image runs as uid `65532` (distroless `nonroot`). The mounted signing key must be
  readable by that uid — `0640` group-readable with a matching group, or simply owned by
  `65532`. A `0600` root-owned key fails at boot with a clear read error.
- Both ports are `EXPOSE`d; only the public one should ever be published.
- `AUTH_ISSUER` and `AUTH_AUDIENCE` must match the Gateway env values character for
  character. A mismatch fails closed — every player request 401s — but it wastes debugging
  time, so change them in both services in the same deploy (contract §9.2).
- **Jenkins note:** `ci/services/Jenkinsfile` runs the container with no environment. With
  fail-fast config it will exit immediately on the missing `AUTH_DATABASE_URL`. That is
  correct and intentional — wiring env and secrets into the deploy is COM-9, not this task.
  Do not add placeholder defaults to make the staging container stay up; it would come up
  "healthy" without a database or a signing key and serve nothing.

---

## Decisions worth not re-litigating

1. **The service learns its own `kid` by looking up the public key**, not from an env var.
   At boot it loads the private key, derives the public half, and finds the matching active
   `signing_key` row; no row means exit `1` with instructions to run `genkey`. This catches
   a key/database mismatch at boot instead of as mysterious 401s at Gateway.
2. **The private key file is PKCS#8 PEM**, mode `0600`.
3. **`genkey` never overwrites**, and removes the file it wrote if the `signing_key` insert
   fails, so operators can retry with the same `-kid`.
4. **Postgres down at boot is exit `1`, with no retry loop.** Gateway retries its JWKS fetch
   because it can still serve public routes; Auth has nothing to serve without its database,
   so failing fast and letting Compose restart is the honest behaviour.
5. **Module path is `github.com/otomo-live/otomo/services/auth`**, not `auth/auth`.
6. **Store tests are gated on `AUTH_TEST_DATABASE_URL`**, not testcontainers — a hard
   dependency on Docker would turn CI red for environmental reasons.
7. **`iss`/`aud` defaults are the contract §9.2 proposed values**, still marked "needs
   confirmation" there. They are env vars, so confirming them later is a config change.
8. **Prometheus uses a private registry**, not the process-wide default one, so a second
   `Server` in a test cannot panic on duplicate registration.
9. **`server.Run` takes a context that is already signal-aware**; `auth.go` builds it with
   `signal.NotifyContext`. Tests cancel that context directly, which exercises the same
   shutdown path without raising a real signal.

---

## Scope

**In:** config, HTTP server and middleware, error shape, metrics, JWKS, signing-key
management, token issuance, device login (AUTH-4), refresh rotation and family
revocation (AUTH-5), the tokens-only login body (AUTH-8, D2), the AUTH-1 schema and its
AUTH-5 indexes.

**Out (do not assume it exists):** automatic key rotation (`auth key` is by hand), JWKS rebuild on
`LISTEN/NOTIFY` (a rebuild is the minute's timer or `SIGHUP`), multi-key signing, rate limiting (Gateway does that), and the shared
`platform` module (COM-13 — this service deliberately has no imports outside its own
directory, because Jenkins checks out `services/auth` alone).

## Retention

Every table that holds data about a player, and how long it is kept (design/41). The reaper
(`serve` every `AUTH_REAPER_INTERVAL`, or `auth reap`) enforces the timed ones under a
Postgres advisory lock, so several copies never sweep at once, deleting in batches of 5000.

| Table | What | Kept | Export / erase |
| --- | --- | --- | --- |
| `account` | The random account id and when it was created. | Life of the account. | Exported; deleted on erase. |
| `identity_binding` | Each way to sign in: method, provider id (a keyed hash for a device), when linked and last used, a short display hint. | Life of the account (or until unlinked). | Exported without the external id; deleted on erase. |
| `refresh_token` | Sessions: a hash of each refresh token, its family, expiry, revocation. | Live, then `AUTH_RETENTION_REFRESH_TOKENS` (`168h`) after revocation or expiry. | Exported as sessions without hashes; deleted on erase. |
| `auth_login_event` | Sign-in audit: time, method, outcome, keyed hashes of the address and User-Agent. | `AUTH_RETENTION_LOGIN_EVENTS` (`2160h`). | Exported without the hashes; deleted on erase, except the one erase event. |
| `create_budget` | Account-creation counts per keyed hash of an address, per hour. | `AUTH_RETENTION_CREATE_BUDGET` (`2h`). | Not linked to an account; neither exported nor erased. |
| `provider_credential_seen` | SHA-256s of single-use provider credentials (Steam tickets, Apple identity tokens; replay guard). | Until the credential's own expiry (`AUTH_STEAM_TICKET_REPLAY_WINDOW`, or an Apple token's expiry). | Not linked to an account. |
| `erased_account` | A keyed hash of each erased account id and when. | Kept: it names nobody, and it is the record of the erasure. | Written by erase. |
