# Shared by the deploy/multihost scripts: reading deploy/multihost/hosts. Sourced, not run.
#
# HOSTS_FILE defaults to deploy/multihost/hosts; every script takes --hosts FILE as well.

HOSTS_FILE=${HOSTS_FILE:-multihost/hosts}

# hosts_check: the file exists and names exactly one core and one edge host, each line complete.
hosts_check() {
    [ -f "$HOSTS_FILE" ] || { echo "multihost: $HOSTS_FILE is missing; copy deploy/multihost/hosts.example and fill it in" >&2; return 1; }
    _bad=$(awk '!/^[[:space:]]*(#|$)/ {
            n[$1]++
            if (NF != 5) print "line " NR ": want 5 fields (role ssh wg peer dir), found " NF
            if ($1 != "core" && $1 != "edge") print "line " NR ": role \"" $1 "\" is neither core nor edge"
            if ($3 !~ /^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$/) print "line " NR ": wg \"" $3 "\" is not an IPv4 address"
            if ($4 !~ /:[0-9]+$/) print "line " NR ": peer \"" $4 "\" is not address:port"
            if ($5 !~ /^\//) print "line " NR ": dir \"" $5 "\" is not an absolute path"
        }
        END {
            if (n["core"] != 1) print "want exactly one core host, found " n["core"] + 0
            if (n["edge"] != 1) print "want exactly one edge host, found " n["edge"] + 0
        }' "$HOSTS_FILE")
    [ -z "$_bad" ] || { printf 'multihost: %s:\n%s\n' "$HOSTS_FILE" "$_bad" >&2; return 1; }
}

# host_field <role> <ssh|wg|peer|dir>
host_field() {
    case $2 in
        ssh) _col=2 ;;
        wg) _col=3 ;;
        peer) _col=4 ;;
        dir) _col=5 ;;
        *) echo "host_field: unknown field $2" >&2; return 1 ;;
    esac
    awk -v r="$1" -v c="$_col" '!/^[[:space:]]*(#|$)/ && $1 == r { print $c; exit }' "$HOSTS_FILE"
}

# other_role <role>
other_role() {
    case $1 in core) echo edge ;; edge) echo core ;; esac
}

# service_role <compose service>: which host runs it in this split.
service_role() {
    case $1 in
        gateway | gateway_dev | admin-ui | mcp | edge | edge-proxy | cloudflared | cloudflared-token-check | \
            wiki-docs | wiki-site | gameplay-proxy | gameplay-proxy-b | gs-1 | gs-2)
            echo edge ;;
        *) echo core ;;
    esac
}
