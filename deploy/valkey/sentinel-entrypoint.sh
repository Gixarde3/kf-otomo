#!/bin/sh
# Start one Valkey Sentinel of the `valkey-ha` profile (design/46 §5).
#
# Sentinel rewrites its own config file as it learns the topology (which server is the primary
# after a failover, which other Sentinels exist), so the file lives on the container's volume and
# is written here only the first time. The password is read from the same valkey.conf the servers
# use, never from the environment or the command line, and is converged on every start so a
# rotated password reaches the Sentinels with a restart. The Sentinels require it too (requirepass):
# the services authenticate to them with the password in their *_VALKEY_URL.
set -eu

conf=/data/sentinel.conf
password=$(awk '/^requirepass /{print $2}' /etc/valkey/valkey.conf)
if [ -z "$password" ]; then
    echo "sentinel: no requirepass in /etc/valkey/valkey.conf; run deploy/scripts/generate-secrets.sh" >&2
    exit 1
fi

if [ ! -f "$conf" ]; then
    cat >"$conf" <<CONF
port 26379
sentinel resolve-hostnames yes
sentinel announce-hostnames yes
sentinel announce-ip ${SENTINEL_ANNOUNCE_HOST:?}
sentinel monitor otomo valkey 6379 2
sentinel down-after-milliseconds otomo 5000
sentinel failover-timeout otomo 60000
sentinel parallel-syncs otomo 1
CONF
fi

tmp="$conf.tmp"
grep -v -e '^requirepass ' -e '^sentinel auth-pass ' "$conf" >"$tmp" || true
printf 'requirepass %s\nsentinel auth-pass otomo %s\n' "$password" "$password" >>"$tmp"
mv "$tmp" "$conf"
exec valkey-sentinel "$conf"
