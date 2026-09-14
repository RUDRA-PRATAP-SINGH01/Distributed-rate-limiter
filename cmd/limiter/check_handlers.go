package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	urlpath "path"
	"strings"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/audit"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/metrics"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

// maxEndpointKeyLen bounds the route key so a crafted path cannot grow Redis keys.
const maxEndpointKeyLen = 64

// endpointRouteKey reduces the endpoint the caller sent (the sidecar sends the
// raw request path) to a bounded route key: the first path segment with a
// leading slash ("/items/42?x=1" -> "/items"), "/" for the root. The limiter
// has no route table, so /items/1 and /items/2 share one bucket and a client
// cannot mint a Redis key per ID. Admins address endpoint overrides by this
// key ("<tenant>|/items"). Dot segments are resolved first, so "/a/../b" is
// "/b" and cannot escape into another route's bucket by spelling.
func endpointRouteKey(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	seg := strings.TrimPrefix(urlpath.Clean("/"+raw), "/")
	if i := strings.IndexByte(seg, '/'); i >= 0 {
		seg = seg[:i]
	}
	if seg == "" {
		return "/"
	}
	seg = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '_'
		}
		return r
	}, strings.ToValidUTF8(seg, "_"))
	if len(seg) > maxEndpointKeyLen {
		seg = strings.ToValidUTF8(seg[:maxEndpointKeyLen], "")
	}
	return "/" + seg
}

// hierarchicalKeys returns the global, tenant, user and endpoint bucket keys.
// User and endpoint buckets are tenant-scoped so the same user ID in two tenants
// never shares quota. The separator is '|' rather than ':' because ValidateID
// allows ':' in tenant IDs ("a:b"+"c" would collide with "a"+"b:c") but never
// '|', so the first '|' always ends the tenant ID. User IDs may contain '|'
// (ValidateUserID); that is safe because the tenant always comes first.
func hierarchicalKeys(tenantID, userID, endpoint string) []string {
	return []string{
		"rate:global",
		fmt.Sprintf("rate:tenant:%s", tenantID),
		fmt.Sprintf("rate:user:%s|%s", tenantID, userID),
		fmt.Sprintf("rate:endpoint:%s|%s", tenantID, endpoint),
	}
}

// checkHandler serves /check, the flat per-user limiter path. Every request
// consumes quota; there is no caller-controlled bypass. A user override for the
// default tenant (config:user:default|<user>) replaces the flat capacity and,
// for the token bucket, the refill rate.
func checkHandler(cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx := r.Context()
		ctx, span := telemetry.StartSpan(ctx, "limiter.check",
			attribute.String("limiter.handler", "check"),
		)
		defer span.End()

		userID, err := identity.ResolveUserID(r, cfg.AllowQueryUserID)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			telemetry.SetHTTPStatus(span, http.StatusBadRequest)
			return
		}

		if !checkRedisCircuit(ctx, w, span) {
			elapsed := time.Since(start).Seconds()
			metrics.RecordRequestDuration("check", elapsed)
			metrics.RecordDependencyFailure("circuit_redis", "check", elapsed)
			telemetry.SetHTTPStatus(span, http.StatusServiceUnavailable)
			return
		}

		// limits is cfg with the default-tenant user override applied, so the
		// headers below describe the limits this check actually ran with.
		limits := cfg
		var (
			allowed    bool
			remaining  int
			retryAfter time.Duration
		)
		if ll, ok := limiterInstance.(LimitsLimiter); ok {
			limits = effectiveFlatLimits(ctx, cfg, overrideStore, userID)
			allowed, remaining, retryAfter, err = ll.AllowWithLimits(ctx, userID, limits.Capacity, limits.RefillRate)
		} else {
			allowed, remaining, retryAfter, err = allowWithRetryAfter(ctx, limiterInstance, userID)
		}
		recordRedisCircuit(ctx, err, start)
		if err != nil {
			elapsed := time.Since(start).Seconds()
			metrics.RecordRequestDuration("check", elapsed)
			metrics.RecordDependencyFailure("redis", "check", elapsed)
			telemetry.RecordError(span, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "Rate limiter unavailable",
			})
			recordAudit(ctx, auditStore, audit.RecordInput{
				UserID: userID, Decision: audit.DecisionError,
				Reason: "check: redis unavailable", Handler: "check",
			})
			return
		}

		metrics.RecordRequest("check", allowed)
		metrics.RecordRequestDuration("check", time.Since(start).Seconds())
		span.SetAttributes(
			attribute.Bool("rate_limit.allowed", allowed),
			attribute.Int("rate_limit.remaining", remaining),
		)

		w.Header().Set("Content-Type", "application/json")
		setRateLimitHeaders(w, rateLimitLimitHeader(limits), remaining)

		if !allowed {
			w.Header().Set("Retry-After", retryAfterHeader(limits, retryAfter))
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(map[string]string{"error": "Too many requests"})
			telemetry.SetHTTPStatus(span, http.StatusTooManyRequests)
			recordAudit(ctx, auditStore, audit.RecordInput{
				UserID: userID, Decision: audit.DecisionDenied,
				Reason: audit.ReasonFor(false, "check"), Handler: "check", Remaining: remaining,
			})
			return
		}
		recordAudit(ctx, auditStore, audit.RecordInput{
			UserID: userID, Decision: audit.DecisionAllowed,
			Reason: audit.ReasonFor(true, "check"), Handler: "check", Remaining: remaining,
		})
		json.NewEncoder(w).Encode(map[string]interface{}{
			"allowed":   true,
			"remaining": remaining,
		})
	}
}

// hierarchicalCheckHandler serves /check_hierarchical: four independent buckets
// enforced in one Lua round-trip. A request must pass every level; remaining
// reflects the tightest constraint.
func hierarchicalCheckHandler(cfg Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ctx := r.Context()
		ctx, span := telemetry.StartSpan(ctx, "limiter.check_hierarchical",
			attribute.String("limiter.handler", "hierarchical"),
		)
		defer span.End()

		userID, err := identity.ResolveUserID(r, cfg.AllowQueryUserID)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		tenantID, err := identity.ResolveTenantID(r, cfg.AllowQueryUserID)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		endpoint := r.URL.Query().Get("endpoint")
		if endpoint == "" {
			endpoint = "default"
		}
		endpoint = endpointRouteKey(endpoint)

		if !checkRedisCircuit(ctx, w, span) {
			elapsed := time.Since(start).Seconds()
			metrics.RecordRequestDuration("hierarchical", elapsed)
			metrics.RecordDependencyFailure("circuit_redis", "hierarchical", elapsed)
			return
		}

		capacities, refillRates := effectiveHierarchicalLimits(r.Context(), cfg, overrideStore, tenantID, userID, endpoint)
		span.SetAttributes(
			attribute.String("tenant.id", tenantID),
			attribute.String("endpoint", endpoint),
		)
		allowed, remaining, err := hierarchicalLimiter.AllowWithParams(
			ctx,
			hierarchicalKeys(tenantID, userID, endpoint),
			capacities,
			refillRates,
		)
		recordRedisCircuit(ctx, err, start)
		if err != nil {
			elapsed := time.Since(start).Seconds()
			metrics.RecordRequestDuration("hierarchical", elapsed)
			metrics.RecordDependencyFailure("redis", "hierarchical", elapsed)
			telemetry.RecordError(span, err)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "Hierarchical rate limiter unavailable",
			})
			recordAudit(ctx, auditStore, audit.RecordInput{
				TenantID: tenantID, UserID: userID, Decision: audit.DecisionError,
				Reason: "hierarchical: redis unavailable", Handler: "hierarchical",
			})
			return
		}

		metrics.RecordRequest("hierarchical", allowed)
		metrics.RecordRequestDuration("hierarchical", time.Since(start).Seconds())
		span.SetAttributes(
			attribute.Bool("rate_limit.allowed", allowed),
			attribute.Int("rate_limit.remaining", remaining),
		)

		w.Header().Set("Content-Type", "application/json")
		setRateLimitHeaders(w, effectiveHierarchicalLimitHeader(capacities), remaining)

		if !allowed {
			w.Header().Set("Retry-After", retryAfterForHierarchical(refillRates))
			w.WriteHeader(http.StatusTooManyRequests)
			json.NewEncoder(w).Encode(map[string]string{"error": "Too many requests (hierarchical limit)"})
			recordAudit(ctx, auditStore, audit.RecordInput{
				TenantID: tenantID, UserID: userID, Decision: audit.DecisionDenied,
				Reason: audit.ReasonFor(false, "hierarchical"), Handler: "hierarchical", Remaining: remaining,
			})
			return
		}
		recordAudit(ctx, auditStore, audit.RecordInput{
			TenantID: tenantID, UserID: userID, Decision: audit.DecisionAllowed,
			Reason: audit.ReasonFor(true, "hierarchical"), Handler: "hierarchical", Remaining: remaining,
		})
		json.NewEncoder(w).Encode(map[string]interface{}{
			"allowed":   true,
			"remaining": remaining,
			"message":   "Request allowed by all levels",
		})
	}
}
