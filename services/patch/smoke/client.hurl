# The update gate (design/25-ops-gates.md; design/23 UG-2): the launcher document
# through the player edge.
#
#   hurl --test --variable gateway=http://127.0.0.1:8080 services/patch/smoke/client.hurl
#
# Needs a live release; client_update is null unless that release carries a gate.

# live is public: the document, a strong ETag and no-cache.
GET {{gateway}}/patch/v1/live/client
HTTP 200
[Captures]
etag: header "ETag"
[Asserts]
header "Cache-Control" == "no-cache"
header "ETag" matches /^"[0-9a-f]{64}"$/
jsonpath "$.channel" == "live"
jsonpath "$.release_id" isInteger
jsonpath "$.min_client_version" matches /^\d+\.\d+\.\d+$/
jsonpath "$.client_update" exists

# Revalidation: 304, no body, the same ETag.
GET {{gateway}}/patch/v1/live/client
If-None-Match: {{etag}}
HTTP 304
[Asserts]
header "ETag" == "{{etag}}"

# dev and staging are staff-only at the edge.
GET {{gateway}}/patch/v1/dev/client
HTTP 401
