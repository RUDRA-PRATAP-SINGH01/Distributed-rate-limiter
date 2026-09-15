# Limiter Architecture

## Purpose

This document describes the internal structure of the central rate limiter (`cmd/limiter`): `/check` and `/check_hierarchical` handlers, swappable quota algorithms, Redis circuit guard (`cb:redis`), and audit trail emission. Readers should understand enforcement logic, failure modes, and the boundaries of admin integration.

## Executive Summary

The `rate-limiter` process holds fleet-wide **authoritative quota**. The sidecar queries it via HTTP `GET`; the limiter makes atomic decisions by running Lua scripts in Redis. There are two hot-path endpoints: **flat** `/check` (per-user, algorithm env-selected) and **hierarchical** `/check_hierarchical` (four stacked token buckets, admin overrides merged). Each check is preceded by the `cb:redis` circuit guard; each decision is followed by optional audit append. The Admin API runs on a separate HTTP server at `:8082` — network-isolated from the hot path at `:8080`.

## Architecture

```mermaid
flowchart TB
    subgraph HTTP["Limiter HTTP :8080"]
        H[health /health]
        M[metrics /metrics]
        CHK["/check"]
        HIER["/check_hierarchical"]
    end

    subgraph Middleware["Per-handler pipeline"]
        AUTH[auth.RequireAPIKey INTERNAL_API_KEY]
        CIR[checkRedisCircuit]
        CBK[(cb:redis LocalStore)]
        ALG[Algorithm Allow]
        AUD[recordAudit]
        AUTH --> CIR --> ALG --> AUD
        CIR --> CBK
    end

    subgraph Algorithms["internal/limiter"]
        TB[RedisAtomicTokenBucket<br/>rate:flat:userID]
        SW[RedisSlidingWindow<br/>sw:userID]
        HL[HierarchicalLimiter<br/>4 keys one Lua]
    end

    subgraph Redis["Redis"]
        QUOTA[(quota keys)]
        OVR[(override keys)]
        AUDK[(audit indexes)]
    end

    subgraph Admin["Admin :8082"]
        ADM[admin_api.go routes]
    end

    CHK --> Middleware
    HIER --> Middleware
    ALG --> TB
    ALG --> SW
    HIER --> HL
    TB --> QUOTA
    SW --> QUOTA
    HL --> QUOTA
    ADM --> OVR
    HIER --> OVR
    AUD --> AUDK
```

### Algorithm selection (`ALGORITHM` env)

| Value | Implementation | Redis key pattern | Semantics |
|-------|----------------|-------------------|-----------|
| `token` (default) | `RedisAtomicTokenBucket` | `rate:flat:{userID}` | Continuous refill + deduct |
| `sliding` | `RedisSlidingWindow` | `sw:{userID}` | Sliding-window log (ZSET of request timestamps); no reset instant |
| hierarchical (flag) | `HierarchicalLimiter` | `rate:global`, `rate:tenant:*`, `rate:user:{tenant}\|{user}`, `rate:endpoint:{tenant}\|{route}` | All four must allow |

Default compose: `ALGORITHM=sliding`, `ENABLE_HIERARCHICAL=true` (`docker-compose.yml`).

### `/check` handler flow

Every request consumes quota. There is no caller-controlled bypass: the former `?idempotent_replay=true` shortcut was removed (audit C-05); sidecar idempotent replays are served from `claim.lua` before the limiter is called.

1. `identity.ResolveUserID` — `X-User-ID` header or query (`ALLOW_QUERY_USER_ID`)
2. `checkRedisCircuit` → `cb:redis` in-process `LocalStore`
3. `limiterInstance.Allow(ctx, userID)` (or `AllowWithLimits` with `default|<user>` override) → token or sliding Lua
4. `recordRedisCircuit` on error
5. Response: 200 + JSON, 429 + `Retry-After`, or 503
6. `recordAudit` — `allowed` / `denied` / `error`

### `/check_hierarchical` handler flow

1. Identity + `tenantID` (header/query, default `default`) + `endpoint` query (default `default`)
2. Redis circuit guard
3. Keys (`hierarchicalKeys` in `cmd/limiter/check_handlers.go`): `rate:global`, `rate:tenant:{tenant}`, `rate:user:{tenant}|{user}`, `rate:endpoint:{tenant}|{route}`. User and endpoint buckets are tenant-scoped; `|` is the separator because tenant IDs may contain `:` but never `|`.
4. `effectiveHierarchicalLimits` — env defaults + Redis overrides via `override.Store`
5. `hierarchicalLimiter.AllowWithParams` — single `hierarchical.lua` EVAL
6. `remaining` = tightest bucket; audit with `Handler: "hierarchical"`

**Important:** Flat `/check` reads only the default-tenant user override (`config:user:default|{user}`, `effectiveFlatLimits`); global, tenant and endpoint overrides are hierarchical-only (TEST-PROVEN, `docs/limitations.md`).

## State Ownership

| State | Key / structure | Writer | Reader |
|-------|-----------------|--------|--------|
| Flat token bucket | `rate:flat:{userID}` hash | `token_bucket.lua` | `/check` |
| Sliding window | `sw:{userID}` ZSET | `sliding_window.lua` | `/check` |
| Hierarchical buckets | 4× `rate:*` hashes | `hierarchical.lua` | `/check_hierarchical` |
| Runtime overrides | override Redis keys + `config:generation` | Admin API `:8082` | `effectiveHierarchicalLimits`, `effectiveFlatLimits` (user only) |
| Override local cache (hits and misses) | `sync.Map` in limiter process | lookups; flushed by `RefreshGeneration` (1 s background poll) | hierarchical path; flat `/check` user lookup |
| Redis circuit | `cb:redis` in-process `LocalStore` | `local_store.go` | `checkRedisCircuit` |
| Audit events | `audit:{audit}:event:{id}` + secondary indexes | `audit/lua/append.lua` | Admin `/admin/audit` |

## Implementation Evidence

| File / Symbol | Responsibility |
|---------------|----------------|
| `cmd/limiter/main.go` | Startup, mux, `/check`, `/check_hierarchical`, graceful shutdown |
| `cmd/limiter/check_handlers.go` | `checkHandler`, `hierarchicalCheckHandler`, `endpointRouteKey`, `hierarchicalKeys` |
| `cmd/limiter/config.go` — `LoadConfig` | `PORT`, `ALGORITHM`, hierarchical capacities, `ADMIN_PORT` |
| `cmd/limiter/circuit.go` — `checkRedisCircuit`, `recordRedisCircuit` | Redis CB guard + outcome recording |
| `cmd/limiter/audit_record.go` — `recordAudit` | Telemetry request ID injection, async fire |
| `cmd/limiter/admin_api.go` — `effectiveHierarchicalLimits`, `startAdminServer` | Override merge + admin server |
| `internal/limiter/redis_atomic_token_bucket.go` — `Allow` | `lua/token_bucket.lua` |
| `internal/limiter/redis_sliding_window.go` — `Allow` | `lua/sliding_window.lua` |
| `internal/limiter/hierarchical.go` — `AllowWithParams` | `lua/hierarchical.lua` |
| `internal/circuitbreaker/local_store.go` — `Allow`, `Record` | In-process `LocalStore` for `cb:redis` |
| `internal/circuitbreaker/types.go` — `TargetRedis` | Constant `"redis"` |
| `internal/audit/store.go` — `Record`, `Shutdown` | Async queue, `lua/append.lua` |
| `internal/override/override.go` | Generation-validated cache |
| `internal/limiter/lua/*.lua` | Atomic quota scripts |

## Correctness Invariants

1. **Startup fail-fast**: Redis `Ping` failure → process exit (`cmd/limiter/main.go` `Ping` check) — unhealthy limiter does not start.
2. **Lua atomicity**: Token refill + deduct in one `EVAL` — multi-sidecar race safe.
3. **Hierarchical all-or-nothing**: Four keys in one script; partial deduction impossible (`hierarchical.go` comment).
4. **Circuit before quota**: Open `cb:redis` → 503, Redis quota Lua **does not** run.
5. **429 only on explicit deny**: Redis error → 503, not 429.
6. **INTERNAL_API_KEY**: Empty or dev-placeholder key → startup refused (`validateSecurity` in `config.go`); only `INSECURE_DEV_MODE=true` lets it start, with a loud warning per weak key.
7. **Audit best-effort**: Async queue full → drop, request path unaffected (`audit/store.go`).

## Failure Semantics

### Redis circuit guard (`checkRedisCircuit`)

| Condition | HTTP | JSON fields |
|-----------|------|-------------|
| `Allow` error, `CIRCUIT_FAIL_OPEN=false` | 503 | `error`, `circuit_state: unavailable` |
| Circuit open / half-open exhausted | 503 | `circuit_state: open` / `half_open` |
| `CIRCUIT_FAIL_OPEN=true` on Allow error | Proceed to quota Lua | — |

`recordRedisCircuit` classifies Lua errors via `circuitbreaker.ClassifyError` and updates `cb:redis`.

### Quota Lua failure

- Response: 503 `Rate limiter unavailable` (flat) or `Hierarchical rate limiter unavailable`
- Audit: `DecisionError`, reason `check: redis unavailable` / `hierarchical: redis unavailable`
- Circuit: failure recorded

### Health endpoint

- Redis disconnected → 503 `status: unhealthy` + `redis` object
- Connected → 200 `status: healthy` + replication info (`redisclient.CheckHealth`)

## Concurrency

- HTTP handlers stateless; Go `net/http` per-connection goroutines.
- Redis Lua serializes conflicting operations per key (single-threaded Redis primary).
- Audit async mode: bounded channel + worker pool; `Record` non-blocking enqueue or drop.
- Override cache: `sync.Map` — per-replica; `RefreshGeneration` runs in a background goroutine every 1 s (started/stopped in `main.go`), not on the hierarchical merge.
- `TestLimiter` concurrency tests exist (`cmd/limiter/concurrency_test.go`) — parallel `/check` safety.

## Operational Behavior

| Env var | Default | Effect |
|---------|---------|--------|
| `PORT` | 8080 | Hot path listener |
| `ADMIN_PORT` | 8082 | Admin listener (`EnableAdminAPI`) |
| `ALGORITHM` | `token` | `sliding` in compose |
| `ENABLE_HIERARCHICAL` | `true` | Registers `/check_hierarchical` |
| `ENABLE_AUDIT_TRAIL` | compose `true` | Audit store active |
| `AUDIT_ASYNC` | env-driven | Async workers + shutdown drain |
| `OVERRIDE_CACHE_TTL_MS` | 5000 | Local override cache TTL (hits and misses); generation poll is a fixed 1 s |
| `CIRCUIT_FAIL_OPEN` | `false` | Redis CB error bypass |
| `METRICS_REQUIRE_AUTH` | `false` | Prometheus scrape auth |

Server timeouts: `ReadTimeout=5s`, `WriteTimeout=10s`, `IdleTimeout=120s` (`main.go`).

Shutdown: admin server + main server 5s drain; audit `Shutdown` if async enabled.

## Verified Evidence

| Claim | Type | Source |
|------|--------|-------|
| Redis down → 503 on `/check` | TEST-PROVEN | `cmd/limiter/redis_failure_test.go` |
| Hierarchical four-key evaluation | SOURCE-PROVEN | `cmd/limiter/check_handlers.go` `hierarchicalCheckHandler` |
| `/check` applies only the default-tenant user override | TEST-PROVEN | `override_scope_test.go` |
| Token bucket Lua key `rate:flat:{userID}` | SOURCE-PROVEN | `redis_atomic_token_bucket.go` `flatBucketKey` |
| Sliding window key `sw:{userID}` | SOURCE-PROVEN | `redis_sliding_window.go:38` |
| Circuit target `redis` | SOURCE-PROVEN | `circuitbreaker/types.go` |
| Admin on separate port | SOURCE-PROVEN | `main.go` comment + `startAdminServer` |
| Check handler tests | TEST-PROVEN | `cmd/limiter/check_handler_test.go`, `hierarchical_handler_test.go` |

## Known Limitations

- **Flat path overrides are user-only**: flat `/check` applies only the default-tenant user override (`POST /admin/limits/user/default%7C{user}`); global, tenant and endpoint overrides apply on the hierarchical path only. The sliding window takes the override capacity as its limit and ignores `refill_rate` (the window stays `WINDOW_SEC`).
- **Redis Cluster**: Hierarchical 4-key Lua not atomically safe without hash-tag redesign.
- **Audit durability**: Async drop on overload/shutdown — no external SIEM outbox (`docs/limitations.md`).
- **Single Redis**: Default topology — CB + quota + audit share fate.
- Benchmark throughput numbers are not in this document — see `docs/benchmarks/` (BENCHMARK-PROVEN).
