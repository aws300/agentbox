-- reserve: create a record in one step with its name, quota slot and indexes.
--
-- KEYS[1] record hash of the new id
-- KEYS[2] name index of the owner (hash name -> id)
-- KEYS[3] live set of the owner
-- KEYS[4] quota counter of the quota key
-- KEYS[5] due index of the kind (zset)
-- KEYS[6] record hash of ARGV[10] when it is set, else any of the keys above
--
-- ARGV[1] id            ARGV[2] name ('' for none)   ARGV[3] limit (<= 0: unlimited)
-- ARGV[4] record JSON   ARGV[5] owner key            ARGV[6] quota key
-- ARGV[7] state         ARGV[8] fixed due time, ms   ARGV[9] idle timeout, ms
-- ARGV[10] last active, ms
-- ARGV[11] id a previous call found under the name without a record ('' for none)
--
-- Returns {code, id}:
--   0  the name is taken by id; nothing was written
--   1  the quota is exhausted; nothing was written
--   2  the id itself already exists; nothing was written
--   3  created
--
-- Invariants: an existing name wins over the quota check. The counter is
-- incremented if and only if a record with h=1 is written. A name is only
-- taken away from an id whose record no longer exists (it expired).
local id = ARGV[1]
local name = ARGV[2]

if name ~= '' then
  local taken = redis.call('HGET', KEYS[2], name)
  if taken then
    if taken == ARGV[11] and redis.call('EXISTS', KEYS[6]) == 0 then
      redis.call('HDEL', KEYS[2], name)
      redis.call('ZREM', KEYS[5], taken)
    else
      return {0, taken}
    end
  end
end

if redis.call('EXISTS', KEYS[1]) == 1 then
  return {2, id}
end

local limit = tonumber(ARGV[3])
if limit > 0 then
  local held = tonumber(redis.call('GET', KEYS[4]) or '0')
  if held >= limit then
    return {1, ''}
  end
end

local fixed = tonumber(ARGV[8])
local idle = tonumber(ARGV[9])
local active = tonumber(ARGV[10])
local score = fixed
if idle > 0 and active + idle < fixed then
  score = active + idle
end

redis.call('INCR', KEYS[4])
redis.call('HSET', KEYS[1],
  'd', ARGV[4], 'v', '1', 'h', '1', 'o', ARGV[5], 'q', ARGV[6], 'n', name,
  's', ARGV[7], 'f', ARGV[8], 'i', ARGV[9], 'a', ARGV[10])
if name ~= '' then
  redis.call('HSET', KEYS[2], name, id)
end
redis.call('SADD', KEYS[3], id)
redis.call('ZADD', KEYS[5], string.format('%.0f', score), id)

return {3, id}
