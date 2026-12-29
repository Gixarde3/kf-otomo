# 02-ops-gates §18, manual step 1: the snapshot's key check and conditional GET.
#
#   hurl --test --variable ops=http://ops:8081 --variable key=<ops_gateway key> \
#     services/ops/smoke/snapshot.hurl
#
# Run it from a container on otomo-net: ops publishes no port.

# No key: 401, and no ETag to learn the revision from.
GET {{ops}}/internal/ops/snapshot
HTTP 401
[Asserts]
header "ETag" not exists
jsonpath "$.error.code" == "unauthorized"

# An unknown key: 401.
GET {{ops}}/internal/ops/snapshot
Authorization: Bearer AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
HTTP 401

# The gateway's key: 200, a strong ETag, no-cache, and the §6 shape.
GET {{ops}}/internal/ops/snapshot
Authorization: Bearer {{key}}
HTTP 200
[Captures]
etag: header "ETag"
[Asserts]
header "Cache-Control" == "no-cache"
header "ETag" matches /^"[0-9]+"$/
jsonpath "$.schema" == 1
jsonpath "$.revision" isInteger
jsonpath "$.server_time" matches /Z$/
jsonpath "$.maintenance.mode" matches /^(off|warning|hard)$/
jsonpath "$.update.channels" exists

# The same ETag back: 304, no body, the same ETag.
GET {{ops}}/internal/ops/snapshot
Authorization: Bearer {{key}}
If-None-Match: {{etag}}
HTTP 304
[Asserts]
header "ETag" == "{{etag}}"
header "Cache-Control" == "no-cache"
body == ""
