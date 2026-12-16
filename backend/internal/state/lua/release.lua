-- release: give the record's quota slot back, once; optionally forget it.
--
-- KEYS[1] record hash
-- KEYS[2] quota counter of the quota key
-- KEYS[3] name index of the owner (hash name -> id)
-- KEYS[4] live set of the owner
-- KEYS[5] due index of the kind (zset)
--
-- ARGV[1] id            ARGV[2] owner key     ARGV[3] quota key
-- ARGV[4] '1' to forget (delete the record and free its name)
-- ARGV[5] now, ms       ARGV[6] retain margin, ms
--
-- Returns:
--   0  no such record (already forgotten or expired): nothing to do
--   1  done
--   2  the record belongs to another owner; nothing was written
--   3  the record is metered under another quota key; nothing was written
--
-- Invariants: the counter is decremented if and only if h goes from 1 to 0,
-- so any number of calls free the slot once. The counter key is deleted at
-- zero. A stopped record that no longer holds a slot gets its TTL.
local cur = redis.call('HMGET', KEYS[1], 'o', 'q', 'h', 'n', 's', 'f')
if not cur[1] then
  return 0
end
if cur[1] ~= ARGV[2] then
  return 2
end
if cur[2] ~= ARGV[3] then
  return 3
end

if cur[3] == '1' then
  redis.call('HSET', KEYS[1], 'h', '0')
  if redis.call('DECR', KEYS[2]) <= 0 then
    redis.call('DEL', KEYS[2])
  end
end

if ARGV[4] == '1' then
  redis.call('DEL', KEYS[1])
  if cur[4] and cur[4] ~= '' and redis.call('HGET', KEYS[3], cur[4]) == ARGV[1] then
    redis.call('HDEL', KEYS[3], cur[4])
  end
  redis.call('SREM', KEYS[4], ARGV[1])
  redis.call('ZREM', KEYS[5], ARGV[1])
elseif cur[5] == 'stopped' then
  local now = tonumber(ARGV[5])
  local at = tonumber(cur[6] or ARGV[5])
  if at < now then
    at = now
  end
  redis.call('PEXPIREAT', KEYS[1], string.format('%.0f', at + tonumber(ARGV[6])))
end

return 1
