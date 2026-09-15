// Sidecar proxy: sits in front of the application and enforces limits before upstream work runs.
//
// Architecture pattern (service mesh lite):
//
//	Client -> Sidecar -> [central limiter + Redis] -> upstream backend
//
// Denials can be cached briefly to protect Redis under abuse; allowances always re-check
// so token counts stay accurate. Every request the denial cache does not answer makes its
// own limiter call: sharing one result across concurrent requests would let N requests
// through on a single token (C-04).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	urlpath "path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/auth"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/circuitbreaker"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/idempotency"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/logging"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/metrics"
	redisclient "github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/redis"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/routing"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
)

type CacheEntry struct {
	Allowed    bool
	Remaining  int
	Limit      int
	RetryAfter string
	ExpiresAt  time.Time
}

type limitResult struct {
	allowed    bool
	remaining  int
	limit      int
	retryAfter string
}

const defaultDenialCacheCap int64 = 10000

type Sidecar struct {
	upstreamTarget   *url.URL // parsed once at startup; empty when routing supplies the upstream
	limiterURL       string
	internalAPIKey   string
	metricsAPIKey    string
	allowQueryUserID bool
	allowedPaths     []string
	cache            sync.Map     // cacheKey → CacheEntry; denials only
	cacheSize        atomic.Int64 // keys in cache; changed only by storeDenial and evictCacheEntry
	maxCacheSize     int64        // 0 → defaultDenialCacheCap; tests may lower it
	ttl              time.Duration
	failOpen         bool
	defaultLimit     int
	useHierarchical  bool
	httpClient       *http.Client
	proxy            *httputil.ReverseProxy // created once — reusing per request would leak goroutines
	idempotency      idempotency.Store
	idempotencyCfg   idempotency.Config
	router           *routing.Router
	limiterCircuit   *circuitbreaker.Breaker
}

func NewSidecar(
	upstream, limiter, internalAPIKey, metricsAPIKey string,
	ttl time.Duration,
	failOpen bool,
	defaultLimit int,
	useHierarchical, allowQueryUserID bool,
	allowedPaths []string,
) *Sidecar {
	target, err := parseUpstreamURL(upstream)
	if err != nil {
		logging.Fatal("invalid UPSTREAM_URL", "error", err)
	}
	return &Sidecar{
		upstreamTarget:   target,
		limiterURL:       limiter,
		internalAPIKey:   internalAPIKey,
		metricsAPIKey:    metricsAPIKey,
		allowQueryUserID: allowQueryUserID,
		allowedPaths:     allowedPaths,
		ttl:              ttl,
		failOpen:         failOpen,
		defaultLimit:     defaultLimit,
		useHierarchical:  useHierarchical,
		httpClient:       newLimiterHTTPClient(loadLimiterHTTPConfigFromEnv()),
		proxy: func() *httputil.ReverseProxy {
			p := httputil.NewSingleHostReverseProxy(target)
			p.Transport = telemetry.NewHTTPTransport(http.DefaultTransport)
			return p
		}(),
	}
}

// parseUpstreamURL validates UPSTREAM_URL once at startup. An empty value is
// allowed (routing mode supplies the upstream) and yields an empty URL.
func parseUpstreamURL(raw string) (*url.URL, error) {
	if raw == "" {
		return &url.URL{}, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("must be an absolute http(s) URL with a host, got %q", raw)
	}
	return u, nil
}

func (s *Sidecar) denialCacheCap() int64 {
	if s.maxCacheSize > 0 {
		return s.maxCacheSize
	}
	return defaultDenialCacheCap
}

// storeDenial inserts or refreshes a cached denial. cacheSize counts keys, not
// writes: a slot is reserved before inserting so the cap holds under
// concurrency, and handed back when another goroutine inserted the key first.
func (s *Sidecar) storeDenial(key string, entry CacheEntry) {
	for {
		if old, ok := s.cache.Load(key); ok {
			if s.cache.CompareAndSwap(key, old, entry) {
				return
			}
			continue // evicted or refreshed concurrently; look again
		}
		if s.cacheSize.Add(1) > s.denialCacheCap() {
			s.cacheSize.Add(-1)
			return
		}
		if _, loaded := s.cache.LoadOrStore(key, entry); !loaded {
			return
		}
		s.cacheSize.Add(-1)
	}
}

// evictCacheEntry is the only removal path. It deletes key only while it still
// holds value, so a goroutine that saw an expired entry cannot drop a fresh
// denial stored meanwhile, and it decrements only for a key it actually
// removed — every decrement pairs with one insert, so cacheSize never goes
// negative.
func (s *Sidecar) evictCacheEntry(key, value any) {
	if s.cache.CompareAndDelete(key, value) {
		s.cacheSize.Add(-1)
	}
}

func (s *Sidecar) sweepExpiredDenials(now time.Time) {
	s.cache.Range(func(key, value any) bool {
		if now.After(value.(CacheEntry).ExpiresAt) {
			s.evictCacheEntry(key, value)
		}
		return true
	})
}

func (s *Sidecar) StartCacheSweeper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case now := <-ticker.C:
				s.sweepExpiredDenials(now)
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (s *Sidecar) SetIdempotency(store idempotency.Store, cfg idempotency.Config) {
	s.idempotency = store
	s.idempotencyCfg = cfg
}

func (s *Sidecar) SetRouter(router *routing.Router) {
	s.router = router
}

func (s *Sidecar) SetLimiterCircuit(b *circuitbreaker.Breaker) {
	s.limiterCircuit = b
}

// cacheKey scopes entries by tenant + user + path in hierarchical mode so
// /api/login and /api/search maintain separate endpoint buckets.
func (s *Sidecar) cacheKey(r *http.Request, tenantID, userID string) string {
	if !s.useHierarchical {
		return userID
	}
	return tenantID + "|" + userID + "|" + r.URL.Path
}

func normalizeHTTPPath(p string) string {
	if p == "" {
		return "/"
	}
	cleaned := urlpath.Clean(p)
	if cleaned == "." {
		return "/"
	}
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return cleaned
}

func (s *Sidecar) pathAllowed(requestPath string) bool {
	if len(s.allowedPaths) == 0 {
		return true
	}
	path := normalizeHTTPPath(requestPath)
	for _, prefix := range s.allowedPaths {
		p := normalizeHTTPPath(prefix)
		if p == "/" {
			return true
		}
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

func (s *Sidecar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/health" || r.URL.Path == "/metrics" {
		http.NotFound(w, r)
		return
	}

	if !s.pathAllowed(r.URL.Path) {
		http.Error(w, "path not allowed", http.StatusNotFound)
		return
	}

	userID, err := identity.ResolveUserID(r, s.allowQueryUserID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tenantID, err := identity.ResolveTenantID(r, s.allowQueryUserID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if s.idempotency != nil && idemKey != "" && idempotency.IsMutatingMethod(r.Method) {
		s.serveIdempotent(w, r, userID, tenantID, idemKey)
		return
	}

	s.serveNormal(w, r, userID, tenantID)
}

func (s *Sidecar) serveIdempotent(w http.ResponseWriter, r *http.Request, userID, tenantID, idemKey string) {
	ctx := r.Context()
	ctx, span := telemetry.StartSpan(ctx, "sidecar.idempotency")
	defer span.End()
	r = r.WithContext(ctx)
	start := time.Now()

	if err := idempotency.ValidateKey(idemKey); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	body, err := idempotency.ReadBody(r, s.idempotencyCfg.MaxBodyBytes)
	if err != nil {
		if errors.Is(err, idempotency.ErrBodyTooLarge) {
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	scope := idempotency.BuildScope(tenantID, userID)
	reqHash := idempotency.Fingerprint(r.Method, r.URL.Path, r.URL.RawQuery, body)

	claim, err := s.idempotency.Claim(ctx, scope, idemKey, reqHash)
	if err != nil {
		logging.Error(ctx, "idempotency claim failed",
			"component", "sidecar",
			"operation", "idempotency_claim",
			"key_present", true,
			"error", err,
		)
		if s.idempotencyCfg.FailOpen {
			logging.Warn(ctx, "idempotency fail-open proceeding without dedup",
				"component", "sidecar",
				"operation", "idempotency_claim",
				"fail_open", true,
			)
			s.serveNormal(w, r, userID, tenantID)
			return
		}
		http.Error(w, "Idempotency store unavailable", http.StatusServiceUnavailable)
		return
	}

	switch claim.Result {
	case idempotency.ResultReplay:
		logging.Debug(ctx, "idempotency replay served",
			"component", "sidecar",
			"operation", "idempotency_replay",
			"key_present", true,
		)
		idempotency.WriteClaimResponse(w, claim)
		return
	case idempotency.ResultInProgress, idempotency.ResultHashMismatch:
		idempotency.WriteClaimResponse(w, claim)
		return
	case idempotency.ResultClaimed:
		logging.Debug(ctx, "idempotency key claimed",
			"component", "sidecar",
			"operation", "idempotency_claim",
			"key_present", true,
		)
	default:
		http.Error(w, "idempotency error", http.StatusInternalServerError)
		return
	}

	// Detached from client cancellation for the same reason as in serveNormal.
	result, err := s.checkRateLimit(context.WithoutCancel(ctx), r, userID, tenantID)
	if err != nil {
		metrics.RecordDependencyFailure("central_limiter", "sidecar_idempotent", time.Since(start).Seconds())
		logging.Error(ctx, "rate limit check failed",
			"component", "sidecar",
			"operation", "rate_limit_check",
			"error", err,
		)
		if s.failOpen {
			s.forwardIdempotent(w, r, scope, idemKey, claim.FenceToken, body)
			return
		}
		s.releaseIdempotent(r.Context(), scope, idemKey, claim.FenceToken)
		http.Error(w, "Rate limiter unavailable", http.StatusServiceUnavailable)
		return
	}

	if !result.allowed {
		// The upstream never ran: release the claim rather than storing the 429,
		// which would be replayed for the whole LockTTL after tokens refill.
		s.releaseIdempotent(r.Context(), scope, idemKey, claim.FenceToken)
		s.writeDenial(w, result.limit, result.remaining, result.retryAfter)
		return
	}

	idempotency.SetCreatedHeader(w)
	s.writeRateLimitHeaders(w, result.limit, result.remaining)
	s.forwardIdempotent(w, r, scope, idemKey, claim.FenceToken, body)
}

func (s *Sidecar) forwardIdempotent(w http.ResponseWriter, r *http.Request, scope, idemKey, fenceToken string, body []byte) {
	ctx, span := telemetry.StartSpan(r.Context(), "sidecar.upstream_proxy",
		attribute.String("http.path", r.URL.Path),
	)
	defer span.End()
	r = r.WithContext(ctx)

	capturer := idempotency.NewResponseCapturer(w, s.idempotencyCfg.MaxBodyBytes)
	defer func() {
		// httputil.ReverseProxy panics with http.ErrAbortHandler when the copy
		// to the client or from the upstream fails mid-body. The upstream has
		// already answered, so store its status (body omitted) before
		// re-panicking; otherwise the key stays processing and a retry after
		// LockTTL would run the upstream again.
		p := recover()
		if p == nil {
			return
		}
		if captured, ok := capturer.Interrupted(); ok {
			s.persistCaptured(r.Context(), scope, idemKey, fenceToken, captured)
		}
		panic(p)
	}()
	if s.router != nil {
		if err := s.router.Forward(r.Context(), capturer, r, body); err != nil {
			if errors.Is(err, routing.ErrResponseCopy) {
				// The upstream already ran and the body was cut short. Abort like
				// ReverseProxy does: the deferred recover stores status + headers
				// with the body omitted, so the truncated body is never replayed
				// as complete and the upstream is not re-executed.
				logging.Error(r.Context(), "routing response copy failed",
					"component", "sidecar",
					"operation", "upstream_proxy",
					"error", err,
				)
				panic(http.ErrAbortHandler)
			}
			logging.Error(r.Context(), "routing forward failed",
				"component", "sidecar",
				"operation", "upstream_proxy",
				"error", err,
			)
			s.failIdempotent(r.Context(), scope, idemKey, fenceToken,
				jsonFailure(http.StatusServiceUnavailable, `{"error":"all gateways unavailable"}`))
			http.Error(w, "all gateways unavailable", http.StatusServiceUnavailable)
			return
		}
	} else {
		r.Host = s.upstreamTarget.Host
		s.proxy.ServeHTTP(capturer, r)
	}
	s.persistCaptured(r.Context(), scope, idemKey, fenceToken, capturer.Commit())
}

// persistCaptured stores an upstream response as completed or failed by status.
func (s *Sidecar) persistCaptured(ctx context.Context, scope, idemKey, fenceToken string, captured idempotency.CapturedResponse) {
	if idempotency.PersistAsComplete(captured.StatusCode) {
		s.completeIdempotent(ctx, scope, idemKey, fenceToken, captured)
		return
	}
	s.failIdempotent(ctx, scope, idemKey, fenceToken, captured)
}

// Bounds for persisting an idempotency outcome. The handler waits for this
// before the response finishes, so the whole retry loop shares one budget.
const (
	idemPersistAttempts = 3
	idemPersistBackoff  = 20 * time.Millisecond // doubles per attempt
	idemPersistBudget   = time.Second
)

func jsonFailure(status int, body string) idempotency.CapturedResponse {
	return idempotency.CapturedResponse{
		StatusCode: status,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       []byte(body),
	}
}

func (s *Sidecar) completeIdempotent(ctx context.Context, scope, key, fenceToken string, resp idempotency.CapturedResponse) {
	s.persistIdempotent(ctx, "complete", scope, func(ctx context.Context) error {
		return s.idempotency.Complete(ctx, idempotency.CompleteRequest{
			Scope:       scope,
			Key:         key,
			FenceToken:  fenceToken,
			HTTPStatus:  resp.StatusCode,
			Headers:     resp.Headers,
			Body:        resp.Body,
			BodyOmitted: resp.BodyOmitted,
		})
	})
}

func (s *Sidecar) failIdempotent(ctx context.Context, scope, key, fenceToken string, resp idempotency.CapturedResponse) {
	s.persistIdempotent(ctx, "fail", scope, func(ctx context.Context) error {
		return s.idempotency.Fail(ctx, idempotency.FailRequest{
			Scope:       scope,
			Key:         key,
			FenceToken:  fenceToken,
			HTTPStatus:  resp.StatusCode,
			Headers:     resp.Headers,
			Body:        resp.Body,
			BodyOmitted: resp.BodyOmitted,
		})
	})
}

// releaseIdempotent drops the claim of a request rejected before the upstream
// ran, so a retry claims the key again and gets a fresh limiter decision.
func (s *Sidecar) releaseIdempotent(ctx context.Context, scope, key, fenceToken string) {
	s.persistIdempotent(ctx, "release", scope, func(ctx context.Context) error {
		return s.idempotency.Release(ctx, idempotency.ReleaseRequest{
			Scope:      scope,
			Key:        key,
			FenceToken: fenceToken,
		})
	})
}

// persistIdempotent runs a Complete, Fail or Release write. An unpersisted Complete
// leaves the key "processing", and once LockTTL expires a retry would run the
// upstream again, so store errors are retried a few times on a context that
// ignores client cancellation. A stale fence is final (another owner holds the
// lease). Anything left unpersisted is logged and counted.
func (s *Sidecar) persistIdempotent(ctx context.Context, op, scope string, write func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), idemPersistBudget)
	defer cancel()

	var err error
	backoff := idemPersistBackoff
retry:
	for attempt := 1; ; attempt++ {
		err = write(ctx)
		if err == nil || !errors.Is(err, idempotency.ErrStoreUnavailable) || attempt == idemPersistAttempts {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
			backoff *= 2
		case <-ctx.Done():
			timer.Stop()
			break retry
		}
	}
	if err == nil {
		return
	}
	metrics.RecordIdempotencyPersistFailure(op)
	logging.Error(ctx, "idempotency persist failed",
		"component", "sidecar",
		"operation", "idempotency_"+op,
		"scope", scope,
		"error", err,
	)
}

func (s *Sidecar) serveNormal(w http.ResponseWriter, r *http.Request, userID, tenantID string) {
	ctx := r.Context()
	ctx, span := telemetry.StartSpan(ctx, "sidecar.proxy",
		attribute.String("http.path", r.URL.Path),
	)
	defer span.End()
	r = r.WithContext(ctx)
	start := time.Now()

	cacheKey := s.cacheKey(r, tenantID, userID)
	logging.Debug(ctx, "processing proxied request",
		"component", "sidecar",
		"operation", "proxy",
		"http.path", r.URL.Path,
		"hierarchical", s.useHierarchical,
	)

	if val, ok := s.cache.Load(cacheKey); ok {
		entry := val.(CacheEntry)
		if time.Now().Before(entry.ExpiresAt) {
			if !entry.Allowed {
				logging.Debug(ctx, "serving cached denial",
					"component", "sidecar",
					"operation", "cache",
					"cache_hit", true,
				)
				metrics.RecordCacheHit()
				s.writeDenial(w, entry.Limit, entry.Remaining, entry.RetryAfter)
				return
			}
			logging.Debug(ctx, "allowed cache entry ignored",
				"component", "sidecar",
				"operation", "cache",
			)
		} else {
			s.evictCacheEntry(cacheKey, val)
		}
	} else {
		logging.Debug(ctx, "cache miss",
			"component", "sidecar",
			"operation", "cache",
		)
	}

	metrics.RecordCacheMiss()

	// Each request spends its own token. The call ignores client cancellation
	// (the limiter HTTP client's timeout bounds it) so a disconnect cannot leave
	// a circuit-breaker probe taken but unrecorded.
	result, err := s.checkRateLimit(context.WithoutCancel(ctx), r, userID, tenantID)
	if err != nil {
		elapsed := time.Since(start).Seconds()
		metrics.RecordDependencyFailure("central_limiter", "sidecar", elapsed)
		logging.Error(ctx, "rate limit check failed",
			"component", "sidecar",
			"operation", "rate_limit_check",
			"error", err,
		)
		if s.failOpen {
			logging.Warn(ctx, "fail-open forwarding despite limiter error",
				"component", "sidecar",
				"operation", "rate_limit_check",
				"fail_open", true,
			)
			s.forwardRequest(w, r)
			return
		}
		http.Error(w, "Rate limiter unavailable", http.StatusServiceUnavailable)
		return
	}

	if !result.allowed {
		s.storeDenial(cacheKey, CacheEntry{
			Allowed:    false,
			Remaining:  result.remaining,
			Limit:      result.limit,
			RetryAfter: result.retryAfter,
			ExpiresAt:  time.Now().Add(s.ttl),
		})
		s.writeDenial(w, result.limit, result.remaining, result.retryAfter)
		return
	}

	s.writeRateLimitHeaders(w, result.limit, result.remaining)
	s.forwardRequest(w, r)
}

func (s *Sidecar) writeRateLimitHeaders(w http.ResponseWriter, limit, remaining int) {
	w.Header().Set("X-RateLimit-Limit", fmt.Sprintf("%d", limit))
	w.Header().Set("X-RateLimit-Remaining", fmt.Sprintf("%d", remaining))
}

func (s *Sidecar) writeDenial(w http.ResponseWriter, limit, remaining int, retryAfter string) {
	s.writeRateLimitHeaders(w, limit, remaining)
	if retryAfter != "" {
		w.Header().Set("Retry-After", retryAfter)
	}
	http.Error(w, "Too many requests", http.StatusTooManyRequests)
}

func (s *Sidecar) checkRateLimit(ctx context.Context, r *http.Request, userID, tenantID string) (limitResult, error) {
	ctx, span := telemetry.StartSpan(ctx, "sidecar.rate_limit_check",
		attribute.Bool("hierarchical", s.useHierarchical),
	)
	defer span.End()

	start := time.Now()
	var (
		callErr    error
		statusCode int
		skipRecord bool
	)
	defer func() {
		if s.limiterCircuit == nil || skipRecord {
			return
		}
		input := circuitbreaker.ClassifyHTTP(callErr, statusCode, time.Since(start), s.limiterCircuit.Config().LatencyThresholdMs)
		_ = s.limiterCircuit.Record(ctx, circuitbreaker.TargetCentralLimiter, input)
	}()

	if s.limiterCircuit != nil {
		allow, err := s.limiterCircuit.Allow(ctx, circuitbreaker.TargetCentralLimiter)
		if err != nil {
			if !s.limiterCircuit.Config().FailOpen {
				callErr = err
				telemetry.RecordError(span, err)
				return limitResult{}, fmt.Errorf("circuit breaker unavailable: %w", err)
			}
		} else if !allow.Allowed {
			skipRecord = true
			err := fmt.Errorf("central limiter circuit %s", allow.State)
			telemetry.RecordError(span, err)
			return limitResult{}, err
		}
	}

	var req *http.Request
	var err error

	if s.useHierarchical {
		endpoint := r.URL.Path
		if endpoint == "" {
			endpoint = "/"
		}
		checkURL := fmt.Sprintf(
			"%s/check_hierarchical?endpoint=%s",
			s.limiterURL,
			url.QueryEscape(endpoint),
		)
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, checkURL, nil)
	} else {
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, s.limiterURL+"/check", nil)
	}
	if err != nil {
		callErr = err
		return limitResult{}, err
	}

	// Identity travels in headers, not query strings — harder to spoof from the browser.
	req.Header.Set(identity.UserIDHeader, userID)
	if s.internalAPIKey != "" {
		req.Header.Set(auth.InternalAPIKeyHeader, s.internalAPIKey)
	}
	req.Header.Set(identity.TenantIDHeader, tenantID)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		callErr = err
		telemetry.RecordError(span, err)
		return limitResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	statusCode = resp.StatusCode
	span.SetAttributes(attribute.Int("http.status_code", resp.StatusCode))

	// A malformed header keeps the local default rather than a partially
	// scanned value, so a limiter bug cannot silently widen the quota shown
	// to clients.
	limit := s.defaultLimit
	if val := resp.Header.Get("X-RateLimit-Limit"); val != "" {
		if parsed, convErr := strconv.Atoi(val); convErr == nil {
			limit = parsed
		}
	}
	remaining := 0
	if val := resp.Header.Get("X-RateLimit-Remaining"); val != "" {
		if parsed, convErr := strconv.Atoi(val); convErr == nil {
			remaining = parsed
		}
	}
	retryAfter := resp.Header.Get("Retry-After")

	if resp.StatusCode == http.StatusTooManyRequests {
		span.SetAttributes(attribute.Bool("rate_limit.allowed", false))
		telemetry.SetHTTPStatus(span, resp.StatusCode)
		return limitResult{allowed: false, remaining: remaining, limit: limit, retryAfter: retryAfter}, nil
	}
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("limiter returned %d", resp.StatusCode)
		callErr = err
		telemetry.RecordError(span, err)
		return limitResult{}, err
	}

	var body struct {
		Allowed bool `json:"allowed"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		callErr = err
		telemetry.RecordError(span, err)
		return limitResult{}, err
	}
	span.SetAttributes(attribute.Bool("rate_limit.allowed", body.Allowed))
	return limitResult{allowed: body.Allowed, remaining: remaining, limit: limit, retryAfter: retryAfter}, nil
}

func (s *Sidecar) forwardRequest(w http.ResponseWriter, r *http.Request) {
	ctx, span := telemetry.StartSpan(r.Context(), "sidecar.upstream_proxy",
		attribute.String("http.path", r.URL.Path),
	)
	defer span.End()
	r = r.WithContext(ctx)

	if s.router != nil {
		maxBytes := s.idempotencyCfg.MaxBodyBytes
		if maxBytes <= 0 {
			maxBytes = 1048576 // 1MB default
		}
		body, err := readRequestBody(w, r, maxBytes)
		if err != nil {
			logging.Error(ctx, "failed to read request body for routing", "error", err)
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "failed to read request body", http.StatusBadRequest)
			}
			return
		}
		if err := s.router.Forward(ctx, w, r, body); err != nil {
			if errors.Is(err, routing.ErrResponseCopy) {
				// Headers are sent; abort so the client sees a failed transfer
				// instead of a cleanly terminated truncated body.
				logging.Error(ctx, "routing response copy failed",
					"component", "sidecar",
					"operation", "upstream_proxy",
					"error", err,
				)
				panic(http.ErrAbortHandler)
			}
			logging.Error(ctx, "routing forward failed",
				"component", "sidecar",
				"operation", "upstream_proxy",
				"error", err,
			)
			telemetry.RecordError(span, err)
			http.Error(w, "all gateways unavailable", http.StatusServiceUnavailable)
		}
		return
	}

	r.Host = s.upstreamTarget.Host
	s.proxy.ServeHTTP(w, r)
}

func readRequestBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = 1048576 // 1MB default
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return body, nil
}

func parseAllowedPaths(raw string) []string {
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func sidecarMetricsAuthKey(internalKey, metricsKey string) string {
	if metricsKey != "" {
		return metricsKey
	}
	return internalKey
}

// validateSidecarSecurity applies the shared weak-key rule to the key the sidecar
// presents to the limiter: empty or dev-placeholder keys refuse startup unless
// insecureDevMode is set, and strictSecurity with insecureDevMode always refuses.
func validateSidecarSecurity(internalAPIKey string, strictSecurity, insecureDevMode bool) ([]string, error) {
	return auth.CheckSecrets(strictSecurity, insecureDevMode, auth.Secret{Env: "INTERNAL_API_KEY", Value: internalAPIKey})
}

func main() {
	logging.Init()

	upstream := os.Getenv("UPSTREAM_URL")
	limiter := os.Getenv("RATE_LIMITER_URL")
	if limiter == "" {
		logging.Fatal("RATE_LIMITER_URL must be set")
	}
	if upstream == "" && os.Getenv("ENABLE_ROUTING") != "true" {
		logging.Fatal("UPSTREAM_URL must be set when ENABLE_ROUTING is false")
	}
	internalAPIKey := os.Getenv("INTERNAL_API_KEY")
	weakKeys, err := validateSidecarSecurity(internalAPIKey,
		os.Getenv("STRICT_SECURITY") == "true", os.Getenv("INSECURE_DEV_MODE") == "true")
	if err != nil {
		logging.Fatal("refusing to start: " + err.Error())
	}
	for _, env := range weakKeys {
		logging.Warn(context.Background(), "INSECURE_DEV_MODE: "+env+" is empty or a public dev placeholder — NEVER run this configuration outside local development",
			"component", "sidecar",
			"insecure_dev_mode", true,
			"weak_key", env,
		)
	}

	otelCfg := telemetry.LoadConfigFromEnv("rate-sidecar")
	otelShutdown, err := telemetry.Init(context.Background(), otelCfg)
	if err != nil {
		logging.Fatal("OpenTelemetry init failed", "error", err)
	}

	ttl := 30 * time.Millisecond
	if raw := os.Getenv("CACHE_TTL_MS"); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms > 0 {
			ttl = time.Duration(ms) * time.Millisecond
		}
	}

	failOpen := os.Getenv("FAIL_OPEN") == "true"
	if failOpen {
		logging.Warn(context.Background(), "FAIL_OPEN enabled — sidecar forwards traffic when limiter or Redis is down",
			"component", "sidecar",
			"fail_open", true,
		)
	}

	useHierarchical := os.Getenv("USE_HIERARCHICAL") == "true"
	allowQueryUserID := os.Getenv("ALLOW_QUERY_USER_ID") == "true"
	metricsRequireAuth := os.Getenv("METRICS_REQUIRE_AUTH") == "true"
	metricsAPIKey := sidecarMetricsAuthKey(internalAPIKey, os.Getenv("METRICS_API_KEY"))
	metricsKey := ""
	if metricsRequireAuth {
		metricsKey = metricsAPIKey
	}
	allowedPaths := parseAllowedPaths(os.Getenv("ALLOWED_PATHS"))

	if len(allowedPaths) == 0 {
		logging.Warn(context.Background(), "ALLOWED_PATHS is not set — all paths are proxied",
			"component", "sidecar",
			"security_dev_mode", true,
		)
	}

	// Silently falling back on a typo would run the fleet at the wrong quota,
	// so a malformed RATE_LIMIT stops startup instead.
	defaultLimit := 10
	if l := os.Getenv("RATE_LIMIT"); l != "" {
		parsed, err := strconv.Atoi(l)
		if err != nil || parsed <= 0 {
			logging.Fatal("RATE_LIMIT must be a positive integer")
		}
		defaultLimit = parsed
	}

	tlsCert := os.Getenv("TLS_CERT_FILE")
	tlsKey := os.Getenv("TLS_KEY_FILE")
	if (tlsCert != "" || tlsKey != "") && (tlsCert == "" || tlsKey == "") {
		logging.Fatal("TLS_CERT_FILE and TLS_KEY_FILE must both be set to enable TLS")
	}

	sidecar := NewSidecar(
		upstream, limiter, internalAPIKey, metricsAPIKey,
		ttl, failOpen, defaultLimit, useHierarchical, allowQueryUserID, allowedPaths,
	)

	var sharedRdb redis.UniversalClient
	var redisCfg redisclient.Config
	var probeCancel context.CancelFunc
	needsRedis := os.Getenv("ENABLE_IDEMPOTENCY") == "true" || os.Getenv("ENABLE_ROUTING") == "true"
	if needsRedis {
		redisCfg = redisclient.LoadConfigFromEnv()
		sharedRdb = connectSidecarRedis(otelCfg, redisCfg)
	}

	if os.Getenv("ENABLE_IDEMPOTENCY") == "true" {
		rdb := sharedRdb
		idemCfg := idempotency.DefaultConfig()
		idemCfg.FailOpen = os.Getenv("IDEMPOTENCY_FAIL_OPEN") == "true"
		if raw := os.Getenv("IDEMPOTENCY_LOCK_TTL_MS"); raw != "" {
			if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
				idemCfg.LockTTL = ms
			}
		}
		if raw := os.Getenv("IDEMPOTENCY_COMPLETED_TTL_MS"); raw != "" {
			if ms, err := strconv.ParseInt(raw, 10, 64); err == nil && ms > 0 {
				idemCfg.CompletedTTL = ms
			}
		}
		if raw := os.Getenv("IDEMPOTENCY_MAX_BODY_BYTES"); raw != "" {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
				idemCfg.MaxBodyBytes = n
			}
		}
		sidecar.SetIdempotency(idempotency.NewRedisStore(rdb, idemCfg), idemCfg)
		if os.Getenv("ENABLE_CIRCUIT_BREAKER") != "false" {
			cbCfg := circuitbreaker.LoadConfigFromEnv()
			sidecar.SetLimiterCircuit(circuitbreaker.NewBreaker(circuitbreaker.NewRedisStore(rdb, cbCfg)))
		}
		logging.Info(context.Background(), "Idempotency layer enabled",
			"component", "sidecar",
			"lock_ttl_ms", idemCfg.LockTTL,
			"completed_ttl_ms", idemCfg.CompletedTTL,
		)
	}

	if os.Getenv("ENABLE_ROUTING") == "true" {
		rdb := sharedRdb
		routeCfg := routing.LoadConfigFromEnv()
		cbCfg := circuitbreaker.LoadConfigFromEnv()
		breaker := circuitbreaker.NewBreaker(circuitbreaker.NewRedisStore(rdb, cbCfg))
		store := routing.NewRedisStore(rdb, routeCfg)
		store.SetBreaker(breaker)
		router := routing.NewRouter(store, sidecar.httpClient, routeCfg, breaker)
		sidecar.SetLimiterCircuit(breaker)
		gateways, err := routing.ParseGatewaysEnv(os.Getenv("GATEWAYS"), routeCfg.AllowPrivate)
		if err != nil {
			logging.Fatal("invalid GATEWAYS", "error", err)
		}
		if len(gateways) == 0 {
			logging.Fatal("ENABLE_ROUTING=true requires GATEWAYS env")
		}
		if err := router.Seed(context.Background(), gateways); err != nil {
			logging.Fatal("gateway seed failed", "error", err)
		}
		probeCtx, cancel := context.WithCancel(context.Background())
		probeCancel = cancel
		router.StartHealthProbes(probeCtx)
		sidecar.SetRouter(router)
		logging.Info(context.Background(), "Intelligent routing enabled",
			"component", "sidecar",
			"gateway_count", len(gateways),
		)
	}

	mux := http.NewServeMux()
	mux.Handle("/metrics", auth.RequireAPIKey(metricsKey, promhttp.Handler().ServeHTTP))
	mux.HandleFunc("/health", newSidecarHealthHandler(sidecarHealthDeps{
		needsRedis:  needsRedis,
		limiterURL:  limiter,
		httpClient:  sidecar.httpClient,
		redisClient: sharedRdb,
		redisCfg:    redisCfg,
	}))
	mux.Handle("/", sidecar)

	port := os.Getenv("PORT")
	if port == "" {
		port = "9090"
	}

	handler := telemetry.WrapHandler(mux, otelCfg.ServiceName)

	mode := "simple /check"
	if useHierarchical {
		mode = "hierarchical /check_hierarchical"
	}
	logging.Info(context.Background(), "Sidecar starting",
		"component", "sidecar",
		"port", port,
		"upstream", upstream,
		"limiter_mode", mode,
	)

	sweeperCtx, sweeperCancel := context.WithCancel(context.Background())
	sidecar.StartCacheSweeper(sweeperCtx, 500*time.Millisecond)

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      handler,
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 10 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		var err error
		if tlsCert != "" {
			err = srv.ListenAndServeTLS(tlsCert, tlsKey)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			logging.Fatal("listen failed", "error", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	logging.Info(context.Background(), "Shutting down sidecar", "component", "sidecar")

	sweeperCancel()
	if probeCancel != nil {
		probeCancel()
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		logging.Fatal("Sidecar forced to shutdown", "error", err)
	}
	if err := otelShutdown(shutdownCtx); err != nil {
		logging.Error(shutdownCtx, "OpenTelemetry shutdown error", "component", "sidecar", "error", err)
	}
	if sharedRdb != nil {
		if err := redisclient.Close(sharedRdb); err != nil {
			logging.Error(shutdownCtx, "Redis close error", "component", "sidecar", "error", err)
		} else {
			logging.Info(shutdownCtx, "Redis client closed", "component", "sidecar")
		}
	}
	logging.Info(context.Background(), "Sidecar exited", "component", "sidecar")
}

func connectSidecarRedis(otelCfg telemetry.Config, cfg redisclient.Config) redis.UniversalClient {
	if err := cfg.Validate(); err != nil {
		logging.Fatal("Invalid Redis configuration", "error", err)
	}
	if cfg.Mode == redisclient.ModeStandalone && cfg.Addr == "" {
		logging.Fatal("REDIS_ADDR is required when ENABLE_IDEMPOTENCY or ENABLE_ROUTING is true")
	}
	if cfg.Mode == redisclient.ModeSentinel && len(cfg.SentinelAddrs) == 0 {
		logging.Fatal("REDIS_SENTINEL_ADDRS is required when REDIS_MODE=sentinel")
	}
	rdb := redisclient.New(cfg)
	if err := redisclient.Ping(rdb); err != nil {
		logging.Fatal("Redis unreachable", "redis", redisclient.Describe(cfg), "error", err)
	}
	if otelCfg.Enabled {
		if err := telemetry.InstrumentRedis(rdb); err != nil {
			logging.Fatal("Redis OpenTelemetry instrumentation failed", "error", err)
		}
	}
	logging.Info(context.Background(), "Sidecar Redis connected", "component", "sidecar", "redis", redisclient.Describe(cfg))
	return rdb
}
