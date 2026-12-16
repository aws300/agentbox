-- touch: record activity of a record for the idle timeout.
--
-- KEYS[1] record hash
-- KEYS[2] due index of the kind (zset)
--
-- ARGV[1] id            ARGV[2] owner key     ARGV[3] activity time, ms
--
-- Returns 1 when the activity was recorded, 0 otherwise.
--
-- Invariants: only the owner's record is touched, activity never moves back,
-- and the due time of a ready record follows it. Nothing else changes; in
-- particular the version does not, so a touch never makes an update stale.
local cur = redis.call('HMGET', KEYS[1], 'o', 'a', 's', 'f', 'i')
if not cur[1] or cur[1] ~= ARGV[2] then
  return 0
end

local at = tonumber(ARGV[3])
if cur[2] and tonumber(cur[2]) >= at then
  return 0
end
redis.call('HSET', KEYS[1], 'a', ARGV[3])

local idle = tonumber(cur[5] or '0')
if cur[3] == 'ready' and idle > 0 then
  local score = tonumber(cur[4])
  if at + idle < score then
    score = at + idle
  end
  redis.call('ZADD', KEYS[2], string.format('%.0f', score), ARGV[1])
end

return 1
