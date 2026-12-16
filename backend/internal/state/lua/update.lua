-- update: replace a record if its version is the one the caller read.
--
-- KEYS[1] record hash
-- KEYS[2] live set of the owner
-- KEYS[3] due index of the kind (zset)
--
-- ARGV[1] id            ARGV[2] owner key           ARGV[3] version the caller read
-- ARGV[4] new version   ARGV[5] record JSON         ARGV[6] state
-- ARGV[7] fixed due time, ms                        ARGV[8] idle timeout, ms
-- ARGV[9] last active, ms                           ARGV[10] now, ms
-- ARGV[11] retain margin, ms
--
-- Returns {code, held, active}:
--   0  no such record for this owner
--   1  the version is stale; nothing was written
--   2  written; held is the quota flag ('0' or '1'), active the last activity kept
--
-- Invariants: a stale writer changes nothing. The quota flag (h), the owner,
-- the quota key and the name are never written here. Activity recorded by
-- touch is never moved back. A record gets a TTL only when it is stopped and
-- holds no slot.
local cur = redis.call('HMGET', KEYS[1], 'o', 'v', 'h', 'a')
if not cur[1] or cur[1] ~= ARGV[2] then
  return {0, '', ''}
end
if cur[2] ~= ARGV[3] then
  return {1, '', ''}
end

local fixed = tonumber(ARGV[7])
local idle = tonumber(ARGV[8])
local active = tonumber(ARGV[9])
local stored = tonumber(cur[4] or ARGV[9])
if stored > active then
  active = stored
end
local score = fixed
if idle > 0 and active + idle < fixed then
  score = active + idle
end
local activeText = string.format('%.0f', active)

redis.call('HSET', KEYS[1],
  'd', ARGV[5], 'v', ARGV[4], 's', ARGV[6], 'f', ARGV[7], 'i', ARGV[8], 'a', activeText)

if ARGV[6] == 'stopped' then
  redis.call('SREM', KEYS[2], ARGV[1])
  if cur[3] == '1' then
    redis.call('PERSIST', KEYS[1])
  else
    local now = tonumber(ARGV[10])
    local at = fixed
    if at < now then
      at = now
    end
    redis.call('PEXPIREAT', KEYS[1], string.format('%.0f', at + tonumber(ARGV[11])))
  end
else
  redis.call('SADD', KEYS[2], ARGV[1])
  redis.call('PERSIST', KEYS[1])
end
redis.call('ZADD', KEYS[3], string.format('%.0f', score), ARGV[1])

return {2, cur[3], activeText}
