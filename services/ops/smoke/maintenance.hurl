# 02-ops-gates R48, R49, R52 and §14 through the maintenance API:
#
#   hurl --test --variable ops=http://ops:8081 \
#     --variable viewer=<ops_admin_viewer key> --variable live_ops=<ops_admin_live_ops key> \
#     --variable starts=2026-10-30T09:00:00Z --variable ends=2026-10-30T09:30:00Z \
#     services/ops/smoke/maintenance.hurl
#
# starts and ends are a future window in whole minutes. Run it from a container on
# otomo-net against a record that is off; the last request turns it off again.

# Read the current revision.
GET {{ops}}/api/admin/ops/maintenance
Authorization: Bearer {{viewer}}
HTTP 200
[Captures]
base: jsonpath "$.maintenance.revision"
[Asserts]
jsonpath "$.maintenance.mode" == "off"

# A stale If-Match: 409 with the current revision.
PUT {{ops}}/api/admin/ops/maintenance
Authorization: Bearer {{live_ops}}
If-Match: "0"
{"mode":"off","message":{}}
HTTP 409
[Asserts]
jsonpath "$.error.code" == "stale_revision"
jsonpath "$.error.details.current_revision" == {{base}}

# Exempting a write class needs the admin key.
PUT {{ops}}/api/admin/ops/maintenance
Authorization: Bearer {{live_ops}}
If-Match: "{{base}}"
{"mode":"hard","starts_at":"{{starts}}","ends_at":"{{ends}}","exempt_classes":["session.write"],"message":{"en":"Back soon."}}
HTTP 403
[Asserts]
jsonpath "$.error.details.field" == "exempt_classes"

# Preview the window for a purchase at its start: blocked with the 503 body.
POST {{ops}}/api/admin/ops/preview
Authorization: Bearer {{viewer}}
{"kind":"maintenance","at":"{{starts}}","class":"economy.write","maintenance":{"mode":"hard","starts_at":"{{starts}}","ends_at":"{{ends}}","exempt_classes":["match.result"],"message":{"en":"Back soon."}}}
HTTP 200
[Captures]
preview_id: jsonpath "$.preview_id"
[Asserts]
jsonpath "$.decision" == "block"
jsonpath "$.rule" == "hard_maintenance"
jsonpath "$.status" == 503
jsonpath "$.body.error.code" == "maintenance"
jsonpath "$.body.error.details.notice_id" matches /^ntc_[0-9]{8}_[0-9a-f]{6}$/
jsonpath "$.snapshot_revision" == {{base}}

# A preview_id for another record: 422.
PUT {{ops}}/api/admin/ops/maintenance
Authorization: Bearer {{live_ops}}
If-Match: "{{base}}"
{"mode":"hard","block_login":true,"starts_at":"{{starts}}","ends_at":"{{ends}}","exempt_classes":["match.result"],"message":{"en":"Back soon."},"preview_id":"{{preview_id}}"}
HTTP 422
[Asserts]
jsonpath "$.error.code" == "preview_required"

# The previewed record with its preview_id: saved with a notice id.
PUT {{ops}}/api/admin/ops/maintenance
Authorization: Bearer {{live_ops}}
If-Match: "{{base}}"
{"mode":"hard","starts_at":"{{starts}}","ends_at":"{{ends}}","exempt_classes":["match.result"],"message":{"en":"Back soon."},"preview_id":"{{preview_id}}"}
HTTP 200
[Captures]
saved: jsonpath "$.maintenance.revision"
notice: jsonpath "$.maintenance.notice_id"
[Asserts]
jsonpath "$.maintenance.revision" > {{base}}
jsonpath "$.maintenance.notice_id" matches /^ntc_[0-9]{8}_[0-9a-f]{6}$/

# The same body again: 200 with the unchanged revision and notice id.
PUT {{ops}}/api/admin/ops/maintenance
Authorization: Bearer {{live_ops}}
If-Match: "{{saved}}"
{"mode":"hard","starts_at":"{{starts}}","ends_at":"{{ends}}","exempt_classes":["match.result"],"message":{"en":"Back soon."}}
HTTP 200
[Asserts]
jsonpath "$.maintenance.revision" == {{saved}}
jsonpath "$.maintenance.notice_id" == "{{notice}}"

# Turn it off again: no preview needed to open up, and the notice id is cleared.
PUT {{ops}}/api/admin/ops/maintenance
Authorization: Bearer {{live_ops}}
If-Match: "{{saved}}"
{"mode":"off","message":{}}
HTTP 200
[Asserts]
jsonpath "$.maintenance.mode" == "off"
jsonpath "$.maintenance.notice_id" == null
