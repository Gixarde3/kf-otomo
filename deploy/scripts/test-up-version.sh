#!/bin/sh
# Tests for `up.sh --version` (installing a released version) and images-lib.sh, through
# up.sh's --dry-run.
#
# No Docker, no network, no cosign: `docker`, `curl` and `cosign` are FAKES on PATH that log
# every call, in a sandbox copy of deploy/. The fake `docker compose config` renders a small
# stand-in for compose.yaml from the OTOMO_IMAGE_* variables up.sh exported, so what this proves
# is argument handling, lock parsing and refusal, the signature policy, and which services are
# pulled or built. What it cannot prove is that the real Compose, registry and cosign behave as
# the fakes say; that is a real install (docs/guide/install-a-release.md).
#
# Usage: sh deploy/scripts/test-up-version.sh

set -u

SCRIPT_DIR=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
DEPLOY_DIR=$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)

BASE=$(mktemp -d "${TMPDIR:-/tmp}/up-version-test.XXXXXX")
trap '[ -n "${KEEP:-}" ] || rm -rf "$BASE"' EXIT INT TERM
failures=0
fail() { echo "  FAIL: $1" >&2; failures=$((failures + 1)); }
pass() { echo "  ok: $1"; }
has() { grep -q -- "$2" "$1"; } # file pattern

# --- fakes -------------------------------------------------------------------------
FAKEBIN=$BASE/bin
COSIGNBIN=$BASE/cosign-bin
mkdir -p "$FAKEBIN" "$COSIGNBIN"
cat >"$FAKEBIN/docker" <<'EOF'
#!/bin/sh
echo "docker $*" >>"$F/calls"
[ "$1" = compose ] || exit 0
shift
while [ $# -gt 0 ]; do case $1 in --env-file | -f) shift 2 ;; *) break ;; esac; done
case $1 in
    version) echo "Docker Compose version v2.40.0" ;;
    config)
        # A stand-in for the rendering of compose.yaml: the shapes images_plan must tell apart.
        cat <<YAML
name: otomo
services:
  auth:
    build:
      context: /src/services/auth
    image: ${OTOMO_IMAGE_AUTH:-127.0.0.1:5000/otomo-auth:local}
  auth-migrate:
    build:
      context: /src/services/auth
    image: ${OTOMO_IMAGE_AUTH:-127.0.0.1:5000/otomo-auth:local}
  cloudflared-token-check:
    image: ${OTOMO_IMAGE_EDGE:-127.0.0.1:5000/otomo-edge:local}
  edge-proxy:
    build:
      context: /src/services/edge
    image: ${OTOMO_IMAGE_EDGE:-127.0.0.1:5000/otomo-edge:local}
  postgres:
    image: postgres:17
  wiki-site:
    build:
      context: /src/services/wiki
    image: "${OTOMO_IMAGE_WIKI_SITE:-127.0.0.1:5000/otomo-wiki-site:local}"
networks:
  otomo-net:
    name: otomo-net
YAML
        ;;
    *) echo "fake docker: compose $1 must not run in a dry run" >&2; exit 97 ;;
esac
EOF
cat >"$FAKEBIN/curl" <<'EOF'
#!/bin/sh
echo "curl $*" >>"$F/calls"
out=
while [ $# -gt 0 ]; do case $1 in -o) out=$2; shift 2 ;; *) url=$1; shift ;; esac; done
[ -f "$F/remote.lock" ] || exit 22
cp "$F/remote.lock" "$out"
EOF
cat >"$COSIGNBIN/cosign" <<'EOF'
#!/bin/sh
echo "cosign $*" >>"$F/calls"
for last; do :; done
case $last in *"${FAKE_COSIGN_FAIL:-NEVER}"*) echo "Error: no matching signatures" >&2; exit 1 ;; esac
exit 0
EOF
chmod +x "$FAKEBIN/docker" "$FAKEBIN/curl" "$COSIGNBIN/cosign"

# --- sandbox -----------------------------------------------------------------------
SB=$BASE/deploy
mkdir -p "$SB"
cp -R "$DEPLOY_DIR/scripts" "$DEPLOY_DIR/profiles" "$SB/"
cp "$DEPLOY_DIR/compose.yaml" "$DEPLOY_DIR/.env.example" "$SB/"
cp "$SB/.env.example" "$SB/.env"
F=$BASE/state
export F
mkdir -p "$F"

D1=$(printf 'a%.0s' $(seq 64))
D2=$(printf 'b%.0s' $(seq 64))
D3=$(printf 'c%.0s' $(seq 64))
LOCK=$BASE/images.lock
cat >"$LOCK" <<EOF
# otomo release images
# version=v1.2.3
auth=ghcr.io/example/otomo-auth@sha256:$D1
edge=ghcr.io/example/otomo-edge@sha256:$D2
EOF

OUT=$BASE/out
# up [args...]: run up.sh in the sandbox with the fakes (and fake cosign) on PATH. RC is its status.
up() {
    : >"$F/calls"
    (cd "$SB" && OTOMO_PROFILE=dev PATH="$FAKEBIN:$COSIGNBIN:$PATH" sh ./scripts/up.sh "$@") >"$OUT" 2>&1
    RC=$?
}
# up_nocosign [args...]: the same with no cosign anywhere on PATH.
up_nocosign() {
    : >"$F/calls"
    (cd "$SB" && OTOMO_PROFILE=dev PATH="$FAKEBIN:/usr/bin:/bin" sh ./scripts/up.sh "$@") >"$OUT" 2>&1
    RC=$?
}
ok_rc() { # label want
    if [ "$RC" -eq "$2" ]; then pass "$1"; else fail "$1 (exit $RC, want $2): $(tail -n 3 "$OUT")"; fi
}
out_has() { # label pattern
    if has "$OUT" "$2"; then pass "$1"; else fail "$1: output lacks '$2': $(tail -n 5 "$OUT")"; fi
}
out_lacks() { # label pattern
    if has "$OUT" "$2"; then fail "$1: output has '$2'"; else pass "$1"; fi
}
calls_lack() { # label pattern
    if has "$F/calls" "$2"; then fail "$1: called '$2'"; else pass "$1"; fi
}

echo "== arguments"
up --help
ok_rc "--help exits 0" 0
out_has "--help prints usage" "usage: deploy/scripts/up.sh"
up --frobnicate
ok_rc "an unknown argument is refused" 1
out_has "the unknown argument is named" "unknown argument: --frobnicate"
up --version
ok_rc "--version without a value is refused" 1
up --version 1.2.3 --dry-run
ok_rc "a version without the v is refused" 1
out_has "the bad version is named" "must look like v1.2.3"
up --version 'v1.2.3;rm' --dry-run
ok_rc "a version with shell characters is refused" 1

echo "== dry run without a version: unchanged behaviour"
up --dry-run
ok_rc "dry run exits 0" 0
out_has "it would build everything" "compose.yaml build$"
out_has "it would start with a plain up -d" "compose.yaml up -d$"
out_lacks "no --no-build without a version" "no-build"
calls_lack "no lock is fetched" "curl"
calls_lack "no compose config is rendered" "compose.* config"

echo "== dry run installing a version from a local lock"
up --version v1.2.3 --lock "$LOCK" --dry-run
ok_rc "dry run with a lock exits 0" 0
out_has "auth's variable is set from the lock" "OTOMO_IMAGE_AUTH=ghcr.io/example/otomo-auth@sha256:$D1"
out_has "edge's variable is set from the lock" "OTOMO_IMAGE_EDGE=ghcr.io/example/otomo-edge@sha256:$D2"
out_has "pinned and third-party services are pulled" "pull auth auth-migrate cloudflared-token-check edge-proxy postgres$"
out_has "the operator's own site is still built here" "build wiki-site$"
out_has "services start with --no-build" "up -d --no-build$"
if has "$F/calls" "cosign verify --certificate-identity https://github.com/otomo-live/otomo/.github/workflows/images.yml@refs/tags/v1.2.3 --certificate-oidc-issuer https://token.actions.githubusercontent.com ghcr.io/example/otomo-auth@sha256:$D1"; then
    pass "auth's digest is verified against the release workflow's identity at that tag"
else
    fail "cosign was not asked to verify auth with the release identity: $(cat "$F/calls")"
fi
[ "$(grep -c '^cosign verify' "$F/calls")" -eq 2 ] && pass "every image in the lock is verified" || fail "want 2 cosign verify calls: $(cat "$F/calls")"
calls_lack "a dry run pulls nothing" "compose.* pull"
calls_lack "a dry run builds nothing" "compose.* build"
out_has "the checkout not being at the tag is said" "not at a release tag"
[ -f "$SB/.rendered/images.lock" ] && pass "the lock is kept in .rendered/" || fail "no .rendered/images.lock"

echo "== the version comes from the lock, or from OTOMO_VERSION"
up --lock "$LOCK" --dry-run
ok_rc "--lock alone reads the version from the file" 0
has "$F/calls" "refs/tags/v1.2.3 " && pass "and verifies against that version" || fail "identity without the lock's version: $(cat "$F/calls")"
cp "$LOCK" "$F/remote.lock"
(cd "$SB" && : >"$F/calls" && OTOMO_VERSION=v1.2.3 OTOMO_PROFILE=dev PATH="$FAKEBIN:$COSIGNBIN:$PATH" sh ./scripts/up.sh --dry-run) >"$OUT" 2>&1
RC=$?
ok_rc "OTOMO_VERSION installs like --version" 0
has "$F/calls" "curl .*https://github.com/otomo-live/otomo/releases/download/v1.2.3/images.lock" \
    && pass "the lock is fetched from the release by default" || fail "default lock URL: $(cat "$F/calls")"
(cd "$SB" && : >"$F/calls" && OTOMO_RELEASE_REPO=example/fork OTOMO_PROFILE=dev PATH="$FAKEBIN:$COSIGNBIN:$PATH" sh ./scripts/up.sh --version v1.2.3 --dry-run) >"$OUT" 2>&1
RC=$?
ok_rc "OTOMO_RELEASE_REPO is accepted" 0
has "$F/calls" "releases/download/v1.2.3" && has "$F/calls" "github.com/example/fork/.github/workflows/images.yml@refs/tags/v1.2.3" \
    && pass "OTOMO_RELEASE_REPO moves both the lock URL and the signing identity" || fail "fork repo: $(cat "$F/calls")"
rm -f "$F/remote.lock"
up --version v1.2.3 --dry-run
ok_rc "a release without a lock is refused" 1
out_has "the failed download is explained" "could not download"

echo "== a lock that is wrong is refused"
up --version v9.9.9 --lock "$LOCK" --dry-run
ok_rc "a lock for another version is refused" 1
out_has "both versions are named" "lock file is for v1.2.3, not v9.9.9"
printf '%s\n' "# version=v1.2.3" "auth=ghcr.io/example/otomo-auth:v1.2.3" >"$BASE/bad.lock"
up --lock "$BASE/bad.lock" --dry-run
ok_rc "a tag instead of a digest is refused" 1
out_has "the bad line is named" "line 2 is not"
printf '%s\n' "# version=v1.2.3" 'auth=$(touch /tmp/x)@sha256:'"$D1" >"$BASE/bad.lock"
up --lock "$BASE/bad.lock" --dry-run
ok_rc "a line with shell characters is refused" 1
printf '%s\n' "# version=v1.2.3" "auth=ghcr.io/example/otomo-auth@sha256:$D1" "auth=ghcr.io/example/otomo-auth@sha256:$D2" >"$BASE/bad.lock"
up --lock "$BASE/bad.lock" --dry-run
ok_rc "a name given twice is refused" 1
out_has "the duplicate is named" "names auth twice"
printf '%s\n' "# version=v1.2.3" "comment-only" | sed '2d' >"$BASE/bad.lock"
up --lock "$BASE/bad.lock" --dry-run
ok_rc "an empty lock is refused" 1
printf '%s\r\n' "# version=v1.2.3" "auth=ghcr.io/example/otomo-auth@sha256:$D1" "newthing=ghcr.io/example/otomo-newthing@sha256:$D3" >"$BASE/crlf.lock"
up --lock "$BASE/crlf.lock" --dry-run
ok_rc "CRLF line ends and an image this checkout does not know are tolerated" 0
out_has "the unknown image is reported" "newthing is in the lock but"
[ "$(grep -c '^cosign verify' "$F/calls")" -eq 1 ] && pass "a skipped image is not verified" || fail "want 1 cosign call: $(cat "$F/calls")"
up --lock "$BASE/missing.lock" --dry-run
ok_rc "a missing lock file is refused" 1

echo "== signatures"
up_nocosign --version v1.2.3 --lock "$LOCK" --dry-run
ok_rc "without cosign, installing is refused" 1
out_has "the refusal names --no-verify" "pass --no-verify"
up_nocosign --version v1.2.3 --lock "$LOCK" --no-verify --dry-run
ok_rc "without cosign, --no-verify installs" 0
out_has "--no-verify warns" "NOT checked"
(cd "$SB" && : >"$F/calls" && FAKE_COSIGN_FAIL=otomo-edge OTOMO_PROFILE=dev PATH="$FAKEBIN:$COSIGNBIN:$PATH" sh ./scripts/up.sh --version v1.2.3 --lock "$LOCK" --dry-run) >"$OUT" 2>&1
RC=$?
ok_rc "an image that does not verify stops the install" 1
out_has "the failing image is named" "signature of ghcr.io/example/otomo-edge"
(cd "$SB" && : >"$F/calls" && OTOMO_COSIGN_IDENTITY=https://example.com/id OTOMO_PROFILE=dev PATH="$FAKEBIN:$COSIGNBIN:$PATH" sh ./scripts/up.sh --lock "$LOCK" --dry-run) >"$OUT" 2>&1
RC=$?
ok_rc "OTOMO_COSIGN_IDENTITY is accepted" 0
has "$F/calls" "certificate-identity https://example.com/id " && pass "OTOMO_COSIGN_IDENTITY replaces the identity" || fail "identity override: $(cat "$F/calls")"

echo "== a dry run changes nothing"
rm -f "$SB/.env"
up --version v1.2.3 --lock "$LOCK" --dry-run
ok_rc "a dry run without .env is refused" 1
[ ! -f "$SB/.env" ] && pass "and no .env was generated" || fail "a dry run generated .env"

echo "== compose.yaml: every image variable this lock format can set exists"
for name in auth admin_auth session allocator ops matchmaker chat economy telemetry gameplay_proxy config patch dashboard adminui gateway gateway_dev edge wiki-docs mcp; do
    var="OTOMO_IMAGE_$(printf '%s' "$name" | tr 'a-z-' 'A-Z_')"
    grep -q "\${$var:-127.0.0.1:5000/otomo-$name:" "$DEPLOY_DIR/compose.yaml" || fail "compose.yaml has no $var defaulting to the local $name image"
done
pass "every published image has its variable"

echo
if [ "$failures" -ne 0 ]; then
    echo "test-up-version: $failures FAILED" >&2
    exit 1
fi
echo "test-up-version: all passed"
