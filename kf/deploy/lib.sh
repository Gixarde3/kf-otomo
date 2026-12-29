# Shared by the scripts beside it. Sourced, never run.
ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
export OTOMO_PROFILE=production OTOMO_PROFILES_DIR="$ROOT/kf/deploy/profiles" COMPOSE_PARALLEL_LIMIT=1
SECRETS=$ROOT/deploy/secrets
die() { echo "ERROR: $*" >&2; exit 1; }
[ "$(id -u)" = 0 ] || die "run this with sudo: otomo's keys are readable by root only"
command -v docker >/dev/null || die "docker is not installed"
command -v python3 >/dev/null || die "python3 is not installed"

# set_env <file> <KEY> <value>: replaces or adds one line, keeping the file's owner and mode.
set_env() {
    if grep -q "^$2=" "$1"; then
        _t=$(mktemp); awk -v k="$2" -v v="$3" 'index($0, k "=") == 1 { print k "=" v; next } { print }' "$1" > "$_t"
        cat "$_t" > "$1"; rm -f "$_t"
    else
        [ -z "$(tail -c1 "$1")" ] || echo >> "$1"
        printf '%s=%s\n' "$2" "$3" >> "$1"
    fi
}
get_env() { sed -n "s/^$2=//p" "$1" 2>/dev/null | tail -n 1; }
