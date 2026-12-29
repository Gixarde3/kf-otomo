# The loadout routes through the player gateway, against the deployed stack.
#
#   hurl --test --variable gateway=http://127.0.0.1:8080 services/session/smoke/loadout.hurl
#
# Needs a stack that deploy/scripts/up.sh started, with Session holding a Patch key and
# the live release publishing the loadout rules (Config namespace session.loadout, schema
# version 1: the envelope in internal/loadout/schema/loadout.v1.schema.json). Without the
# rules the routes answer 404 loadout_not_enabled, and without Patch 503. Each run makes
# two new players, so it can be repeated.

# ---- Unauthenticated: refused at the gateway ------------------------------------------

GET {{gateway}}/api/player/session/loadout
HTTP 401

PUT {{gateway}}/api/player/session/loadout
If-Match: 0
{"schema_version": 1, "revision": 0, "identity": {}, "slots": {}, "stats": {}}
HTTP 401

# ---- Player A: nothing saved, then a first save ---------------------------------------

POST {{gateway}}/auth/anonymous
{"device_id": "{{newUuid}}"}
HTTP 200
[Captures]
token_a: jsonpath "$.access_token"

POST {{gateway}}/api/player/session/me/init
Authorization: Bearer {{token_a}}
HTTP 200

GET {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
HTTP 404
[Asserts]
jsonpath "$.error.code" == "loadout_not_found"

# No If-Match: refused before anything is checked or written.
PUT {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
{"schema_version": 1, "revision": 0, "identity": {}, "slots": {}, "stats": {}}
HTTP 428
[Asserts]
jsonpath "$.error.code" == "precondition_required"

PUT {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
If-Match: 0
{"schema_version": 1, "revision": 0, "identity": {"archetype": "ranger"}, "slots": {"primary": "short_bow", "secondary": null}, "stats": {"health": 120}}
HTTP 200
[Asserts]
header "ETag" == "\"1\""
jsonpath "$.revision" == 1
jsonpath "$.identity.archetype" == "ranger"

GET {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
HTTP 200
[Asserts]
header "ETag" == "\"1\""
jsonpath "$.revision" == 1
jsonpath "$.slots.primary" == "short_bow"

# ---- A second save at the revision just read -------------------------------------------

PUT {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
If-Match: "1"
{"schema_version": 1, "revision": 1, "identity": {"archetype": "ranger"}, "slots": {"primary": "long_bow", "secondary": null}, "stats": {"health": 120}}
HTTP 200
[Asserts]
header "ETag" == "\"2\""
jsonpath "$.slots.primary" == "long_bow"

# ---- Conflict: the same revision again is stale ----------------------------------------

PUT {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
If-Match: 1
{"schema_version": 1, "revision": 1, "identity": {}, "slots": {"primary": "dagger"}, "stats": {}}
HTTP 409
[Asserts]
header "ETag" == "\"2\""
jsonpath "$.error.code" == "revision_conflict"
jsonpath "$.current.revision" == 2
jsonpath "$.current.slots.primary" == "long_bow"

# ---- An invalid document is refused and changes nothing --------------------------------

PUT {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
If-Match: 2
{"schema_version": 1, "revision": 2, "identity": {}, "slots": [], "stats": {}}
HTTP 422
[Asserts]
jsonpath "$.error.code" == "invalid_loadout"
jsonpath "$.issues[0].pointer" == "/slots"

GET {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_a}}
HTTP 200
[Asserts]
jsonpath "$.revision" == 2
jsonpath "$.slots.primary" == "long_bow"

# ---- Player B cannot see player A's loadout --------------------------------------------

POST {{gateway}}/auth/anonymous
{"device_id": "{{newUuid}}"}
HTTP 200
[Captures]
token_b: jsonpath "$.access_token"

POST {{gateway}}/api/player/session/me/init
Authorization: Bearer {{token_b}}
HTTP 200

GET {{gateway}}/api/player/session/loadout
Authorization: Bearer {{token_b}}
HTTP 404
[Asserts]
jsonpath "$.error.code" == "loadout_not_found"
