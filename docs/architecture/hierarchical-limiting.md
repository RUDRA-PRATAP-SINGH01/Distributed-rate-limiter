# Hierarchical Limiting Architecture

Hierarchical rate limiting evaluates **four stacked token buckets** in a single Redis Lua round-trip. Tokens are deducted from a level only if all levels approve — **partial commit impossible**.

---

## Four-level merge

```mermaid
flowchart TB
  REQ["/check_hierarchical"] --> MERGE["effectiveHierarchicalLimits()"]
  MERGE --> L0["L0: global — rate:global"]
  MERGE --> L1["L1: tenant — rate:tenant:{tenantID}"]
  MERGE --> L2["L2: user — rate:user:{tenant}#124;{userID}"]
  MERGE --> L3["L3: endpoint — rate:endpoint:{tenant}#124;{route}"]
  L0 & L1 & L2 & L3 --> LUA["hierarchical.lua — single EVALSHA"]
  LUA -->|allowed=1| OK[200 + remaining]
  LUA -->|allowed=0| DENY[429]
```

### Level semantics

| Level | Redis key | Default source | Override key |
|-------|-----------|----------------|--------------|
| 0 Global | `rate:global` | `GLOBAL_CAPACITY`, `GLOBAL_REFILL_RATE` | `config:global:default` |
| 1 Tenant | `rate:tenant:{tenantID}` | `TENANT_*` env | `config:tenant:{tenantID}` |
| 2 User | `rate:user:{tenantID}\|{userID}` | `USER_*` env | `config:user:{tenantID\|userID}` |
| 3 Endpoint | `rate:endpoint:{tenantID}\|{endpoint}` | `ENDPOINT_*` env | `config:endpoint:{tenant\|endpoint}` |

`tenantID` / `userID` come from headers (`identity` package); endpoint is the query param `?endpoint=/items/42` (the sidecar sends the request path), reduced by the limiter to a route key before it is used (see below).

---

## User and endpoint keys — tenant isolation

The user and endpoint buckets are **tenant-scoped** (`hierarchicalKeys` in `cmd/limiter/check_handlers.go`):

```
rate:user:{tenantID}|{userID}
rate:endpoint:{tenantID}|{route}
```

**Route key.** The limiter (`endpointRouteKey` in `cmd/limiter/check_handlers.go`) turns the `endpoint` value into a bounded route key: query string and fragment dropped, dot segments resolved, then the first path segment with a leading slash, at most 64 bytes (`/items/42?x=1` becomes `/items`, `/` stays `/`, an empty value is `/default`). `/items/1` and `/items/2` therefore spend one endpoint bucket, `/orders/1` another, and a client cannot create a Redis key per ID. The limiter has no route table, so two routes under the same first segment (`/api/login`, `/api/search`) also share a bucket. Endpoint overrides are addressed by the route key: `POST /admin/limits/endpoint/acme%7C%2Fitems` limits every `/items/...` path for tenant `acme`. An override stored for a deeper path such as `acme|/items/42` never matches. Upgrade: buckets keyed by raw path are left to expire on their TTL; new route-keyed buckets start fresh.

The same user ID in two tenants does **not** share a user bucket, and two tenants with the same path (`/api/login`) do **not** share an endpoint bucket. `|` is the separator because tenant IDs may contain `:` but never `|` (`identity.ValidateID`), so tenant `a:b` + user `c` and tenant `a` + user `b:c` stay distinct. The user and endpoint override IDs use the same `tenantID + "|" + id` form (`override.UserOverrideID`, `override.EndpointOverrideID`), so an override for tenant `acme`'s `alice` never changes tenant `globex`'s `alice`. User IDs may contain `|` (`identity.ValidateUserID`); the key stays unambiguous because the first `|` ends the tenant.

**Upgrade note:** the key change from `rate:user:{userID}` / `rate:endpoint:{path}` to the tenant-scoped form starts every user and endpoint bucket fresh on deploy (old keys expire on their own TTL). While old and new limiter replicas run side by side, each version spends its own bucket, so a user or endpoint can be admitted up to 2x its quota for the rollout window. Use a recreate (stop-then-start) deploy, or keep the rollout short, if that burst matters. The tenant bucket key is unchanged. Flat `/check` token buckets moved from `rate:{userID}` to `rate:flat:{userID}` (a user named `global` or `tenant:acme` used to share the hierarchical bucket), so they also start fresh once. Endpoint overrides written before this change through a URL with a trailing slash (`POST .../endpoint/acme%7C%2Fapi%2F`) were stored under the trimmed id `acme|/api`; the same URL now addresses `acme|/api/`, so the old key stays live until you delete it with the slash-less URL (`DELETE .../endpoint/acme%7C%2Fapi`).

**Override upgrade note:** user overrides moved from `config:user:{userID}` (applied to that user in every tenant) to `config:user:{tenantID}|{userID}`. Old keys are **not migrated**, and every `config:user:*` key written before the upgrade is legacy. A key with no `|` after `config:user:` is never read again. A legacy key whose user ID contains `|` is **not** ignored: `config:user:auth0|abc` (written by `POST /admin/limits/user/auth0%7Cabc` before the upgrade) is the key the new code reads for tenant `auth0`, user `abc`, so it silently applies to the wrong tenant and no longer applies to `auth0|abc` anywhere. Before deploying, list every legacy key (`SCAN 0 MATCH config:user:* COUNT 1000`), re-apply each one for the tenants it should cover with the tenant-scoped route, then delete the old key. Deleting it is the only way to stop a `|` key applying to the wrong tenant. During a rolling deploy, old replicas read `config:user:<userID>` and new replicas read `config:user:<tenant>|<user>`, so the two groups enforce different user limits for the same request; do not create, change or delete user overrides until every replica runs the new version. `/admin/limits/user/<id>` without a `|` now returns `400`, so old scripts fail loudly instead of writing an override nothing reads.

Admin path examples: `POST /admin/limits/user/acme%7Calice` (tenant `acme`, user `alice`; split on the first `|`, so `acme%7Cauth0%7Cabc` is user `auth0|abc`), `POST /admin/limits/user/default%7Calice` (requests without `X-Tenant-ID`, and flat `/check`), `POST /admin/limits/endpoint/default%7C%2Fapi`. The path after the prefix is the override ID verbatim, trailing slash included: `.../endpoint/acme%7C%2F` is the override for endpoint `/`, and an endpoint override must name a route key (`/api`, not `/api/v1/resource`); the admin API returns `400` for any other endpoint id. Endpoint overrides stored under a deeper path before the route-key change (`acme|/api/v1/resource`) no longer apply: re-apply them under the route key (`acme|/api`) or delete them.

In sidecar hierarchical mode, the denial cache key is also scoped to `tenant + user + path` (`cmd/sidecar/main.go` — `cacheKey`).

---

## Lua merge algorithm (`hierarchical.lua`)

1. **Read phase:** On each level, `HMGET tokens, last_refill` → refill from elapsed time.
2. **Check phase:** If any level has `floor(tokens) < requested` → `allowed=0`.
3. **Write phase:**
   - Allowed → deduct `requested` from all levels + `EXPIRE` per level (`ceil(capacity / refill_rate)`, clamped to `[1, 86400]`).
   - Denied → persist refill state (no deduct) + `EXPIRE`.
4. **Return:** `{allowed, remaining}` — `remaining` = tightest level's floor minus request.

```go
// internal/limiter/hierarchical.go — AllowWithParams
keys := []string{globalKey, tenantKey, userKey, endpointKey}
capacities, refillRates := effectiveHierarchicalLimits(...)
```

---

## Override merge (`effectiveHierarchicalLimits`)

On every `/check_hierarchical` call:

1. Per-level: env default → override from the local cache (hits and misses are cached, so a warm check makes no override round trip).
2. The cache is invalidated by a background poll of `config:generation` every 1 s (`override.GenerationRefreshInterval`) and at once by an admin write on the same replica; another replica's write applies here within one interval.
3. Pass capacities + refill rates to Lua.

`X-RateLimit-Limit` header = **smallest capacity** across levels (to show the bottleneck).

---

## Request flow

```
Client → Sidecar (optional) → GET /check_hierarchical?endpoint=...
  → auth (INTERNAL_API_KEY)
  → override merge (local cache)
  → hierarchical.lua (4 KEYS, 9 ARGV)
  → audit record (async)
  → JSON {allowed, remaining}
```

Flat `/check` does **not** use the hierarchical path — separate algorithm/env.

---

## Benchmark note (`bench-progress.log`)

`hierarchical-1000` @ target 1000:

| Metric | Value |
|--------|-------|
| Actual RPS | **870.2** |
| p99 | **34.17 ms** |
| 200 / 429 | 440 / 60474 |

High 429 rate is **by design** — benchmark endpoint capacity configured so the majority of requests deny at the endpoint level; latency path still healthy.

---

## Correctness guarantees

| Property | Mechanism |
|----------|-----------|
| No partial deduct | Single Lua script |
| Cross-replica consistency | Shared Redis keys |
| Override visibility | Generation-validated cache (see `override-consistency.md`) |
| Fail-closed on Redis error | HTTP 503, no silent allow |

---

## Source references

| File | Role |
|------|------|
| `internal/limiter/hierarchical.go` | Go wrapper |
| `internal/limiter/lua/hierarchical.lua` | Atomic 4-level logic |
| `cmd/limiter/check_handlers.go` | `/check_hierarchical` handler, `endpointRouteKey`, `hierarchicalKeys` |
| `cmd/limiter/admin_api.go` | `effectiveHierarchicalLimits` |
| `docs/algorithms/hierarchical-rate-limiting.md` | Algorithm deep dive |
