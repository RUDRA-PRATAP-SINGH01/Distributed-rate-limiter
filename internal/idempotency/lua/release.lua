-- Atomically release a claim that never reached the upstream (the request was
-- rejected before it ran, e.g. rate-limited), so the next retry claims afresh.
-- KEYS[1] = idem:{scope}:meta:{key}
-- ARGV[1] = fence_token (must match current owner)
--
-- Returns {1} when the record was deleted, or was already gone (the owner is
-- re-sending after a lost reply), {0} if another owner holds the key or the
-- record is no longer 'processing'.

local meta_key = KEYS[1]

local current_fence = redis.call('HGET', meta_key, 'fence_token')
if not current_fence then
  return {1}
end
if current_fence ~= ARGV[1] then
  return {0}
end
if redis.call('HGET', meta_key, 'status') ~= 'processing' then
  return {0}
end

redis.call('DEL', meta_key)
return {1}
