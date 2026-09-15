# Concurrency Model

## Problem Statement

The system runs highly concurrent HTTP handlers across multiple processes. I need a clear model of **what serializes where**, which races are impossible by design, and which optimizations only reduce load without changing semantics.

This document covers Lua atomicity, sidecar per-request admission, `sync.Map` caches, and audit mutex boundaries.

## Why the problem exists

Go's memory model gives goroutine safety inside one process, but sidecars and limiters are separate OS processes. Concurrent requests for the same user can arrive at:

- Different goroutines on the same sidecar
- Different sidecar replicas
- Different limiter replicas

Without explicit serialization at the shared store, quota races return.

## Design goals

| Layer | Serialization mechanism | Scope |
|-------|------------------------|-------|
| Quota state | Redis Lua (single-threaded primary) | Global |
| Concurrent limiter misses (same key) | None in the sidecar: each request makes its own limiter call; Redis Lua serializes | Global |
| Denial / override cache | `sync.Map` | Per process |
| Audit async lifecycle | `sync.Mutex` + `sync.WaitGroup` | Per limiter process |
| HTTP handler safety | Standard Go net/http per-connection goroutines | Per process |

## Alternative approaches considered

| Approach | Verdict |
|----------|---------|
| `sync.Mutex` around Redis calls in sidecar | Does not coordinate across replicas |
| Channel per user in sidecar | Memory leak; doesn't cross processes |
| Redis WATCH/MULTI | Retry storms under hot keys |
| Global lock service | Extra dependency; latency |

Lua + selective process-local dedup won.

## Final architecture

### Redis Lua atomicity

Redis executes each script atomically — no interleaving of other commands during `EVAL`.

**Quota scripts:**

| Script | Keys touched | Atomic unit |
|--------|--------------|-------------|
| `token_bucket.lua` | 1 × `rate:flat:{id}` | Refill + check + deduct |
| `sliding_window.lua` | 1 × `sw:{id}` | Prune + count + conditional add |
| `hierarchical.lua` | 4 × `rate:*` | Refill/check all → deduct all or none |

**Other atomic scripts:** `claim.lua`, `complete.lua`, `fail.lua`, `release.lua`, `allow.lua` (circuit breaker), `record.lua`, `append.lua` (audit).

Go pattern:

```go
//go:embed lua/token_bucket.lua
var luaScript string
script := redis.NewScript(luaScript)
result, err := script.Run(ctx, rdb, keys, args...)
```

`redis.NewScript` uses `EVALSHA` with `EVAL` fallback. Parsing via `luautil.LuaInt` avoids RESP type mismatches.

**Proof:** `TestTokenBucket_Atomicity_30Goroutines` — 30 goroutines, cap=10 → exactly 10 wins (TEST-PROVEN). Same pattern for sliding window ZCARD and hierarchical all-or-nothing suites.

### Sidecar: one limiter call per request

On cache miss (`serveNormal`):

```go
result, err := s.checkRateLimit(context.WithoutCancel(ctx), r, userID, tenantID)
```

**Semantics:**

- Every request the denial cache does not answer spends its own token. Concurrent requests for one user are **not** coalesced.
- Each call runs on `context.WithoutCancel` of its own request, bounded by the limiter HTTP client timeout. A client cancel does not abort the call, so the circuit-breaker outcome is always recorded and a half-open probe slot is never leaked; the token is spent either way.

**Why singleflight was removed (C-04, H-12):** `singleflight.Group` ran one `/check` for all concurrent requests sharing `cacheKey` and handed the same allow to every waiter. One token admitted N requests, so throughput under a burst became N × the configured rate. The shared call also ran on the leader's context, so a leader disconnect failed every waiter. Lua atomicity only bounds what reaches Lua; it cannot bound requests that never call it.

**Tests:**

- `TestSidecar_ConcurrentRequestsEachSpendAToken` — fake limiter with K tokens, 100 concurrent requests → exactly K × 200 and (100−K) × 429, 100 limiter calls (TEST-PROVEN).
- `TestSidecar_ConcurrentBurstAgainstRedisTokenBucket` — sidecar in front of the Redis Lua token bucket, capacity 5 → exactly 5 allowed of 100 (TEST-PROVEN).
- `TestSidecar_ConcurrentUsersEachCallLimiter` — 100×user-A + 100×user-B → 200 limiter calls.
- `TestSidecar_ConcurrentDenialCacheMiss` — 50 concurrent denials → all 429, 0 upstream, one cache key (TEST-PROVEN).
- `TestSidecar_CancelledRequestDoesNotAffectConcurrentRequest` — a cancelled request does not fail a concurrent one.
- `TestSidecar_CB_CancelledHalfOpenProbesStillRecorded` — cancelling every half-open probe still records their outcomes, so the breaker closes.

### sync.Map caches

**Sidecar denial cache** (`cache sync.Map`):

- Stores `CacheEntry{Allowed, Remaining, Limit, RetryAfter, ExpiresAt}`.
- Concurrent access safe without external mutex.
- Only **denials** are stored and served; allows are never cached.
- Bounded to 10,000 keys by an `atomic.Int64` counter that only `storeDenial` and `evictCacheEntry` change. `storeDenial` reserves a slot and inserts with `LoadOrStore`, so the counter grows only for a new key; `evictCacheEntry` decrements only when `CompareAndDelete` removed the entry. The counter equals the key count and never goes negative.
- Expired entries are evicted on lookup and by the sweeper (`sweepExpiredDenials`), both through `evictCacheEntry`.
- Tests: `TestSidecar_DenialCacheCounterReturnsToZero`, `TestSidecar_StoreDenialCountsKeysNotWrites`, `TestSidecar_DenialCacheRecoversAfterCapAndExpiry`, `TestSidecar_DenialCacheCounterUnderChurn` (`-race`).

**Override store** (`internal/override/override.go`):

```go
type Store struct {
    cache sync.Map // keyed by config:{level}:{id}
    localGeneration atomic.Int64
}
```

- `RefreshGeneration` runs on one background goroutine (1 s ticker, `StartGenerationRefresh`); it may `Range`+`Delete` entire cache on generation bump, and each tick deletes expired entries.
- `getOverride` uses load-or-fetch from Redis and caches misses too; each entry carries the generation it was read under and is ignored once the generation moves, so a fetch that races a refresh cannot re-insert stale data; concurrent readers safe.
- Generation stored in `atomic.Int64` — lock-free read on hot path.

**Cache key isolation** (hierarchical sidecar):

```go
return tenantID + "|" + userID + "|" + r.URL.Path
```

Pipe separator prevents `tenant="ab", user="c"` colliding with `tenant="a", user="bc"` (`TestSidecar_CacheIsolation`).

### Audit mutex model

`audit.Store` (`internal/audit/store.go`):

```go
type Store struct {
    mu     sync.Mutex      // state + queue send
    shutMu sync.Mutex      // Shutdown serialization
    wg     sync.WaitGroup  // worker drain
    state  storeState      // running | shuttingDown | stopped
}
```

**Async Record path:**

1. `mu.Lock` → check `state == stateRunning`.
2. Non-blocking `select` on `queue` → drop if full (`audit_dropped_total`).
3. Worker goroutines read queue, call `record()` → `append.lua`.

**Shutdown path** (`shutdown.go`):

- `shutMu` ensures one shutdown waiter.
- `shutdownBeginOnce` closes queue exactly once.
- `waitWorkers` blocks on `wg.Wait()` or context deadline.
- `RedisCloseSafe()` reads `state` under `mu`.

**Tests:** `TestShutdown_ConcurrentRecordNoPanic`, `TestShutdown_Idempotent` (4 parallel `Shutdown` calls), `TestShutdown_HighContentionRaceStress` (TEST-PROVEN, `-race`).

## Tradeoffs

- **No request coalescing:** a burst of N same-user requests costs N limiter calls. That load is the price of admitting at most one request per token.
- **sync.Map vs RWMutex:** Chosen for read-heavy cache; size bounded by the 10,000-key cap on insert.
- **Audit drops under load:** `select default` on full queue — quota path unaffected, audit loss possible.
- **Lua blocks Redis:** Long scripts (audit append + trim) delay other keys on same primary.

## Failure modes

1. **Stale denial cache entry:** TTL-bound; may extend 429 briefly after refill — under-admit only.
2. **Generation refresh during Range delete:** Brief window where cache empty → extra Redis reads, not wrong values.
3. **Shutdown timeout:** Workers may survive past deadline; Redis close skipped (`RedisCloseSafe` false).
4. **Hot key Lua queueing:** Latency spikes, not quota violations.

## Operational concerns

- Run `go test -race ./cmd/sidecar/... ./internal/audit/... ./internal/circuitbreaker/...` in CI.
- `singleflight.js` k6 same-user burst (historical name) — functional load, not instrumented for call count at runtime.
- Monitor `rate_limiter_cache_hits_total` vs misses on sidecar.
- Do not replace `sync.Map` denial cache with a mutex map without reviewing sweeper concurrency.

## Performance implications

| Mechanism | Effect |
|-----------|--------|
| Lua atomicity | Correctness baseline; ~1 RTT per admit |
| Per-request admission | 100 concurrent same user → 100 limiter RTTs (exact quota) |
| Denial cache | 618k cached 429s at p99 7 ms (hammer test) |
| Override sync.Map | Avoids Redis `HGETALL` on every hierarchical read when generation unchanged |

Redis single-threaded execution is the global ceiling (~870 RPS sustainable in benchmarks).

## Lessons learned

I initially thought singleflight was a pure **load** feature that Lua made safe. It was not: it let one token admit every waiting request (C-04). Lua is correct only for the requests that reach it, and an admission must never be shared, so singleflight was removed.

`sync.Map` for denial cache was controversial in review — a regular map+RWMutex is easier to reason about. `sync.Map` won for read-heavy abuse patterns without manual shard locking.

Audit mutex complexity (`mu` + `shutMu` + `workersOnce`) looks heavy, but `TestShutdown_RedisCloseOrdering` proved why: closing Redis early is worse than the mutex cost.
