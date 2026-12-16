-- lease_renew: extend a lease the caller still holds.
--
-- KEYS[1] the lease
-- ARGV[1] holder        ARGV[2] ttl, ms
--
-- Returns 1 when extended, 0 when the lease expired or has another holder.
--
-- Invariant: a lost lease is never revived.
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return 0
end
redis.call('PEXPIRE', KEYS[1], ARGV[2])

return 1
