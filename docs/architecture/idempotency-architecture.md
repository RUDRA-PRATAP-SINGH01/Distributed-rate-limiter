# Idempotency Architecture

For mutating requests (`POST`, `PUT`, `PATCH`, `DELETE` + `Idempotency-Key`), the sidecar layer implements a **distributed claim → execute → complete** flow. Guarantee: **duplicate suppression + cached replay + fencing** — **NOT exactly-once** upstream execution.

---

## State machine

```mermaid
stateDiagram-v2
  [*] --> Absent : First request
  Absent --> Processing : claim.lua new claim
  Processing --> Completed : complete.lua with valid fence
  Processing --> Failed : fail.lua with valid fence
  Processing --> Absent : release.lua with valid fence (rejected before upstream)
  Processing --> Processing : Duplicate in-flight 409
  Processing --> Processing : Lock expired / reclaim with new fence
  Completed --> Completed : Replay cached response
  Failed --> Failed : Replay cached error response
  Absent --> HashMismatch : Same key with different payload 422
  Completed --> [*] : TTL expiry
  Failed --> [*] : TTL expiry
```

### Redis record (`idem:{scope}:meta:{key}`)

| Field | Purpose |
|-------|---------|
| `status` | `processing` \| `completed` \| `failed` |
| `request_hash` | Body fingerprint — mismatch → 422 |
| `fence_token` | UUID per claim/reclaim owner |
| `lock_until` | Processing lease (`IDEMPOTENCY_LOCK_TTL_MS`) |
| `http_status`, `resp_headers`, `resp_body` / `body_ref` | Cached response |

Large bodies: `idem:{scope}:body:{key}` STRING when > inline threshold (default 64 KiB). Both keys share the `{scope}` hash tag for Redis Cluster slot co-location (`N-02`).

Oversized bodies (> `IDEMPOTENCY_MAX_BODY_BYTES`, default 1 MiB): `ResponseCapturer` stops buffering at the limit and streams the rest to the client; `complete.lua` / `fail.lua` store status + headers with `body_ref=omitted` and no body. Replays carry `X-Idempotency-Body-Omitted: true` and an empty body; upstream is not called again.

Replayed headers are an allowlist (`Content-Type`, `Content-Encoding`, `Vary`, `X-Request-Id`, `X-Correlation-Id`); `Content-Encoding` is required because the stored body is the upstream's bytes, which are gzipped when the client sent `Accept-Encoding: gzip`. A response cut short mid-body (upstream reset, client gone) is never stored as a complete body: the client connection is aborted and status + headers are stored body-omitted, on both the proxy and routing paths.

---

## Request flow

```mermaid
sequenceDiagram
  participant C as Client
  participant S as Sidecar
  participant R as Redis
  participant U as Upstream

  C->>S: POST + Idempotency-Key
  S->>R: EVAL claim.lua
  alt claimed new
    R-->>S: 1, fence_token
    S->>U: Forward request
    U-->>S: Response payload
    S->>R: EVAL complete.lua
    S-->>C: 200 + X-Idempotency-Status: created
  else replay
    R-->>S: 2, status, headers, body
    S-->>C: Cached response (replayed)
  else in progress
    R-->>S: 3, retry_after_ms
    S-->>C: 409 Conflict
  end
```

Scope = `SHA256(tenant|user)` prefix (32 hex chars) — prevents cross-tenant key collision.

---

## Fencing tokens

1. Go `Claim()` generates a fresh UUID.
2. `claim.lua` stores `fence_token` on new claim or expired-lock reclaim.
3. `complete.lua` / `fail.lua` / `release.lua`:
   - `fence_token` must match ARGV; mismatch → `{0}` → Go `ErrStaleFence`
   - same fence and the record already `completed` (complete.lua) / `failed` (fail.lua) → `{1}`: the owner is re-sending after a lost reply, so the retry reports success instead of a persist failure
   - otherwise `status == processing` required
   - `release.lua` deletes the record only while it is `processing` under the caller's fence; a missing record also returns `{1}` (lost-reply retry)
4. Stale holder (crashed worker, reclaimed lock) cannot complete old execution.

**Purpose:** after reclaim, the old completer cannot silently succeed.

---

## NOT exactly-once

| Scenario | Behavior |
|----------|----------|
| Happy path | One upstream call, one completion |
| Concurrent duplicates | 1× claim winner, N×409 in-progress |
| Crash **after** upstream, **before** `Complete` | Lock expires → reclaim → **second upstream possible** |
| Redis error / client disconnect on `Complete` or `Fail` | 3 attempts with backoff on a detached 1 s context, only for `ErrStoreUnavailable` (any other error, including a stale fence, is not retried); final failure → error log (scope, request_id) + `idempotency_persist_failures_total{op}`, then same reclaim window as a crash |
| Response body over the limit | Stored as status + headers (`body_ref=omitted`), replayed without body; trailers still reach the live client |
| Client disconnects mid-body | ReverseProxy aborts the handler (`http.ErrAbortHandler`); the sidecar persists the status + headers it already sent as body-omitted before re-panicking, so a retry replays instead of re-executing |
| Replay after complete | Cached response, zero upstream |
| Rate-limited (429), or limiter unavailable (503) with `FAIL_OPEN=false`, **after** the claim | The upstream never ran, so the sidecar `Release`s the claim (fence-checked delete) instead of storing a failure. A retry re-claims and gets a fresh limiter decision; storing the 429 would replay it for the whole `LockTTL` even after tokens refill. Claim-before-limit is kept so replays of completed keys cost no quota |

**Crash window:** owner dead during `processing` lease TTL + upstream already mutated → at-least-once upstream side effects possible. Documented limitation, not hidden.

---

## HTTP outcomes

| Code | Meaning |
|------|---------|
| 200 + `X-Idempotency-Status: created` | Fresh execution |
| 200 + `replayed` | Cached success |
| cached status + `replayed` + `X-Idempotency-Body-Omitted: true` | Cached response whose body was too large to store |
| 409 + `in_progress` | Another holder active; `Retry-After` is the remaining lease rounded **up** to whole seconds (minimum 1) |
| 422 | Key reused with different request hash |
| 503 | Redis unavailable |

Key validation: `ValidateKey()` — empty / too long → error before Lua (k6 script issues).

---

## Benchmark evidence

### k6 `idempotency-race` (`bench-progress.log`) — **invalid**

```
total=100  rps=3.3  200=10  errors=90 (422)
```

The script sent an invalid idempotency key format — **422 validation failures**, not an architecture test.

### Runtime proof — **valid**

40 parallel POST, same GUID key, 2 sidecars:

| Result | Count |
|--------|-------|
| 200 (upstream executed) | **1** |
| 409 (in-progress / lost race) | **39** |

Evidence: `docs/testing/concurrency-and-race-testing.md`, RUNTIME-PROVEN.

Unit: `TestClaimSingleWinnerUnderConcurrency` — 1 claim, 99 in_progress (TEST-PROVEN).

---

## Circuit breaker coupling

Idempotency enabled → sidecar `cb:central-limiter` guard on limiter HTTP; optional per-gateway CB when routing on.

---

## Source references

| File | Role |
|------|------|
| `internal/idempotency/store.go` | Claim/Complete/Fail/Release |
| `internal/idempotency/lua/*.lua` | Atomic semantics |
| `cmd/sidecar/main.go` | `serveIdempotent`, `forwardIdempotent` |
| `docs/limitations.md` | Explicit non-guarantees |
