-- revoke: put a key on the revocation list for a time.
--
-- KEYS[1] the revocation marker
-- ARGV[1] ttl, ms
--
-- Returns 1.
--
-- Invariant: a revocation is never shortened by a later, shorter one.
if redis.call('PTTL', KEYS[1]) < tonumber(ARGV[1]) then
  redis.call('SET', KEYS[1], '1', 'PX', ARGV[1])
end

return 1
