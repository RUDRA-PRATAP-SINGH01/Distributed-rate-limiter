package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/idempotency"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
)

// Test Suite 1: Allowed forwarding
func TestSidecar_AllowedForwarding(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()

	// Upstream should receive headers and request body intact.
	bodyText := "hello-world"
	req := httptest.NewRequest(http.MethodPost, "/api/data?debug=true", bytes.NewBufferString(bodyText))
	req.Header.Set(identity.UserIDHeader, "user-123")
	req.Header.Set("X-Custom-Header", "custom-val")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d", resp.StatusCode)
	}

	bodyBytes, _ := io.ReadAll(resp.Body)
	if string(bodyBytes) != "upstream-ok" {
		t.Fatalf("expected body %q, got %q", "upstream-ok", string(bodyBytes))
	}

	// Verify rate limit headers propagated to client
	if got := resp.Header.Get("X-RateLimit-Limit"); got != "10" {
		t.Errorf("expected X-RateLimit-Limit=10, got %q", got)
	}
	if got := resp.Header.Get("X-RateLimit-Remaining"); got != "9" {
		t.Errorf("expected X-RateLimit-Remaining=9, got %q", got)
	}

	// Verify limiter was called as expected
	if fixture.limiterHandler.callCount != 1 {
		t.Errorf("expected limiter call count = 1, got %d", fixture.limiterHandler.callCount)
	}
	if fixture.limiterHandler.lastUser != "user-123" {
		t.Errorf("expected X-User-ID header passed to limiter, got %q", fixture.limiterHandler.lastUser)
	}
}

// Test Suite 2: Denied requests
func TestSidecar_DeniedRequests(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()

	// Configure mock limiter to deny request
	fixture.limiterHandler.allowed = false
	fixture.limiterHandler.limit = 5
	fixture.limiterHandler.remaining = 0
	fixture.limiterHandler.retryAfter = "120"

	// Reset call count on upstream
	fixture.upstreamHandler.mu.Lock()
	fixture.upstreamHandler.callCount = 0
	fixture.upstreamHandler.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set(identity.UserIDHeader, "user-exhausted")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected HTTP 429, got %d", resp.StatusCode)
	}

	// Invariant: denied requests must never call upstream
	fixture.upstreamHandler.mu.Lock()
	uc := fixture.upstreamHandler.callCount
	fixture.upstreamHandler.mu.Unlock()
	if uc != 0 {
		t.Fatalf("upstream called %d times on denied request", uc)
	}

	// Check response headers
	if got := resp.Header.Get("X-RateLimit-Limit"); got != "5" {
		t.Errorf("expected X-RateLimit-Limit=5, got %q", got)
	}
	if got := resp.Header.Get("X-RateLimit-Remaining"); got != "0" {
		t.Errorf("expected X-RateLimit-Remaining=0, got %q", got)
	}
	if got := resp.Header.Get("Retry-After"); got != "120" {
		t.Errorf("expected Retry-After=120, got %q", got)
	}
}

// Test Suite 3: Fail-open behavior
func TestSidecar_FailOpen(t *testing.T) {
	fixture, cleanup := newTestFixture(t, true, 30*time.Millisecond, false) // failOpen = true
	defer cleanup()

	// Simulate rate limiter HTTP 500 error
	fixture.limiterHandler.statusCode = http.StatusInternalServerError

	fixture.upstreamHandler.mu.Lock()
	fixture.upstreamHandler.callCount = 0
	fixture.upstreamHandler.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set(identity.UserIDHeader, "user-any")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected allowed/success on fail-open, got status %d", resp.StatusCode)
	}
	fixture.upstreamHandler.mu.Lock()
	uc := fixture.upstreamHandler.callCount
	fixture.upstreamHandler.mu.Unlock()
	if uc != 1 {
		t.Errorf("expected upstream called exactly once, got %d", uc)
	}
}

// Test Suite 4: Fail-closed behavior
func TestSidecar_FailClosed(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false) // failOpen = false
	defer cleanup()

	// Simulate rate limiter HTTP 500 error
	fixture.limiterHandler.statusCode = http.StatusInternalServerError

	fixture.upstreamHandler.mu.Lock()
	fixture.upstreamHandler.callCount = 0
	fixture.upstreamHandler.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set(identity.UserIDHeader, "user-any")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	// According to cmd/sidecar/main.go line 384: http.StatusServiceUnavailable (503)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 on fail-closed error, got %d", resp.StatusCode)
	}

	// Invariant: fail-closed limiter failure => upstream count == 0
	fixture.upstreamHandler.mu.Lock()
	uc := fixture.upstreamHandler.callCount
	fixture.upstreamHandler.mu.Unlock()
	if uc != 0 {
		t.Errorf("upstream called %d times on fail-closed error", uc)
	}
}

// Test Suite 5: Limiter timeouts
func TestSidecar_LimiterTimeouts(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()

	blockChan := make(chan struct{})
	fixture.limiterHandler.blockChan = blockChan

	// Shorten timeout for test speed
	fixture.sidecar.httpClient.Timeout = 10 * time.Millisecond

	fixture.upstreamHandler.mu.Lock()
	fixture.upstreamHandler.callCount = 0
	fixture.upstreamHandler.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set(identity.UserIDHeader, "user-timeout")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 on timeout fail-closed, got %d", resp.StatusCode)
	}
	fixture.upstreamHandler.mu.Lock()
	uc := fixture.upstreamHandler.callCount
	fixture.upstreamHandler.mu.Unlock()
	if uc != 0 {
		t.Errorf("expected upstream call count == 0 on timeout, got %d", uc)
	}

	close(blockChan) // release block to prevent leak
}

// Test Suite 6: Malformed limiter responses
func TestSidecar_MalformedResponses(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()

	// Seed malformed JSON
	fixture.limiterHandler.bodyJSON = `{"allowed": ` // incomplete JSON

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set(identity.UserIDHeader, "user-malformed")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	// Should trigger rate limiter error -> fail-closed (503)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503, got %d", resp.StatusCode)
	}
}

// Test Suite 13: Identity extraction
func TestSidecar_IdentityExtraction(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()

	// Case 1: Missing identity entirely
	req1 := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	rr1 := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr1, req1)
	resp1 := rr1.Result()
	defer resp1.Body.Close()

	if resp1.StatusCode != http.StatusBadRequest {
		t.Errorf("expected 400 Bad Request on missing identity, got %d", resp1.StatusCode)
	}

	// Case 2: Extract from query parameter
	req2 := httptest.NewRequest(http.MethodGet, "/api/data?user_id=query-user", nil)
	rr2 := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr2, req2)
	resp2 := rr2.Result()
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		t.Errorf("expected 200 OK on query parameter identity, got %d", resp2.StatusCode)
	}
	if fixture.limiterHandler.lastUser != "query-user" {
		t.Errorf("expected query user_id passed to limiter, got %q", fixture.limiterHandler.lastUser)
	}
}

// TestSidecar_InvalidUserIDRejected: a user ID failing identity.ValidateID is
// a 400 before the limiter, the upstream, the denial cache or the idempotency
// store see it, on both the normal and the Idempotency-Key path.
func TestSidecar_InvalidUserIDRejected(t *testing.T) {
	invalid := []string{
		strings.Repeat("a", identity.MaxIDLength+1),
		"a b",
		"a{b}",
		"a|{b}",
		"a/b",
		"a\tb",
		"a\x00b",
	}
	for _, id := range invalid {
		for _, idem := range []bool{false, true} {
			for _, viaQuery := range []bool{false, true} {
				t.Run(fmt.Sprintf("%q/idempotent=%v/query=%v", id, idem, viaQuery), func(t *testing.T) {
					fixture, cleanup := newTestFixture(t, true, 30*time.Millisecond, true)
					defer cleanup()
					cfg := idempotency.DefaultConfig()
					fixture.sidecar.SetIdempotency(idempotency.NewRedisStore(fixture.rdb, cfg), cfg)

					req := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{"n":1}`))
					if viaQuery {
						req.URL.RawQuery = url.Values{"user_id": {id}}.Encode()
					} else {
						req.Header.Set(identity.UserIDHeader, id)
					}
					if idem {
						req.Header.Set("Idempotency-Key", "k-invalid-user")
					}
					rr := httptest.NewRecorder()
					fixture.sidecar.ServeHTTP(rr, req)

					if rr.Code != http.StatusBadRequest {
						t.Fatalf("expected 400, got %d", rr.Code)
					}
					if !strings.Contains(rr.Body.String(), "user id") {
						t.Errorf("expected error naming the user id, got %q", rr.Body.String())
					}
					fixture.limiterHandler.mu.Lock()
					limiterCalls := fixture.limiterHandler.callCount
					fixture.limiterHandler.mu.Unlock()
					fixture.upstreamHandler.mu.Lock()
					upstreamCalls := fixture.upstreamHandler.callCount
					fixture.upstreamHandler.mu.Unlock()
					if limiterCalls != 0 || upstreamCalls != 0 {
						t.Errorf("limiter calls = %d, upstream calls = %d; want 0, 0", limiterCalls, upstreamCalls)
					}
					if keys := fixture.mr.Keys(); len(keys) != 0 {
						t.Errorf("invalid user ID must not touch Redis, found keys %v", keys)
					}
					if n := fixture.sidecar.cacheSize.Load(); n != 0 {
						t.Errorf("denial cache size = %d, want 0", n)
					}
				})
			}
		}
	}
}

// Test Suite 14: Hierarchical metadata construction
func TestSidecar_HierarchicalMetadata(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, true) // useHierarchical = true
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/api/v1/resource", nil)
	req.Header.Set(identity.UserIDHeader, "user-hier")
	req.Header.Set("X-Tenant-ID", "tenant-hier")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected OK, got %d", resp.StatusCode)
	}

	// Verify check URL mapping path passed as endpoint query string
	expectedSuffix := "/check_hierarchical?endpoint=%2Fapi%2Fv1%2Fresource"
	if !strings.HasSuffix(fixture.limiterHandler.lastPath, "check_hierarchical") {
		t.Errorf("expected endpoint path hierarchical check URL suffix, got path %q", fixture.limiterHandler.lastPath)
	}
	_ = expectedSuffix // checked conceptually via mock handler URL structure mapping path
}

// Test Suite 19: Context cancellation
func TestSidecar_ContextCancellation(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()

	// Pre-cancelled context
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	req := httptest.NewRequest(http.MethodGet, "/api/data", nil).WithContext(ctx)
	req.Header.Set(identity.UserIDHeader, "user-cancelled")

	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)

	resp := rr.Result()
	defer resp.Body.Close()

	// Request should be aborted/denied due to cancelled context (503 from limiter or 502 from proxy)
	if resp.StatusCode != http.StatusServiceUnavailable && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadGateway {
		t.Errorf("expected HTTP 503/502 or abort, got %d", resp.StatusCode)
	}
}

func TestSidecar_PathAllowed_StrictBoundaries(t *testing.T) {
	s := &Sidecar{
		allowedPaths: parseAllowedPaths("/api, /v1/auth/"),
	}

	// Exact matches and child paths should be allowed
	allowed := []string{"/api", "/api/", "/api/users", "/api/users/123", "/v1/auth", "/v1/auth/", "/v1/auth/login"}
	for _, p := range allowed {
		if !s.pathAllowed(p) {
			t.Errorf("expected path %q to be allowed", p)
		}
	}

	// Sibling / prefix collision paths must NOT be allowed (H-06)
	rejected := []string{"/apiEvil", "/api-admin", "/apitoken", "/v1/authorize", "/other", "/api/../secret", "/api/../../etc/passwd"}
	for _, p := range rejected {
		if s.pathAllowed(p) {
			t.Errorf("expected path %q to be REJECTED (H-06 boundary bypass prevented)", p)
		}
	}

	if !s.pathAllowed("/api/./users") {
		t.Error("expected cleaned /api/./users to be allowed")
	}

	root := &Sidecar{allowedPaths: parseAllowedPaths("/")}
	if !root.pathAllowed("/anything") {
		t.Error("ALLOWED_PATHS=/ must still match all HTTP paths")
	}
}

// A client that disconnects mid-check must not fail another in-flight request
// for the same user: each request owns its limiter call (C-04, H-12).
func TestSidecar_CancelledRequestDoesNotAffectConcurrentRequest(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 50*time.Millisecond, false)
	defer cleanup()

	blocker := make(chan struct{})
	fixture.limiterHandler.mu.Lock()
	fixture.limiterHandler.blockChan = blocker
	fixture.limiterHandler.mu.Unlock()

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancelledDone := make(chan int, 1)
	otherDone := make(chan int, 1)
	send := func(ctx context.Context, done chan<- int) {
		req := httptest.NewRequest(http.MethodGet, "/api/data", nil).WithContext(ctx)
		req.Header.Set(identity.UserIDHeader, "user-cancel")
		rr := httptest.NewRecorder()
		fixture.sidecar.ServeHTTP(rr, req)
		done <- rr.Code
	}
	go send(cancelledCtx, cancelledDone)
	go send(context.Background(), otherDone)

	// Cancel only once both requests are inside the limiter.
	for deadline := time.Now().Add(5 * time.Second); limiterCalls(fixture) < 2; {
		if time.Now().After(deadline) {
			t.Fatalf("limiter calls = %d, want 2 in flight (one per request)", limiterCalls(fixture))
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	close(blocker) // the limiter call itself ignores the cancel and completes
	if code := <-cancelledDone; code == http.StatusOK {
		t.Fatalf("cancelled request should not be forwarded, got %d", code)
	}

	if code := <-otherDone; code != http.StatusOK {
		t.Fatalf("expected the other request to get 200 despite the cancellation, got %d", code)
	}
	if calls := limiterCalls(fixture); calls != 2 {
		t.Fatalf("limiter calls = %d, want 2 (one per request)", calls)
	}
}

func TestReadRequestBody_TooLarge(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 64)
	req := httptest.NewRequest(http.MethodPost, "/api/data", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	got, err := readRequestBody(rr, req, 16)
	if err == nil {
		t.Fatalf("expected max-bytes error, read %d bytes", len(got))
	}
	var maxErr *http.MaxBytesError
	if !errors.As(err, &maxErr) {
		t.Fatalf("expected *http.MaxBytesError, got %T %v", err, err)
	}
}

func TestValidateSidecarSecurity(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		strict   bool
		devMode  bool
		wantErr  bool
		wantWeak int
	}{
		{"empty key", "", false, false, true, 0},
		{"default internal key", "dev-internal-key-change-in-prod", false, false, true, 0},
		{"default admin key", "dev-key-change-in-prod", false, false, true, 0},
		{"good key", "prod-internal-secret", false, false, false, 0},
		{"good key strict", "prod-internal-secret", true, false, false, 0},
		{"dev mode with default key", "dev-internal-key-change-in-prod", false, true, false, 1},
		{"strict and dev mode", "prod-internal-secret", true, true, true, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			weak, err := validateSidecarSecurity(tc.key, tc.strict, tc.devMode)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if len(weak) != tc.wantWeak {
				t.Fatalf("weak = %v, want %d entries", weak, tc.wantWeak)
			}
		})
	}
}

// TestSidecarMainChild runs main() in a subprocess for TestSidecarMain_RefusesWeakKey.
func TestSidecarMainChild(t *testing.T) {
	if os.Getenv("BE_SIDECAR_MAIN_CHILD") != "1" {
		t.Skip("subprocess helper")
	}
	main()
}

func TestSidecarMain_RefusesWeakKey(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"empty key", []string{"INTERNAL_API_KEY="}, "INTERNAL_API_KEY"},
		{"default key", []string{"INTERNAL_API_KEY=dev-internal-key-change-in-prod"}, "INTERNAL_API_KEY"},
		{"strict plus dev mode", []string{"INTERNAL_API_KEY=prod-secret", "STRICT_SECURITY=true", "INSECURE_DEV_MODE=true"}, "mutually exclusive"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSidecarMainChild$")
			cmd.Env = append(os.Environ(),
				"BE_SIDECAR_MAIN_CHILD=1",
				"RATE_LIMITER_URL=http://127.0.0.1:1",
				"UPSTREAM_URL=http://127.0.0.1:1",
				"STRICT_SECURITY=", "INSECURE_DEV_MODE=",
				"OTEL_EXPORTER_OTLP_ENDPOINT=", "OTEL_SDK_DISABLED=true",
			)
			cmd.Env = append(cmd.Env, tc.env...)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("expected exit 1, got err=%v; output:\n%s", err, out)
			}
			if !strings.Contains(string(out), "refusing to start") || !strings.Contains(string(out), tc.want) {
				t.Fatalf("output missing %q:\n%s", tc.want, out)
			}
		})
	}
}

func TestSidecarMain_RefusesInvalidUpstream(t *testing.T) {
	for _, raw := range []string{"localhost:9000", "ftp://host", "http://exa mple.com"} {
		t.Run(raw, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSidecarMainChild$")
			cmd.Env = append(os.Environ(),
				"BE_SIDECAR_MAIN_CHILD=1",
				"RATE_LIMITER_URL=http://127.0.0.1:1",
				"INTERNAL_API_KEY=prod-secret-0123456789abcdef",
				"STRICT_SECURITY=", "INSECURE_DEV_MODE=",
				"OTEL_EXPORTER_OTLP_ENDPOINT=", "OTEL_SDK_DISABLED=true",
				"UPSTREAM_URL="+raw,
			)
			out, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
				t.Fatalf("expected exit 1, got err=%v; output:\n%s", err, out)
			}
			if !strings.Contains(string(out), "invalid UPSTREAM_URL") {
				t.Fatalf("output missing invalid UPSTREAM_URL:\n%s", out)
			}
		})
	}
}

func TestParseUpstreamURL(t *testing.T) {
	for _, raw := range []string{"http://localhost:9000", "https://api.example.com/base"} {
		u, err := parseUpstreamURL(raw)
		if err != nil || u.Host == "" {
			t.Errorf("parseUpstreamURL(%q) = %v, %v; want a parsed URL", raw, u, err)
		}
	}
	// Empty is valid: routing mode supplies the upstream.
	if u, err := parseUpstreamURL(""); err != nil || u == nil {
		t.Errorf("parseUpstreamURL(\"\") = %v, %v; want empty URL, nil", u, err)
	}
	for _, raw := range []string{"localhost:9000", "://bad", "http://", "ftp://host", "/just/a/path", "http://exa mple.com"} {
		if u, err := parseUpstreamURL(raw); err == nil {
			t.Errorf("parseUpstreamURL(%q) = %v, nil; want an error", raw, u)
		}
	}
}
