# Serving the edge behind a TLS-terminating front

How to run otomo's public edge on a host that cannot publish 80/443: a managed
front terminates TLS and proxies plain HTTP to the `edge-proxy` service, which
applies the same policy as the TLS edge and forwards the real client address. This
document is one runbook per front, the trust rule that makes the client address
survivable, and the list of things a front cannot do.

Read `services/edge/README.md` first for what the edge serves in either mode.

## Prerequisites

- [ ] The host cannot own 80/443. If it can, use the TLS edge (`COMPOSE_PROFILES=edge`);
      this mode exists for double NAT, an ISP that blocks the ports, a host whose
      80/443 belong to another service, or no router access at all.
- [ ] `OTOMO_PUBLIC_HOST` in `deploy/.env` is the **public** name the front serves,
      not the host's LAN name. The Allocator hands it to clients and the edge logs it.
- [ ] The stack is up (`deploy/scripts/up.sh`) and the gateway answers on
      `otomo-edge`; in this mode `up.sh`'s readiness polls are unchanged, because
      they poll the gateway and not the edge.
- [ ] You have a certificate at the front, not on this host. Nothing here needs
      `/etc/letsencrypt`, and no ACME path exists to serve a challenge from.

## Choose a front

| Front | Carries | Terminates TLS | Inbound ports | Client address header | Cost |
|---|---|---|---|---|---|
| Cloudflare Tunnel (`cloudflared`) | HTTP(S) only | Cloudflare | none | `CF-Connecting-IP` | free plan is enough |
| Tailscale Funnel | HTTP(S) only | Tailscale | none | `X-Forwarded-For` | free; public name is `*.ts.net` |
| Direct publish (`edge`) | HTTP(S) **and UDP** | this host | 80, 443 | — | — |

Neither managed front carries UDP. The player plane is UDP and needs its own path
either way; see "What a front cannot do".

## What the edge does in this mode

`EDGE_LISTEN_MODE=behind-proxy` renders a plain-HTTP vhost on `EDGE_HTTP_PORT`
(8080). It keeps every policy line of the TLS vhost - HSTS for this host only,
`Cookie` stripping in both directions, `nosniff`, the referrer policy, the same
routes, the same timeouts, `client_max_body_size 1m` - and always sends
`X-Forwarded-Proto: https`, because the browser's connection was HTTPS even though
its last hop was not.

The client address is the part that needs care. The edge forwards
`X-Forwarded-For: <one address>`, and the gateway believes that header from
`172.31.250.2` (`edge`) and `172.31.250.3` (`edge-proxy`) only
(`GATEWAY_TRUSTED_PROXIES`). Rate-limit buckets and auth's account-creation quota
are keyed on that address, so it must be the client's and not something the client
chose:

| Peer of the connection is | Claimed address comes from | Result |
|---|---|---|
| inside `EDGE_TRUSTED_FRONTS` | `CF-Connecting-IP`, else the leftmost `X-Forwarded-For` entry | forwarded as the client |
| outside `EDGE_TRUSTED_FRONTS` | ignored entirely | the peer's own address is forwarded |
| inside, but claims nothing | — | the peer's own address is forwarded |

The check is `geo`/`map` in `services/edge/templates/behind-proxy.conf`; the
rendered `include` lives at `/etc/otomo-edge/fronts.geo`. `EDGE_TRUSTED_FRONTS` is
a comma-separated CIDR list and defaults to the whole public tier,
`172.31.250.0/28`, which covers both fronts below. Narrow it to the one address
your front dials from where you know it: a peer that is not a front is a client,
and anything on that subnet is being trusted as one.

`ci/scripts/edge-checks.sh` runs both halves of that table against a live
container, with a negative control that removes the check and must then forward
the forged address.

## Cloudflare Tunnel

One container (`cloudflared`) dials out to Cloudflare, so no port is opened in
either direction. It runs in `compose.yaml` under the `tunnel` profile.

1. **Zone active.** The domain's nameservers point at Cloudflare. Nothing below
   works otherwise.
2. **SSL/TLS mode Full** (not Flexible): Cloudflare terminates TLS and dials the
   tunnel; Flexible would make Cloudflare speak plain HTTP to the internet on your
   behalf and cannot set `X-Forwarded-Proto: https` honestly. Leave *Always Use
   HTTPS* off until the tunnel has answered once, then turn it on.
3. **Create the tunnel.** Zero Trust > Networks > Tunnels > Create a tunnel >
   Cloudflared. Name it for the host.
4. **Ingress.** Public hostname = `OTOMO_PUBLIC_HOST`; service type **HTTP**;
   URL `edge-proxy:8080`. That is the compose service name on `otomo-edge`, so the
   connector reaches it without publishing anything.
5. **Token into `deploy/.env`**, never into the repository or a shell history:
   ```sh
   # paste when prompted; the token is not echoed and the file stays 0600
   read -rs TOKEN && printf 'CLOUDFLARE_TUNNEL_TOKEN=%s\n' "$TOKEN" >> deploy/.env && unset TOKEN
   chmod 0600 deploy/.env
   ```
   An empty token stops the tunnel profile with a message naming this file
   (`cloudflared-token-check`), rather than letting the connector crash-loop.
6. **Select the profile.** In `deploy/.env`: `COMPOSE_PROFILES=economy,chat,matchmaker,allocator,tunnel`. Never
   `edge,tunnel`: both answer the same public name, and the TLS edge would publish
   80/443 on a host that cannot use them. `check-compose.sh` fails on both.
7. **Cache bypass for the API hostname.** Cloudflare caches GETs by default, and a
   cached `/api/player/*` response is a stale session answer. Cache Rule: *bypass
   cache* for `OTOMO_PUBLIC_HOST`.
8. **Bot Fight Mode off** for that hostname. Game clients are not browsers and get
   challenged otherwise.
9. **No Access policy** on the player hostname. A Zero Trust Access application
   would put an interactive login in front of the player API. Admin surfaces get
   their own hostname behind a policy; they are not served by this edge.
10. **Start it and verify** (`docker compose --env-file .env -f compose.yaml up -d`),
    then run the checks under "Verifying a front".

## Tailscale Funnel

No container: `tailscaled` runs on the host and proxies to the container. Funnel
publishes HTTPS only on ports 443, 8443 and 10000, on the tailnet's `*.ts.net`
name, and must be allowed for the tailnet in the Tailscale admin console.

1. **Start the edge** with `tunnel` in `COMPOSE_PROFILES` in `deploy/.env` and
   `docker compose --env-file .env -f compose.yaml up -d edge-proxy`. Do not start
   `cloudflared` as well; a host runs one front.
2. **Give Funnel a way in.** Two shapes, both without opening a public port:
   - *Linux host:* `tailscaled` reaches the container's address on the bridge
     directly - `tailscale serve --bg --https=443 http://172.31.250.3:8080`,
   - *any host that cannot route to the container address:* publish the port on
     loopback only, with an override file
     (`docker compose -f compose.yaml -f compose.loopback.yaml up -d edge-proxy`,
     where the override adds `ports: ["127.0.0.1:8080:8080"]` to `edge-proxy`), then
     `tailscale serve --bg --https=443 http://127.0.0.1:8080`.
     Loopback, never `0.0.0.0`: a published port would let a client reach the edge
     without the front.
3. **`EDGE_TRUSTED_FRONTS` must contain the address the connection arrives from**,
   which is `tailscaled`'s, not the client's. Find it, do not guess: request the
   host once and read the edge's log line for the request
   (`docker compose logs edge-proxy | tail`); `remote_addr` there is the peer.
   - container address (`172.31.250.3`): the peer is the network's gateway,
     `172.31.250.1`, which the default `/28` already covers;
   - loopback publish: the peer is usually the gateway address too, but if the log
     shows `127.0.0.1`, set
     `EDGE_TRUSTED_FRONTS=127.0.0.1/32` for that host.
   Set it in the `edge-proxy` service's environment (or a compose override), then
   recreate the container: `docker compose up -d --force-recreate edge-proxy`.
4. **Verify** as below, remembering the public name is `<tailnet>.ts.net`: set
   `OTOMO_PUBLIC_HOST` to it, because that is what players resolve and what the
   Allocator hands out.

`tailscale funnel reset` removes the mapping; `tailscale serve status` shows what is
claimed.

## Verifying a front

Through the **public name**, not through the container:

```sh
curl -s -o /dev/null -w '%{http_code}\n' "https://$OTOMO_PUBLIC_HOST/api/player/session/me"   # 401
curl -s -o /dev/null -w '%{http_code}\n' "https://$OTOMO_PUBLIC_HOST/docs/"                   # 200
curl -sI "https://$OTOMO_PUBLIC_HOST/docs/" | grep -i strict-transport-security               # max-age=31536000
```

- `401 missing_token` is the pass for the first: the gateway is reachable and the
  request arrived, and it is the gateway's own guard answering.
- The client address is right when a **real** request from a player's network
  appears in the gateway's log as that player's address, not as the front's or as
  `172.31.250.*`. One request per network is enough.
- `docker compose logs edge-proxy` shows `edge-render: behind-proxy mode on :8080
  for <name>, trusting N front address range(s)` at start. A `N` of 0 or a failure
  to start means `EDGE_TRUSTED_FRONTS` is wrong, and the container says which.

## What a front cannot do

- **No UDP.** Cloudflare Tunnel exposes no public UDP below Spectrum (Enterprise,
  paid add-on), and Tailscale Funnel is TCP/HTTP only. The player plane is UDP
  (`gameplay-proxy`, `${GAMEPLAY_PROXY_PORT:-27000}:27000/udp`) and needs its own
  path: a forwarded high UDP port, a relay, or the proxy on a public host. Do not
  let anything derive the UDP endpoint from `OTOMO_PUBLIC_HOST` - a tunnel name
  resolves to the front, which carries no UDP. A match that never connects while
  every HTTP request works is this, every time.
- **Cloudflare caches proxied objects only up to 512 MB**, and the free plan caps
  **proxied uploads at 100 MB**. Large patch blobs do not belong behind the tunnel;
  the API hostname bypasses cache anyway (step 7), so caching is not a reason to
  send them through it.
- **The API hostname must bypass caching and bot challenges.** Both are on by
  default for a proxied hostname, and both break non-browser clients: stale GETs
  and interactive challenges. Steps 7 and 8 are not optional.
- **Cloudflare's terms restrict non-HTML content** served through the tunnel. A
  patch CDN is not what a tunnel is for.
- **The front is another hop.** A long-poll and a patch download both traverse two
  networks now; the edge's timeouts (`/api/player/` 60 s, `/patch/` 300 s) are
  unchanged and are usually the smaller half of it. When a client times out and
  the gateway has no matching log line, the front's own limits are the place to
  look.

## When it goes wrong

| Symptom | Cause | Fix |
|---|---|---|
| 502 from the front | `edge-proxy` is not up, or the ingress names the wrong service/port | `docker compose ps edge-proxy`; ingress service must be HTTP `edge-proxy:8080` |
| Every request is 503 | the container is in bootstrap mode, i.e. it is not in behind-proxy mode | `EDGE_LISTEN_MODE` is not set on `edge-proxy`; check `docker compose config` |
| Every player shares one rate-limit bucket | the gateway does not trust `172.31.250.3`, or the edge does not trust the front's address | `GATEWAY_TRUSTED_PROXIES` and `EDGE_TRUSTED_FRONTS`; request once and read both logs |
| A player reports someone else's address, or a forged one | `EDGE_TRUSTED_FRONTS` is wider than the front | narrow it to the front's own address |
| `cloudflared` exits immediately | empty `CLOUDFLARE_TUNNEL_TOKEN`, or a revoked tunnel | the check container prints which; re-copy the token from the dashboard |
| Browser redirect loop | Cloudflare SSL/TLS mode is Flexible | set it to Full |
| `Edge: ...` refuses to start with `EDGE_TRUSTED_FRONTS is empty` | the variable was set to nothing | remove it (the default applies) or name the front's address |

## Known limit: which header the trust rule can and cannot police

`CF-Connecting-IP` is believed first, because Cloudflare owns that header and
overwrites whatever the client sent. Tailscale Funnel does not own it: it appends
to `X-Forwarded-For` and passes other request headers through. On a Funnel-fronted
host, a client that sends its own `CF-Connecting-IP` therefore gets that value
believed - the peer is the Funnel, which is a trusted front by design.

If that matters for a deployment, do not front the edge with Funnel: use Cloudflare
Tunnel (which overwrites the header), or accept that clients on that host can name
their own rate-limit bucket. Everything the trust list does protect - a client that
reaches the container directly - is protected in both cases, and is what
`ci/scripts/edge-checks.sh` asserts.
