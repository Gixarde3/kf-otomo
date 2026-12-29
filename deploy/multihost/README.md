# One stack on two hosts

The one supported split of a stack over hosts: a **core** host with everything that holds state and
an **edge** host with everything players and staff reach. Design: `design/48-console-federation-and-multi-host.md`
§8 and §9; the operator's procedure: `docs/guide/run-on-two-hosts.md`.

| Host | Runs |
|---|---|
| core | Postgres, Valkey, Auth, admin-auth, Session, the Allocator, Ops, the Matchmaker, Chat, Economy, Config, Patch, the Dashboard, the observability stack, the optional telemetry and fleet services |
| edge | the public edge (TLS or the tunnel) and the docs sites, the player gateway, gateway_dev and the admin UI (and the MCP server), the Gameplay Proxy, the game servers |
| both | a local image registry, and the **hop** |

The hosts are joined by one WireGuard link. Every call between them goes through the hop (`fleet hop`):
services keep calling each other by their compose names, the hop container carries the names that live
on the other host as network aliases, and it carries each call to the other host's hop over mutual TLS
1.3 with certificates from a hop CA of its own. Nothing else crosses: no service publishes a port on a
WireGuard or public address, Postgres and Valkey are never reachable from the edge host, and the edge
host holds no database password, signing key or CA key.

## Files

| File | What it is |
|---|---|
| `compose.core.yaml`, `compose.edge.yaml` | layered over `../compose.yaml` on each host (`OTOMO_COMPOSE_FILES` in `.env`): each switches the other host's services off and adds the hop |
| `hop/core.json.in`, `hop/edge.json.in` | the hop's routes per host; `bundle.sh` fills in the WireGuard addresses |
| `secrets.edge.list` | the secret files the edge host receives, and nothing else |
| `hosts.example` | the two hosts: role, SSH target, WireGuard address and endpoint, checkout |
| `scripts/wireguard.sh` | keys per host (0600) and each host's `wg-quick` configuration |
| `scripts/bundle.sh` | the hop CA and certificates, the core host's in place, the edge host's bundle (`--push` copies it over SSH) |
| `scripts/up.sh` | starts this host's part (`deploy/scripts/up.sh` on the core host) |
| `scripts/release.sh` | releases one service on the host that runs it, over SSH for the edge host |
| `check.py` | static checks: every service on one host, every cross-host call through the hop, the edge host's secrets list |

## Order

1. Both hosts: the repository checked out at the same commit, Docker with Compose 2.24.4 or later,
   wireguard-tools.
2. Core host: `deploy/scripts/generate-secrets.sh`, then `cp multihost/hosts.example multihost/hosts`
   and fill it in, then `multihost/scripts/wireguard.sh`; install each `wg-otomo.conf`.
3. Core host: add `OTOMO_HOST_ROLE=core`, `OTOMO_COMPOSE_FILES=multihost/compose.core.yaml` and
   `OTOMO_WG_ADDRESS` to `deploy/.env`, build the hop image, run `multihost/scripts/bundle.sh`, then
   `multihost/scripts/up.sh`. Run `bundle.sh --push` once the stack is up (Auth has exported the player
   key set by then).
4. Edge host: `multihost/scripts/up.sh`.
5. Releases: `multihost/scripts/release.sh <service>` from the core host.

## What is not validated here

The repository's checks run `check.py` and the hop's Go tests (including that both templates parse
and agree). Docker Compose's own reading of the overrides (`!override`, `!reset`), the WireGuard link
and a release across the two hosts have not been run in this repository's CI; the guide's checklist
is how to confirm them on real hosts.
