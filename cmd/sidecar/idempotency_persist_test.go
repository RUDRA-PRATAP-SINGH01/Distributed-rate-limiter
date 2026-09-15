package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/idempotency"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/logging"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/routing"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/telemetry"
	"github.com/prometheus/client_golang/prometheus"
)

func TestSidecar_Upstream5xxDoesNotPoisonIdempotencyKey(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()

	cfg := idempotency.DefaultConfig()
	cfg.LockTTL = 150
	cfg.CompletedTTL = 60_000
	store := idempotency.NewRedisStore(fixture.rdb, cfg)
	fixture.sidecar.SetIdempotency(store, cfg)

	fixture.upstreamHandler.mu.Lock()
	fixture.upstreamHandler.statusCode = http.StatusServiceUnavailable
	fixture.upstreamHandler.body = "upstream-down"
	fixture.upstreamHandler.mu.Unlock()

	post := func() *http.Response {
		req := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{"n":1}`))
		req.Header.Set(identity.UserIDHeader, "user-idem-5xx")
		req.Header.Set("Idempotency-Key", "k-n04")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		fixture.sidecar.ServeHTTP(rr, req)
		return rr.Result()
	}

	resp := post()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("first call: expected 503, got %d", resp.StatusCode)
	}

	time.Sleep(250 * time.Millisecond)

	fixture.upstreamHandler.mu.Lock()
	fixture.upstreamHandler.statusCode = http.StatusOK
	fixture.upstreamHandler.body = "recovered"
	fixture.upstreamHandler.mu.Unlock()

	resp2 := post()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("after Fail LockTTL, retry must hit recovered upstream, got %d", resp2.StatusCode)
	}
}

func TestSidecar_QueryTenantIgnoredWhenDisallowed(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, true)
	defer cleanup()
	fixture.sidecar.allowQueryUserID = false

	req := httptest.NewRequest(http.MethodGet, "/api/data?tenant_id=spoofed-tenant", nil)
	req.Header.Set(identity.UserIDHeader, "user-n07")
	if got := cacheKeyFor(t, fixture.sidecar, req, "user-n07"); !strings.HasPrefix(got, identity.DefaultTenant+"|") {
		t.Fatalf("query tenant must not enter cache key, got %q", got)
	}

	bad := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	bad.Header.Set(identity.UserIDHeader, "user-n07")
	bad.Header.Set(identity.TenantIDHeader, "no spaces allowed")
	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, bad)
	if rr.Result().StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid tenant header must 400, got %d", rr.Result().StatusCode)
	}
}

// TestSidecar_NeverSendsIdempotentReplayParam guards the removed replay bypass: the
// sidecar must not ask the limiter to skip quota on any path, including idempotent POSTs.
func TestSidecar_NeverSendsIdempotentReplayParam(t *testing.T) {
	tests := []struct {
		name         string
		hierarchical bool
		method       string
		idemKey      string
		wantPath     string
	}{
		{"flat GET", false, http.MethodGet, "", "/check"},
		{"flat idempotent POST", false, http.MethodPost, "k-replay-flat", "/check"},
		{"hierarchical GET", true, http.MethodGet, "", "/check_hierarchical"},
		{"hierarchical idempotent POST", true, http.MethodPost, "k-replay-hier", "/check_hierarchical"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, tc.hierarchical)
			defer cleanup()
			cfg := idempotency.DefaultConfig()
			fixture.sidecar.SetIdempotency(idempotency.NewRedisStore(fixture.rdb, cfg), cfg)

			for i := 0; i < 2; i++ { // second call is the replay of the same key
				req := httptest.NewRequest(tc.method, "/api/orders", strings.NewReader(`{"n":1}`))
				req.Header.Set(identity.UserIDHeader, "user-replay")
				if tc.idemKey != "" {
					req.Header.Set("Idempotency-Key", tc.idemKey)
				}
				rr := httptest.NewRecorder()
				fixture.sidecar.ServeHTTP(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("call %d: expected 200, got %d", i+1, rr.Code)
				}
			}

			fixture.limiterHandler.mu.Lock()
			defer fixture.limiterHandler.mu.Unlock()
			if fixture.limiterHandler.callCount == 0 {
				t.Fatal("limiter was never called")
			}
			if fixture.limiterHandler.lastPath != tc.wantPath {
				t.Fatalf("limiter path = %q, want %q", fixture.limiterHandler.lastPath, tc.wantPath)
			}
			if strings.Contains(fixture.limiterHandler.lastQuery, "idempotent_replay") {
				t.Fatalf("sidecar sent replay bypass param: %q", fixture.limiterHandler.lastQuery)
			}
		})
	}
}

func TestSidecar_CacheKeyIsTenantScoped(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, true)
	defer cleanup()

	key := func(tenant string) string {
		req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
		req.Header.Set(identity.TenantIDHeader, tenant)
		return cacheKeyFor(t, fixture.sidecar, req, "alice")
	}
	if a, b := key("tenant-a"), key("tenant-b"); a == b {
		t.Fatalf("same user in two tenants shares denial-cache key %q", a)
	}
	if a, b := key("a:b"), key("a"); a == b {
		t.Fatalf("tenant a:b and a share denial-cache key %q", a)
	}
}

// Finding 7: once the upstream has answered, a retry with the same key must
// not call it again, whatever the body size. Bodies over MaxBodyBytes reach the
// client in full and replay as status + headers with the body-omitted marker.
func TestSidecar_IdempotentOversizedResponseNotReExecuted(t *testing.T) {
	const twoMB = 2 << 20
	tests := []struct {
		name        string
		status      int
		size        int
		wantOmitted bool
	}{
		{"small 201 replays body", http.StatusCreated, 64, false},
		{"2 MB 201 replays without body", http.StatusCreated, twoMB, true},
		{"2 MB 503 replays without body during lock", http.StatusServiceUnavailable, twoMB, true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
			defer cleanup()
			cfg := idempotency.DefaultConfig()
			fixture.sidecar.SetIdempotency(idempotency.NewRedisStore(fixture.rdb, cfg), cfg)

			want := bytes.Repeat([]byte("0123456789abcdef"), tc.size/16+1)[:tc.size]
			fixture.upstreamHandler.customFn = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				w.WriteHeader(tc.status)
				_, _ = w.Write(want)
			}

			key := fmt.Sprintf("k-big-%d", i)
			first := postIdempotent(fixture, key, nil)
			if first.Code != tc.status || !bytes.Equal(first.Body.Bytes(), want) {
				t.Fatalf("first call: status %d, %d body bytes; want %d, %d", first.Code, first.Body.Len(), tc.status, len(want))
			}
			if first.Header().Get(idempotency.BodyOmittedHeader) != "" {
				t.Fatal("original response must not carry the body-omitted marker")
			}

			retry := postIdempotent(fixture, key, nil)
			if got := retry.Header().Get("X-Idempotency-Status"); got != "replayed" {
				t.Fatalf("retry: X-Idempotency-Status = %q (code %d), want replayed", got, retry.Code)
			}
			if retry.Code != tc.status || retry.Header().Get("Content-Type") != "application/octet-stream" {
				t.Fatalf("retry: %d %q, want original status and Content-Type", retry.Code, retry.Header().Get("Content-Type"))
			}
			omitted := retry.Header().Get(idempotency.BodyOmittedHeader) == "true"
			if omitted != tc.wantOmitted {
				t.Fatalf("retry: body omitted = %v, want %v", omitted, tc.wantOmitted)
			}
			wantBody := want
			if tc.wantOmitted {
				wantBody = nil
			}
			if !bytes.Equal(retry.Body.Bytes(), wantBody) {
				t.Fatalf("retry body: %d bytes, want %d", retry.Body.Len(), len(wantBody))
			}
			if calls := fixture.upstreamCalls(); calls != 1 {
				t.Fatalf("upstream called %d times, want 1", calls)
			}
		})
	}
}

// Finding 7: Complete/Fail errors are retried on a context detached from the
// client, then logged and counted, never silently dropped.
func TestSidecar_IdempotencyPersistRetries(t *testing.T) {
	transientOnce := func(n int) error {
		if n == 1 {
			return idempotency.ErrStoreUnavailable
		}
		return nil
	}
	always := func(int) error { return idempotency.ErrStoreUnavailable }
	stale := func(int) error { return idempotency.ErrStaleFence }

	tests := []struct {
		name           string
		upstreamStatus int
		op             string // store call under test: "complete" or "fail"
		inject         func(n int) error
		cancelClient   bool // client goes away while the first write fails
		wantCalls      int32
		wantMetric     float64
		wantRetryCode  int // response to a second request with the same key
	}{
		{"complete transient error retried", http.StatusOK, "complete", transientOnce, false, 2, 0, http.StatusOK},
		{"complete survives client cancel", http.StatusOK, "complete", transientOnce, true, 2, 0, http.StatusOK},
		{"complete permanent error counted", http.StatusOK, "complete", always, false, idemPersistAttempts, 1, http.StatusConflict},
		{"complete stale fence not retried", http.StatusOK, "complete", stale, false, 1, 1, http.StatusConflict},
		{"fail transient error retried", http.StatusBadGateway, "fail", transientOnce, false, 2, 0, http.StatusBadGateway},
		{"fail permanent error counted", http.StatusBadGateway, "fail", always, false, idemPersistAttempts, 1, http.StatusConflict},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
			defer cleanup()
			logs := captureLogs(t)

			const secret = "upstream-secret-body"
			fixture.upstreamHandler.statusCode = tc.upstreamStatus
			fixture.upstreamHandler.body = secret

			cfg := idempotency.DefaultConfig()
			store := &flakyIdemStore{Store: idempotency.NewRedisStore(fixture.rdb, cfg)}
			ctx, cancel := context.WithCancel(telemetry.WithRequestID(context.Background(), "req-persist"))
			defer cancel()
			inject := func(n int) error {
				if tc.cancelClient && n == 1 {
					cancel()
				}
				return tc.inject(n)
			}
			calls := &store.completeCalls
			if tc.op == "complete" {
				store.completeErr = inject
			} else {
				store.failErr = inject
				calls = &store.failCalls
			}
			fixture.sidecar.SetIdempotency(store, cfg)
			before := persistFailures(t, tc.op)

			key := fmt.Sprintf("k-persist-%d", i)
			start := time.Now()
			first := postIdempotent(fixture, key, ctx)
			if elapsed := time.Since(start); elapsed > idemPersistBudget+500*time.Millisecond {
				t.Fatalf("persist retry held the response for %v", elapsed)
			}
			if first.Code != tc.upstreamStatus || first.Body.String() != secret {
				t.Fatalf("client must get the upstream response: %d %q", first.Code, first.Body.String())
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Fatalf("%s called %d times, want %d", tc.op, got, tc.wantCalls)
			}
			if got := persistFailures(t, tc.op) - before; got != tc.wantMetric {
				t.Fatalf("idempotency_persist_failures_total{op=%q} += %v, want %v", tc.op, got, tc.wantMetric)
			}

			entry := logs.find("idempotency persist failed")
			switch {
			case tc.wantMetric == 0 && entry != nil:
				t.Fatalf("unexpected persist failure log: %v", entry)
			case tc.wantMetric > 0 && entry == nil:
				t.Fatal("persist failure was not logged")
			case tc.wantMetric > 0:
				wantScope := idempotency.BuildScope(identity.DefaultTenant, "user-persist")
				if entry["scope"] != wantScope || entry["request_id"] != "req-persist" || entry["level"] != "ERROR" {
					t.Fatalf("log entry missing scope/request_id: %v", entry)
				}
				if strings.Contains(logs.String(), secret) {
					t.Fatal("response body leaked into logs")
				}
			}

			retry := postIdempotent(fixture, key, nil)
			if retry.Code != tc.wantRetryCode {
				t.Fatalf("retry: status %d, want %d", retry.Code, tc.wantRetryCode)
			}
			if calls := fixture.upstreamCalls(); calls != 1 {
				t.Fatalf("upstream called %d times, want 1", calls)
			}
		})
	}
}

func postIdempotent(f *testFixture, key string, ctx context.Context) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{"n":1}`))
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	req.Header.Set(identity.UserIDHeader, "user-persist")
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	f.sidecar.ServeHTTP(rr, req)
	return rr
}

func (f *testFixture) upstreamCalls() int {
	f.upstreamHandler.mu.Lock()
	defer f.upstreamHandler.mu.Unlock()
	return f.upstreamHandler.callCount
}

// flakyIdemStore injects errors into Complete/Fail; a nil error from the hook
// delegates to the real store. n is the 1-based call number.
type flakyIdemStore struct {
	idempotency.Store
	completeErr   func(n int) error
	failErr       func(n int) error
	completeCalls atomic.Int32
	failCalls     atomic.Int32
}

func (f *flakyIdemStore) Complete(ctx context.Context, req idempotency.CompleteRequest) error {
	n := int(f.completeCalls.Add(1))
	if f.completeErr != nil {
		if err := f.completeErr(n); err != nil {
			return err
		}
	}
	return f.Store.Complete(ctx, req)
}

func (f *flakyIdemStore) Fail(ctx context.Context, req idempotency.FailRequest) error {
	n := int(f.failCalls.Add(1))
	if f.failErr != nil {
		if err := f.failErr(n); err != nil {
			return err
		}
	}
	return f.Store.Fail(ctx, req)
}

type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// captureLogs redirects the global logger to a buffer for the rest of the test.
func captureLogs(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{}
	logging.InitWith(c, slog.LevelInfo, "json")
	t.Cleanup(logging.Init)
	return c
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// find returns the first JSON log entry with the given message, or nil.
func (c *logCapture) find(msg string) map[string]any {
	for _, line := range strings.Split(c.String(), "\n") {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && entry["msg"] == msg {
			return entry
		}
	}
	return nil
}

// persistFailures reads idempotency_persist_failures_total{op} from the
// default registry (0 before the first increment).
func persistFailures(t *testing.T, op string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, mf := range families {
		if mf.GetName() != "idempotency_persist_failures_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "op" && l.GetValue() == op {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// Behind a real http.Server, a client that disconnects while a large response
// streams makes httputil.ReverseProxy panic with http.ErrAbortHandler. The
// upstream status must still be stored, so a retry after LockTTL replays it
// instead of running the upstream a second time.
func TestSidecar_IdempotentClientDisconnectMidBodyNotReExecuted(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
	defer cleanup()
	cfg := idempotency.DefaultConfig()
	cfg.LockTTL = 200
	fixture.sidecar.SetIdempotency(idempotency.NewRedisStore(fixture.rdb, cfg), cfg)

	chunk := bytes.Repeat([]byte("x"), 64<<10)
	fixture.upstreamHandler.customFn = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusCreated)
		for i := 0; i < 1024 && r.Context().Err() == nil; i++ { // up to 64 MB
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}

	handlerDone := make(chan struct{})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		fixture.sidecar.ServeHTTP(w, r)
	}))
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/api/orders", strings.NewReader(`{"n":1}`))
	req.Header.Set(identity.UserIDHeader, "user-persist")
	req.Header.Set("Idempotency-Key", "k-disconnect")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first call: status %d, want 201", resp.StatusCode)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 2<<20)); err != nil { // past MaxBodyBytes: streaming
		t.Fatalf("read first 2 MB: %v", err)
	}
	_ = resp.Body.Close() // disconnect mid-body
	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("sidecar handler did not return after the client disconnected")
	}

	time.Sleep(300 * time.Millisecond) // past LockTTL
	retry := postIdempotent(fixture, "k-disconnect", nil)
	if got := retry.Header().Get("X-Idempotency-Status"); got != "replayed" || retry.Code != http.StatusCreated {
		t.Fatalf("retry: %d X-Idempotency-Status=%q, want 201 replayed", retry.Code, got)
	}
	if retry.Header().Get(idempotency.BodyOmittedHeader) != "true" {
		t.Fatal("retry should replay status without the body")
	}
	if calls := fixture.upstreamCalls(); calls != 1 {
		t.Fatalf("upstream called %d times, want 1", calls)
	}
}

// A request rate-limited (or refused because the limiter is down) after it
// claimed its key never ran upstream, so the retry must get a fresh decision
// instead of a stored 429/503 replayed for the whole LockTTL.
func TestSidecar_PostClaimRejectionReleasesKey(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(f *testFixture)
		reject  int
		recover func(f *testFixture)
	}{
		{
			"rate limited",
			func(f *testFixture) { f.limiterHandler.allowed = false },
			http.StatusTooManyRequests,
			func(f *testFixture) { f.limiterHandler.allowed = true },
		},
		{
			"limiter unavailable",
			func(f *testFixture) { f.limiterHandler.statusCode = http.StatusInternalServerError },
			http.StatusServiceUnavailable,
			func(f *testFixture) { f.limiterHandler.statusCode = 0 },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
			defer cleanup()

			cfg := idempotency.DefaultConfig() // 60s LockTTL: a stored failure would outlive the test
			fixture.sidecar.SetIdempotency(idempotency.NewRedisStore(fixture.rdb, cfg), cfg)

			post := func() *http.Response {
				req := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{"n":1}`))
				req.Header.Set(identity.UserIDHeader, "user-release")
				req.Header.Set("Idempotency-Key", "k-release")
				rr := httptest.NewRecorder()
				fixture.sidecar.ServeHTTP(rr, req)
				return rr.Result()
			}

			fixture.limiterHandler.mu.Lock()
			tc.setup(fixture)
			fixture.limiterHandler.mu.Unlock()
			if resp := post(); resp.StatusCode != tc.reject {
				t.Fatalf("first call: want %d, got %d", tc.reject, resp.StatusCode)
			}

			fixture.limiterHandler.mu.Lock()
			tc.recover(fixture)
			fixture.limiterHandler.mu.Unlock()
			resp := post()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("retry after recovery: want 200, got %d (replay header %q)", resp.StatusCode, resp.Header.Get("X-Idempotency-Status"))
			}
			if got := resp.Header.Get("X-Idempotency-Status"); got != "created" {
				t.Fatalf("retry must be a fresh execution, X-Idempotency-Status = %q", got)
			}
			if n := fixture.upstreamCalls(); n != 1 {
				t.Fatalf("upstream calls = %d, want 1", n)
			}
		})
	}
}

// enableRouting sends the fixture's traffic through the routing path with its
// upstream as the only gateway.
func enableRouting(t *testing.T, f *testFixture) {
	t.Helper()
	rcfg := routing.DefaultConfig()
	rcfg.AllowPrivate = true // the test upstream listens on loopback
	router := routing.NewRouter(routing.NewRedisStore(f.rdb, rcfg), nil, rcfg, nil)
	if err := router.Seed(context.Background(), []routing.Gateway{{ID: "gw-1", URL: f.upstreamURL, Weight: 100}}); err != nil {
		t.Fatal(err)
	}
	f.sidecar.SetRouter(router)
}

func gzipBytes(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// A client that sends Accept-Encoding: gzip gets the upstream's compressed
// bytes; the replay must carry Content-Encoding (and Vary) too, or the client
// receives binary garbage.
func TestSidecar_IdempotentReplayKeepsContentEncoding(t *testing.T) {
	for _, routed := range []bool{false, true} {
		t.Run(fmt.Sprintf("routing=%v", routed), func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
			defer cleanup()
			cfg := idempotency.DefaultConfig()
			fixture.sidecar.SetIdempotency(idempotency.NewRedisStore(fixture.rdb, cfg), cfg)
			if routed {
				enableRouting(t, fixture)
			}

			const payload = `{"order":"created"}`
			compressed := gzipBytes(t, payload)
			fixture.upstreamHandler.customFn = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Encoding", "gzip")
				w.Header().Set("Vary", "Accept-Encoding")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write(compressed)
			}

			post := func() *http.Response {
				req := httptest.NewRequest(http.MethodPost, "/api/orders", strings.NewReader(`{"n":1}`))
				req.Header.Set(identity.UserIDHeader, "user-persist")
				req.Header.Set("Idempotency-Key", "k-gzip")
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept-Encoding", "gzip")
				rr := httptest.NewRecorder()
				fixture.sidecar.ServeHTTP(rr, req)
				return rr.Result()
			}

			for i, want := range []string{"created", "replayed"} {
				resp := post()
				if got := resp.Header.Get("X-Idempotency-Status"); got != want {
					t.Fatalf("call %d: X-Idempotency-Status=%q, want %q", i+1, got, want)
				}
				if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
					t.Fatalf("call %d: Content-Encoding=%q, want gzip", i+1, got)
				}
				if got := resp.Header.Get("Vary"); got != "Accept-Encoding" {
					t.Fatalf("call %d: Vary=%q, want Accept-Encoding", i+1, got)
				}
				zr, err := gzip.NewReader(resp.Body)
				if err != nil {
					t.Fatalf("call %d: body is not gzip: %v", i+1, err)
				}
				plain, err := io.ReadAll(zr)
				if err != nil || string(plain) != payload {
					t.Fatalf("call %d: decoded body %q err %v, want %q", i+1, plain, err, payload)
				}
			}
			if calls := fixture.upstreamCalls(); calls != 1 {
				t.Fatalf("upstream called %d times, want 1", calls)
			}
		})
	}
}

// An upstream that dies mid-body has already executed: the truncated body must
// not be stored as complete, and the retry must not run the upstream again.
func TestSidecar_IdempotentUpstreamResetMidBodyNotStoredAsComplete(t *testing.T) {
	for _, routed := range []bool{false, true} {
		t.Run(fmt.Sprintf("routing=%v", routed), func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, false, 30*time.Millisecond, false)
			defer cleanup()
			cfg := idempotency.DefaultConfig()
			fixture.sidecar.SetIdempotency(idempotency.NewRedisStore(fixture.rdb, cfg), cfg)
			if routed {
				enableRouting(t, fixture)
			}

			fixture.upstreamHandler.customFn = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Content-Length", "1000")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"partial":`))
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler) // closes the connection mid-body
			}

			front := httptest.NewServer(fixture.sidecar)
			defer front.Close()
			req, _ := http.NewRequest(http.MethodPost, front.URL+"/api/orders", strings.NewReader(`{"n":1}`))
			req.Header.Set(identity.UserIDHeader, "user-persist")
			req.Header.Set("Idempotency-Key", "k-reset")
			req.Header.Set("Content-Type", "application/json")
			// Headers are still buffered when the body breaks, so the client sees
			// the aborted connection either as a failed request or a failed read;
			// what it must never see is a cleanly finished truncated body.
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_, readErr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if readErr == nil {
					t.Fatal("client read a truncated body without an error")
				}
			}

			retry := postIdempotent(fixture, "k-reset", nil)
			if got := retry.Header().Get("X-Idempotency-Status"); got != "replayed" || retry.Code != http.StatusCreated {
				t.Fatalf("retry: %d X-Idempotency-Status=%q, want 201 replayed", retry.Code, got)
			}
			if retry.Header().Get(idempotency.BodyOmittedHeader) != "true" {
				t.Fatal("retry should replay status without the truncated body")
			}
			if retry.Body.Len() != 0 {
				t.Fatalf("truncated body replayed: %q", retry.Body.String())
			}
			if calls := fixture.upstreamCalls(); calls != 1 {
				t.Fatalf("upstream called %d times, want 1", calls)
			}
		})
	}
}
