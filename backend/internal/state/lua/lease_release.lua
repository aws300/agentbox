-- lease_release: free a lease the caller holds.
--
-- KEYS[1] the lease
-- ARGV[1] holder
--
-- Returns 1 when freed, 0 when the caller did not hold it.
--
-- Invariant: nobody frees another holder's lease.
if redis.call('GET', KEYS[1]) ~= ARGV[1] then
  return 0
end
redis.call('DEL', KEYS[1])

return 1
