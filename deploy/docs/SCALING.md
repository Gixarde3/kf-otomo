# Running the player gateway as several copies

The player gateway (`gateway` in `deploy/compose.yaml`) holds no state that another copy
needs, so it can run as several containers on one host behind the edge. This page is how,
and what to check. The reasoning, and the state of every other service, is in
`design/38-replica-audit.md`.

## What makes it possible

Nothing in the composition pins the gateway to one container:

- **No fixed address.** The edges (`edge`, `edge-proxy`) reach `gateway:8080` by name over
  `otomo-edge`, and nginx re-resolves the name every 10 seconds, so it spreads requests over
  every copy and notices a new or stopped one within that time.
- **Auth trusts a range, not an address.** Auth believes the client address a gateway puts in
  `X-Forwarded-For` (for the account-creation quota and the login audit) only from
  `AUTH_TRUSTED_PROXIES`. That is `172.31.252.128/25`, the dynamic range of `otomo-gateway`, a
  network that only `gateway` and `auth` join (`internal: true`, so it carries nothing else).
  Every gateway copy gets an address in that range, and nothing else can:
  - no other service is on the network, and `deploy/scripts/check-compose.sh` fails if one is
    added;
  - the host's end of the bridge (`172.31.252.1`) is outside the trusted range, so a process
    on the host cannot name a client either;
  - the gateway reaches auth as `auth-via-gateway`, an alias that exists on `otomo-gateway`
    only, so its requests always leave from its address there. Plain `auth` could resolve to
    auth's `otomo-net` address, where the gateway is not trusted and every player would
    share one creation budget; the check also fails on that.
- **The host port is the only obstacle.** `gateway` publishes
  `${GATEWAY_BIND_ADDR:-127.0.0.1}:${GATEWAY_PORT:-8080}`, and a host port can belong to one
  container only. The edge does not use it. `deploy/compose.gateway-scale.yaml` removes it and
  changes nothing else.

A host that changes nothing runs one copy with the port, exactly as before.

## Before you scale

- [ ] **Share the rate limits.** Each copy keeps its own per-IP buckets unless
      `GATEWAY_VALKEY_URL` is set (`design/38-replica-audit.md` §4). Without it every limit,
      the login bucket included, is multiplied by the number of copies.
- [ ] **Nothing on the host needs `127.0.0.1:${GATEWAY_PORT}`.** `smoke-player-login.sh` does;
      run it on a one-copy stack. `smoke-release.sh` goes through the public base URL by
      default, which still works. A host with no edge in front of the gateway cannot scale it
      this way at all: its players reach the gateway through that port.
- [ ] **Room on `otomo-edge`.** Its dynamic range is `172.31.250.8/29`, seven addresses, and
      `wiki-docs` and `wiki-site` take two of them, so at most **five** gateway copies fit.
      More needs a larger `otomo-edge` subnet, which recreates the network and every container
      on it.
- [ ] Docker Compose 2.24 or later (the override uses `!reset`).

## Scale

From `deploy/`, after a normal `deploy/scripts/up.sh` (which renders `.rendered/profile.env`
for the selected profile):

```sh
dc="docker compose --env-file .env --env-file .rendered/profile.env -f compose.yaml -f compose.gateway-scale.yaml"
$dc up -d --scale gateway=3
```

Compose recreates the one gateway without its port and starts two more. Expect a few seconds
of 502s while the first copy is recreated, as with any gateway restart; the edge picks up the
new copies within 10 seconds.

Check:

```sh
$dc ps gateway                                              # three containers, no published port
$dc logs --since 2m gateway | cut -d'|' -f1 | sort | uniq -c  # every copy is serving requests
docker network inspect otomo-gateway \
  --format '{{range .Containers}}{{.Name}} {{.IPv4Address}}{{"\n"}}{{end}}'
```

The last command must list `auth` and the three gateway containers and nothing else, each with
an address in `172.31.252.128/25`. Auth keeps client addresses only as keyed hashes, so the
trust itself is checked statically: `OTOMO_PROFILE=<profile> deploy/scripts/check-compose.sh`
fails if anything else joins the network, if the trusted range and the network's range differ,
or if the gateway reaches auth by a name other than `auth-via-gateway`.

## Back to one copy

`deploy/scripts/up.sh` (or any `compose up` without the override) returns the gateway to one
container with its host port. A later `up.sh` does this too, so a host that keeps several
copies runs the scale command again after every `up.sh` or release.
