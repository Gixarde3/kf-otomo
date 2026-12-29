# The matchmaker stack test (03-matchmaker §12 step 3, §9): the player contract through the Gateway, against a
# running Session, Matchmaker and Allocator. Two players each lead a party of one in the duo pool,
# queue, are placed in one match, reconnect, see the match end, and can queue again.
#
# smoke/stack.sh runs it with every variable set:
#
#   hurl --test \
#     --variable gateway=http://127.0.0.1:18500 --variable allocator=http://127.0.0.1:18300 \
#     --variable mm_key=<allocator_matchmaker.key> --variable gs_key=<allocator_gameserver.key> \
#     --variable token_a=<player token> --variable token_b=<another player token> \
#     services/matchmaker/smoke/match.hurl

# Each player has a profile and leads a fresh party.
POST {{gateway}}/api/player/session/me/init
Authorization: Bearer {{token_a}}
HTTP 200

POST {{gateway}}/api/player/session/party
Authorization: Bearer {{token_a}}
HTTP 201
[Captures]
party_a: jsonpath "$.party_id"

POST {{gateway}}/api/player/session/me/init
Authorization: Bearer {{token_b}}
HTTP 200

POST {{gateway}}/api/player/session/party
Authorization: Bearer {{token_b}}
HTTP 201
[Captures]
party_b: jsonpath "$.party_id"

# A party that never queued is idle.
GET {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
HTTP 200
[Asserts]
jsonpath "$.state" == "idle"

# The leader queues; a repeat answers the same ticket and writes nothing (R2).
POST {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
{"pool_id": "duo", "settings": {}}
HTTP 201
[Captures]
ticket_a: jsonpath "$.ticket_id"
[Asserts]
jsonpath "$.state" == "queued"
jsonpath "$.created" == true
jsonpath "$.pool_id" == "duo"
jsonpath "$.party_size" == 1

POST {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
{"pool_id": "duo", "settings": {}}
HTTP 200
[Asserts]
jsonpath "$.created" == false
jsonpath "$.ticket_id" == {{ticket_a}}

# Session follows the queue: a queued party is locked (R10).
GET {{gateway}}/api/player/session/party
Authorization: Bearer {{token_a}}
HTTP 200
[Asserts]
jsonpath "$.state" == "queued"

# Cancel withdraws the entry and the party reads idle (R9); it can queue again.
DELETE {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
HTTP 200
[Asserts]
jsonpath "$.cancelled" == true

GET {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
HTTP 200
[Asserts]
jsonpath "$.state" == "idle"

POST {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
{"pool_id": "duo", "settings": {}}
HTTP 201
[Asserts]
jsonpath "$.ticket_id" != {{ticket_a}}

POST {{gateway}}/api/player/match?party_id={{party_b}}
Authorization: Bearer {{token_b}}
{"pool_id": "duo", "settings": {}}
HTTP 201

# Two parties of one in a pool of two: one match, found by reading (no event is needed). The read
# carries the descriptor and never a credential (R21).
GET {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
[Options]
retry: 40
retry-interval: 250ms
HTTP 200
[Captures]
match_id: jsonpath "$.match.match_id"
[Asserts]
jsonpath "$.state" == "in_match"
jsonpath "$.match.transport" == "otomo-udp"
jsonpath "$.match.descriptor.transport" == "otomo-udp"
jsonpath "$.match.descriptor.endpoint.port" == 27000
jsonpath "$.match.credential" == null

GET {{gateway}}/api/player/match?party_id={{party_b}}
Authorization: Bearer {{token_b}}
HTTP 200
[Asserts]
jsonpath "$.state" == "in_match"
jsonpath "$.match.match_id" == {{match_id}}

# A matched party cannot be cancelled (§9).
DELETE {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
HTTP 409
[Asserts]
jsonpath "$.error.code" == "already_matched"

# Reconnect: the ticket route mints this player's credential for the live match (§7.1).
POST {{gateway}}/api/player/match/ticket
Authorization: Bearer {{token_a}}
HTTP 200
[Asserts]
jsonpath "$.match_id" == {{match_id}}
jsonpath "$.credential.kind" == "placement_claim"
jsonpath "$.credential.value" isString
jsonpath "$.credential.expires_at" isString

# The game server ends the match: the Allocator ends the allocation, its outbox tells the
# Matchmaker, and both parties are free (§7.5). The allocation is active once the game server's
# next heartbeat reports its players, which the read waits for.
GET {{allocator}}/internal/matches/{{match_id}}
Authorization: Bearer {{mm_key}}
[Options]
retry: 20
retry-interval: 250ms
HTTP 200
[Captures]
server_id: jsonpath "$.server_id"
allocation_id: jsonpath "$.allocation_id"
[Asserts]
jsonpath "$.status" == "active"

POST {{allocator}}/internal/servers/{{server_id}}/ended
Authorization: Bearer {{gs_key}}
{"allocation_id": "{{allocation_id}}"}
HTTP 204

GET {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
[Options]
retry: 40
retry-interval: 250ms
HTTP 200
[Asserts]
jsonpath "$.state" == "idle"

GET {{gateway}}/api/player/session/party
Authorization: Bearer {{token_b}}
[Options]
retry: 20
retry-interval: 250ms
HTTP 200
[Asserts]
jsonpath "$.state" == "forming"

# Reconnect after the match ended: there is nothing to join (§9).
POST {{gateway}}/api/player/match/ticket
Authorization: Bearer {{token_a}}
HTTP 409
[Asserts]
jsonpath "$.error.code" == "match_ended"

# And the party can queue again; the test leaves it cancelled.
POST {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
{"pool_id": "duo", "settings": {}}
HTTP 201

DELETE {{gateway}}/api/player/match?party_id={{party_a}}
Authorization: Bearer {{token_a}}
HTTP 200
