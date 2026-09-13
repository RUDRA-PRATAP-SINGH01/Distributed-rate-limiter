# Concurrency and Race Testing

**Sources:** `.github/workflows/ci.yml` (`race` job), `cmd/limiter/concurrency_test.go`, `cmd/sidecar/concurrency_test.go`, `internal/audit/shutdown_test.go`

---

## Race detector (CI)

Job **`race`** runs on every push/PR to `main`:

```bash
go test -count=1 -race ./...
```

Timeout: 15 minutes. Catches data races in cache, audit workers, circuit state, and HTTP handlers.

---

## Limiter concurrency

`cmd/limiter/concurrency_test.go` — **`TestConcurrency_RateChecking`**:

- Capacity 50, 150 concurrent goroutines via barrier release.
- Same user `concur-user` hits `/check`.
- Asserts: allowed + denied + errors == total; allowed ≤ capacity; no unexpected status codes.

Validates Redis Lua atomicity under burst — no over-admission beyond bucket capacity.

---

## Sidecar concurrency

### Per-request admission (C-04)

`cmd/sidecar/concurrency_test.go`:

- **`TestSidecar_ConcurrentRequestsEachSpendAToken`** — a fake limiter holds K tokens (K = 0, 1, 5, 50, 100) and blocks until all 100 same-user requests are in flight. Exactly K get 200, 100−K get 429, and the limiter sees 100 calls.
- **`TestSidecar_ConcurrentBurstAgainstRedisTokenBucket`** — the sidecar in front of the real Redis Lua token bucket (miniredis, or Redis via `REDIS_TEST_ADDR`), capacity 5 → exactly 5 of 100 allowed.
- **`TestSidecar_ConcurrentUsersEachCallLimiter`** — 100×user-A + 100×user-B → 200 limiter calls.
- **`TestSidecar_CancelledRequestDoesNotAffectConcurrentRequest`** (`sidecar_test.go`) — cancelling one request does not fail another for the same user.
- **`TestSidecar_CB_CancelledHalfOpenProbesStillRecorded`** (`circuit_breaker_test.go`) — cancelled half-open probes are still recorded; the breaker closes instead of leaking probe slots.

### Denial cache counter

`cmd/sidecar/cache_test.go`:

- **`TestSidecar_DenialCacheCounterReturnsToZero`** — counter back to 0 after entries expire and are evicted by lookup or sweeper.
- **`TestSidecar_StoreDenialCountsKeysNotWrites`** — 100 goroutines storing one key leave the counter at 1; the cap is never exceeded.
- **`TestSidecar_DenialCacheRecoversAfterCapAndExpiry`** — after the cap fills and entries expire, new denials are cached again.
- **`TestSidecar_EvictKeepsFreshEntry`**, **`TestSidecar_DenialCacheCounterUnderChurn`** — concurrent store/evict/sweep keep the counter equal to the key count and never negative.

---

## Audit shutdown races

`internal/audit/shutdown_test.go`:

| Test | Proves |
|------|--------|
| `TestShutdown_ConcurrentRecordNoPanic` | Record during shutdown — no panic |
| `TestShutdown_HighContentionRaceStress` | Many goroutines + shutdown |
| `TestShutdown_Idempotent` | Parallel Shutdown calls safe |
| `TestShutdown_RedisCloseOrdering` | Redis close after workers stop |

---

## Idempotency races

`benchmarks/scripts/idempotency-race.js` — 40 parallel requests across 2 sidecars → **1×200**, 39×409.

Unit tests: `internal/idempotency/store_test.go` for claim races with miniredis/Redis.

---

## Running locally

```bash
go test -race -count=1 ./cmd/limiter/ -run Concurrency
go test -race -count=1 ./cmd/sidecar/ -run 'Concurrent|DenialCache|StoreDenial'
go test -race -count=1 ./internal/audit/ -run Shutdown
```

Full race pass (slow):

```bash
go test -race -count=1 ./...
```

---

## Known non-goals

Race tests use in-process HTTP test servers — not multi-process Redis contention at production scale. Supplement with k6 multi-replica scripts for fleet behavior.
