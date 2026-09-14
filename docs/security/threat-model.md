# Threat Model

**Sources:** `cmd/limiter/config.go`, `cmd/sidecar/main.go`, `internal/auth/middleware.go`, `internal/identity/user.go`

---

## Assets

| Asset | Location | Impact if compromised |
|-------|----------|------------------------|
| Quota state | Redis | Unlimited API abuse, revenue loss |
| `INTERNAL_API_KEY` | Sidecar → limiter | Arbitrary quota consumption |
| `ADMIN_API_KEY` | Admin `:8082` | Override limits, circuit reset, audit access |
| `REDIS_PASSWORD` | All Redis clients | Full data read/write |
| User identity | `X-User-ID` header | Wrong bucket, bypass if spoofed |
| Idempotency records | Redis | Duplicate charges if broken |
| Audit trail | Redis | Compliance / forensics loss |

---

## Trust boundaries

```
[Untrusted client] → [Sidecar edge] → [Central limiter + Redis]
                          ↓
                    [Upstream app]
```

**Trusted:** Sidecar, limiter, Redis network path.  
**Untrusted by default:** Browser/query params, public internet clients.

---

## Threats and mitigations

| Threat | Mitigation in code |
|--------|-------------------|
| Anonymous quota consumption | `auth.RequireAPIKey` on `/check` (`INTERNAL_API_KEY`); startup refuses an empty/dev key |
| Quota bypass via query flag | None exists: `?idempotent_replay=true` removed (C-05); every `/check*` call consumes quota |
| Cross-tenant quota sharing | User/endpoint buckets keyed `rate:user:{tenant}\|{user}`, `rate:endpoint:{tenant}\|{endpoint}` |
| Admin API abuse | `ADMIN_API_KEY` on admin routes; separate port `:8082`; startup refuses an empty/dev key while admin is enabled; admin JSON bodies are capped at 64 KiB (`413` above that, nothing written) |
| User ID spoofing via query | `ALLOW_QUERY_USER_ID=false` in prod; header-only identity |
| Redis key / hash-tag injection via IDs | `ResolveUserID` runs `identity.ValidateUserID` and `ResolveTenantID` runs `identity.ValidateID` (max 128 bytes; letters/digits/marks/`-_.:@+`, plus `\|` for user IDs only); anything else is 400 before Redis. Admin `/admin/limits/{user,tenant}/<id>` uses the same check after the admin key check. Rotating *valid* IDs still mints fresh buckets (C-01) |
| Timing & length attack on API keys | `auth.SecureCompare` (SHA-256 pre-hashed constant-time compare) in `internal/auth/middleware.go` |
| Metrics scraping / recon | Optional `METRICS_REQUIRE_AUTH` |
| Path traversal to internal routes | Sidecar `ALLOWED_PATHS` prefix allowlist |
| Redis outage → traffic flood | Fail-closed default (`FAIL_OPEN=false`) |
| Duplicate mutating requests | Idempotency + fencing tokens (when enabled) |
| Gateway cascade failure | Per-gateway circuit breakers + routing scores |

---

## Startup refusals and dev-mode warnings

- Empty or dev-placeholder `INTERNAL_API_KEY` (limiter and sidecar), or `ADMIN_API_KEY` with the admin API enabled: **refuses to start**. With `INSECURE_DEV_MODE=true` it starts and logs one `INSECURE_DEV_MODE` warning per weak key.
- Empty `ALLOWED_PATHS` — all paths proxied on sidecar.
- `FAIL_OPEN=true` — forwards despite limiter/Redis errors.

`STRICT_SECURITY=true` additionally refuses `INSECURE_DEV_MODE=true`.

---

## Out of scope (operator responsibility)

- TLS termination at ingress (optional `TLS_CERT_FILE` on binaries).
- Network policies (admin port not on public internet).
- Redis ACLs beyond password.
- JWT validation — expected **upstream** of sidecar; sidecar trusts `X-User-ID` from gateway.

---

## Related

- [authentication.md](authentication.md)
- [sensitive-data-policy.md](sensitive-data-policy.md)
- `docs/operations/production-hardening.md`
