# Circuit Breaker Architecture

The circuit breaker supports two backends with identical state semantics: Redis hash `cb:{target}` (with 24h / `86400s` idle TTL, used by the sidecar for `central-limiter` and `gateway-*`) and in-process `LocalStore` (used by the limiter for `cb:redis` so Redis outages stay trippable and observable). **Pre-call** `Allow` gates traffic; **post-call** `Record` updates metrics and transitions. Fleet-wide half-open probe budget **`HalfOpenMaxProbes=3`** (default).

---

## States

```mermaid
stateDiagram-v2
  [*] --> Closed: first call / reset
  Closed --> Open: thresholds tripped (record.lua / LocalStore)
  Open --> HalfOpen: cooldown elapsed (allow.lua / LocalStore)
  HalfOpen --> Closed: enough successes (record.lua / LocalStore)
  HalfOpen --> HalfOpen: probe budget full (reject excess without reopening)
  HalfOpen --> Open: recorded failures OR half-open cooldown expired
  Closed --> Closed: successes
```

| State | `allow.lua` / `LocalStore` behavior |
|-------|---------------------|
| **closed** | Allow all (`{1, 0, -1}`) |
| **open** | Reject until `now - opened_at >= open_cooldown_ms` (default 30 s) |
| **half_open** | Allow up to `half_open_max_probes` concurrent probes; excess requests stay `half_open` and are rejected (`{0, 2, 0}`) until probes record or `now - half_open_at >= open_cooldown_ms` |

State codes: `0=closed`, `1=open`, `2=half_open`.

---

## `allow.lua` — global probe bound

```lua
-- KEYS[1] = cb:{target}
-- ARGV: now_ms, open_cooldown_ms, half_open_max_probes

if state == 'half_open' then
  if probes >= max_probes then
    if now - half_open_at >= cooldown then
      -- cooldown deadline expired without recovery -> reopen
      return {0, 1, 0}
    end
    -- in-flight probe budget reached: stay half-open, reject excess (H-08)
    return {0, 2, 0}
  end
  HINCRBY half_open_calls 1
  EXPIRE key 86400
  return {1, 2, max_probes - probes - 1}
end
```

**Global bound:** across all processes sharing Redis — even with 32 concurrent callers, at most **3** simultaneous half-open admissions (`TestHalfOpenConcurrentProbeBound`, `-race`).

Default config (`internal/circuitbreaker/config.go`):

| Field | Default | Env |
|-------|---------|-----|
| `HalfOpenMaxProbes` | **3** | `CB_HALF_OPEN_MAX_PROBES` |
| `HalfOpenSuccessRequired` | 2 | `CB_HALF_OPEN_SUCCESS_REQUIRED` |
| `OpenCooldownMs` | 30000 | `CB_OPEN_COOLDOWN_MS` |
| `FailureRateThreshold` | 0.5 | `CB_FAILURE_RATE` |
| `MinSamples` | 10 | `CB_MIN_SAMPLES` |
| `ConsecutiveFailures` | 5 | `CB_CONSECUTIVE_FAILURES` |

Exhausting `HalfOpenMaxProbes` keeps the circuit `half_open` and rejects excess calls until in-flight probes record outcomes (or the half-open cooldown deadline expires without recovery, avoiding a stuck `half_open` state on hung probes — `H-08`).

---

## `record.lua` — post-call transitions

Outcomes: `success`, `failure`, `timeout`, `latency_spike`.

- Rolling counters + latency EMA (`CB_EMA_ALPHA`, default 0.2)
- Counter halving when `total_count` grows (memory bound)
- Open transition: failure rate, consecutive failures, timeout rate, latency spikes
- Half-open → closed: `half_open_successes >= half_open_success_required`

---

## Targets

| Target | Component | Store | Guards |
|--------|-----------|-------|--------|
| `cb:redis` | Limiter | In-process `LocalStore` | Redis Lua before quota |
| `cb:central-limiter` | Sidecar | Redis (`allow.lua` / `record.lua`) | HTTP to limiter |
| `cb:{gatewayID}` | Sidecar routing | Redis (`allow.lua` / `record.lua`) | Per-gateway upstream |

429 responses **do not** trip breaker (quota, not infra failure).

---

## Call sequence

```mermaid
sequenceDiagram
  participant S as Sidecar/Limiter
  participant B as Store (Redis Lua or LocalStore)
  participant U as Upstream/Redis quota

  S->>B: Allow(target)
  alt rejected
    B-->>S: {0, open|half_open, 0}
    S-->>Client: 503 fast-fail (~23ms open state)
  else admitted
    B-->>S: {1, state, probes_remaining}
    S->>U: actual call
    S->>B: Record(outcome)
  end
```

---

## Fail-open danger

`CIRCUIT_FAIL_OPEN=true` → Redis errors allow traffic (default **false**). Avoid in production.

---

## Runtime evidence

| Test | Result |
|------|--------|
| 32 workers half-open | admitted ≤ 3 (TEST-PROVEN) |
| 64 concurrent /check, seeded half-open | 3 admitted, 61×503 (RUNTIME) |
| Open state latency | ~23 ms → 503 |

---

## Source references

| File | Role |
|------|------|
| `internal/circuitbreaker/store.go` | Redis `Allow`/`Record`/`Reset` |
| `internal/circuitbreaker/local_store.go` | In-process `LocalStore` for `TargetRedis` |
| `internal/circuitbreaker/lua/allow.lua` | Pre-call gate |
| `internal/circuitbreaker/lua/record.lua` | Transitions |
| `internal/circuitbreaker/config.go` | Defaults |
