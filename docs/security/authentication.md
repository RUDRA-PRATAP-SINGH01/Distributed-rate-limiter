# Authentication

**Source:** `internal/auth/middleware.go`, `cmd/limiter/config.go`, `cmd/sidecar/main.go`

---

## Mechanism

Shared-secret **API key** in HTTP headers. No OAuth/JWT inside limiter or sidecar — identity for quota is separate (`X-User-ID`).

---

## Headers

| Header | Used for |
|--------|----------|
| `X-API-Key` | Primary API key header |
| `X-Internal-API-Key` | Alternate (sidecar → limiter) |

`RequireAPIKey` accepts either header. Comparison uses `auth.SecureCompare` (SHA-256 digest pre-hashing followed by `crypto/subtle.ConstantTimeCompare`) to prevent both byte-value timing and length oracle side-channels (M-05).

Empty expected key → **auth disabled** in the middleware. That path is only reachable for `/metrics` (scrape convenience) or with `INSECURE_DEV_MODE=true`: startup refuses an empty `INTERNAL_API_KEY`, so `/check` is never open by default (see [Startup key gate](#startup-key-gate)).

---

## Protected endpoints

### Limiter main port (`PORT`, default 8080)

| Route | Key env | Notes |
|-------|---------|-------|
| `/check`, `/check_hierarchical` | `INTERNAL_API_KEY` | Sidecar sends `X-Internal-API-Key` |
| `/metrics` | `METRICS_API_KEY` or `INTERNAL_API_KEY` if `METRICS_REQUIRE_AUTH=true` | Open by default |
| `/health` | None | Public readiness |

### Limiter admin port (`ADMIN_PORT`, default 8082)

| Route | Key env |
|-------|---------|
| `/admin/*` | `ADMIN_API_KEY` |

Separate port allows network isolation from hot path.

### Sidecar (`PORT`, default 9090)

| Route | Key env |
|-------|---------|
| `/metrics` | Optional via `METRICS_REQUIRE_AUTH` |
| `/health` | None |
| Proxied app routes | **No API key** — relies on edge gateway + path allowlist |

Sidecar attaches `INTERNAL_API_KEY` to outbound limiter requests only.

---

## Configuration matrix

| Variable | Component | Purpose |
|----------|-----------|---------|
| `INTERNAL_API_KEY` | Limiter + sidecar | Protect quota endpoints |
| `ADMIN_API_KEY` | Limiter admin | Overrides, audit, circuit admin |
| `METRICS_API_KEY` | Both | Override for scrape auth |
| `METRICS_REQUIRE_AUTH` | Both | Require key on `/metrics` |
| `STRICT_SECURITY` | Limiter + sidecar | Refuses `INSECURE_DEV_MODE=true` (weak keys are refused regardless) |
| `INSECURE_DEV_MODE` | Limiter + sidecar | Local dev only: allow empty/dev keys, one warning per weak key |

### Startup key gate

Both binaries refuse to start (`refusing to start: ...`, exit 1) when `INTERNAL_API_KEY` is empty or a known dev key. The limiter applies the same rule to `ADMIN_API_KEY` whenever `ENABLE_ADMIN_API=true`. Known dev keys (one list, `internal/auth/keys.go`): `dev-key-change-in-prod`, `dev-internal-key-change-in-prod`, `change-me-internal-key`, `change-me-admin-key`, `pick-a-strong-internal-key`, `pick-a-strong-admin-key` (the `terraform.tfvars.example` values).

`INSECURE_DEV_MODE=true` lets the process start anyway and logs `INSECURE_DEV_MODE: <ENV> is empty or a public dev placeholder` for each weak key. The Compose files set it for local stacks and bind limiter ports to `127.0.0.1`. `STRICT_SECURITY=true` together with `INSECURE_DEV_MODE=true` is refused.

---

## Production checklist

1. Set strong random keys — not `dev-key-change-in-prod` / `dev-internal-key-change-in-prod`.
2. Never set `INSECURE_DEV_MODE` outside local development. Set `STRICT_SECURITY=true` in staging/production so an accidental dev-mode flag is refused too.
3. Rotate keys via env reload / redeploy (no hot reload in code).
4. Bind admin `:8082` to internal network only.
5. Do not expose limiter `:8080` publicly without mTLS or private network.

---

## Failure responses

| Condition | HTTP |
|-----------|------|
| Missing/wrong API key | **401** `unauthorized` |
| Valid key, Redis down | **503** (not 401) |

Tests: `cmd/limiter/admin_auth_test.go`, `cmd/limiter/route_security_test.go`.

---

## Identity vs authentication

**Authentication** (API key): proves caller is trusted sidecar/service.  
**Identity** (`X-User-ID`): which end-user bucket to debit. It is charset- and length-validated (bad ID → 400), not authenticated — see [sensitive-data-policy.md](sensitive-data-policy.md).
