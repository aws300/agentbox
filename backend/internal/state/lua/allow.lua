-- allow: take one token from a bucket (generic cell rate algorithm).
--
-- KEYS[1] the bucket: its theoretical arrival time in microseconds
-- ARGV[1] interval, microseconds: the time one token takes to refill
-- ARGV[2] tolerance, microseconds: interval * (burst - 1)
--
-- Returns {1, 0} when a token was taken, {0, wait} with the microseconds to
-- wait when the bucket is empty.
--
-- Invariants: the clock is the Redis server's, so all replicas share one
-- bucket whatever their own clocks say. A refused call changes nothing. The
-- key expires when the bucket is full again, which is what a missing key
-- means.
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local interval = tonumber(ARGV[1])
local tolerance = tonumber(ARGV[2])

local tat = tonumber(redis.call('GET', KEYS[1]) or '0')
if tat < now then
  tat = now
end

local wait = tat - now - tolerance
if wait > 0 then
  return {0, wait}
end

tat = tat + interval
redis.call('SET', KEYS[1], string.format('%.0f', tat), 'PX', string.format('%.0f', math.ceil((tat - now) / 1000) + 1))

return {1, 0}
