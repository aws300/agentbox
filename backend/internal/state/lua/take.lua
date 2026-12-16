-- take: read and delete a one-time value (GETDEL, for servers before 6.2).
--
-- KEYS[1] the value
--
-- Returns the value, or nil when there is none.
--
-- Invariant: of any number of concurrent callers exactly one gets the value.
local v = redis.call('GET', KEYS[1])
if v then
  redis.call('DEL', KEYS[1])
end

return v
