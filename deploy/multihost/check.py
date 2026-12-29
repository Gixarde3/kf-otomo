#!/usr/bin/env python3
"""Static checks of the two-host split (deploy/multihost, design/48 §8).

Docker Compose and WireGuard are not needed: this reads deploy/compose.yaml, the two overrides, the
hop configuration templates, deploy/observability/prometheus.yml and secrets.edge.list, and checks
what keeps the split whole when compose.yaml changes:

  1. Every service of compose.yaml runs on exactly one host: switched off on the other by its
     override (the registry, a local image cache, runs on both).
  2. No core-host service waits on an edge-host service; every edge-host service that waits on a
     core-host one has its depends_on dropped by the edge override.
  3. Every call that crosses hosts goes through the hop: each http://<name>:<port> an edge-host
     service names for a core-host service (and each core-host name, target or scrape job for an
     edge-host service) is forwarded by the calling host's hop, under a network alias it carries, and
     served by the other host's hop to that host. And no hop serves or forwards anything else.
  4. The edge host receives exactly the secret files its services read (secrets.edge.list).
  5. The hop publishes one port, on the WireGuard address, and its serve listener binds the fixed
     address the override gives it; no other service publishes a port it did not on one host.
  6. The profile model (docs/architecture/optional-services.md): a core-host service behind a compose
     profile is carried by the edge hop under an alias that bundle.sh can switch off
     (${OTOMO_HOP_ALIAS_<SERVICE>:-<service>}, listed in HOP_OPTIONAL_SERVICES), so on an edge host
     whose core host runs it with the profile off its name does not resolve, as on one host; and
     every always-on service is aliased plainly. For every combination of the optional profiles,
     no edge-host service that runs then waits on a core-host service, and no core-host service that
     runs waits on an edge-host one.

The fleet service's link listener (regions and member control planes, design/40 and design/43's
relay paths /v1/relay/*) is not a cross-host call between the two hosts: it is published on the core
host and dialled from outside, so it is not on the hop, and rule 3 finds no service that names it.

Exit 0 when clean, 1 with a list of findings. Usage: deploy/multihost/check.py [deploy dir]
"""

import json
import os
import re
import sys

import yaml

DEPLOY = sys.argv[1] if len(sys.argv) > 1 else os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")


class Tagged:
    def __init__(self, tag, value):
        self.tag, self.value = tag, value


def tag_constructor(loader, node):
    if isinstance(node, yaml.SequenceNode):
        value = loader.construct_sequence(node)
    elif isinstance(node, yaml.MappingNode):
        value = loader.construct_mapping(node)
    else:
        value = loader.construct_scalar(node)
    return Tagged(node.tag, value)


class Loader(yaml.SafeLoader):
    pass


Loader.add_constructor("!override", tag_constructor)
Loader.add_constructor("!reset", tag_constructor)


def load(path):
    with open(os.path.join(DEPLOY, path), encoding="utf-8") as f:
        return yaml.load(f, Loader=Loader)


problems = []


def fail(msg):
    problems.append(msg)


base = load("compose.yaml")["services"]
core = load("multihost/compose.core.yaml")
edge = load("multihost/compose.edge.yaml")
hop_cfg = {}
for role in ("core", "edge"):
    with open(os.path.join(DEPLOY, "multihost", "hop", f"{role}.json.in"), encoding="utf-8") as f:
        hop_cfg[role] = json.loads(f.read().replace("@CORE_WG@", "10.20.0.1").replace("@EDGE_WG@", "10.20.0.2"))


def switched_off(override):
    out = set()
    for name, svc in (override.get("services") or {}).items():
        p = (svc or {}).get("profiles")
        if isinstance(p, Tagged) and p.tag == "!override":
            out.add(name)
    return out


off_core, off_edge = switched_off(core), switched_off(edge)
EDGE = off_core  # switched off on the core host: they run on the edge host
CORE = off_edge
BOTH = {"registry"}

# 1. every service on exactly one host
for name in base:
    if name in BOTH:
        if name in EDGE | CORE:
            fail(f"{name}: runs on both hosts, so neither override may switch it off")
        continue
    where = [h for h, s in (("edge", EDGE), ("core", CORE)) if name in s]
    if len(where) != 1:
        fail(f"{name}: must run on exactly one host (switched off by the other host's override); runs on {['core', 'edge'] if not where else ['core' if w == 'edge' else 'edge' for w in where]}")
for name in EDGE | CORE:
    if name not in base:
        fail(f"{name}: an override names it, but compose.yaml has no such service")
for role, override in (("core", core), ("edge", edge)):
    if "hop" not in (override.get("services") or {}):
        fail(f"compose.{role}.yaml: has no hop service")


def depends(svc):
    d = svc.get("depends_on") or []
    return set(d) if isinstance(d, list) else set(d.keys())


# 2. waiting across hosts
for name in CORE:
    for dep in depends(base[name]) & EDGE:
        fail(f"{name} (core host) depends on {dep} (edge host)")
for name in EDGE:
    deps = depends(base[name]) & CORE
    ov = ((edge.get("services") or {}).get(name) or {}).get("depends_on")
    if deps and not (isinstance(ov, Tagged) and ov.tag == "!reset"):
        fail(f"{name} (edge host) depends on {sorted(deps)} on the core host; reset its depends_on in compose.edge.yaml")


# 3. calls across hosts
ALIAS_VAR = re.compile(r"^\$\{(OTOMO_HOP_ALIAS_[A-Z_]+):-([a-z0-9_-]+)\}$")


def aliases_of(svc):
    """Network -> the names an alias list gives, a switchable alias resolved to its default."""
    out = {}
    for net, cfg in (svc.get("networks") or {}).items():
        names = set()
        for a in (cfg or {}).get("aliases") or []:
            m = ALIAS_VAR.match(str(a))
            names.add(m.group(2) if m else str(a))
        out[net] = names
    return out


def switchable_aliases(svc):
    out = {}
    for cfg in (svc.get("networks") or {}).values():
        for a in (cfg or {}).get("aliases") or []:
            m = ALIAS_VAR.match(str(a))
            if m:
                out[m.group(2)] = m.group(1)
    return out


# Names on the core host other than service names, reachable on a network.
CORE_ALIASES = {"auth-via-gateway": "auth"}
URL = re.compile(r"http://([a-z0-9_.-]+):(\d+)")


def env_values(svc):
    env = svc.get("environment") or {}
    if isinstance(env, list):
        env = dict(e.split("=", 1) for e in env if "=" in e)
    return [str(v) for v in env.values() if v is not None]


def calls(names, targets):
    """Every name:port the services in names address among targets (service names or aliases)."""
    out = set()
    for name in names:
        for v in env_values(base[name]):
            for host, port in URL.findall(v):
                svc = CORE_ALIASES.get(host, host)
                if svc in targets:
                    out.add((name, f"{host}:{port}"))
    return out


edge_calls = calls(EDGE, CORE)
core_calls = calls(CORE, EDGE)
# Prometheus scrapes by name too.
for doc in yaml.safe_load_all(open(os.path.join(DEPLOY, "observability", "prometheus.yml"), encoding="utf-8")):
    for job in (doc or {}).get("scrape_configs") or []:
        for sc in job.get("static_configs") or []:
            for t in sc.get("targets") or []:
                host = t.split(":")[0]
                if host in EDGE:
                    core_calls.add(("prometheus", t))


def forwarded(cfg):
    out = {}
    for fw in cfg.get("forward") or []:
        port = fw["listen"].rsplit(":", 1)[1]
        for n in fw["names"]:
            out[f"{n}:{port}"] = fw
    return out


def served(cfg):
    return {s["route"]: s for s in cfg.get("serve") or []}


for caller_role, server_role, wanted in (("edge", "core", edge_calls), ("core", "edge", core_calls)):
    fw, sv = forwarded(hop_cfg[caller_role]), served(hop_cfg[server_role])
    hop_svc = ((core if caller_role == "core" else edge).get("services") or {}).get("hop") or {}
    al = aliases_of(hop_svc)
    all_aliases = set().union(*al.values()) if al else set()
    need = {route for _, route in wanted}
    for caller, route in sorted(wanted):
        name = route.split(":")[0]
        if route not in fw:
            fail(f"{caller} on the {caller_role} host calls {route}, which its hop does not forward (hop/{caller_role}.json.in)")
        if route not in sv or caller_role not in sv[route].get("peers", []):
            fail(f"{caller} on the {caller_role} host calls {route}, which the {server_role} hop does not serve to it (hop/{server_role}.json.in)")
        if name not in all_aliases:
            fail(f"{caller} on the {caller_role} host calls {name}, which is no network alias of its hop (compose.{caller_role}.yaml)")
    # Nothing beyond what is called, apart from the release gate's two metrics reads.
    extra_ok = {"allocator:9090", "matchmaker:9090"} if caller_role == "edge" else set()
    for route in sorted(set(fw) - need - extra_ok):
        fail(f"hop/{caller_role}.json.in forwards {route}, which no {caller_role}-host service calls")
    for route in sorted(set(sv) - need - extra_ok):
        fail(f"hop/{server_role}.json.in serves {route}, which no {caller_role}-host service calls")
    if "auth-via-gateway" in all_aliases and "auth-via-gateway" not in al.get("otomo-gateway", set()):
        fail(f"compose.{caller_role}.yaml: auth-via-gateway must be an alias on otomo-gateway only")
    for f in hop_cfg[caller_role].get("forward") or []:
        if "auth-via-gateway" in f["names"] and f["from"] != ["172.31.252.0/24"]:
            fail(f"hop/{caller_role}.json.in: auth-via-gateway must be forwarded from otomo-gateway (172.31.252.0/24) only")

# 4. the edge host's secrets
listed = set()
with open(os.path.join(DEPLOY, "multihost", "secrets.edge.list"), encoding="utf-8") as f:
    for line in f:
        line = line.split("#", 1)[0].strip()
        if line:
            listed.add(line)
needed = set()
for name in EDGE:
    svc = base[name]
    mounts = {}
    for v in svc.get("volumes") or []:
        if isinstance(v, str) and v.startswith("./secrets/"):
            src, dst = v.split(":")[0:2]
            mounts[dst] = src[len("./secrets/"):]
    for v in env_values(svc):
        for path in re.findall(r"/run/secrets/[A-Za-z0-9_./-]+", v):
            for dst, src in mounts.items():
                if path.startswith(dst + "/"):
                    needed.add(src + path[len(dst):])
for f in sorted(needed - listed):
    fail(f"secrets.edge.list: misses {f}, which an edge-host service reads")
for f in sorted(listed - needed):
    fail(f"secrets.edge.list: lists {f}, which no edge-host service reads; the edge host gets only what it needs")

# 5. ports
for role, override in (("core", core), ("edge", edge)):
    hop = (override.get("services") or {}).get("hop") or {}
    ports = hop.get("ports") or []
    if len(ports) != 1 or not str(ports[0]).startswith("${OTOMO_WG_ADDRESS:?") or not str(ports[0]).endswith(":7400:7400"):
        fail(f"compose.{role}.yaml: the hop must publish exactly 7400 on ${{OTOMO_WG_ADDRESS}}, found {ports}")
    ip = ((hop.get("networks") or {}).get("otomo-hop") or {}).get("ipv4_address")
    if hop_cfg[role].get("listen") != f"{ip}:7400":
        fail(f"hop/{role}.json.in listens on {hop_cfg[role].get('listen')}, but the hop's otomo-hop address is {ip}")
    for name, svc in (override.get("services") or {}).items():
        if name != "hop" and (svc or {}).get("ports"):
            fail(f"compose.{role}.yaml: {name} publishes a port; only the hop may, on the WireGuard address")

# 6. the profile model
def profiles_of(name):
    return list(base[name].get("profiles") or [])


edge_hop = (edge.get("services") or {}).get("hop") or {}
switch = switchable_aliases(edge_hop)
with open(os.path.join(DEPLOY, "multihost", "scripts", "bundle.sh"), encoding="utf-8") as f:
    m = re.search(r'^HOP_OPTIONAL_SERVICES="([^"]*)"', f.read(), re.M)
bundle_optional = set(m.group(1).split()) if m else set()
for name in sorted(set().union(*aliases_of(edge_hop).values()) if edge_hop else set()):
    svc = CORE_ALIASES.get(name, name)
    if svc not in base:
        fail(f"compose.edge.yaml: the hop aliases {name}, which is no core-host service")
        continue
    prof = profiles_of(svc)
    if prof:
        if prof != [svc]:
            fail(f"{svc}: behind profile(s) {prof}; the hop's switchable alias assumes a profile named after the service")
        want = "OTOMO_HOP_ALIAS_" + svc.upper().replace("-", "_")
        if switch.get(name) != want:
            fail(f"compose.edge.yaml: {name} runs only with profile {prof} on the core host; alias it as ${{{want}:-{name}}}")
        if svc not in bundle_optional:
            fail(f"bundle.sh: HOP_OPTIONAL_SERVICES does not name {svc}, so its alias is never switched off")
    elif name in switch:
        fail(f"compose.edge.yaml: {name} always runs; alias it plainly, not through {switch[name]}")
for svc in sorted(bundle_optional - set(switch)):
    fail(f"bundle.sh: HOP_OPTIONAL_SERVICES names {svc}, which the edge hop has no switchable alias for")

all_profiles = sorted({p for s in base.values() for p in (s.get("profiles") or [])})


def runs(name, on):
    prof = base[name].get("profiles") or []
    return not prof or any(p in on for p in prof)


import itertools  # noqa: E402

for n in range(len(all_profiles) + 1):
    for combo in itertools.combinations(all_profiles, n):
        on = set(combo)
        for name in CORE:
            if runs(name, on):
                for dep in depends(base[name]) & EDGE:
                    if runs(dep, on):
                        fail(f"profiles {sorted(on)}: {name} (core host) waits on {dep} (edge host)")

if problems:
    print("multihost check: FAILED", file=sys.stderr)
    for p in problems:
        print("  " + p, file=sys.stderr)
    sys.exit(1)
print(f"multihost check: ok ({len(CORE)} core-host services, {len(EDGE)} edge-host services, "
      f"{len({r for _, r in edge_calls})} routes edge to core, {len({r for _, r in core_calls})} core to edge, "
      f"{len(listed)} secret files for the edge host)")
