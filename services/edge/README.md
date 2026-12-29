# edge

The public edge: nginx in front of the player gateway and the wiki sites. It is
normally the TLS terminator - 443 with the host's certificate, Let's Encrypt
HTTP-01 challenges on 80 - and it is then the only container that publishes 80/443.
It has a second listen mode for hosts whose 80/443 belong to someone else.

| Path | Goes to |
|---|---|
| `/auth/`, `/patch/`, `/api/player/`, `/webhooks/` | the player gateway (`EDGE_GATEWAY_URL`) |
| `/docs/` | the technical wiki (`EDGE_DOCS_URL`), which serves itself under `/docs/` |
| everything else | the optional site (`EDGE_SITE_URL`); without one, `/` redirects to `/docs/` |
| `http://…/.well-known/acme-challenge/` | the ACME webroot certbot writes into (TLS mode only) |
| any other `http://` | 301 to `https://` (TLS mode only) |

## Two listen modes

| `EDGE_LISTEN_MODE` | Binds | Certificate | Client address |
|---|---|---|---|
| `tls` (default) | 80 and 443 | required; certbot's, mounted read-only | the connection's peer |
| `behind-proxy` | `EDGE_HTTP_PORT` (8080) only | none | the front's header, believed only from `EDGE_TRUSTED_FRONTS` |

`behind-proxy` exists for a **TLS-terminating front**: a Cloudflare Tunnel or a
Tailscale Funnel terminates TLS and proxies plain HTTP to this container, so the
host needs no certificate and publishes no port. Every policy of the TLS vhost
holds in both modes - HSTS, cookie stripping, nosniff, the referrer policy, the
routes and the timeouts - and only the source of the client address differs.

**The client address is a trust boundary.** In `behind-proxy` the edge reads
`CF-Connecting-IP` (Cloudflare sets it) or the leftmost `X-Forwarded-For` entry
(Tailscale Funnel), and forwards it as `X-Forwarded-For` - but only when the
connection's peer is inside `EDGE_TRUSTED_FRONTS`. Any other peer reached this
container directly and its header is discarded: the gateway's rate-limit buckets
and auth's account-creation quota are keyed on that address, so a client must not
be able to choose it. The check is nginx `geo`/`map` in
`templates/behind-proxy.conf`; `edge-render` only turns the CIDR list into
`/etc/otomo-edge/fronts.geo`.

In `behind-proxy` mode the access log's `remote_addr` is the **front's** address,
because that is the connection's peer. The client's address is what the edge
forwards, and the gateway's log is where it appears.

**Certificates are never requested by this container.** The host's certbot issues and
renews them (`deploy/edge/`), and its deploy hook runs `edge-reload` inside the container.
Until a certificate exists, the edge runs in **bootstrap mode**: port 80 answers ACME
challenges and every other request gets 503. Player traffic is never served over plain
HTTP. `behind-proxy` mode renders neither: there is no certificate to wait for and no
ACME path, because the front owns TLS.

**No cookies cross the edge**, in either direction. `Cookie` is removed from every
proxied request and `Set-Cookie` from every response. HSTS covers this host only;
there's no `includeSubDomains` or `preload`, because the parent domain is shared.

| Env | Default | |
|---|---|---|
| `EDGE_SERVER_NAME` | required | the certificate name, e.g. `play.example.com`; the vhost's `server_name` in either mode |
| `EDGE_GATEWAY_URL` | `http://gateway:8080` | player gateway |
| `EDGE_DOCS_URL` | `http://wiki-docs:8080` | technical wiki |
| `EDGE_SITE_URL` | empty | optional site served at `/` (e.g. a game's wiki) |
| `EDGE_LISTEN_MODE` | `tls` | `tls` or `behind-proxy` |
| `EDGE_HTTP_PORT` | `8080` | the plain-HTTP listener in `behind-proxy` mode |
| `EDGE_TRUSTED_FRONTS` | `172.31.250.0/28` | comma-separated CIDRs whose client-address header is believed |

Mounts: `/etc/letsencrypt` (read-only) and the ACME webroot at `/var/www/acme` (read-only).
Neither is needed in `behind-proxy` mode.

Operator runbooks for both fronts, including what a front cannot carry, are in
[`deploy/docs/EDGE-FRONTS.md`](../../deploy/docs/EDGE-FRONTS.md).
