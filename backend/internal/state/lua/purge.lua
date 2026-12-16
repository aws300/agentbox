-- purge: delete a stopped record and free its name. Reaper only.
--
-- KEYS[1] record hash
-- KEYS[2] quota counter of the quota key
-- KEYS[3] name index of the owner (hash name -> id)
-- KEYS[4] live set of the owner
-- KEYS[5] due index of the kind (zset)
--
-- ARGV[1] id            ARGV[2] owner key     ARGV[3] quota key
--
-- Returns 1 when the record was deleted, 0 when it was left alone (missing,
-- of another owner or quota key, or not stopped).
--
-- Invariants: only a stopped record is deleted. If it still holds its slot
-- the counter is decremented with it, so the counter stays equal to the
-- number of records with h=1. A name is freed only if it still points here.
local cur = redis.call('HMGET', KEYS[1], 'o', 'q', 'h', 'n', 's')
if not cur[1] or cur[1] ~= ARGV[2] or cur[2] ~= ARGV[3] or cur[5] ~= 'stopped' then
  return 0
end

if cur[3] == '1' then
  if redis.call('DECR', KEYS[2]) <= 0 then
    redis.call('DEL', KEYS[2])
  end
end

redis.call('DEL', KEYS[1])
if cur[4] and cur[4] ~= '' and redis.call('HGET', KEYS[3], cur[4]) == ARGV[1] then
  redis.call('HDEL', KEYS[3], cur[4])
end
redis.call('SREM', KEYS[4], ARGV[1])
redis.call('ZREM', KEYS[5], ARGV[1])

return 1
