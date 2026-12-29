# Fleet

The regions service: both ends of the link between a control plane and its regions. Design:
`design/40-regions-and-topology.md`; operator guide: `docs/guide/add-a-region.md`.

It is **optional**. A single-region install runs none of it and changes in no way: with no fleet
service and no agent, everything is local, as it always was.

## Two sides, one binary

| Command | Runs on | Does |
|---|---|---|
| `serve` (default) | the control plane (compose profile `fleet`) | the fleet CA, the staff API (`/api/admin/fleet`, through gateway_dev) and the mutual-TLS link listener regions connect out to |
| `migrate` | the control plane | applies the embedded schema |
| `genca` | the control plane, once | writes `ca.key` (0600, PKCS#8) and `ca.crt` into `-dir`; refuses to overwrite |
| `agent` | a region host (`deploy/region/compose.yaml`) | enrols once with a one-time token, then heartbeats, renews its certificate and keeps the player key set |
| `enroll` | a region host | the enrolment alone, then exits |
| `federate` | a member control plane (console federation) | enrols with a console's fleet CA with a one-time federation token and writes its federation listener's key and certificate |
| `hop-ca`, `hop-cert` | the core host of a split stack | the hop's own CA (not the fleet CA), and one host's hop key and certificate |
| `hop` | each host of a split stack (`deploy/multihost`) | carries HTTP calls between the hosts over mutual TLS (see "The hop") |

## The link

Regions dial out to `FLEET_LINK_ADDR` (`:7443`, published on the control plane host). Nothing
dials a region. Four routes, JSON over TLS 1.3:

| Route | Client certificate | Does |
|---|---|---|
| `POST /v1/enroll` | none | token + CSR in; certificate + CA bundle out; the token is spent |
| `POST /v1/renew` | required | CSR for the same node in; a fresh certificate out |
| `POST /v1/heartbeat` | required | version, health, capacity in; server time, renewal time, CA bundle out |
| `GET /v1/player-jwks` | required | the player verification keys (public keys only) for a regional gateway |
| `POST /v1/relay/poll` | required | held up to 10 s: the control plane's calls waiting for this region's Allocator |
| `POST /v1/relay/respond` | required | the Allocator's answer to one of those calls (only the region that took it may answer) |
| `POST /v1/relay/callback` | required | one call from the region's Allocator to the control plane's Matchmaker or Session, answered inline |

Every presented certificate is looked up by serial at the handshake **and** on every request, so
removing a region or revoking a node takes effect at once, also on a connection that was already
open. Certificates last 7 days (`FLEET_CERT_LIFETIME`) and are renewed at two thirds of their life;
each is valid from 5 minutes before it was signed, the clock-skew allowance.

## The relay

A region opens no inbound port, so the control plane reaches its Allocator through the link
(design/43 §6). On the control plane's internal listener (`FLEET_LISTEN_ADDR`, never forwarded by
a gateway):

| Route | Does |
|---|---|
| `GET /internal/regions` | every active region but the local one: `online` (a heartbeat within `FLEET_HEARTBEAT_STALE`), `relay` (its agent is polling), the pool counts and the registered proxies, least loaded first |
| `ANY /internal/regions/{region}/allocator/{route}` | one call to that region's Allocator: queued for the region's agent, made by it, answered back. `503 region_unreachable` when no agent took it (it was not made), `504 region_timeout` when the answer did not come back in time, `403 not_relayed` for a route off the allow-list |

The allow-list (`internal/link/relay.go`) is the Matchmaker's Allocator routes: `POST /internal/matches`,
`GET /internal/matches/{id}`, `POST /internal/matches/{id}/tickets`, `GET /internal/matches/{id}/host`,
`POST /internal/matches/{id}/roster`, `DELETE /internal/allocations/{id}`, `GET /internal/proxies`. The
agent checks it again before it makes a call. The other way, the agent's callback listener takes the
Allocator's `POST /internal/matchmaker/matches/{id}/ended` and `POST /internal/session/allocations/{id}/ended`
at `/relay/matchmaker/...` and `/relay/session/...` and the control plane forwards them to
`FLEET_MATCHMAKER_URL` and `FLEET_SESSION_URL` with `X-Otomo-Region` set to the certificate's region.
Every relayed call keeps the caller's own service key; the relay authenticates the region and
nothing else. The hub that matches answers to callers is in memory: run one fleet copy.

## Staff API

| Route | Role | Does |
|---|---|---|
| `GET /api/admin/fleet` | viewer | the fleet view: regions, nodes, versions, health, capacity, last heartbeat, warnings |
| `POST /api/admin/fleet/regions` | admin | add a region `{id, label}` |
| `POST /api/admin/fleet/regions/{region}/tokens` | admin | mint a one-time enrolment token `{ttl}` (default 24h, at most 7 days) |
| `DELETE /api/admin/fleet/regions/{region}` | admin | remove the region: its certificates and unused tokens are refused from then on |
| `POST /api/admin/fleet/regions/{region}/nodes/{node}/revoke` | admin | revoke one node; a new token re-admits it |

A service-account token is refused on every route.

## Configuration (serve)

| Variable | Default | Meaning |
|---|---|---|
| `FLEET_DATABASE_URL` | required | `postgres://fleet_rw:...@postgres:5432/fleet` |
| `FLEET_JURISDICTION` | `default` | this control plane's jurisdiction id |
| `FLEET_JURISDICTION_LABEL` | the id | shown in the console |
| `FLEET_LOCAL_REGION` | `default` | the region the control plane's own stack serves (`ALLOCATOR_REGION`) |
| `FLEET_LINK_HOSTS` | required | comma-separated names/addresses regions dial; the link certificate's SANs |
| `FLEET_LINK_PUBLIC_URL` | `https://<first host>:<link port>` | put in every token |
| `FLEET_LINK_ADDR` / `FLEET_LISTEN_ADDR` / `FLEET_METRICS_ADDR` | `:7443` / `:8080` / `:9090` | listeners |
| `FLEET_CA_CERT_FILE` / `FLEET_CA_KEY_FILE` | `/run/secrets/fleet/ca.crt` / `ca.key` | the CA; the key must be 0600 |
| `FLEET_CA_EXTRA_BUNDLE_FILE` | empty | a previous CA, trusted during a CA rotation |
| `FLEET_CERT_LIFETIME` | `168h` | 1h to 720h |
| `FLEET_TOKEN_TTL` / `FLEET_TOKEN_MAX_TTL` | `24h` / `168h` | |
| `FLEET_PLAYER_JWKS_FILE` | empty | Auth's exported player JWKS, served to regions |
| `FLEET_STAFF_JWKS_URL` or `FLEET_STAFF_JWKS_FILE` | required | admin-auth's key set |
| `FLEET_HEARTBEAT_STALE` / `FLEET_HEARTBEAT_OFFLINE` | `45s` / `5m` | when the view calls a node stale / offline |
| `FLEET_MATCHMAKER_URL` / `FLEET_SESSION_URL` | empty | where relayed Allocator callbacks are sent; empty refuses that callback |

## Configuration (agent)

| Variable | Default | Meaning |
|---|---|---|
| `FLEET_AGENT_TOKEN` or `FLEET_AGENT_TOKEN_FILE` | | the one-time token; needed only until enrolled |
| `FLEET_AGENT_CONTROL_URL` | the token's | `https://host:port` of the control plane's link |
| `FLEET_AGENT_NODE` | `node-1` | this host's node id |
| `FLEET_AGENT_STATE_DIR` | `/var/lib/otomo/fleet-agent` | key (0600), certificate, CA bundle, identity |
| `FLEET_AGENT_PROBES` | empty | `name=http://host:9090,...`: services whose `/readyz` and `/metrics` are reported |
| `FLEET_AGENT_JWKS_FILE` | empty | where to write the player key set for a regional gateway |
| `FLEET_AGENT_HEARTBEAT_INTERVAL` | `15s` | |
| `FLEET_AGENT_ALLOCATOR_URL` | empty | the region's Allocator; set, the agent relays the control plane's calls to it |
| `FLEET_AGENT_ALLOCATOR_KEY_FILE` | empty | `allocator_matchmaker.key`, to read the Allocator's proxies for the heartbeat |
| `FLEET_AGENT_CALLBACK_ADDR` | empty | where the agent takes the Allocator's callbacks (`ALLOCATOR_MATCHMAKER_URL=http://fleet-agent:8091/relay/matchmaker`) |

## Console federation

Design: `design/48-console-federation-and-multi-host.md`; operator guide: `docs/guide/federate-deployments.md`.
Another control plane, in its own jurisdiction, enrols with this one as a **member**: the same CA, the
same token format with the prefix `otomo-federate-1.`, the same pin check before the token is sent, and
`POST /v1/federation/enroll` on the link listener (no client certificate). The member gets a **server**
certificate for its gateway_dev's federation listener (CN `control-plane`, one DNS SAN: its jurisdiction
id); the console gets a **client** certificate (one URI SAN, `urn:otomo:federation:console:<jurisdiction>`).
Members, their tokens and certificates are in tables of their own (migration 00003).

| Route | Role | Does |
|---|---|---|
| `GET /api/admin/fleet/federation` | admin | the members, their status (pending, enrolled, removed) and certificate expiry |
| `POST /api/admin/fleet/federation/members` | admin | add a member `{id, label, url}`: its jurisdiction id and `https://host:port` of its federation listener |
| `POST /api/admin/fleet/federation/members/{member}/tokens` | admin | mint a one-time federation token `{ttl}` |
| `DELETE /api/admin/fleet/federation/members/{member}` | admin | remove the member: its certificates are refused from the next sync |

| Variable | Default | Meaning |
|---|---|---|
| `FLEET_FEDERATION_DIR` | empty | the directory kept for the console's gateway_dev: `members.json` (each member and its valid certificate serials), `ca.crt`, and the console's client key and certificate (re-issued at two thirds of their 7 days). Rewritten every 30 s and on every change. Empty: nothing is written |
| `FLEET_FEDERATION_CERT_LIFETIME` | `2160h` | a member listener certificate's validity, 24h to 8760h; a member renews by enrolling again |

## The hop

`fleet hop -config hop.json` runs on each host of a stack split over hosts (`deploy/multihost`). Services
keep calling each other by compose name; on a host where a service does not run, the hop carries its name
as a network alias and forwards the call to the other host's hop over TLS 1.3 with client certificates from
the hop CA. The serve listener binds one address (the WireGuard one), closes connections from addresses
that are no peer's before any TLS, accepts only a peer's hop certificate from that peer's addresses, and
serves only the routes configured for that peer; a forward listener accepts a name only from its configured
source networks. Headers pass unchanged. `deploy/multihost/hop/*.json.in` are the shipped configurations.

## Tests

```sh
go test -count=1 ./...
```

The store's Postgres half runs when `FLEET_TEST_DATABASE_URL` is set; everything else (the whole
enrolment protocol over loopback TLS, rotation, revocation, clock skew, the relay against stand-in
Allocators) needs nothing. `TestRelayToRealRegionAllocators` builds `services/allocator` and runs two
real Allocators, one schema each of `ALLOCATOR_TEST_DATABASE_URL`, behind their own agents; it skips
without that variable.
