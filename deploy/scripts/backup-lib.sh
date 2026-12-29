#!/bin/sh
# Helpers shared by backup.sh, backup-alert.sh and (the status part) restore.sh.
# Sourced, never executed.
#
# The status file is the contract with alerting. node_exporter's textfile
# collector reads *.prom from OTOMO_BACKUP_STATUS_DIR, Prometheus scrapes it, and
# the rules in deploy/observability/alerts.yml (BackupStale, BackupFailed,
# BackupNoOffsiteCopy) fire on it. Nothing secret is written to it: a timestamp,
# a size and 0/1 flags.

# backup_status_write <ok|fail> <reason> <size_bytes> <offsite 0|1>
#   ok    records now as the last success and clears last-failure.txt.
#   fail  keeps the previous last-success timestamp (so "older than 26h" still
#         counts from the last good archive), sets last_run_success 0 and writes
#         the reason to last-failure.txt.
# The file is replaced atomically, so the collector never reads half of it. A
# status directory that cannot be written is reported on stderr and is not fatal
# by itself: refusing to finish a good backup because the metrics directory is
# missing would turn a monitoring fault into a data-protection one.
backup_status_write() {
    st_state=$1
    st_reason=${2:-}
    st_size=${3:-0}
    st_off=${4:-0}
    st_dir=${OTOMO_BACKUP_STATUS_DIR:-}
    [ -n "$st_dir" ] || return 0
    mkdir -p "$st_dir" 2>/dev/null || { echo "backup status: cannot create $st_dir" >&2; return 0; }
    st_file="$st_dir/otomo_backup.prom"
    now=$(date +%s)
    last_ok=0
    last_size=0
    if [ -f "$st_file" ]; then
        last_ok=$(sed -n 's/^otomo_backup_last_success_timestamp_seconds \([0-9]*\).*/\1/p' "$st_file" | head -n 1)
        last_size=$(sed -n 's/^otomo_backup_last_size_bytes \([0-9]*\).*/\1/p' "$st_file" | head -n 1)
        last_ok=${last_ok:-0}
        last_size=${last_size:-0}
    fi
    if [ "$st_state" = ok ]; then
        last_ok=$now
        last_size=$st_size
        run_ok=1
    else
        run_ok=0
    fi
    tmp="$st_dir/.otomo_backup.prom.$$"
    {
        echo "# HELP otomo_backup_last_success_timestamp_seconds Unix time of the last backup that completed (archive written, encrypted, offsite verified)."
        echo "# TYPE otomo_backup_last_success_timestamp_seconds gauge"
        echo "otomo_backup_last_success_timestamp_seconds $last_ok"
        echo "# HELP otomo_backup_last_run_timestamp_seconds Unix time of the last backup attempt."
        echo "# TYPE otomo_backup_last_run_timestamp_seconds gauge"
        echo "otomo_backup_last_run_timestamp_seconds $now"
        echo "# HELP otomo_backup_last_run_success 1 if the last attempt succeeded, 0 if it failed."
        echo "# TYPE otomo_backup_last_run_success gauge"
        echo "otomo_backup_last_run_success $run_ok"
        echo "# HELP otomo_backup_last_size_bytes Size of the last good archive."
        echo "# TYPE otomo_backup_last_size_bytes gauge"
        echo "otomo_backup_last_size_bytes $last_size"
        echo "# HELP otomo_backup_offsite_enabled 1 if the last attempt shipped a verified copy off-host, 0 if offsite is none or failed."
        echo "# TYPE otomo_backup_offsite_enabled gauge"
        echo "otomo_backup_offsite_enabled $st_off"
    } > "$tmp" 2>/dev/null && chmod 644 "$tmp" && mv -f "$tmp" "$st_file" || {
        rm -f "$tmp"
        echo "backup status: cannot write $st_file" >&2
        return 0
    }
    if [ "$st_state" = ok ]; then
        rm -f "$st_dir/last-failure.txt"
    else
        printf '%s %s\n' "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" "$st_reason" > "$st_dir/last-failure.txt" 2>/dev/null \
            && chmod 644 "$st_dir/last-failure.txt" || true
    fi
}

# Wire a log line containing no secret to the journal at crit priority when
# logger exists; the same line always goes to stderr, which systemd captures.
backup_log_crit() {
    echo "$1" >&2
    command -v logger >/dev/null 2>&1 && logger -t otomo-backup -p daemon.crit -- "$1" 2>/dev/null || true
}
