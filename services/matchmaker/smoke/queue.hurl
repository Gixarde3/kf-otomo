# The matchmaker service (design/19-milestone-2-plan.md): a running matchmaker's listeners.
#
#   hurl --test --variable host=matchmaker --variable key=<matchmaker_allocator key> \
#     services/matchmaker/smoke/queue.hurl
#
# Run it from a container on otomo-net: the matchmaker publishes no port.

# Ready: Postgres and Valkey answer and the index was rebuilt.
GET http://{{host}}:9090/readyz
HTTP 200

# The public listener is the player API: a call with no player token is 401 before
# any handler runs, and says which of the refusals it is.
GET http://{{host}}:8080/api/player/match
HTTP 401
[Asserts]
jsonpath "$.error.code" == "missing_token"

# No key: 401, before any route is matched.
POST http://{{host}}:8081/internal/matchmaker/matches/9b2a7f30-2f5e-4d3a-8a41-6c9d0e1f2a3b/ended
HTTP 401
[Asserts]
jsonpath "$.error.code" == "unauthorized"

# An unknown key: 401.
GET http://{{host}}:8081/internal/anything
Authorization: Bearer AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA
HTTP 401

# The Allocator's key: past the check, and no route yet.
GET http://{{host}}:8081/internal/anything
Authorization: Bearer {{key}}
HTTP 404
[Asserts]
header "X-Request-Id" exists
jsonpath "$.error.code" == "not_found"
