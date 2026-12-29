# deploy/region: a region host

The deploy bundle for one host of a **region**: the latency-sensitive part of otomo that runs near the
players (the Allocator, the Gameplay Proxy, the game servers, an optional content cache), joined to a
control plane elsewhere. Design: `design/40-regions-and-topology.md`. Step by step:
`docs/guide/add-a-region.md`.

A single-region install does not use this directory: `deploy/compose.yaml` already runs the gameplay
services next to everything else.

| File | What it is |
|---|---|
| `compose.yaml` | The region's services. Publishes only the players' ports: the proxy's UDP port and, with the `cache` profile, the cache's TCP port. |
| `.env.example` | The region's settings; `scripts/init-region.sh` copies it to `.env`. |
| `scripts/init-region.sh` | Writes `.env`, the Allocator's keys and (with `--token-stdin`) the enrolment token. Idempotent. |
| `cache/default.conf.template` | The asset cache: a pull-through cache of content blobs, nothing else. |

The region joins its control plane through the `fleet-agent` container, which dials out to the control
plane's link (`FLEET_LINK_PORT` there, 7443 by default) with mutual TLS. Nothing on the control plane
dials the region.

Secrets live in `secrets/` and `.env`, both git-ignored. `secrets/region/enrol.token` is spent on the
first start and can be deleted after it. The agent's key and certificate are in the
`fleet-agent-state` volume: losing it means enrolling the node again with a new token.
