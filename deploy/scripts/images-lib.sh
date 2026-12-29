#!/bin/sh
# Installing a released version: the images.lock helpers behind `up.sh --version`.
#
# Sourced, never executed, after lib.sh (it uses `die`):
#   . ./scripts/images-lib.sh
#
# A release's images.lock (written by .github/workflows/images.yml) is plain text, one image
# per line, `<name>=<registry>/<path>@sha256:<64 hex>`, plus `#` comments; a `# version=vX.Y.Z`
# comment names the release. <name> is the image's name in compose.yaml: the line
# `auth=ghcr.io/example/otomo-auth@sha256:...` sets OTOMO_IMAGE_AUTH, which every service built
# from services/auth reads. Nothing in the file is ever sourced or evaluated: each line is
# matched against that shape and refused otherwise.

# Who signs the images, and where their releases are. A fork that publishes its own images sets
# OTOMO_RELEASE_REPO (owner/name), or OTOMO_COSIGN_IDENTITY for a different workflow identity.
IMAGES_RELEASE_REPO=${OTOMO_RELEASE_REPO:-otomo-live/otomo}
IMAGES_OIDC_ISSUER=https://token.actions.githubusercontent.com

# images_valid_version <version>: 0 for vX.Y.Z, optionally with a -suffix (v1.2.0-rc.1).
images_valid_version() {
    printf '%s\n' "$1" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
}

# images_lock_url <version>: where the release workflow attaches the lock.
images_lock_url() {
    echo "https://github.com/$IMAGES_RELEASE_REPO/releases/download/$1/images.lock"
}

# images_fetch_lock <path-or-url> <dest>: copy a local lock file, or download one.
images_fetch_lock() {
    case $1 in
        https://* | http://*)
            if command -v curl >/dev/null 2>&1; then
                curl -fsSL --retry 3 -o "$2" "$1" || die "up: could not download $1 (is the version right, and is the release published?)"
            elif command -v wget >/dev/null 2>&1; then
                wget -q -O "$2" "$1" || die "up: could not download $1 (is the version right, and is the release published?)"
            else
                die "up: neither curl nor wget is installed; download $1 yourself and pass --lock <file>"
            fi
            ;;
        *)
            [ -f "$1" ] || die "up: lock file $1 does not exist"
            cp "$1" "$2"
            ;;
    esac
}

# images_lock_version <file>: the release the lock names (`# version=...`), or empty.
images_lock_version() {
    sed -n 's/^# *version=\([^ ]*\) *$/\1/p' "$1" | tail -n 1 | tr -d '\r'
}

# images_var <name>: the compose variable for an image name, e.g. wiki-docs -> OTOMO_IMAGE_WIKI_DOCS.
images_var() {
    echo "OTOMO_IMAGE_$(printf '%s' "$1" | tr 'a-z-' 'A-Z_')"
}

# images_load_lock <file> <compose file>: check every line, then export one OTOMO_IMAGE_* per
# image. Sets IMAGES_REFS (the references, one per line) and IMAGES_COUNT. Dies on any line
# that is not a comment, blank, or `<name>=<ref>@sha256:<digest>`, and on a name given twice.
# A name compose.yaml has no variable for (an image from a newer release) is reported and skipped.
images_load_lock() {
    IMAGES_REFS=
    IMAGES_COUNT=0
    _seen=" "
    _n=0
    while IFS= read -r _line || [ -n "$_line" ]; do
        _n=$((_n + 1))
        _line=$(printf '%s' "$_line" | tr -d '\r')
        case $_line in '' | '#'*) continue ;; esac
        printf '%s\n' "$_line" | grep -Eq '^[a-z0-9][a-z0-9_-]*=[a-z0-9][a-z0-9.:_/-]*@sha256:[0-9a-f]{64}$' \
            || die "up: $1 line $_n is not <name>=<image>@sha256:<digest>: $_line"
        _name=${_line%%=*}
        _ref=${_line#*=}
        case $_seen in *" $_name "*) die "up: $1 names $_name twice" ;; esac
        _seen="$_seen$_name "
        _var=$(images_var "$_name")
        if ! grep -q "\${$_var:-" "$2"; then
            echo "  warning $_name is in the lock but $2 has no $_var; skipped (is this checkout older than the release?)" >&2
            continue
        fi
        export "$_var=$_ref"
        IMAGES_REFS="$IMAGES_REFS$_ref
"
        IMAGES_COUNT=$((IMAGES_COUNT + 1))
        echo "  $_var=$_ref"
    done <"$1"
    [ "$IMAGES_COUNT" -gt 0 ] || die "up: $1 names no image this compose.yaml uses"
}

# images_verify <identity>: cosign verify every reference in IMAGES_REFS against the release
# workflow's keyless identity. Dies on the first one that does not verify.
images_verify() {
    for _ref in $IMAGES_REFS; do
        if _out=$(cosign verify --certificate-identity "$1" --certificate-oidc-issuer "$IMAGES_OIDC_ISSUER" "$_ref" 2>&1 >/dev/null); then
            echo "  ok      signed  $_ref"
        else
            printf '%s\n' "$_out" | tail -n 5 >&2
            die "up: the signature of $_ref does not verify as $1. Not installing. (A fork's images: set OTOMO_RELEASE_REPO or OTOMO_COSIGN_IDENTITY.)"
        fi
    done
}

# images_plan: read `docker compose config` output (rendered YAML) on stdin and print one line
# per service in the active profiles:
#   pull  <service>   a digest-pinned image, or a third-party one
#   build <service>   built from this checkout: compose.yaml builds it and the lock did not pin it
#                     (the game server and the game's own site, whose content is the operator's)
#   skip  <service>   a local image with no build of its own (another service builds it)
images_plan() {
    awk '
        function flush() {
            if (svc == "") return
            if (img ~ /@sha256:/) print "pull " svc
            else if (bld) print "build " svc
            else if (img ~ /^127\.0\.0\.1:5000\//) print "skip " svc
            else print "pull " svc
            svc = ""
        }
        /^[^ #]/ { flush(); insvc = ($0 == "services:"); next }
        !insvc { next }
        /^  [^ #-][^ ]*:[ ]*$/ { flush(); svc = $1; sub(/:$/, "", svc); bld = 0; img = ""; next }
        /^    build:/ { bld = 1; next }
        /^    image:/ { img = $2; gsub(/["\047]/, "", img); next }
        END { flush() }
    '
}

# images_list <verb>: the services of one verb from images_plan output on stdin, space-separated.
images_list() {
    awk -v v="$1" '$1 == v { printf "%s%s", (n++ ? " " : ""), $2 } END { if (n) print "" }'
}
