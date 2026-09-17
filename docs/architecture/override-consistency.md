# Override Consistency Architecture

Runtime limit overrides are written to Redis via the admin API. Cross-replica consistency is achieved through the **`config:generation` counter** + per-replica local cache invalidation — **not Pub/Sub**, and applied only on the **hierarchical path**.

---

## Problem

Admin writes an override on one replica → other limiter replicas must see it quickly, without redeploy, and without adding Redis round trips to every check. Pub/Sub risks missed messages (network gap, subscriber down); pure TTL wait is slow.

---

## Solution: generation-validated cache

```mermaid
sequenceDiagram
  participant Admin as Admin API :8082
  participant Redis as Redis
  participant L1 as Limiter replica A
  participant L2 as Limiter replica B

  Admin->>Redis: PIPELINE HSET config:user:acme|alice + INCR config:generation
  Note over L1,L2: No pub/sub message

  L2->>Redis: GET config:generation (background poll, every 1 s)
  Redis-->>L2: gen=42
  L2->>L2: gen changed → sync.Map Range+Delete (full cache flush)
  L2->>Redis: HGETALL config:user:acme|alice (next /check_hierarchical, cache miss)
  Redis-->>L2: new capacity
```

### Redis keys

| Key | Write trigger |
|-----|---------------|
| `config:{level}:{id}` | `SetOverride` / `DeleteOverride` |
| `config:generation` | Atomic `INCR` in same pipeline |

Levels: `global`, `tenant`, `user`, `endpoint` (user id = `tenant|user`, endpoint id = `tenant|path`; the first `|` ends the tenant).

---

## `RefreshGeneration` (`internal/override/override.go`)

```go
func (s *Store) RefreshGeneration(ctx context.Context) {
    gen, err := s.rdb.Get(ctx, generationKey).Int64()
    // Redis error → return without advancing (stale cache persists)
    if gen == s.localGeneration.Load() { return }
    s.localGeneration.Store(gen)
    s.cache.Range(func(k, _ any) bool { s.cache.Delete(k); return true })
}
```

**Call site:** a background poller, not the request path. `cmd/limiter/main.go` calls `overrideStore.StartGenerationRefresh(override.GenerationRefreshInterval)` at startup (refreshes once at once, then every **1 s**; a constant, not an env var) and stops it on shutdown. Each tick also drops expired cache entries. `effectiveHierarchicalLimits()` only reads the cache.

### Local cache (`sync.Map`)

- Key: full Redis key (`config:user:acme|alice`)
- Value: `{cfg, found, gen, expiry}` — **misses are cached too** (`found=false`), so levels without an override cost no `HGETALL`; TTL `OVERRIDE_CACHE_TTL_MS` (default **5000 ms**)
- An entry is used only while its `gen` equals the local generation; a lookup that raced a generation change is ignored
- Generation bump → **entire cache flushed** (not per-key selective)
- Writer replica (`SetOverride` / `DeleteOverride`) adopts the generation returned by its `INCR`, which invalidates every older entry on that replica at once
- Redis error on `HGETALL` → defaults for that check, **not cached**; the next check retries Redis

Warm cache: a `/check_hierarchical` makes **zero** override round trips (only the hierarchical Lua `EVAL`). Cold or expired key: one `HGETALL` per level, then cached.

---

## NOT Pub/Sub — by design

| Approach | Verdict |
|----------|---------|
| Redis Pub/Sub broadcast | Rejected — missed messages, extra moving parts |
| Fixed TTL only | Rejected — up to TTL staleness after write |
| **Poll `config:generation`** | Chosen — one background GET per second per replica, deterministic |

Trade-off: another replica's write can take up to one refresh interval (1 s) to apply here, in exchange for no override round trips on the check path.

---

## Where overrides apply

| Path | Overrides applied? |
|------|-------------------|
| `/check_hierarchical` | **Yes** — all four levels, `effectiveHierarchicalLimits`; `Retry-After` uses the merged refill rates |
| Flat `/check` (token) | **User only** — `config:user:default|<user>` replaces `CAPACITY` and `REFILL_RATE` (`effectiveFlatLimits`); `X-RateLimit-Limit` and the fallback `Retry-After` follow it. Flat `/check` ignores the tenant and its bucket `rate:flat:<user>` is shared across tenants, so this override applies to that user ID in every tenant |
| Flat `/check` (sliding) | **User only** — the override capacity is the per-window limit; `refill_rate` is ignored and the window stays `WINDOW_SEC` |
| Sidecar flat mode | Limiter side merge (as flat `/check`) |
| Sidecar hierarchical mode | Limiter side merge |

Admin API `:8082` (`cmd/limiter/admin_api.go`) — `X-API-Key: ADMIN_API_KEY`.

---

## Visibility guarantees

| Guarantee | Detail |
|-----------|--------|
| Same replica after write | Immediate (writer adopts the new generation; all older entries ignored) |
| Other replica | Within one refresh interval (**≤ 1 s**, `override.GenerationRefreshInterval`) while Redis is reachable |
| Redis GET failure | Stale cache until next successful refresh or `OVERRIDE_CACHE_TTL_MS` per-key expiry (default 5 s) |
| Not instant global | No cross-replica push; bounded by the poll interval |

**Tests:** `TestOverrideRefreshLoopPicksUpOtherReplicaWrites` — write and delete on A, manual refresh tick on B → visible (TEST-PROVEN); `TestOverrideMissIsCached` and `TestEffectiveHierarchicalLimits_WarmCacheNoRedis` — warm checks make 0 Redis commands; `TestOverrideLocalWriteDropsOtherReplicasStaleEntries`; `TestOverrideRedisErrorIsNotCachedAsMiss`.

---

## Write atomicity

```go
pipe.HSet(ctx, key, "capacity", ..., "refill_rate", ...)
incr := pipe.Incr(ctx, generationKey)
pipe.Exec(ctx)
```

Override data and generation bump in **one pipeline** — readers never see new generation with old override data.

---

## Operational checks

```bash
# Current generation
redis-cli GET config:generation

# After admin POST, from each limiter pod:
curl -H "X-API-Key: $INTERNAL_API_KEY" \
  "http://limiter:8080/check_hierarchical?endpoint=/api/v1/foo" \
  -H "X-User-ID: test"
```

---

## Source references

| File | Role |
|------|------|
| `internal/override/override.go` | Store, generation, cache |
| `cmd/limiter/admin_api.go` | CRUD + `effectiveHierarchicalLimits` |
| `docs/correctness/multi-replica-correctness.md` | Cross-replica evidence |
