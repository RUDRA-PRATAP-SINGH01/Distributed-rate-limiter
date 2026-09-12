-- Atomically store a completed idempotency response.
-- KEYS[1] = idem:{scope}:meta:{key}
-- KEYS[2] = idem:{scope}:body:{key}
-- ARGV[1] = http_status
-- ARGV[2] = resp_headers (JSON)
-- ARGV[3] = response body
-- ARGV[4] = completed_ttl_ms
-- ARGV[5] = now_ms
-- ARGV[6] = inline_threshold bytes
-- ARGV[7] = fence_token (must match current owner)
-- ARGV[8] = body_omitted ('1' = body too large to store; replay status + headers only)
--
-- Returns {1} on success (also when this fence already stored 'completed', so a
-- retry after a lost reply is not reported as a failure), {0} if not owner or
-- not in processing state.

local meta_key = KEYS[1]
local body_key = KEYS[2]
local http_status = ARGV[1]
local headers_json = ARGV[2]
local body = ARGV[3]
local completed_ttl_ms = tonumber(ARGV[4])
local now_ms = tonumber(ARGV[5])
local inline_threshold = tonumber(ARGV[6]) or 65536
local fence_token = ARGV[7]
local body_omitted = ARGV[8] == '1'

local current_fence = redis.call('HGET', meta_key, 'fence_token')
if current_fence ~= fence_token then
  return {0}
end

local status = redis.call('HGET', meta_key, 'status')
if status == 'completed' then
  -- Same owner re-sending after a lost reply: already stored, report success.
  return {1}
end
if status ~= 'processing' then
  return {0}
end

redis.call('HSET', meta_key,
  'status', 'completed',
  'http_status', http_status,
  'resp_headers', headers_json,
  'completed_at', now_ms
)

if body_omitted then
  redis.call('HSET', meta_key, 'body_ref', 'omitted')
  redis.call('HDEL', meta_key, 'resp_body')
  redis.call('DEL', body_key)
elseif #body > inline_threshold then
  redis.call('SET', body_key, body)
  redis.call('PEXPIRE', body_key, completed_ttl_ms)
  redis.call('HSET', meta_key, 'body_ref', 'external')
  redis.call('HDEL', meta_key, 'resp_body')
else
  redis.call('HSET', meta_key, 'resp_body', body, 'body_ref', 'inline')
  redis.call('DEL', body_key)
end

redis.call('PEXPIRE', meta_key, completed_ttl_ms)
return {1}
