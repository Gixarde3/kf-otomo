#!/bin/sh
# Assert the properties of compose.yaml that the file's comments
# promise, from the same rendering Compose itself uses. `docker compose config`
# resolves anchors, interpolation and defaults, so the JSON checked here is what a
# deploy would actually run rather than the YAML's text.
#
# The properties are the ones a reviewer cannot see from a diff:
#
#   1. Staff trust is one pinned pair everywhere. Every *_STAFF_JWKS_URL and
#      *_STAFF_ISSUER, and admin-auth's own ADMIN_AUTH_ISSUER, is the service
#      name and the contract issuer - not a host-local override.
#   2. Config mounts the blobs volume read-write and Patch mounts it read-only.
#   3. Only registry, gateway, gateway_dev, the edge, the gameplay proxy and (profile `fleet`) the fleet
#      service's regional link publish a host port, and each on the interface and port it did before.
#   4. Every one-shot *-migrate service is restart: "no", so a completed
#      migration does not get looped by the daemon.
#   5. Each service's database user reaches exactly the database that role owns.
#   6. The observability stack's limits (see below).
#   7. Player trust is one pinned pair everywhere: auth's
#      AUTH_ISSUER/AUTH_AUDIENCE, every *_PLAYER_ISSUER/_AUDIENCE in compose,
#      and the same keys in every services/*/.env.example (where the local
#      development *_PLAYER_JWKS_URL is pinned too). A mismatch fails closed at
#      runtime (every player request 401s), which is safe but costs a debugging
#      session; this makes it a failed check instead.
#   9. The player trust root is the JWKS file auth exports (design/07-auth-techspec.md):
#      no *_PLAYER_JWKS_URL in compose; GATEWAY_PLAYER_JWKS_FILE and
#      SESSION_PLAYER_JWKS_FILE name auth's AUTH_JWKS_EXPORT_PATH; secrets/jwks is
#      mounted read-write on auth only and read-only on gateway and session.
#   8. Session's internal listener (:8081, the Allocator's callback and the
#      Matchmaker's party reads) is named by the Allocator and the Matchmaker and by
#      no other service.
#  10. The ops gate service and its migration publish no port and sit on otomo-net
#      only, and mount the service keys read-only (design/25-ops-gates.md).
#      The economy service and its migration hold the same five properties, and
#      so does the matchmaker, which also waits for Valkey. The matchmaker now has a
#      gateway route (/api/player/match) and still publishes no port: it is
#      reached on otomo-net by name, through the gateway.
#  12. Config's internal API listener is the release bundle, for game servers only: it is
#      keyed, mounted read-only, named by the game servers and by nothing else, and the
#      artefact ceiling is a positive number of bytes.
#  13. The ops admin API's transport: gateway_dev points at ops's internal
#      listener (:8081) and at nothing else, and the staff role keys
#      (OPS_ADMIN_KEY_PATHS on ops, GATEWAY_DEV_OPS_ADMIN_KEY_PATHS on the edge)
#      name the same three files, are mounted read-only, and are all present.
#      Configured-but-not-mounted is the failure this catches: the path renders,
#      the container cannot read it, and every maintenance call is a 503.
#  14. The three gate enforcers (design/25-ops-gates.md): gateway, auth and
#      session read one .env value per GATE_ENFORCE_* key, so a deployment where two
#      disagree cannot be expressed, and each reads ops's snapshot with its own key.
#  15. Chat's membership and ownership reads are wired from the accepting side:
#      Session, Economy and the Matchmaker each name the key chat presents
#      (session_chat, economy_chat, matchmaker_chat) and each is the file the
#      secrets mount carries. A role the accepting service never names is a read
#      that 401s with nothing failing at start-up — a party channel that refuses
#      its own members, a match channel that does the same, and an attachment
#      refused as ownership_unavailable.
#  11. The `tunnel` profile - the edge behind a TLS-terminating front, plus the
#      Cloudflare connector - publishes nothing at all, puts `edge-proxy` and
#      `cloudflared` on otomo-edge only, renders behind-proxy mode, and keeps the
#      addresses the gateway and the edge's own trust list believe in step with
#      the containers that exist. `edge` and `tunnel` cannot both be selected:
#      they answer the same public name, and the TLS edge would leave 80/443
#      published on a host that cannot use them.
#  12. The Allocator publishes the region it stamps on every connection descriptor
#      (design/22 §2.2), in the alphabet its own start-up check accepts. A malformed
#      one is refused by the service at boot, which is a container that will not
#      start; this makes it a failed check instead.
#  16. The player gateway can run as several copies: it has no fixed address, and auth
#      trusts X-Forwarded-For from otomo-gateway's dynamic range, a network only the
#      gateway and auth join, which the gateway reaches auth over by an alias that
#      exists there only (design/38-replica-audit.md, gateway).
#
# Usage: deploy/scripts/check-compose.sh
#   OTOMO_PROFILE  REQUIRED: dev, staging or production (deploy/profiles/). Checked
#                against the rendered config as that profile; CI runs all three.
#   ENV_FILE     read this deploy env file instead of a generated throwaway
#   COMPOSE_BIN  the compose command to use (e.g. "$HOME/bin/docker-compose");
#                otherwise docker-compose or the docker compose plugin is found.

set -eu

DEPLOY_DIR=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
cd "$DEPLOY_DIR"

command -v python3 >/dev/null 2>&1 || {
    echo "check-compose: python3 is not on PATH" >&2
    exit 2
}

# The composition of the command is the caller's business: a bare name uses
# PATH, while COMPOSE_BIN may carry a subcommand ("docker compose"). Word
# splitting is deliberate for that reason.
compose() {
    if [ -n "${COMPOSE_BIN:-}" ]; then
        # shellcheck disable=SC2086
        $COMPOSE_BIN "$@"
    elif command -v docker-compose >/dev/null 2>&1; then
        docker-compose "$@"
    elif command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
        docker compose "$@"
    else
        echo "check-compose: no compose binary found; set COMPOSE_BIN" >&2
        exit 2
    fi
}

generated_env=
json=$(mktemp)
rendered=$(mktemp -d)
cleanup() {
    rm -f "$json"
    rm -rf "$rendered"
    [ -n "$generated_env" ] && rm -f "$generated_env"
    return 0
}
trap cleanup EXIT INT TERM

# A throwaway env with every password filled in, so `config` can render without a
# real deploy/.env. An operator can point ENV_FILE at one instead.
if [ -z "${ENV_FILE:-}" ]; then
    [ -f .env.example ] || {
        echo "check-compose: deploy/.env.example is missing" >&2
        exit 1
    }
    generated_env=$(mktemp)
    sed 's/^\([A-Z_]*PASSWORD\)=$/\1=x/' .env.example > "$generated_env"
    ENV_FILE=$generated_env
fi

# The build profile is selected, never defaulted: compose.yaml has no fallback for the keys it owns.
if [ -z "${OTOMO_PROFILE:-}" ]; then
    echo "check-compose: OTOMO_PROFILE is not set; choose dev, staging or production (deploy/docs/PROFILES.md)" >&2
    exit 2
fi
sh ./scripts/profile.sh "$OTOMO_PROFILE" "$rendered" > /dev/null || exit 2

# Every profile, so the opt-in edge is checked like everything else.
compose --env-file "$ENV_FILE" --env-file "$rendered/profile.env" -f compose.yaml --profile '*' config --format json > "$json"

python3 - "$json" "$DEPLOY_DIR/.." "$ENV_FILE" "$rendered/profile.env" <<'PY'
import ipaddress
import json
import re
import sys
import urllib.parse

cfg = json.load(open(sys.argv[1]))
services = cfg["services"]
problems = []


def fail(msg):
    problems.append(msg)


def env_of(name):
    return {
        k: "" if v is None else str(v)
        for k, v in (services[name].get("environment") or {}).items()
    }


PINNED_JWKS = "http://admin-auth:8080/.well-known/jwks.json"
PINNED_ISSUER = "https://admin-auth.otomo.internal"
STAFF_AUDIENCE = "otomo:staff"

# 1. One staff trust pair everywhere, with no Compose indirection left.
for name, svc in services.items():
    for key, value in (svc.get("environment") or {}).items():
        if key.endswith("_STAFF_JWKS_URL") and value != PINNED_JWKS:
            fail(f"{name}: {key} is {value!r}, want {PINNED_JWKS!r}")
        if key.endswith("_STAFF_ISSUER") and value != PINNED_ISSUER:
            fail(f"{name}: {key} is {value!r}, want {PINNED_ISSUER!r}")
        if key.endswith("_STAFF_AUDIENCE") and str(value) != STAFF_AUDIENCE:
            fail(f"{name}: {key} is {value!r}, want {STAFF_AUDIENCE!r}")
        if "${" in str(value):
            fail(f"{name}: {key} still contains a substitution: {value!r}")

# Every staff verifier must actually carry the pair, not merely not contradict it.
for name, prefix in {
    "gateway": "GATEWAY",
    "gateway_dev": "GATEWAY",
    "config": "CONFIG",
    "patch": "PATCH",
    "dashboard": "DASHBOARD",
    "session": "SESSION",
    "telemetry": "TELEMETRY",
    "ai-egress": "AI_EGRESS",
    "fleet": "FLEET",
}.items():
    e = env_of(name)
    if e.get(f"{prefix}_STAFF_JWKS_URL") != PINNED_JWKS:
        fail(f"{name}: {prefix}_STAFF_JWKS_URL is missing or wrong")
    if e.get(f"{prefix}_STAFF_ISSUER") != PINNED_ISSUER:
        fail(f"{name}: {prefix}_STAFF_ISSUER is missing or wrong")

admin_auth = env_of("admin-auth")
if admin_auth.get("ADMIN_AUTH_ISSUER") != PINNED_ISSUER:
    fail("admin-auth: ADMIN_AUTH_ISSUER must equal the pinned issuer")
if admin_auth.get("ADMIN_AUTH_AUDIENCE") != STAFF_AUDIENCE:
    fail("admin-auth: ADMIN_AUTH_AUDIENCE must equal the pinned audience")

# 2. blobs is read-write for Config and read-only for Patch.
def blobs_mounts(name):
    return [
        v
        for v in services[name].get("volumes", [])
        if v.get("source") == "blobs"
    ]


for name, want_ro in (("config", False), ("patch", True)):
    mounts = blobs_mounts(name)
    if len(mounts) != 1:
        fail(f"{name}: expected exactly one blobs mount, found {len(mounts)}")
        continue
    mount = mounts[0]
    if bool(mount.get("read_only")) != want_ro:
        state = "read-only" if want_ro else "read-write"
        fail(f"{name}: blobs must be mounted {state}")
    if mount.get("target") != "/var/lib/otomo/blobs":
        fail(f"{name}: blobs must be mounted at /var/lib/otomo/blobs")

# Config must create the blobs volume: whoever mounts an empty named volume first
# decides its ownership, and only Config's image carries a nonroot-owned directory.
if "config" not in (services["patch"].get("depends_on") or {}):
    fail("patch: must depend on config so Config initialises the blobs volume")

# 2b. Recordings are the one tree Patch writes, and only Patch mounts it. A second writer
# (or a read-only mount) would be a silent way to lose a match's replay.
RECORDINGS = "/var/lib/otomo/recordings"
if "recordings" not in (cfg.get("volumes") or {}):
    fail("recordings: is not a top-level named volume")
mounts = [v for v in services["patch"].get("volumes", []) if v.get("source") == "recordings"]
if len(mounts) != 1:
    fail(f"patch: expected exactly one recordings mount, found {len(mounts)}")
else:
    if mounts[0].get("read_only"):
        fail("patch: recordings must be mounted read-write; it is the only writer")
    if mounts[0].get("target") != RECORDINGS:
        fail(f"patch: recordings must be mounted at {RECORDINGS}")
for name, svc in services.items():
    if name == "patch":
        continue
    for v in svc.get("volumes", []):
        if v.get("source") == "recordings":
            fail(f"{name}: mounts the recordings volume; only patch may")

# 3. The published set: registry, gateway and gateway_dev on loopback, and the
# edge on 80/443 on every interface - the only public TCP ports.
expected_ports = {
    "registry": [("127.0.0.1", "5000", 5000)],
    "gateway": [("127.0.0.1", "8080", 8080)],
    "gateway_dev": [("127.0.0.1", "8090", 8080)],
    "edge": [(None, "80", 80), (None, "443", 443)],
    # The Gameplay Proxy is the one public UDP port (checked for udp below).
    "gameplay-proxy": [(None, "27000", 27000)],
    # The regional link (profile `fleet`, design/40): mutual TLS, terminated by the fleet service itself.
    "fleet": [(None, "7443", 7443)],
}
for name, want in expected_ports.items():
    ports = services[name].get("ports") or []
    got = sorted(((p.get("host_ip") or None), str(p.get("published")), p.get("target")) for p in ports)
    if got != sorted(want, key=str):
        fail(f"{name}: publishes {got}, want {want}")
for name, svc in services.items():
    if name not in expected_ports and svc.get("ports"):
        fail(f"{name}: publishes a host port; only registry, gateway, gateway_dev, edge, gameplay-proxy and fleet may")
for p in services["gameplay-proxy"].get("ports") or []:
    if p.get("protocol") != "udp":
        fail(f"gameplay-proxy: port {p.get('published')} must be udp, got {p.get('protocol')!r}")


def edge_address(name):
    """The fixed otomo-edge address of an edge service, or None."""
    return ((services[name].get("networks") or {}).get("otomo-edge") or {}).get("ipv4_address")


# The gateway believes X-Forwarded-For only from the edge containers' addresses,
# and both listen modes count: `edge` terminates TLS itself, `edge-proxy` sits
# behind a front, and which one a host runs is a choice of profile. Leaving one
# out is not a loud failure - every request still works, and every player is
# charged to the front's address instead of their own, which is one rate-limit
# bucket for the world and an account-creation quota spent by the first few.
edge_addresses = {edge_address("edge"), edge_address("edge-proxy")} - {None, ""}
if len(edge_addresses) != 2:
    fail(
        "edge and edge-proxy both need a fixed ipv4_address on otomo-edge, and "
        f"different ones; found {sorted(edge_addresses)}"
    )
trusted_proxies = {
    addr.strip() for addr in env_of("gateway").get("GATEWAY_TRUSTED_PROXIES", "").split(",") if addr.strip()
}
if trusted_proxies != edge_addresses:
    fail(
        f"gateway: GATEWAY_TRUSTED_PROXIES is {sorted(trusted_proxies)}, want exactly the "
        f"edge containers' addresses {sorted(edge_addresses)}"
    )
edge_ipam = ((cfg.get("networks") or {}).get("otomo-edge") or {}).get("ipam", {}).get("config") or [{}]
ip_range = edge_ipam[0].get("ip_range")
for addr in sorted(edge_addresses):
    if not ip_range or ipaddress.ip_address(addr) in ipaddress.ip_network(ip_range):
        fail(
            f"otomo-edge: the edge's {addr} must lie outside the dynamic ip_range ({ip_range!r}), "
            "or another container can take it"
        )

# Auth believes X-Forwarded-For only from otomo-gateway's dynamic ip_range (01-auth
# R25), the network only the gateway and auth join, so any number of gateway copies is
# trusted and nothing else is (design/38-replica-audit.md, gateway). Each property
# below is one way that trust could quietly widen or stop matching the gateway:
#   - another service on the network could name any client it liked;
#   - trusting the whole subnet would trust the host's end of the bridge (.1);
#   - a gateway that reached auth by a name resolving on otomo-net would leave from
#     an untrusted address, and every player would share one creation budget;
#   - a non-internal network could become a container's default route.
gw_net = (cfg.get("networks") or {}).get("otomo-gateway") or {}
gw_ipam = (gw_net.get("ipam") or {}).get("config") or [{}]
gw_range = gw_ipam[0].get("ip_range")
on_gateway_net = {n for n, s in services.items() if "otomo-gateway" in (s.get("networks") or {})}
if on_gateway_net != {"gateway", "auth"}:
    fail(f"otomo-gateway must hold only gateway and auth, found {sorted(on_gateway_net)}")
if not gw_net.get("internal"):
    fail("otomo-gateway: must be internal: true (no egress, no default route)")
if not gw_range:
    fail("otomo-gateway: needs a fixed subnet and ip_range, the range auth trusts")
elif env_of("auth").get("AUTH_TRUSTED_PROXIES") != gw_range:
    fail(f"auth: AUTH_TRUSTED_PROXIES must be exactly otomo-gateway's ip_range {gw_range!r}")
pinned = {net: (net_cfg or {}).get("ipv4_address")
          for net, net_cfg in (services["gateway"].get("networks") or {}).items()}
pinned = {net: addr for net, addr in pinned.items() if addr}
if pinned:
    fail(f"gateway: has a fixed address {pinned}; copies of it could not start (design/38-replica-audit.md)")
auth_aliases = ((services["auth"].get("networks") or {}).get("otomo-gateway") or {}).get("aliases") or []
auth_upstream = urllib.parse.urlparse(env_of("gateway").get("GATEWAY_UPSTREAM_AUTH_URL", ""))
if auth_upstream.hostname not in auth_aliases or auth_upstream.hostname in ("auth", None):
    fail(
        f"gateway: GATEWAY_UPSTREAM_AUTH_URL must name auth's otomo-gateway alias {auth_aliases}, "
        f"found {auth_upstream.geturl()!r}; another name may resolve on otomo-net, where auth does not trust it"
    )
for name, svc in services.items():
    if name == "auth":
        continue
    for net, net_cfg in (svc.get("networks") or {}).items():
        clash = set((net_cfg or {}).get("aliases") or []) & set(auth_aliases)
        if clash:
            fail(f"{name}: alias {sorted(clash)} on {net} belongs to auth")
# The wiki sites are public-tier only, and only the public tier is
# on otomo-edge.
for name in ("wiki-docs", "wiki-site"):
    if set(services[name].get("networks") or {}) != {"otomo-edge"}:
        fail(f"{name}: must be on otomo-edge only")
on_edge = {n for n, s in services.items() if "otomo-edge" in (s.get("networks") or {})}
if on_edge != {"edge", "edge-proxy", "cloudflared", "gateway", "wiki-docs", "wiki-site"}:
    fail(
        "otomo-edge must hold only the two edges, the tunnel connector, the gateway "
        f"and the wiki sites, found {sorted(on_edge)}"
    )
for name in ("edge", "edge-proxy", "cloudflared"):
    if set(services[name].get("networks") or {}) != {"otomo-edge"}:
        fail(f"{name}: must be on otomo-edge only (never otomo-net)")

# 4. Every one-shot migration is restart: "no".
for name, svc in services.items():
    if name.endswith("-migrate") and svc.get("restart") != "no":
        fail(f"{name}: restart is {svc.get('restart')!r}, want 'no'")
for name in ("auth-migrate", "admin-auth-migrate", "config-migrate", "session-migrate", "allocator-migrate", "ops-migrate", "economy-migrate", "matchmaker-migrate"):
    if name not in services:
        fail(f"{name} is missing from compose.yaml")

# 5. Each DSN's user owns (or, for patch_ro, may read) exactly its database. The direct and
# read-replica URLs (design/46) are DSNs too and are held to the same rule.
expected_dsn = {
    "auth": {("auth_rw", "auth")},
    "auth-migrate": {("auth_rw", "auth")},
    "admin-auth": {("admin_auth_rw", "admin_auth")},
    "admin-auth-migrate": {("admin_auth_rw", "admin_auth")},
    "config": {("config_rw", "config")},
    "config-migrate": {("config_rw", "config")},
    # Patch is the one service with two stores: Config's releases, read-only, and its own
    # recording index, writable. The two must not be interchangeable.
    "patch": {("patch_ro", "config"), ("patch_rw", "patch")},
    "patch-migrate": {("patch_rw", "patch")},
    "session": {("session_rw", "session")},
    "session-migrate": {("session_rw", "session")},
    "allocator": {("allocator_rw", "allocator")},
    "allocator-migrate": {("allocator_rw", "allocator")},
    "ops": {("ops_rw", "ops")},
    "ops-migrate": {("ops_rw", "ops")},
    "economy": {("economy_rw", "economy")},
    "economy-migrate": {("economy_rw", "economy")},
    "matchmaker": {("matchmaker_rw", "matchmaker")},
    "matchmaker-migrate": {("matchmaker_rw", "matchmaker")},
    "chat": {("chat_rw", "chat")},
    "chat-migrate": {("chat_rw", "chat")},
    # Optional (profile `ai`).
    "ai-egress": {("ai_egress_rw", "ai_egress")},
    "ai-egress-migrate": {("ai_egress_rw", "ai_egress")},
    # Optional (profile `telemetry`); rendered here because the check runs with every profile.
    "telemetry": {("telemetry_rw", "telemetry")},
    "telemetry-migrate": {("telemetry_rw", "telemetry")},
    # Optional (profile `fleet`), likewise.
    "fleet": {("fleet_rw", "fleet")},
    "fleet-migrate": {("fleet_rw", "fleet")},
}
found = set()
for name, svc in services.items():
    for key, value in (svc.get("environment") or {}).items():
        if not key.endswith(("_DATABASE_URL", "_DATABASE_DIRECT_URL", "_DATABASE_READ_URL")):
            continue
        found.add(name)
        parsed = urllib.parse.urlparse(str(value))
        user = urllib.parse.unquote(parsed.username or "")
        database = (parsed.path or "").lstrip("/")
        if name not in expected_dsn:
            fail(f"{name}: unexpected {key}")
            continue
        want = expected_dsn[name]
        if (user, database) not in want:
            fail(f"{name}: {key} is {user!r}@{database!r}, want one of {sorted(want)}")
for name in expected_dsn:
    if name not in found:
        fail(f"{name}: no *_DATABASE_URL found")

# 6. The observability stack publishes nothing, every container has a
# memory ceiling, the ceilings total under the 650 MB budget, and Prometheus and
# Loki keep their data on named volumes. The published-port rule in section 3
# already rejects a port on any of these; this repeats it because it is the
# property that keeps the stores off the internet.
OBSERVABILITY = {
    "prometheus": ("prometheus-data", "/prometheus"),
    "loki": ("loki-data", "/loki"),
    "alloy": (None, None),
    "node_exporter": (None, None),
    "cadvisor": (None, None),
    "postgres_exporter": (None, None),
}
declared_volumes = cfg.get("volumes") or {}
total_limit_bytes = 0
for name, (volume, target) in OBSERVABILITY.items():
    svc = services.get(name)
    if svc is None:
        fail(f"{name} is missing from compose.yaml")
        continue
    if svc.get("ports"):
        fail(f"{name}: publishes a host port; the observability stack must not")
    limits = ((svc.get("deploy") or {}).get("resources") or {}).get("limits") or {}
    raw = limits.get("memory")
    if not raw:
        fail(f"{name}: has no memory limit")
    else:
        try:
            total_limit_bytes += int(raw)
        except (TypeError, ValueError):
            fail(f"{name}: memory limit {raw!r} is not an integer number of bytes")
    if volume is None:
        continue
    if volume not in declared_volumes:
        fail(f"{volume}: is not a top-level named volume")
    mounts = [v for v in svc.get("volumes", []) if v.get("source") == volume]
    if len(mounts) != 1 or mounts[0].get("target") != target:
        fail(f"{name}: {volume} must be mounted at {target}")

if total_limit_bytes > 650 * 1024 * 1024:
    fail(f"observability memory limits total {total_limit_bytes} bytes, over the 650 MB cap")

# 7. One player trust pair everywhere, in compose and in every
# service's .env.example. The JWKS URL is pinned in the .env.example files only,
# where it serves local development; in compose it is forbidden outright (9).
PLAYER = {
    "_PLAYER_ISSUER": "https://auth.otomo.internal",
    "_PLAYER_AUDIENCE": "otomo:player",
}
PLAYER_EXAMPLE = dict(PLAYER, _PLAYER_JWKS_URL="http://auth:8080/.well-known/jwks.json")
ISSUER_KEYS = {"AUTH_ISSUER": PLAYER["_PLAYER_ISSUER"], "AUTH_AUDIENCE": PLAYER["_PLAYER_AUDIENCE"]}


def player_pin(key, pins=PLAYER):
    """The pinned value for key, or None when key is not part of the player pair."""
    if key in ISSUER_KEYS:
        return ISSUER_KEYS[key]
    for suffix, want in pins.items():
        if key.endswith(suffix):
            return want
    return None


for name, svc in services.items():
    for key, value in (svc.get("environment") or {}).items():
        want = player_pin(key)
        if want is not None and str(value) != want:
            fail(f"{name}: {key} is {value!r}, want {want!r}")

# The carriers must actually set the pair, not merely not contradict it: a missing
# variable would fall back to a code default that nothing here checks.
for name, keys in {
    "auth": ("AUTH_ISSUER", "AUTH_AUDIENCE"),
    "gateway": ("GATEWAY_PLAYER_JWKS_FILE", "GATEWAY_PLAYER_ISSUER", "GATEWAY_PLAYER_AUDIENCE"),
    "session": ("SESSION_PLAYER_JWKS_FILE", "SESSION_PLAYER_ISSUER", "SESSION_PLAYER_AUDIENCE"),
    "matchmaker": ("MATCHMAKER_PLAYER_JWKS_FILE", "MATCHMAKER_PLAYER_ISSUER", "MATCHMAKER_PLAYER_AUDIENCE"),
    "telemetry": ("TELEMETRY_PLAYER_JWKS_FILE", "TELEMETRY_PLAYER_ISSUER", "TELEMETRY_PLAYER_AUDIENCE"),
    "chat": ("CHAT_PLAYER_ADDR", "CHAT_PLAYER_JWKS_FILE", "CHAT_PLAYER_ISSUER", "CHAT_PLAYER_AUDIENCE"),
}.items():
    if name not in services:
        fail(f"{name} is missing from compose.yaml")
        continue
    e = env_of(name)
    for key in keys:
        if key not in e:
            fail(f"{name}: {key} is not set")

# Auth's login response carries no services hand-off any more (D2), so
# nothing may set the variable that used to feed it.
if "AUTH_PUBLIC_SESSION_URL" in env_of("auth"):
    fail("auth: AUTH_PUBLIC_SESSION_URL is set, but the services hand-off was removed (D2)")

# The same pair in every service's .env.example, which is what a developer copies
# to run a service outside compose. Staff keys are not checked here.
import glob
import os

repo_root = sys.argv[2]
examples = sorted(glob.glob(os.path.join(repo_root, "services", "*", ".env.example")))
if not examples:
    fail(f"no services/*/.env.example found under {repo_root}")
carriers = set()
for path in examples:
    # A Windows Python answers with backslashes; the names below are forward-slash.
    rel = os.path.relpath(path, repo_root).replace(os.sep, "/")
    with open(path) as f:
        for line in f:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            key, value = line.split("=", 1)
            want = player_pin(key, PLAYER_EXAMPLE)
            if want is None:
                continue
            carriers.add(rel)
            if value != want:
                fail(f"{rel}: {key}={value!r}, want {want!r}")
for rel in ("services/auth/.env.example", "services/gateway/.env.example", "services/session/.env.example"):
    if rel not in carriers:
        fail(f"{rel}: does not pin the player issuer/audience")

# 8. LB-4: Session's internal listener is where the Allocator's callback
# lands, and only the two callers with their own service keys point at it. Its only access
# control is the service key and not being routed, so a gateway upstream naming it would
# expose the callback.
if env_of("session").get("SESSION_INTERNAL_ADDR") != ":8081":
    fail("session: SESSION_INTERNAL_ADDR must be \":8081\", where ALLOCATOR_SESSION_URL points")
if "allocator" in services and env_of("allocator").get("ALLOCATOR_SESSION_URL") != "http://session:8081":
    fail("allocator: ALLOCATOR_SESSION_URL must be http://session:8081, Session's internal listener")
# The Matchmaker is the listener's other caller: it reads a party's roster there (MS-1),
# admitted on session_matchmaker.key. A gateway or any other service naming it would
# expose the callback, which is what this loop is for.
if "matchmaker" in services and env_of("matchmaker").get("MATCHMAKER_SESSION_URL") != "http://session:8081":
    fail("matchmaker: MATCHMAKER_SESSION_URL must be http://session:8081, Session's internal listener")
# chat is the third: it reads a party's roster there to decide a party channel's audience,
# admitted on session_chat.key and on that route alone. It is not a gateway and publishes
# nothing, so it cannot expose the callback the way a routed upstream would.
# economy is the fourth: it asks whether a player exists there before recording a reward for
# them, admitted on session_economy.key and on the per-player profile read alone.
for name, svc in services.items():
    if name in ("allocator", "matchmaker", "chat", "economy"):
        continue
    for key, value in (svc.get("environment") or {}).items():
        if "session:8081" in str(value):
            fail(f"{name}: {key} points at Session's internal listener; only the Allocator, the Matchmaker, chat and economy may")

# 12. The region every connection descriptor carries (design/22 §2.2). The Allocator
# refuses a malformed one at start-up, so this is the same rule one step earlier: a
# compose file that would leave the container in a restart loop fails the check instead.
if "allocator" in services:
    region = env_of("allocator").get("ALLOCATOR_REGION")
    if region is None:
        fail("allocator: ALLOCATOR_REGION must be set; it is what a descriptor's region comes from")
    elif not re.fullmatch(r"[a-z0-9][a-z0-9-]{0,62}", region):
        fail(f"allocator: ALLOCATOR_REGION is {region!r}, want lowercase letters, digits and dashes")

# 9. The player trust root is a file, not a URL (01-auth §5.2, R1, R5, R32). A URL
# would let anything on otomo-net that answers as auth:8080 publish a key.
for name, svc in services.items():
    for key in (svc.get("environment") or {}):
        if key.endswith("_PLAYER_JWKS_URL"):
            fail(f"{name}: {key} is set; player keys come from the JWKS file auth exports, never a URL")

JWKS_DIR = "/run/secrets/jwks"
export_path = env_of("auth").get("AUTH_JWKS_EXPORT_PATH", "")
if not export_path.startswith(JWKS_DIR + "/"):
    fail(f"auth: AUTH_JWKS_EXPORT_PATH is {export_path!r}, want a file under {JWKS_DIR}")
for name, key in (("gateway", "GATEWAY_PLAYER_JWKS_FILE"), ("session", "SESSION_PLAYER_JWKS_FILE"),
                  ("economy", "ECONOMY_PLAYER_JWKS_FILE"), ("patch", "PATCH_PLAYER_JWKS_FILE"),
                  ("matchmaker", "MATCHMAKER_PLAYER_JWKS_FILE"), ("chat", "CHAT_PLAYER_JWKS_FILE"),
                  ("telemetry", "TELEMETRY_PLAYER_JWKS_FILE"), ("fleet", "FLEET_PLAYER_JWKS_FILE")):
    if env_of(name).get(key) != export_path:
        fail(f"{name}: {key} is {env_of(name).get(key)!r}, want auth's AUTH_JWKS_EXPORT_PATH {export_path!r}")


def jwks_mounts(name):
    """The bind mounts of deploy/secrets/jwks in one service."""
    out = []
    for v in services[name].get("volumes") or []:
        source = str(v.get("source") or "").replace("\\", "/").rstrip("/")
        if v.get("type") == "bind" and source.endswith("/secrets/jwks"):
            out.append(v)
    return out


for name, want_ro in (("auth", False), ("gateway", True), ("session", True), ("economy", True),
                      ("patch", True), ("matchmaker", True), ("chat", True), ("telemetry", True), ("fleet", True)):
    mounts = jwks_mounts(name)
    if len(mounts) != 1 or mounts[0].get("target") != JWKS_DIR:
        fail(f"{name}: must mount secrets/jwks at {JWKS_DIR} exactly once")
        continue
    if bool(mounts[0].get("read_only")) != want_ro:
        fail(f"{name}: secrets/jwks must be mounted {'read-only' if want_ro else 'read-write'}")
# Only auth may write the trust root (R32).
for name in services:
    if name == "auth":
        continue
    for m in jwks_mounts(name):
        if not m.get("read_only"):
            fail(f"{name}: mounts secrets/jwks read-write; only auth may write the player JWKS")
# The signing private key and the device pepper live in deploy/secrets itself, so only
# auth may mount that directory (R32). Every other service mounts a subdirectory.
for name, svc in services.items():
    for v in svc.get("volumes") or []:
        source = str(v.get("source") or "").replace("\\", "/").rstrip("/")
        if v.get("type") == "bind" and source.endswith("/deploy/secrets") and name != "auth":
            fail(f"{name}: mounts deploy/secrets, which holds auth's signing key and device pepper; only auth may")

# 10. ops is internal-only (R3, R61), and so are economy (design/24 EC-B1) and the
# matchmaker's internal listener: no published port, otomo-net and nothing else, and their
# keys mounted read-only.
for name in ("ops", "ops-migrate", "economy", "economy-migrate", "matchmaker", "matchmaker-migrate"):
    if name not in services:
        fail(f"{name} is missing from compose.yaml")
        continue
    svc = services[name]
    if svc.get("ports"):
        fail(f"{name}: publishes a port; it is reached on otomo-net only")
    if set(svc.get("networks") or {}) != {"otomo-net"}:
        fail(f"{name}: must be on otomo-net only, found {sorted(svc.get('networks') or {})}")
    keys = [v for v in svc.get("volumes") or []
            if str(v.get("source") or "").replace("\\", "/").rstrip("/").endswith("/secrets/service_keys")]
    if len(keys) != 1 or not keys[0].get("read_only") or keys[0].get("target") != "/run/secrets/service_keys":
        fail(f"{name}: must mount secrets/service_keys read-only at /run/secrets/service_keys")
for name, healthy in (("ops", ("postgres",)), ("economy", ("postgres",)), ("matchmaker", ("postgres", "valkey"))):
    if name not in services or f"{name}-migrate" not in services:
        continue
    deps = services[name].get("depends_on") or {}
    for dep in healthy:
        if (deps.get(dep) or {}).get("condition") != "service_healthy":
            fail(f"{name}: must depend on {dep} being healthy")
    if (deps.get(f"{name}-migrate") or {}).get("condition") != "service_completed_successfully":
        fail(f"{name}: must depend on {name}-migrate having completed")
    if services[name].get("restart") == "no":
        fail(f"{name}: is a long-running service, not a one-shot")
    if services[f"{name}-migrate"].get("command") != ["migrate"]:
        fail(f"{name}-migrate: command must be [\"migrate\"]")

# 12. Config's internal API listener (design/02-config.md §4): the whole server
# configuration of a published release, as one artefact. It is a separate keyed listener
# from the metrics port, so the properties that keep it private are in this file and
# invisible in a diff: the keys are mounted read-only, the address is not one a gateway
# upstream names, and the callers are the two that need server-audience configuration -
# the game servers, and the otomo services that enforce it (today: the economy). Each
# presents the key of its own role, so the two can be revoked apart; both roles read the
# same server-audience content, and every container mounts the whole key directory, so the
# split is attribution rather than isolation.
bundle = env_of("config")
for key in ("CONFIG_INTERNAL_ADDR", "CONFIG_GAMESERVER_KEY_PATH", "CONFIG_BUNDLE_MAX_BYTES"):
    if not bundle.get(key):
        fail(f"config: {key} is not set")
if bundle.get("CONFIG_INTERNAL_ADDR") != ":8081":
    fail(f"config: CONFIG_INTERNAL_ADDR is {bundle.get('CONFIG_INTERNAL_ADDR')!r}, want ':8081'")
bundle_key = bundle.get("CONFIG_GAMESERVER_KEY_PATH", "")
if bundle_key != "/run/secrets/service_keys/config_gameserver.key":
    fail(f"config: CONFIG_GAMESERVER_KEY_PATH is {bundle_key!r}, want the mounted config_gameserver key")
service_key = bundle.get("CONFIG_SERVICE_KEY_PATH", "")
if service_key != "/run/secrets/service_keys/config_service.key":
    fail(f"config: CONFIG_SERVICE_KEY_PATH is {service_key!r}, want the mounted config_service key")
if service_key == bundle_key:
    fail("config: the game-server and service roles share one key file; each caller needs its own")
try:
    ceiling = int(bundle.get("CONFIG_BUNDLE_MAX_BYTES", ""))
except (TypeError, ValueError):
    fail(f"config: CONFIG_BUNDLE_MAX_BYTES is {bundle.get('CONFIG_BUNDLE_MAX_BYTES')!r}, want a positive integer")
else:
    if ceiling <= 0:
        fail(f"config: CONFIG_BUNDLE_MAX_BYTES is {ceiling}, want a positive number of bytes")
config_keys = [
    v for v in services["config"].get("volumes") or []
    if str(v.get("source") or "").replace("\\", "/").rstrip("/").endswith("/secrets/service_keys")
]
if len(config_keys) != 1 or not config_keys[0].get("read_only") or config_keys[0].get("target") != "/run/secrets/service_keys":
    fail("config: must mount secrets/service_keys read-only at /run/secrets/service_keys")
for gs in ("gs-1", "gs-2"):
    e = env_of(gs)
    if e.get("OTOMO_CONFIG_URL") != "http://config:8081":
        fail(f"{gs}: OTOMO_CONFIG_URL is {e.get('OTOMO_CONFIG_URL')!r}, want Config's internal listener")
    if e.get("OTOMO_CONFIG_KEY_FILE") != bundle_key:
        fail(f"{gs}: OTOMO_CONFIG_KEY_FILE is {e.get('OTOMO_CONFIG_KEY_FILE')!r}, want {bundle_key!r}")
# The consumers of that listener, and the key each presents. A container that reads the
# bundle with the wrong role's key gets a 403 at run time, which is a startup failure this
# check turns into a failed build instead. Anything else naming config:8081 is a new caller
# and needs a decision here rather than a silent widening of the listener's audience.
#   name: (env var holding the URL, env var holding the key, key file it must name)
BUNDLE_CONSUMERS = {
    "economy": ("ECONOMY_CONFIG_URL", "ECONOMY_CONFIG_KEY_PATH", service_key),
}
for name, (url_key, path_key, want_key) in BUNDLE_CONSUMERS.items():
    if name not in services:
        continue
    e = env_of(name)
    if e.get(url_key) != "http://config:8081":
        fail(f"{name}: {url_key} is {e.get(url_key)!r}, want Config's internal listener")
    if e.get(path_key) != want_key:
        fail(f"{name}: {path_key} is {e.get(path_key)!r}, want {want_key!r} (the service role's key)")
for name, svc in services.items():
    if name in ("gs-1", "gs-2") or name in BUNDLE_CONSUMERS:
        continue
    for key, value in (svc.get("environment") or {}).items():
        if "config:8081" in str(value):
            fail(f"{name}: {key} points at Config's internal listener; only the game servers may")
# 12. The ops admin API's transport (OG-2, OG-10). The maintenance screen calls
# /api/admin/ops/maintenance on gateway_dev, so the edge needs the route's
# upstream, and ops authenticates the caller by key rather than by token: the
# three files have to exist on both sides, be mounted, and agree. Every one of
# those is invisible in a diff and fails as a 401 or a 503 inside the console.
OPS_ADMIN_KEY_FILES = ("ops_admin_viewer.key", "ops_admin_live_ops.key", "ops_admin_admin.key")
OPS_ADMIN_ROLES = ("viewer", "live_ops", "admin")


def role_key_paths(service_name, variable):
    """The role=path map a service's variable renders to, in Compose's own text."""
    pairs = {}
    for entry in str(env_of(service_name).get(variable, "")).split(","):
        entry = entry.strip()
        if not entry:
            continue
        role, _, path = entry.partition("=")
        pairs[role.strip()] = path.strip()
    return pairs


def service_keys_mount(service_name):
    """The read-only secrets/service_keys mount of one service, or None."""
    for v in services[service_name].get("volumes") or []:
        source = str(v.get("source") or "").replace("\\", "/").rstrip("/")
        if source.endswith("/secrets/service_keys"):
            return v
    return None


def check_ops_admin_keys(service_name, variable):
    pairs = role_key_paths(service_name, variable)
    if not pairs:
        fail(f"{service_name}: {variable} is not set; the maintenance screen cannot reach ops")
        return
    missing = [r for r in OPS_ADMIN_ROLES if r not in pairs]
    if missing:
        fail(f"{service_name}: {variable} has no key for {missing}")
    for role, path in sorted(pairs.items()):
        if role not in OPS_ADMIN_ROLES:
            fail(f"{service_name}: {variable} names role {role!r}, want one of {OPS_ADMIN_ROLES}")
            continue
        if not path.startswith("/run/secrets/service_keys/"):
            fail(f"{service_name}: {variable} {role} key is {path!r}, want a file under /run/secrets/service_keys")
        elif os.path.basename(path) not in OPS_ADMIN_KEY_FILES:
            fail(f"{service_name}: {variable} {role} key is {path!r}, want one of {OPS_ADMIN_KEY_FILES}")
    # Configured but not mounted is the failure this check exists for: the path
    # renders fine and the container cannot read it, so every call is a 503.
    mount = service_keys_mount(service_name)
    if mount is None:
        fail(f"{service_name}: {variable} is set but secrets/service_keys is not mounted")
    elif not mount.get("read_only") or mount.get("target") != "/run/secrets/service_keys":
        fail(f"{service_name}: secrets/service_keys must be mounted read-only at /run/secrets/service_keys")


check_ops_admin_keys("ops", "OPS_ADMIN_KEY_PATHS")
check_ops_admin_keys("gateway_dev", "GATEWAY_DEV_OPS_ADMIN_KEY_PATHS")
if role_key_paths("ops", "OPS_ADMIN_KEY_PATHS") != role_key_paths("gateway_dev", "GATEWAY_DEV_OPS_ADMIN_KEY_PATHS"):
    fail(
        "ops and gateway_dev must name the same ops admin key files: the edge presents the "
        "key ops accepts, and two lists that drift are one role that cannot reach the screen"
    )

# The route is only reachable if the edge points at ops's internal listener. :8080
# is the public listener, which serves 404 to everything in M2, so this wrong
# value reads as "the route is missing" from the console.
if env_of("gateway_dev").get("GATEWAY_DEV_UPSTREAM_OPS_URL") != "http://ops:8081":
    fail(
        "gateway_dev: GATEWAY_DEV_UPSTREAM_OPS_URL must be http://ops:8081, ops's internal "
        f"listener, found {env_of('gateway_dev').get('GATEWAY_DEV_UPSTREAM_OPS_URL')!r}"
    )
# Patch serves its staff routes (/api/admin/patch/*, the curated-recordings rules) on its
# PUBLIC listener. :8081 is the internal one, keyed by service keys, which a staff token
# does not open; pointing there would turn every call into a 404.
if env_of("gateway_dev").get("GATEWAY_DEV_UPSTREAM_PATCH_URL") != "http://patch:8080":
    fail(
        "gateway_dev: GATEWAY_DEV_UPSTREAM_PATCH_URL must be http://patch:8080, patch's public "
        f"listener, found {env_of('gateway_dev').get('GATEWAY_DEV_UPSTREAM_PATCH_URL')!r}"
    )
# Nothing else may point at that listener: it carries the snapshot and the admin
# API, and the enforcers have their own keys for the former. Those three may name it in
# GATE_SNAPSHOT_URL and nowhere else; 14 below pins the value.
for name, svc in services.items():
    if name == "gateway_dev":
        continue
    for key, value in (svc.get("environment") or {}).items():
        if key == "GATE_SNAPSHOT_URL" and name in ("gateway", "auth", "session"):
            continue
        if "ops:8081" in str(value):
            fail(f"{name}: {key} points at ops's internal listener; only gateway_dev may")

# 13. The update reconciler (R42): ops presents to Patch the one key Patch
# accepts from it. A drift here is a reconciler that gets 401 forever and a gate that
# never moves, with nothing failing at start-up.
ops_env, patch_env = services["ops"].get("environment", {}), services["patch"].get("environment", {})
if not ops_env.get("OPS_PATCH_KEY_PATH"):
    fail("ops: OPS_PATCH_KEY_PATH is not set; the update cache would never be filled")
elif ops_env.get("OPS_PATCH_KEY_PATH") != patch_env.get("PATCH_OPS_KEY_PATH"):
    fail("ops: OPS_PATCH_KEY_PATH and patch's PATCH_OPS_KEY_PATH must name one key file")
if ops_env.get("OPS_PATCH_URL") != "http://patch:8081":
    fail("ops: OPS_PATCH_URL must be Patch's internal listener, http://patch:8081")

# 13. The Matchmaker's rules (03-matchmaker §8.1): it presents to Patch the one key Patch
# accepts from it. A drift would leave it with no rules, so it forms nothing and refuses
# every enqueue, with nothing failing at start-up.
mm_env = services["matchmaker"].get("environment", {})
if not mm_env.get("MATCHMAKER_PATCH_KEY_FILE"):
    fail("matchmaker: MATCHMAKER_PATCH_KEY_FILE is not set; it would load no rules")
elif mm_env.get("MATCHMAKER_PATCH_KEY_FILE") != patch_env.get("PATCH_MATCHMAKER_KEY_PATH"):
    fail("matchmaker: MATCHMAKER_PATCH_KEY_FILE and patch's PATCH_MATCHMAKER_KEY_PATH must name one key file")
if mm_env.get("MATCHMAKER_PATCH_URL") != "http://patch:8081":
    fail("matchmaker: MATCHMAKER_PATCH_URL must be Patch's internal listener, http://patch:8081")

# 14. The end of a match (03-matchmaker §7.5): the Allocator's outbox presents to the
# Matchmaker the one key the Matchmaker accepts from it, at its internal listener. A drift
# would answer every match end 401, the outbox would retry it for ever, and the match's
# parties would stay matched.
alloc_env = services["allocator"].get("environment", {})
if not alloc_env.get("ALLOCATOR_MATCHMAKER_CALLBACK_KEY_PATH"):
    fail("allocator: ALLOCATOR_MATCHMAKER_CALLBACK_KEY_PATH is not set; no match end would reach the Matchmaker")
elif alloc_env.get("ALLOCATOR_MATCHMAKER_CALLBACK_KEY_PATH") != mm_env.get("MATCHMAKER_CALLBACK_KEY_PATH"):
    fail("allocator: ALLOCATOR_MATCHMAKER_CALLBACK_KEY_PATH and the matchmaker's MATCHMAKER_CALLBACK_KEY_PATH must name one key file")
if alloc_env.get("ALLOCATOR_MATCHMAKER_URL") != "http://matchmaker:8081":
    fail("allocator: ALLOCATOR_MATCHMAKER_URL must be the Matchmaker's internal listener, http://matchmaker:8081")

# 15. Chat's three reads, from the accepting side. Each service names the file chat presents, and
# each of those is the file the secrets mount carries. Getting this wrong does not fail at
# start-up: the service loads no key for chat, every chat call is 401, and chat reports it as
# membership_unavailable or ownership_unavailable — a party channel that refuses its own members
# with nothing in any log but chat's.
for name, env_var, wanted in (
    ("session", "SESSION_CHAT_KEY_PATH", "/run/secrets/service_keys/session_chat.key"),
    ("matchmaker", "MATCHMAKER_CHAT_KEY_PATH", "/run/secrets/service_keys/matchmaker_chat.key"),
):
    got = env_of(name).get(env_var)
    if got != wanted:
        fail(f"{name}: {env_var} is {got!r}, want {wanted!r}: chat's reads are 401 without it")
# 15b. The economy's player check, from both ends. Economy presents session_economy.key to
# Session's per-player read; Session must name the very file it admits for that caller. Drift is
# silent at start-up and loud at the first mint: every entitlement is refused 503
# identity_unavailable because Session answers economy 401.
for name, env_var, wanted in (
    ("economy", "ECONOMY_SESSION_KEY_PATH", "/run/secrets/service_keys/session_economy.key"),
    ("economy", "ECONOMY_SESSION_URL", "http://session:8081"),
    ("session", "SESSION_ECONOMY_CALLER_KEY_PATH", "/run/secrets/service_keys/session_economy.key"),
):
    got = env_of(name).get(env_var)
    if got != wanted:
        fail(f"{name}: {env_var} is {got!r}, want {wanted!r}: the economy cannot verify a player without it")
economy_chat = role_key_paths("economy", "ECONOMY_SERVICE_KEY_PATHS").get("chat")
if economy_chat != "/run/secrets/service_keys/economy_chat.key":
    fail(
        "economy: ECONOMY_SERVICE_KEY_PATHS has no chat="
        f"/run/secrets/service_keys/economy_chat.key entry (found {economy_chat!r}): "
        "chat's ownership read would be 401"
    )

# 16. chat's five keys and four upstreams, from the side chat mounts and calls. The accepting
# services declare the same files (session_chat, economy_chat, matchmaker_chat, patch_chat), so a
# drift on this side is a membership check, an ownership check or a rules read that 401s while
# nothing fails at start-up.
chat_env = env_of("chat")
for variable, want in (
    ("CHAT_ADAPTER_KEY_PATH", "/run/secrets/service_keys/chat_adapter.key"),
    ("CHAT_SESSION_KEY_FILE", "/run/secrets/service_keys/session_chat.key"),
    ("CHAT_ECONOMY_KEY_FILE", "/run/secrets/service_keys/economy_chat.key"),
    ("CHAT_MATCHMAKER_KEY_FILE", "/run/secrets/service_keys/matchmaker_chat.key"),
    ("CHAT_PATCH_KEY_FILE", "/run/secrets/service_keys/patch_chat.key"),
    ("CHAT_SESSION_URL", "http://session:8081"),
    ("CHAT_ECONOMY_URL", "http://economy:8081"),
    ("CHAT_MATCHMAKER_URL", "http://matchmaker:8081"),
    ("CHAT_PATCH_URL", "http://patch:8081"),
):
    if chat_env.get(variable) != want:
        fail(f"chat: {variable} is {chat_env.get(variable)!r}, want {want!r}")

# chat's player listener (team chat), from both sides: chat serves it on :8080 and the gateway's
# chat upstream names that listener and never the internal one (:8081, the adapters' surface, whose
# only access control is the service key and not being routed).
# The listener is off unless the host opts in: empty (the default) or ':8080', where the gateway's
# chat upstream points, and nothing else.
if chat_env.get("CHAT_PLAYER_ADDR") not in ("", ":8080"):
    fail(f"chat: CHAT_PLAYER_ADDR is {chat_env.get('CHAT_PLAYER_ADDR')!r}, want '' (off) or ':8080', where the gateway's chat upstream points")
if env_of("gateway").get("GATEWAY_UPSTREAM_CHAT_URL") != "http://chat:8080":
    fail(f"gateway: GATEWAY_UPSTREAM_CHAT_URL is {env_of('gateway').get('GATEWAY_UPSTREAM_CHAT_URL')!r}, want 'http://chat:8080': chat's player listener, not the internal one")
for name, svc in services.items():
    for key, value in (svc.get("environment") or {}).items():
        if "chat:8081" in str(value):
            fail(f"{name}: {key} points at chat's internal listener; it is the adapters' surface and no service in this stack is one")

# chat's rules read, from the accepting side: Patch must name the very file chat presents.
if chat_env.get("CHAT_PATCH_KEY_FILE") != env_of("patch").get("PATCH_CHAT_KEY_PATH"):
    fail("chat: CHAT_PATCH_KEY_FILE and patch's PATCH_CHAT_KEY_PATH must name one key file: chat.rules is 401 without it")

# 16b. Patch's player replay upload, from both ends. Patch presents allocator_patch.key and
# matchmaker_patch.key; the Allocator and the Matchmaker must each name the very file they admit
# for that caller, or the host check answers 401 and every upload is refused 503 with nothing
# failing at start-up.
patch_env = env_of("patch")
for name, env_var, wanted in (
    ("patch", "PATCH_ALLOCATOR_URL", "http://allocator:8080"),
    ("patch", "PATCH_ALLOCATOR_KEY_FILE", "/run/secrets/service_keys/allocator_patch.key"),
    ("patch", "PATCH_MATCHMAKER_URL", "http://matchmaker:8081"),
    ("patch", "PATCH_MATCHMAKER_KEY_FILE", "/run/secrets/service_keys/matchmaker_patch.key"),
    ("allocator", "ALLOCATOR_PATCH_KEY_PATH", "/run/secrets/service_keys/allocator_patch.key"),
    ("matchmaker", "MATCHMAKER_PATCH_REPLAY_KEY_PATH", "/run/secrets/service_keys/matchmaker_patch.key"),
):
    got = env_of(name).get(env_var)
    if got != wanted:
        fail(f"{name}: {env_var} is {got!r}, want {wanted!r}: a host's replay upload cannot be verified without it")
if patch_env.get("PATCH_AUTH_KEY_PATH") != "/run/secrets/service_keys/patch_auth.key":
    fail("patch: PATCH_AUTH_KEY_PATH must be /run/secrets/service_keys/patch_auth.key (the erasure hook's key)")

# 11. The `tunnel` profile: the edge behind a TLS-terminating front (Cloudflare
# Tunnel, Tailscale Funnel), the connector that gives Cloudflare somewhere to
# dial, and the one-shot that refuses an empty token. Every property that makes
# that safe is invisible in a diff.
TUNNEL_PROFILE = ("edge-proxy", "cloudflared", "cloudflared-token-check")
for name in TUNNEL_PROFILE:
    svc = services.get(name)
    if svc is None:
        fail(f"{name} is missing from compose.yaml")
        continue
    if (svc.get("profiles") or []) != ["tunnel"]:
        fail(f"{name}: profiles is {svc.get('profiles')!r}, want ['tunnel']")
    # The mode exists for a host with no inbound port. A published port here is
    # the exposure it was chosen to avoid.
    if svc.get("ports"):
        fail(f"{name}: publishes a host port; nothing in the tunnel profile may")

# One profile or the other, never both: the two edges answer the same public
# name, and the TLS edge would leave 80/443 published on a host that cannot use
# them. The rendered config cannot show a runtime choice, so the selection is read
# where it is made - the env file and the caller's environment.
selected = {p.strip() for p in (os.environ.get("COMPOSE_PROFILES") or "").split(",") if p.strip()}
for line in open(sys.argv[3]):
    line = line.strip()
    if line.startswith("COMPOSE_PROFILES="):
        selected |= {p.strip() for p in line.split("=", 1)[1].split(",") if p.strip()}
if {"edge", "tunnel"} <= selected:
    fail(
        "COMPOSE_PROFILES names both edge and tunnel; a host runs one or the other "
        "(deploy/docs/EDGE-FRONTS.md)"
    )

# The TLS edge keeps its profile, its mode and its two public ports; behind-proxy
# is the other service's job, and confusing them renders a vhost with no
# certificate that answers 503 to every front.
if (services["edge"].get("profiles") or []) != ["edge"]:
    fail(f"edge: profiles is {services['edge'].get('profiles')!r}, want ['edge']")
if env_of("edge").get("EDGE_LISTEN_MODE") != "tls":
    fail(
        f"edge: EDGE_LISTEN_MODE is {env_of('edge').get('EDGE_LISTEN_MODE')!r}, want 'tls'; "
        "behind-proxy belongs to edge-proxy"
    )

proxy = env_of("edge-proxy")
if proxy.get("EDGE_LISTEN_MODE") != "behind-proxy":
    fail(f"edge-proxy: EDGE_LISTEN_MODE is {proxy.get('EDGE_LISTEN_MODE')!r}, want 'behind-proxy'")
# The image's default is the same 8080, but a host that changes one and not the
# other publishes nothing and reaches nothing, which reads as a broken tunnel.
if proxy.get("EDGE_HTTP_PORT") != "8080":
    fail(f"edge-proxy: EDGE_HTTP_PORT is {proxy.get('EDGE_HTTP_PORT')!r}, want '8080'")
if proxy.get("GATEWAY_TRUSTED_PROXIES"):
    fail("edge-proxy: GATEWAY_TRUSTED_PROXIES belongs to the gateway, not the edge")

# The trust list edge-proxy applies to a client-address header. The connector's
# own address has to be inside it, or every request through the tunnel is
# forwarded with the connector's address as the client.
fronts = {c.strip() for c in proxy.get("EDGE_TRUSTED_FRONTS", "").split(",") if c.strip()}
if not fronts:
    fail("edge-proxy: EDGE_TRUSTED_FRONTS is empty; no front's client address would be believed")
try:
    front_nets = [ipaddress.ip_network(c, strict=False) for c in sorted(fronts)]
except ValueError as exc:
    fail(f"edge-proxy: EDGE_TRUSTED_FRONTS has an entry that is not an address or CIDR: {exc}")
    front_nets = []
cloudflared_ip = edge_address("cloudflared")
if front_nets and cloudflared_ip:
    if not any(ipaddress.ip_address(cloudflared_ip) in net for net in front_nets):
        fail(
            f"cloudflared: its {cloudflared_ip} is outside edge-proxy's EDGE_TRUSTED_FRONTS "
            f"({sorted(fronts)}); every client address it forwards would be discarded for the "
            "connector's"
        )

# The connector: pinned, no ports (it dials out), and it waits for the token check
# rather than crash-looping on an empty variable.
cf = services["cloudflared"]
image = str(cf.get("image") or "")
tag = image.rsplit("/", 1)[-1].split(":", 1)[1] if ":" in image.rsplit("/", 1)[-1] else ""
if not tag or tag == "latest":
    fail(f"cloudflared: image is {image!r}; pin a version tag, never :latest")
if cf.get("command") != ["tunnel", "--no-autoupdate", "run"]:
    fail(f"cloudflared: command is {cf.get('command')!r}, want ['tunnel', '--no-autoupdate', 'run']")
if (cf.get("environment") or {}).get("TUNNEL_TOKEN") is None:
    fail("cloudflared: TUNNEL_TOKEN must come from CLOUDFLARE_TUNNEL_TOKEN, set in deploy/.env")
deps = cf.get("depends_on") or {}
if (deps.get("cloudflared-token-check") or {}).get("condition") != "service_completed_successfully":
    fail("cloudflared: must wait for cloudflared-token-check to complete, or an empty token crash-loops it")

# The token check: one shot, no network, and a message that names the variable.
# Compose's `${VAR:?}` cannot do this: Compose interpolates every service before
# it filters by profile, so a required variable would break the `edge` hosts that
# never set a token.
token_check = services["cloudflared-token-check"]
if token_check.get("restart") != "no":
    fail(f"cloudflared-token-check: restart is {token_check.get('restart')!r}, want 'no'")
if token_check.get("network_mode") != "none":
    fail("cloudflared-token-check: must run with network_mode: none; it needs no network")
if (token_check.get("environment") or {}).get("TUNNEL_TOKEN") is None:
    fail("cloudflared-token-check: must read TUNNEL_TOKEN from CLOUDFLARE_TUNNEL_TOKEN")
message = " ".join(str(x) for x in (token_check.get("command") or []))
if "CLOUDFLARE_TUNNEL_TOKEN" not in message or "EDGE-FRONTS.md" not in message:
    fail(
        "cloudflared-token-check: the empty-token message must name CLOUDFLARE_TUNNEL_TOKEN "
        "and deploy/docs/EDGE-FRONTS.md"
    )

# 14. One gate policy for the three enforcers, read with each one's own key.
gate_values = {}
for name in ("gateway", "auth", "session"):
    env = env_of(name)
    if env.get("GATE_SNAPSHOT_URL") != "http://ops:8081/internal/ops/snapshot":
        fail(f"{name}: GATE_SNAPSHOT_URL is {env.get('GATE_SNAPSHOT_URL')!r}")
    if env.get("GATE_SERVICE_KEY_PATH") != f"/run/secrets/service_keys/ops_{name}.key":
        fail(f"{name}: GATE_SERVICE_KEY_PATH is {env.get('GATE_SERVICE_KEY_PATH')!r}")
    for key in ("GATE_ENFORCE_CLIENT_VERSION", "GATE_ENFORCE_MAINTENANCE"):
        gate_values.setdefault(key, set()).add(env.get(key))
for key, values in gate_values.items():
    if len(values) != 1 or None in values:
        fail(f"{key}: the three enforcers must share one value, found {sorted(str(v) for v in values)}")


# 17. The build profile reaches the stack, and nothing of another environment does. The profile's
#     values are read from the fragment profile.sh rendered, so this checks the wiring rather than
#     restating the profile: the config channel, the public host, the admin UI's env.json mount,
#     and that no rendered value names a host the profile forbids.
profile = {}
for line in open(sys.argv[4]):
    line = line.strip()
    if line and not line.startswith("#"):
        k, _, v = line.partition("=")
        profile[k] = v
if env_of("economy").get("ECONOMY_CONFIG_CHANNEL") != profile["OTOMO_CONFIG_CHANNEL"]:
    fail(
        f"economy: ECONOMY_CONFIG_CHANNEL is {env_of('economy').get('ECONOMY_CONFIG_CHANNEL')!r}, "
        f"profile says {profile['OTOMO_CONFIG_CHANNEL']!r}"
    )
for name in ("edge", "edge-proxy"):
    if env_of(name).get("EDGE_SERVER_NAME") != profile["OTOMO_PUBLIC_HOST"]:
        fail(f"{name}: EDGE_SERVER_NAME is {env_of(name).get('EDGE_SERVER_NAME')!r}, profile says {profile['OTOMO_PUBLIC_HOST']!r}")
alloc = env_of("allocator").get("ALLOCATOR_PUBLIC_ADDRESS")
if alloc in (None, ""):
    fail("allocator: ALLOCATOR_PUBLIC_ADDRESS is empty")
mounts = [v for v in (services["admin-ui"].get("volumes") or []) if str(v.get("target")) == "/usr/share/nginx/html/admin/env.json"]
if len(mounts) != 1 or not mounts[0].get("read_only") or not str(mounts[0].get("source", "")).endswith("/.rendered/env.json"):
    fail("admin-ui: the profile's env.json must be mounted read-only at /usr/share/nginx/html/admin/env.json")
# 18. The admin console's environment relay. gateway_dev says which environment it is from
#     the build profile (the admin UI trusts that answer over the list it chose from), and the
#     registry of other environments is optional: unset, gateway_dev is a single environment
#     exactly as before. When set, it names a file under the one read-only directory mounted
#     for it, and nothing else sees that directory or the variable.
gw_env = env_of("gateway_dev")
if gw_env.get("GATEWAY_DEV_ENVIRONMENT") != profile["OTOMO_ENVIRONMENT"]:
    fail(
        f"gateway_dev: GATEWAY_DEV_ENVIRONMENT is {gw_env.get('GATEWAY_DEV_ENVIRONMENT')!r}, "
        f"profile says {profile['OTOMO_ENVIRONMENT']!r}: GET /api/admin/env would name the wrong environment"
    )
registry_file = gw_env.get("GATEWAY_DEV_ENVIRONMENTS_FILE") or ""
registry_mounts = [
    v for v in (services["gateway_dev"].get("volumes") or [])
    if str(v.get("target")) == "/etc/otomo/environments"
]
registry_mount_ok = (
    len(registry_mounts) == 1
    and registry_mounts[0].get("read_only")
    and str(registry_mounts[0].get("source", "")).replace("\\", "/").rstrip("/").endswith("/environments")
)
if not registry_mount_ok:
    fail("gateway_dev: ./environments must be mounted read-only at /etc/otomo/environments")
if registry_file and not registry_file.startswith("/etc/otomo/environments/"):
    fail(f"gateway_dev: GATEWAY_DEV_ENVIRONMENTS_FILE is {registry_file!r}, want a file under /etc/otomo/environments/")
for name, svc in services.items():
    if name == "gateway_dev":
        continue
    if "GATEWAY_DEV_ENVIRONMENTS_FILE" in (svc.get("environment") or {}):
        fail(f"{name}: GATEWAY_DEV_ENVIRONMENTS_FILE is gateway_dev's alone")
    for v in svc.get("volumes") or []:
        if str(v.get("target")) == "/etc/otomo/environments":
            fail(f"{name}: the environment registry directory is mounted on gateway_dev only")
# A remote environment's staging host never belongs in the rendered config: it lives in the
# registry file (git-ignored, outside this rendering), not in compose.yaml.

for host in [h for h in profile["OTOMO_FORBIDDEN_HOSTS"].split(",") if h]:
    if host in json.dumps(cfg):
        fail(f"rendered config names {host}, which profile {profile['OTOMO_ENVIRONMENT']} forbids")

# 17. The optional telemetry service (profile `telemetry`, design/36, docs/guide/telemetry.md). It must
# stay optional and stay small: three services, every one behind the profile, none publishing a port,
# all on otomo-net only, a hard memory ceiling on the long-running one, its own volume mounted by it
# alone, its secrets read-only, and nothing that a host without the profile would have to set (a
# required variable would break `up.sh` on every existing deployment).
TELEMETRY_SERVICES = ("telemetry-provision", "telemetry-migrate", "telemetry")
for name in TELEMETRY_SERVICES:
    if name not in services:
        fail(f"{name} is missing from compose.yaml")
        continue
    svc = services[name]
    if svc.get("profiles") != ["telemetry"]:
        fail(f"{name}: profiles is {svc.get('profiles')!r}, want ['telemetry']: the service must be opt-in")
    if svc.get("ports"):
        fail(f"{name}: publishes a port; it is reached on otomo-net only")
    if set(svc.get("networks") or {}) != {"otomo-net"}:
        fail(f"{name}: must be on otomo-net only, found {sorted(svc.get('networks') or {})}")
for name in ("telemetry-provision", "telemetry-migrate"):
    if name in services and services[name].get("restart") != "no":
        fail(f"{name}: is a one-shot and must be restart: 'no'")
if "telemetry" in services:
    tel = services["telemetry"]
    if services["telemetry-migrate"].get("command") != ["migrate"]:
        fail("telemetry-migrate: command must be [\"migrate\"]")
    limits = ((tel.get("deploy") or {}).get("resources") or {}).get("limits") or {}
    try:
        mem = int(limits.get("memory"))
    except (TypeError, ValueError):
        mem = 0
    if not 0 < mem <= 128 * 1024 * 1024:
        fail(f"telemetry: memory limit is {limits.get('memory')!r}, want a ceiling of at most 128 MB: the service's cost is part of its contract")
    if tel.get("restart") == "no":
        fail("telemetry: is a long-running service, not a one-shot")
    deps = tel.get("depends_on") or {}
    for dep in ("postgres", "valkey"):
        if (deps.get(dep) or {}).get("condition") != "service_healthy":
            fail(f"telemetry: must depend on {dep} being healthy")
    if (deps.get("telemetry-migrate") or {}).get("condition") != "service_completed_successfully":
        fail("telemetry: must depend on telemetry-migrate having completed")
    if (services["telemetry-migrate"].get("depends_on") or {}).get("telemetry-provision", {}).get("condition") != "service_completed_successfully":
        fail("telemetry-migrate: must depend on telemetry-provision having completed: the role and database are created there")
    tenv = env_of("telemetry")
    if tenv.get("TELEMETRY_LISTEN_ADDR") != ":8080" or tenv.get("TELEMETRY_METRICS_ADDR") != ":9090":
        fail("telemetry: listeners must be :8080 (public, routed by the gateways) and :9090 (metrics, never routed)")
    if not tenv.get("TELEMETRY_VALKEY_URL", "").endswith("/4"):
        fail("telemetry: TELEMETRY_VALKEY_URL must use Valkey database 4 (0 and 1 are Session's, 2 the Matchmaker's, 3 chat's)")
    if not tenv.get("GOMEMLIMIT"):
        fail("telemetry: GOMEMLIMIT is not set; the Go runtime's soft ceiling belongs under the container's hard one")
    vols = [v for v in (tel.get("volumes") or []) if v.get("source") == "telemetry-data"]
    if len(vols) != 1 or vols[0].get("read_only") or vols[0].get("target") != tenv.get("TELEMETRY_LOG_ROOT"):
        fail("telemetry: telemetry-data must be mounted read-write exactly once, at TELEMETRY_LOG_ROOT")
    for other, osvc in services.items():
        if other != "telemetry" and any(v.get("source") == "telemetry-data" for v in (osvc.get("volumes") or [])):
            fail(f"{other}: mounts telemetry-data; only telemetry may")
    for v in tel.get("volumes") or []:
        if v.get("type") == "bind" and not v.get("read_only"):
            fail(f"telemetry: bind mount {v.get('target')} is read-write; only the telemetry-data volume is writable")
    if tenv.get("TELEMETRY_HMAC_KEY_FILE") != "/run/secrets/telemetry/hmac.key":
        fail("telemetry: TELEMETRY_HMAC_KEY_FILE must be /run/secrets/telemetry/hmac.key, which generate-secrets.sh writes")
    if any(k.endswith("_SERVICE_KEY_PATHS") or k.endswith("_KEY_PATH") for k in tenv):
        fail("telemetry: names a service key; it has no internal listener and no callers but the gateways")
# Both gateways name the service's PUBLIC listener, never its metrics listener, whether or not the profile
# is on (the upstream name must resolve at start-up or the gateway does not boot).
for gw, key in (("gateway", "GATEWAY_UPSTREAM_TELEMETRY_URL"), ("gateway_dev", "GATEWAY_DEV_UPSTREAM_TELEMETRY_URL")):
    if env_of(gw).get(key) != "http://telemetry:8080":
        fail(f"{gw}: {key} is {env_of(gw).get(key)!r}, want http://telemetry:8080 (the public listener)")
# A host that has not switched the profile on must need nothing new in deploy/.env: nothing in the
# telemetry services may be a required (`:?`) variable. `config` renders the defaults, so a rendered
# empty password is the proof, and the postgres container must not have grown a telemetry variable.
if "TELEMETRY_RW_PASSWORD" in env_of("postgres"):
    fail("postgres: has TELEMETRY_RW_PASSWORD; that would recreate the container on every existing host, profile or not (the telemetry-provision one-shot owns this)")

# 19. The optional fleet service (profile `fleet`, design/40, docs/guide/add-a-region.md). Opt-in and small
# like telemetry: three services behind the profile, on otomo-net only, a hard memory ceiling, its CA
# mounted read-only, no service key, and nothing a host without the profile has to set. Its one published
# port is the regional link (section 3), on its link listener and on no other.
FLEET_SERVICES = ("fleet-provision", "fleet-migrate", "fleet")
for name in FLEET_SERVICES:
    if name not in services:
        fail(f"{name} is missing from compose.yaml")
        continue
    svc = services[name]
    if svc.get("profiles") != ["fleet"]:
        fail(f"{name}: profiles is {svc.get('profiles')!r}, want ['fleet']: the service must be opt-in")
    if set(svc.get("networks") or {}) != {"otomo-net"}:
        fail(f"{name}: must be on otomo-net only, found {sorted(svc.get('networks') or {})}")
    if name != "fleet" and svc.get("ports"):
        fail(f"{name}: publishes a port; only the fleet service's link listener may")
for name in ("fleet-provision", "fleet-migrate"):
    if name in services and services[name].get("restart") != "no":
        fail(f"{name}: is a one-shot and must be restart: 'no'")
if "fleet" in services:
    fl = services["fleet"]
    fenv = env_of("fleet")
    if services["fleet-migrate"].get("command") != ["migrate"]:
        fail("fleet-migrate: command must be [\"migrate\"]")
    if (services["fleet-migrate"].get("depends_on") or {}).get("fleet-provision", {}).get("condition") != "service_completed_successfully":
        fail("fleet-migrate: must depend on fleet-provision having completed: the role and database are created there")
    if ((fl.get("depends_on") or {}).get("fleet-migrate") or {}).get("condition") != "service_completed_successfully":
        fail("fleet: must depend on fleet-migrate having completed")
    limits = ((fl.get("deploy") or {}).get("resources") or {}).get("limits") or {}
    try:
        mem = int(limits.get("memory"))
    except (TypeError, ValueError):
        mem = 0
    if not 0 < mem <= 64 * 1024 * 1024:
        fail(f"fleet: memory limit is {limits.get('memory')!r}, want a ceiling of at most 64 MB")
    if fenv.get("FLEET_LISTEN_ADDR") != ":8080" or fenv.get("FLEET_METRICS_ADDR") != ":9090" or fenv.get("FLEET_LINK_ADDR") != ":7443":
        fail("fleet: listeners must be :8080 (staff API, routed by gateway_dev), :7443 (the regional link, published) and :9090 (metrics, never routed)")
    for p in fl.get("ports") or []:
        if p.get("target") != 7443 or (p.get("protocol") or "tcp") != "tcp":
            fail(f"fleet: publishes {p.get('target')}/{p.get('protocol')}; only the link listener (7443/tcp) may be published")
    if fenv.get("FLEET_CA_KEY_FILE") != "/run/secrets/fleet/ca.key" or fenv.get("FLEET_CA_CERT_FILE") != "/run/secrets/fleet/ca.crt":
        fail("fleet: the CA must be read from /run/secrets/fleet, which generate-secrets.sh writes")
    ca_mounts = [v for v in (fl.get("volumes") or []) if v.get("target") == "/run/secrets/fleet"]
    if len(ca_mounts) != 1 or not ca_mounts[0].get("read_only"):
        fail("fleet: secrets/fleet must be mounted read-only at /run/secrets/fleet exactly once")
    for v in fl.get("volumes") or []:
        if not v.get("read_only"):
            fail(f"fleet: mount {v.get('target')} is read-write; the control plane side writes nothing to disk")
    if any(k.endswith("_KEY_PATH") or k.endswith("_KEY_PATHS") or k.endswith("_KEY_FILE") and k != "FLEET_CA_KEY_FILE" for k in fenv):
        fail("fleet: names a service key; its only callers are gateway_dev (staff tokens) and regions (certificates)")
    for other, osvc in services.items():
        if other != "fleet" and any(str(v.get("source") or "").replace("\\", "/").rstrip("/").endswith("/secrets/fleet") for v in (osvc.get("volumes") or [])):
            fail(f"{other}: mounts secrets/fleet; only fleet may read the CA key")
if env_of("gateway_dev").get("GATEWAY_DEV_UPSTREAM_FLEET_URL") != "http://fleet:8080":
    fail("gateway_dev: GATEWAY_DEV_UPSTREAM_FLEET_URL must be http://fleet:8080 (the fleet service's staff listener)")
if "FLEET_RW_PASSWORD" in env_of("postgres"):
    fail("postgres: has FLEET_RW_PASSWORD; that would recreate the container on every existing host, profile or not (fleet-provision owns this)")

# 20. The optional AI egress service (profile `ai`, design/45). Opt-in, small, otomo-net only, and the
# only service that mounts the provider keys: no other container may see deploy/secrets/ai, so a key
# cannot leave by any other path.
AI_SERVICES = ("ai-provision", "ai-egress-migrate", "ai-egress")
for name in AI_SERVICES:
    if name not in services:
        fail(f"{name} is missing from compose.yaml")
        continue
    svc = services[name]
    if svc.get("profiles") != ["ai"]:
        fail(f"{name}: profiles is {svc.get('profiles')!r}, want ['ai']: the service must be opt-in")
    if svc.get("ports"):
        fail(f"{name}: publishes a port; it is reached on otomo-net only")
    if set(svc.get("networks") or {}) != {"otomo-net"}:
        fail(f"{name}: must be on otomo-net only, found {sorted(svc.get('networks') or {})}")
if "ai-egress" in services:
    aenv = env_of("ai-egress")
    if aenv.get("AI_EGRESS_ENABLED") != "false":
        fail("ai-egress: AI_EGRESS_ENABLED must default to false")
    limits = ((services["ai-egress"].get("deploy") or {}).get("resources") or {}).get("limits") or {}
    try:
        mem = int(limits.get("memory"))
    except (TypeError, ValueError):
        mem = 0
    if not 0 < mem <= 128 * 1024 * 1024:
        fail(f"ai-egress: memory limit is {limits.get('memory')!r}, want a ceiling of at most 128 MB")
    for v in services["ai-egress"].get("volumes") or []:
        if v.get("type") == "bind" and not v.get("read_only"):
            fail(f"ai-egress: bind mount {v.get('target')} is read-write")
for other, osvc in services.items():
    if other == "ai-egress":
        continue
    for v in osvc.get("volumes") or []:
        if str(v.get("source") or "").replace("\\", "/").rstrip("/").endswith("/secrets/ai"):
            fail(f"{other}: mounts deploy/secrets/ai; only ai-egress may hold provider keys")
if env_of("gateway_dev").get("GATEWAY_DEV_UPSTREAM_AI_EGRESS_URL") != "http://ai-egress:8080":
    fail("gateway_dev: GATEWAY_DEV_UPSTREAM_AI_EGRESS_URL must be http://ai-egress:8080 (the public listener)")
if "AI_EGRESS_RW_PASSWORD" in env_of("postgres"):
    fail("postgres: has AI_EGRESS_RW_PASSWORD; the ai-provision one-shot owns that role")

if problems:
    print("check-compose: FAILED", file=sys.stderr)
    for problem in problems:
        print(f"  {problem}", file=sys.stderr)
    sys.exit(1)

print("check-compose: ok")
PY
