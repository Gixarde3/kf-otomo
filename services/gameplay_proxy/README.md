# Gameplay Proxy

The public UDP entry point for game traffic. Players send a one-datagram join
handshake carrying their Allocator-minted join ticket; the proxy verifies it, looks up
the game server named by the ticket's `srv` claim, and forwards that client's traffic
to the server. Game servers stay private on the Docker network and publish no public
ports. Protocol: `design/14-launch-handoff.md` §8; ticket: §5.

It has two listeners:

| Port | Purpose |
|---|---|
| `27000/udp` | The public listener. Handshake plus forwarded game traffic. |
| `9090` | `/healthz`, `/readyz`, `/metrics`. Never exposed publicly. |

## What it does

1. **Handshake.** A client sends one datagram from the local port it will later bind
   for ENet: `OTJ1` (4 bytes), the ticket length as a big-endian `uint16`, then the
   ticket bytes. Anything shorter, longer, with the wrong magic or with a length that
   does not match the bytes present is not a handshake.
2. **Verify.** The ticket is an Ed25519 JWT signed by the Allocator. The proxy checks
   the header `kid` against the published JWKS, `iss`, `aud`, and `exp` with 5 s
   leeway, and requires `sub`, `alloc`, `srv` and `jti`.
3. **Look up.** `srv` must name a server in the Allocator's directory.
4. **Replay guard.** Each accepted `jti` is remembered until `exp` + leeway. The same
   jti from a different client address is refused; the same address resending its own
   handshake gets `OTOK` again without opening a second session.
5. **Answer.** `OTOK`, or `OTNO` plus one reason byte: `1` invalid, `2` expired,
   `3` reused, `4` unknown server. Beyond `PROXY_MAX_SESSIONS`, a new handshake gets
   `OTNO 1` and is logged.
6. **Forward.** On `OTOK` the client address gets a session with its own upstream UDP
   socket connected to the server's `internal_addr`. Client datagrams go upstream and
   server datagrams come back from the public socket. A silent session is closed after
   `PROXY_IDLE_TIMEOUT`.
7. A datagram from an address with no session that is not a handshake is dropped
   silently, so the proxy never answers a scan.

## Server discovery

The proxy polls the Allocator every `PROXY_DIRECTORY_REFRESH`:

```
GET {PROXY_ALLOCATOR_URL}/internal/servers
Authorization: Bearer <PROXY_ALLOCATOR_KEY_PATH contents>
```

The answer is `{"servers":[{"server_id","internal_addr","state"}]}`. The last good
snapshot is kept when a poll fails. When a ticket or host claim names a server or room
the snapshot does not know, the proxy decides on a listing fetched after that miss, so a
server that registered or a room created moments ago is found without waiting out the
poll interval. Forced refreshes are rate-limited to one per second: a handshake that
misses within a second of the last fetch (another handshake's refresh, or the poll) waits
the rest of that second for a fresh listing instead of being refused on the stale one,
and handshakes that miss together share one fetch. A handshake waits at most one second
plus one fetch; handshakes run off the read loop, so forwarding never waits.

Ticket-verification keys are fetched from `{PROXY_ALLOCATOR_URL}/.well-known/jwks.json`
at start-up and refetched when a ticket names an unknown `kid`, at most once per 10 s.

## Configuration

Every variable is read once at start-up and has a default. A configuration error prints
**every** problem at once and exits `1`. The Allocator key file is read at start-up and
a missing or malformed file fails the container.

| Variable | Default | Meaning |
|---|---|---|
| `PROXY_LISTEN_ADDR` | `:27000` | Public UDP listener. |
| `PROXY_METRICS_ADDR` | `:9090` | `/healthz`, `/readyz`, `/metrics`. Never exposed publicly. |
| `PROXY_ALLOCATOR_URL` | `http://allocator:8080` | Allocator base URL; the JWKS and directory paths are appended. |
| `PROXY_ALLOCATOR_KEY_PATH` | `/run/secrets/allocator_proxy.key` | Base64url proxy key sent as a bearer token when polling the directory. |
| `PROXY_TICKET_ISSUER` | `https://allocator.otomo.internal` | `iss` required on a ticket. |
| `PROXY_TICKET_AUDIENCE` | `otomo:gameserver` | `aud` required on a ticket. |
| `PROXY_IDLE_TIMEOUT` | `30s` | Silence in either direction after which a session is closed. |
| `PROXY_DIRECTORY_REFRESH` | `5s` | Server-directory poll period. |
| `PROXY_MAX_SESSIONS` | `2000` | Live-session cap; a new handshake beyond it gets `OTNO 1`. |
| `PROXY_SHUTDOWN_TIMEOUT` | `15s` | Bound on the private HTTP listener's graceful drain. |
| `PROXY_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error`. |
| `PROXY_RELAY_ENABLED` | `false` | Relay mode for `p2p_host` rooms (below). Off, the proxy behaves exactly as before and leaves rooms out of its directory. |
| `PROXY_RELAY_ID` | `default` | This relay's name in the Allocator's `relay_status`. With `PROXY_ID` it is `PROXY_ID`, and a different explicit value is a configuration error. |
| `PROXY_REGION` | empty | Refuse claims whose `region` differs, for dedicated servers and rooms alike (`OTNO 1`); empty skips the check, and so does a claim with no `region`. Set it to the Allocator's `ALLOCATOR_REGION` (`deploy/compose.yaml` does). Read whether relay mode is on or not. With `PROXY_ID` it is also the region this proxy registers in (`default` when empty). |
| `PROXY_ID` | empty | Register with the Allocator's proxy registry under this id (below). Empty: do not register, accept only tickets that name no proxy, exactly as before. |
| `PROXY_PUBLIC_ADDRESS` | — | Required with `PROXY_ID`: the host or IP players dial to reach this proxy. |
| `PROXY_PUBLIC_PORT` | the port of `PROXY_LISTEN_ADDR` | The UDP port players dial (the published host port). |
| `PROXY_ACCEPT_UNBOUND_TICKETS` | `true` | **Deprecated.** With `PROXY_ID`, also accept tickets that name no proxy. Turn it off once every Allocator binds placements; must stay on without `PROXY_ID`. |
| `PROXY_REGISTER_INTERVAL` | `5s` | Registry heartbeat period; keep it well inside `ALLOCATOR_HEARTBEAT_TIMEOUT`. |
| `PROXY_MAX_ROOMS` | `25` | Rooms this relay carries; reported to the Allocator as its capacity. Start at 10 on production. |
| `PROXY_RELAY_CLIENT_PPS` / `_CLIENT_BPS` | `120` / `49152` | Per client leg into the relay, burst 2×. |
| `PROXY_RELAY_HOST_PPS_PER_SLOT` / `_HOST_BPS_PER_SLOT` | `120` / `65536` | Host leg, multiplied by the room's slots. |
| `PROXY_RELAY_ROOM_PPS` / `_ROOM_BPS` | `1000` / `524288` | Whole room, both directions. |
| `PROXY_RELAY_MAX_DATAGRAM` | `1410` | Largest host-leg datagram, header included (client legs: 1400). |
| `PROXY_RELAY_HOST_IDLE` | `10s` | Host silence before the room enters grace. |
| `PROXY_RELAY_GRACE` | `30s` | Resume window; then the room ends `host_lost`. |
| `PROXY_RELAY_ATTACH_TIMEOUT` | `90s` | Forget a room nobody hosted (the Allocator expires it at 60 s anyway). |
| `PROXY_RELAY_HEARTBEAT` | `5s` | Report period to the Allocator. |
| `PROXY_PROBE_PER_IP` / `PROXY_PROBE_TOTAL` | `20` / `2000` | `OTP1` answers per second per source IP and in all. |
| `PROXY_LATENCY_PROBE_PER_IP` / `PROXY_LATENCY_PROBE_TOTAL` | `10` / `2000` | `OTL1` latency-probe answers per second per source IP and in all. Every proxy answers them, relay mode or not (`docs/reference/protocol/latency-probes.md`). |

The ticket leeway (5 s) and the unknown-kid JWKS refresh floor (10 s) are fixed by the
contract rather than configured, so a proxy and an Allocator cannot be tuned out of
agreement.

## Several proxies

Design 39 §3. Run each proxy with its own `PROXY_ID`, `PROXY_PUBLIC_ADDRESS` and published
port; no UDP load balancer is needed in front of them. Each one reports itself every
`PROXY_REGISTER_INTERVAL` (`POST {PROXY_ALLOCATOR_URL}/internal/proxies/heartbeat` with the
proxy key: id, region, public address and port, `PROXY_MAX_SESSIONS`, live sessions, relay
mode, and `draining: true` on shutdown). The Allocator binds every new placement of the
region to the least loaded healthy proxy and names it in the descriptor's `endpoint` and in
every ticket's `prx` claim.

| Ticket | Proxy without `PROXY_ID` | Proxy with `PROXY_ID` |
|---|---|---|
| no `prx` | accepted (as before) | accepted while `PROXY_ACCEPT_UNBOUND_TICKETS` is on, and counted in `gameplay_proxy_unbound_tickets_total`; otherwise `OTNO 1` |
| `prx` = this proxy | `OTNO 1` | accepted |
| `prx` = another proxy | `OTNO 1` | `OTNO 1` |

Refusals are counted as `wrong_proxy`. Because a bound ticket is accepted by one proxy
only, that proxy's in-memory jti guard is the ticket's whole replay guard. Peer-hosted rooms
follow the same rule: the host's and clients' claims name the proxy the room is bound to,
so the room lives there.

The deprecation: tickets without `prx` keep working for at least one minor release and
90 days after this one. In a fleet, each proxy that accepts them keeps its own replay guard,
so an unbound ticket could be used once per such proxy; that is why the option goes away.

## Metrics

`/metrics` carries the Go and process collectors, `gameplay_proxy_build_info`, and the
domain instruments below. Every label combination is pre-initialised to `0`, so a
series exists before the first event.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `gameplay_proxy_handshakes_total` | counter | `result` | Answered handshakes: `ok`, `invalid`, `expired`, `reused`, `unknown_server`, `full`, `wrong_proxy`. |
| `gameplay_proxy_sessions` | gauge | — | Live client sessions. |
| `gameplay_proxy_packets_total` | counter | `direction` | Forwarded datagrams: `to_server`, `to_client`. |
| `gameplay_proxy_bytes_total` | counter | `direction` | Forwarded payload bytes: `to_server`, `to_client`. |
| `gameplay_proxy_directory_servers` | gauge | — | Servers in the last good directory snapshot. |
| `gameplay_proxy_directory_refresh_total` | counter | `result` | Directory polls: `ok`, `error`. |
| `gameplay_proxy_relay_rooms` / `_relay_legs` | gauge | — | Rooms with relay state; live host and client legs (relay mode only). |
| `gameplay_proxy_relay_packets_total` / `_relay_bytes_total` | counter | `direction` | Relayed datagrams and payload bytes: `to_host`, `to_client`. |
| `gameplay_proxy_relay_dropped_total` | counter | `reason` | `oversize`, `bad_token`, `short`, `no_slot`, `unknown_type`, `host_absent`, `client_budget`, `host_budget`, `room_budget`, `closed`, `write_error`. |
| `gameplay_proxy_relay_handshakes_total` | counter | `kind`, `result` | `host`/`client`/`probe` × `ok`, `invalid`, `expired`, `reused`, `unknown_server`, `room_full`, `host_not_ready`, `bad_proof`, `busy`, `limited`. |
| `gameplay_proxy_relay_reports_total` | counter | `kind`, `result` | Reports to the Allocator: `heartbeat`/`ended`/`events` × `ok`, `retry`, `dropped`. |
| `gameplay_proxy_relay_rooms_closed_total` | counter | `reason` | `ended`, `host_lost`, `gone` (the Allocator ended it), `unattached`. |
| `gameplay_proxy_unbound_tickets_total` | counter | — | Tickets without `prx` accepted by a proxy with `PROXY_ID` (the deprecated path). |
| `gameplay_proxy_registrations_total` | counter | `result` | Registry heartbeats: `ok`, `error`. |

`/readyz` answers `200` only once the JWKS and the server directory have each loaded at
least once; `/healthz` is liveness only and touches no dependency.

Logs are JSON on stdout. A handshake failure logs the reason, `srv` and the client
address; the ticket and the service key are never logged.

## Secrets it mounts

Read-only files under `/run/secrets`, generated by
`deploy/scripts/generate-secrets.sh`:

- `allocator_proxy.key` — `PROXY_ALLOCATOR_KEY_PATH`, the base64url key the proxy
  presents to the Allocator's `/internal/servers`.

Key material is never logged and never appears in an error message; a load failure
names the file and the role only.

## Tests

```sh
go test -count=1 ./...
```

The relay tests in `internal/relaybot` start an in-process relay, a fake Allocator and host
and client bots on `127.0.0.1` (about 20 s). The tests need no network, no Allocator and no secrets: the fake Allocator is an
`httptest` server, the game server is a UDP echo server, and everything binds
`127.0.0.1`. They cover the handshake codec, the verifier (including JWKS refetch and
its rate limit), the replay guard, configuration, and end-to-end handshake, forwarding,
refusals, replay, idle expiry and directory refresh.

## Relay mode (peer-hosted rooms)

Design 31, behind `PROXY_RELAY_ENABLED`. One player's client hosts the match; the proxy
relays between it and up to seven clients on the same public port, so no player ever learns
another's address. The byte-exact protocol is
[`docs/p2p-wire-contract.md`](../../docs/p2p-wire-contract.md).

- **Host leg:** `OTH1` (claim with `role: host`, `sub` = the room's host, `cnf.jkt` = the
  thumbprint of the 32-byte key that follows) → `OTCH` nonce → `OTHP` Ed25519 signature over
  `"OTHP" ‖ nonce ‖ room` → `OTHK` 64-bit leg token and slot count. Host datagrams are accepted
  only from the leg's address with the leg's token. A second host is `OTNO 6` unless it proves
  the room's key (a resume).
- **Client legs:** the unchanged `OTJ1`. `OTNO 5` while the host is not attached (the claim is
  not consumed, so the client retries it), `OTNO 6` when the room is full or closed. A client
  datagram reaches the host as `DATA(slot, …)`; the host's `DATA(slot, …)` reaches that client
  with the 10-byte header stripped. `JOIN` (16-byte player id from the verified claim),
  `LEAVE`, `KEEPALIVE`, `KICK` and `END` complete the framing.
- **Never:** parse, rewrite, log or queue a payload; tell a host a client's address or the
  reverse; let a host address a slot with no leg. Over-budget datagrams are dropped and
  counted.
- **Failure:** a host silent for `PROXY_RELAY_HOST_IDLE` puts the room in grace (clients
  kept, new clients `OTNO 5`); the host resumes with a fresh claim for the same key, from any
  address, and every live slot's `JOIN` is re-sent. Grace expiry, or `END` with a non-zero
  reason, ends the room `host_lost`; `END(0)` ends it `ended`.
- **Reporting** (`internal/report`): every `PROXY_RELAY_HEARTBEAT` one batched
  `POST /internal/rooms/heartbeat` (rooms, `players_connected`, `max_rooms`, `rooms_free`),
  whose answer lists rooms the Allocator ended; `POST /internal/rooms/{room}/ended` retried
  with backoff for up to 10 minutes; presence events (`host_ready`, `joined`, `left` with byte
  counts, `host_lost`, `host_resumed`) best-effort. Every queue is bounded.
- **`OTP1`** connectivity probe: exactly 64 bytes in, 12 out, rate-limited.

Bots and soak: `go run ./cmd/relaybot -rooms 25 -players 4 -duration 60s` runs bots against an
in-process relay; `-proxy` targets an external one. Numbers: `docs/p2p-capacity.md`.
