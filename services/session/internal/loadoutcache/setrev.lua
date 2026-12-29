-- Write a loadout into the cache, unless the cache already holds that revision or a newer
-- one.
--
-- Postgres decides the order of saves; the cache only ever sees them afterwards, and two
-- of them can arrive out of order (a slow write-through of revision 3 landing after
-- revision 4). Comparing the revision and writing are one script so a late, older write
-- can never replace a newer entry.
--
-- KEYS[1] loadout:{player}:{schema_version}   hash: revision, document, updated_at
-- ARGV[1] revision
-- ARGV[2] document (JSON text)
-- ARGV[3] updated_at (RFC 3339, UTC)
-- ARGV[4] TTL, seconds
--
-- Returns 1 when written, 0 when the cache already had this revision or a newer one.

local current = tonumber(redis.call('HGET', KEYS[1], 'revision') or '0')
if current >= tonumber(ARGV[1]) then
	return 0
end
redis.call('HSET', KEYS[1], 'revision', ARGV[1], 'document', ARGV[2], 'updated_at', ARGV[3])
redis.call('EXPIRE', KEYS[1], ARGV[4])
return 1
