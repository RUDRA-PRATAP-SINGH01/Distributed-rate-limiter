# Request Lifecycle

## Purpose

This document describes the sequential behavior of an HTTP request across the sidecar → limiter → Redis → upstream path under various scenarios (normal, denied, idempotent, hierarchical, redis failure, limiter failure), with sequence diagrams and implementation evidence.

## Executive Summary

All proxied requests enter through `ServeHTTP` in `cmd/sidecar/main.go`. After identity resolution, if `Idempotency-Key` is present and the method is mutating, the `serveIdempotent` path is used; otherwise `serveNormal`. Normal path: denial cache → `checkRateLimit` (one limiter call per request, never shared) → limiter HTTP → upstream proxy. The limiter runs Redis circuit guard and Lua quota on every check. Failure paths default to **fail-closed** (503); `FAIL_OPEN`, `IDEMPOTENCY_FAIL_OPEN`, and `CIRCUIT_FAIL_OPEN` are explicit opt-ins.

## Architecture

### Routing decision (entry)

```mermaid
flowchart TD
    A[HTTP request to sidecar] --> B{path /health or /metrics?}
    B -->|yes| NF[404 NotFound on sidecar handler]
    B -->|no| C{path allowed?}
    C -->|no| P404[404 path not allowed]
    C -->|yes| D[Resolve user ID]
    D --> E{Idempotency-Key + mutating?}
    E -->|yes| IDEM[serveIdempotent]
    E -->|no| NORM[serveNormal]
```

### Cache key semantics

| Mode | `cacheKey` | Source |
|------|------------|-------|
| Flat (`USE_HIERARCHICAL=false`) | `userID` | `Sidecar.cacheKey` |
| Hierarchical | `tenantID\|userID\|path` | `Sidecar.cacheKey` |

## Mermaid Sequence Diagrams

### 1. Normal — allowed request

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Sidecar :9090
    participant Cache as Denial cache
    participant L as Limiter :8080
    participant CB as cb:redis
    participant R as Redis
    participant U as Upstream

    C->>S: GET /api/orders (X-User-ID: alice)
    S->>S: pathAllowed, ResolveUserID
    S->>Cache: Load(cacheKey)
    Cache-->>S: miss or expired
    S->>L: checkRateLimit: GET /check (X-User-ID, X-Internal-API-Key)
    L->>CB: Allow(redis) — LocalStore
    CB-->>L: allowed
    L->>R: quota Lua EVAL
    R-->>L: allowed, remaining
    L-->>S: 200 JSON allowed:true (allows are not cached)
    S->>U: reverse proxy / router.Forward
    U-->>C: upstream response
```

### 2. Denied — quota exhausted (with denial cache)

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Sidecar :9090
    participant Cache as Denial cache
    participant L as Limiter :8080
    participant R as Redis
    participant A as Audit store

    C->>S: GET /api/orders (X-User-ID: alice)
    S->>Cache: Load(cacheKey)
    Cache-->>S: miss
    S->>L: GET /check
    L->>R: Lua quota
    R-->>L: denied
    L->>A: Record(decision=denied)
    L-->>S: 429 + Retry-After
    S->>Cache: Store(Allowed=false, TTL)
    S-->>C: 429 Too many requests

    Note over C,S: Repeat within TTL
    C->>S: same user + path
    S->>Cache: Load(cacheKey)
    Cache-->>S: hit, Allowed=false
    S-->>C: 429 (no limiter call)
```

### 3. Idempotent — mutating POST with Idempotency-Key

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Sidecar :9090
    participant I as Idempotency Redis
    participant L as Limiter :8080
    participant U as Upstream

    C->>S: POST /api/orders<br/>Idempotency-Key: pay-001
    S->>S: ReadBody, Fingerprint(method,path,query,body)
    S->>I: Claim(scope, key, hash)
    alt ResultReplay
        I-->>S: stored response
        S-->>C: replayed response
    else ResultInProgress or HashMismatch
        I-->>S: 409 conflict response
        S-->>C: 409
    else ResultClaimed
        I-->>S: fence token
        S->>L: checkRateLimit (normal quota check)
        alt denied
            L-->>S: 429
            S->>I: Release(fence)
            S-->>C: 429
        else allowed
            L-->>S: 200
            S->>U: forwardIdempotent (capture response)
            U-->>S: 201 + body
            S->>I: Complete(status, headers, body)
            S-->>C: 201
        end
    end
```

**Note:** Replays of a completed key are served from `claim.lua` (`ResultReplay`) and never reach the limiter. A first-time claim always consumes quota through `checkRateLimit`. The limiter has no quota-bypass parameter: the old `?idempotent_replay=true` shortcut was removed (audit C-05) and is ignored if sent.

### 4. Hierarchical — USE_HIERARCHICAL=true

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Sidecar :9090
    participant L as Limiter :8080
    participant O as Override store
    participant R as Redis

    C->>S: GET /api/login (X-User-ID, X-Tenant-ID)
    S->>L: GET /check_hierarchical?endpoint=/api/login
    Note over S,L: Headers: X-User-ID, X-Tenant-ID, X-Internal-API-Key
    L->>L: Build keys global, tenant, user, endpoint
    L->>O: effectiveHierarchicalLimits (local cache)
    O-->>R: HGETALL per level on cache miss only
    L->>R: hierarchical.lua EVAL (4 keys)
    R-->>L: allowed, min remaining
    L-->>S: 200 or 429
    alt allowed
        S->>C: proxy upstream
    else denied
        S-->>C: 429 hierarchical
    end
```

### 5. Redis failure — limiter runtime

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Sidecar :9090
    participant L as Limiter :8080
    participant CB as cb:redis (LocalStore)
    participant R as Redis

    C->>S: GET /api/data
    S->>L: GET /check
    L->>CB: Allow(redis)
    alt circuit closed or half-open
        CB-->>L: allowed
        L->>R: quota Lua
        R-->>L: connection error
        L->>CB: Record(failure)
        L-->>S: 503 Rate limiter unavailable
    else circuit open
        CB-->>L: rejected (open)
        L-->>S: 503 circuit_state: open
    end
    alt FAIL_OPEN=false default
        S-->>C: 503 Rate limiter unavailable
    else FAIL_OPEN=true
        S->>S: forwardRequest (warning log)
        S-->>C: upstream response
    end
```

### 6. Limiter failure — sidecar HTTP error / timeout

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Sidecar :9090
    participant CB as cb:central-limiter
    participant L as Limiter :8080

    C->>S: GET /api/data
    S->>CB: Allow(central-limiter) optional
    CB-->>S: allowed
    S->>L: GET /check (timeout 1500ms default)
    L--xS: dial error / timeout / 503
    S->>CB: Record(ClassifyHTTP failure)
    alt FAIL_OPEN=false
        S-->>C: 503 Rate limiter unavailable
    else FAIL_OPEN=true
        S-->>C: proxied (quota bypass)
    end
```

Sidecar limiter HTTP timeouts: `SIDECAR_LIMITER_HTTP_TIMEOUT_MS` default 1500ms (`cmd/sidecar/limiter_http.go`).

## State Ownership

| Lifecycle stage | Mutable state | Owner |
|---------------|---------------|-------|
| Identity resolution | None (derived from headers/query) | Sidecar |
| Idempotency claim | `idem:{scope}:meta:*`, `idem:{scope}:body:*` | Sidecar + Redis Lua |
| Denial cache entry | `sync.Map` entry | Sidecar process |
| Quota mutation | `rate:flat:*`, `rate:*`, `sw:*` | Limiter Lua |
| Circuit samples | `cb:redis` (`LocalStore`), `cb:central-limiter` (Redis Lua) | Limiter in-process / Sidecar + Redis |
| Audit event | `audit:{audit}:event:{uuid}` | Limiter async workers |
| Upstream response (idempotent) | Idempotency completed/failed record | Sidecar + Redis |

## Implementation Evidence

| File / Symbol | Responsibility |
|---------------|----------------|
| `cmd/sidecar/main.go` — `ServeHTTP` | Entry routing idempotent vs normal |
| `cmd/sidecar/main.go` — `serveNormal` | Cache → per-request limiter call → forward/deny |
| `cmd/sidecar/main.go` — `serveIdempotent` | Claim → check → forward/complete/fail/release |
| `cmd/sidecar/main.go` — `checkRateLimit` | Limiter HTTP, circuit record, header parse |
| `cmd/limiter/check_handlers.go` — `checkHandler` | Circuit, `limiterInstance.Allow`, audit |
| `cmd/limiter/check_handlers.go` — `hierarchicalCheckHandler` | Override merge, `hierarchicalLimiter.AllowWithParams` |
| `cmd/limiter/circuit.go` — `checkRedisCircuit` | Fail-closed 503 with `circuit_state` |
| `internal/idempotency/store.go` | Claim/Complete/Fail Redis semantics |
| `cmd/sidecar/limiter_http.go` — `LimiterHTTPConfig` | Outbound timeout bounds |

## Correctness Invariants

1. **Allow never cached for serve**: Expired or `Allowed=true` cache entries do **not** skip the limiter (`serveNormal`).
2. **Denial cache does not weaken quota**: Only previously denied state is replayed; new allows come from Redis.
3. **One token per admitted request**: every cache miss makes its own limiter call, so a concurrent burst of N with K tokens left forwards exactly K (C-04).
4. **Idempotent deny is not stored**: the key is claimed before the limiter call (replays of completed keys stay free), but a 429 (or a limiter-unavailable 503) means the upstream never ran, so `serveIdempotent` calls `Release` (fence-checked delete) instead of `Complete`/`Fail`. A retry re-claims the key and gets a fresh limiter decision, rather than a stored 429 replayed for the whole `LockTTL`.
5. **Hierarchical endpoint**: Sidecar sends `r.URL.Path` as the `endpoint` query parameter.
6. **Status code separation**: 429 = quota; 503 = infrastructure/policy unavailable.

## Failure Semantics

| Trigger | Client status | Sidecar body | Recoverable |
|---------|---------------|--------------|-------------|
| Quota denied | 429 | `Too many requests` + `Retry-After` | Client backoff |
| Limiter 503 / network | 503 | `Rate limiter unavailable` | Restore Redis/limiter |
| `FAIL_OPEN=true` | Upstream status | (bypass) | Operational risk |
| Idempotency store down | 503 | `Idempotency store unavailable` | Redis restore |
| `IDEMPOTENCY_FAIL_OPEN` | Normal path | dedup disabled | Duplicate risk |
| Circuit open (limiter) | 503 | `circuit_state` in JSON | Cooldown / admin reset |
| Path not allowed | 404 | `path not allowed` | Config `ALLOWED_PATHS` |
| Missing user ID | 400 | identity error | Client fix headers |

## Concurrency

- **Normal allowed burst**: N concurrent same-user → N limiter calls → N Redis Lua evaluations; only the requests that got a token are forwarded.
- **Normal denied burst**: requests that miss the cache each call the limiter and get 429; once the first denial is stored, the cache serves 429 without a limiter call.
- **Idempotent**: Claim Lua serializes same key; concurrent duplicates → `ResultInProgress` / replay.
- **Cross-sidecar**: No shared denial cache — duplicate limiter calls possible on two replicas (correctness preserved, optimization lost).

## Operational Behavior

- Default `CACHE_TTL_MS` = 30ms compose (`cmd/sidecar/main.go` `main()`).
- Idempotency: `ENABLE_IDEMPOTENCY=true` default compose; Redis mandatory at sidecar startup.
- Mutating methods: `idempotency.IsMutatingMethod` — GET checks do not enter idempotency path unless key present on GET (key + mutating gate).
- Limiter records audit on allow/deny/error when `ENABLE_AUDIT_TRAIL=true`.

## Verified Evidence

| Scenario | Type | Source |
|----------|--------|-------|
| Denial cache second hit = 0 extra limiter calls | TEST-PROVEN | `TestSidecar_DenialCache` |
| Allowance re-queries limiter despite cache entry | TEST-PROVEN | `TestSidecar_AllowanceCache` |
| 100 goroutines, K tokens → exactly K allowed (fake limiter and Redis Lua bucket) | TEST-PROVEN | `TestSidecar_ConcurrentRequestsEachSpendAToken`, `TestSidecar_ConcurrentBurstAgainstRedisTokenBucket` |
| Redis closed → 503, no address leak | TEST-PROVEN | `TestRedisFailure_Handling` |
| Hierarchical handler four keys | SOURCE-PROVEN | `hierarchicalKeys` in `cmd/limiter/check_handlers.go` |
| FAIL_OPEN logs warning on forward | SOURCE-PROVEN | `serveNormal` lines 416–421 |

## Known Limitations

- Idempotent path **not** exactly-once upstream — crash between upstream success and `Complete` may duplicate (`docs/limitations.md`).
- Hierarchical + flat cache key differs — tenant/path isolation only in hierarchical mode.
- k6 `singleflight.js` (kept under its historical name) is a same-user burst; it checks behaviour under load, not exact admission counts (see `TestSidecar_ConcurrentRequestsEachSpendAToken`).
