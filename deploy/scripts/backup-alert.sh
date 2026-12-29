#!/bin/sh
# Run by otomo-backup-failed@.service when otomo-backup.service (or anything else
# wired to it with OnFailure=) fails. Three things, each independent of the
# others, so a broken webhook does not hide the failure from the journal:
#
#   1. a clear line in the journal ("otomo-backup FAILED ...") at crit priority;
#   2. the status file is marked failed (BackupFailed fires in Prometheus). The
#      backup script marks it itself on a normal failure, but it cannot when it
#      is killed - a timeout or an OOM kill - and this is the path that covers
#      those;
#   3. if OTOMO_BACKUP_ALERT_WEBHOOK is set, a JSON POST to it. The URL is a
#      credential (Slack, Discord and Teams webhooks authenticate by URL), so it
#      is passed to curl on stdin rather than argv (invisible to `ps`) and is
#      never written to the log, not even on error.
#
# Usage: backup-alert.sh [unit-name]
# Environment: OTOMO_BACKUP_ALERT_WEBHOOK, OTOMO_BACKUP_STATUS_DIR (as backup.sh).

set -u

SCRIPT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
. "$SCRIPT_DIR/backup-lib.sh"

unit=${1:-otomo-backup.service}
host=$(hostname 2>/dev/null || echo unknown)
msg="otomo-backup FAILED: unit=$unit host=$host at $(date -u '+%Y-%m-%dT%H:%M:%SZ'). See: journalctl -u ${unit%%@*} -n 60"
backup_log_crit "$msg"

# Only touch the status if the unit that failed is the backup itself. A failed
# alert unit would otherwise mark a good backup bad.
case $unit in
    otomo-backup.service)
        # Preserve a reason the script itself already recorded.
        if [ -n "${OTOMO_BACKUP_STATUS_DIR:-}" ] && [ -f "$OTOMO_BACKUP_STATUS_DIR/last-failure.txt" ] \
            && [ "$(sed -n 's/^otomo_backup_last_run_success \([01]\).*/\1/p' "$OTOMO_BACKUP_STATUS_DIR/otomo_backup.prom" 2>/dev/null)" = 0 ]; then
            :
        else
            backup_status_write fail "unit $unit failed (killed or timed out; see journal)" 0 0
        fi
        ;;
esac

hook=${OTOMO_BACKUP_ALERT_WEBHOOK:-}
if [ -z "$hook" ]; then
    echo "otomo-backup: no OTOMO_BACKUP_ALERT_WEBHOOK configured; alert is journal and status file only" >&2
    exit 0
fi
if ! command -v curl >/dev/null 2>&1; then
    backup_log_crit "otomo-backup: webhook configured but curl is not installed; alert not delivered"
    exit 1
fi
# "text" is Slack/Mattermost, "content" is Discord. The message has no secret.
payload=$(printf '{"text":"%s","content":"%s"}' "$msg" "$msg")
if printf 'url = "%s"\n' "$hook" | curl -sS -m 20 -o /dev/null --fail -K - \
    -H 'Content-Type: application/json' --data "$payload" 2>/dev/null; then
    echo "otomo-backup: failure alert delivered to webhook"
else
    backup_log_crit "otomo-backup: failure alert to webhook FAILED (curl error; URL not logged)"
    exit 1
fi
