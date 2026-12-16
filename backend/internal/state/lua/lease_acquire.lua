-- lease_acquire: take a lease that is free or already held by the caller.
--
-- KEYS[1] the lease
-- ARGV[1] holder        ARGV[2] ttl, ms
--
-- Returns 1 when the caller holds the lease now, 0 when another holder does.
--
-- Invariant: a live lease is never taken from another holder.
local cur = redis.call('GET', KEYS[1])
if cur and cur ~= ARGV[1] then
  return 0
end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])

return 1
