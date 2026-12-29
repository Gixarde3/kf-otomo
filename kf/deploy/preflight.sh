#!/bin/sh
# Can this machine run otomo beside Kick-Flight? Changes nothing.
set -eu
. "$(dirname -- "$0")/lib.sh"
bad=0; note() { echo "  $1"; }; fail() { echo "  PROBLEM: $1"; bad=1; }
echo "machine: $(uname -m), $(nproc) CPUs"
mem=$(awk '/MemAvailable/ {print int($2/1024)}' /proc/meminfo); swap=$(awk '/SwapFree/ {print int($2/1024)}' /proc/meminfo)
note "memory available: $mem MB, swap free: $swap MB"
[ "$mem" -ge 700 ] || fail "otomo needs about 500 MB while it runs"
[ $((mem + swap)) -ge 2500 ] || fail "building needs about 2.5 GB of memory and swap together; add swap (runbook, step 1)"
disk=$(df -Pm "$(docker info -f '{{.DockerRootDir}}')" | awk 'NR==2 {print $4}'); note "disk free for Docker: $disk MB"
[ "$disk" -ge 7000 ] || fail "building needs about 7 GB free; most of it is given back afterwards (runbook, step 1)"
v=$(docker compose version --short | tr -d v); note "docker compose $v"
[ "$(printf '2.24.4\n%s\n' "$v" | sort -V | head -n1)" = 2.24.4 ] || fail "docker compose 2.24.4 or newer is needed"
docker buildx version >/dev/null 2>&1 || fail "the docker buildx plugin is missing"
for p in 5000 8090 18091 18093; do
    if ss -ltnH "sport = :$p" 2>/dev/null | grep -q . && ! docker ps --format '{{.Names}} {{.Ports}}' | grep '^otomo-' | grep -q ":$p->"; then fail "port $p is already in use"; fi
done
for n in 172.31.250 172.31.251 172.31.252; do
    ip route 2>/dev/null | grep -v 'dev br-' | grep -q "^$n\." && fail "the network $n.0 is already routed on this machine"
done
[ "$bad" = 0 ] && echo "OK: ready for kf/deploy/up.sh" || { echo "Fix the problems above first."; exit 1; }
