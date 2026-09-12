package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/limiter"
	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/redistest"
)

// tokenLimiter is a /check double holding a fixed number of tokens. It spends
// a token on arrival and then waits for release, so concurrent requests are
// all in flight at once.
type tokenLimiter struct {
	tokens  atomic.Int64
	calls   atomic.Int64
	release chan struct{}
}

func (l *tokenLimiter) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	l.calls.Add(1)
	allowed := l.tokens.Add(-1) >= 0
	<-l.release
	w.Header().Set("X-RateLimit-Limit", "10")
	if !allowed {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"allowed":false}`))
		return
	}
	_, _ = w.Write([]byte(`{"allowed":true}`))
}

func limiterCalls(f *testFixture) int {
	f.limiterHandler.mu.Lock()
	defer f.limiterHandler.mu.Unlock()
	return f.limiterHandler.callCount
}

func upstreamCalls(f *testFixture) int {
	f.upstreamHandler.mu.Lock()
	defer f.upstreamHandler.mu.Unlock()
	return f.upstreamHandler.callCount
}

type burstResult struct{ allowed, denied, other int64 }

// burst fires n concurrent requests per user at the sidecar and tallies statuses.
func burst(t *testing.T, s *Sidecar, n int, users ...string) burstResult {
	t.Helper()
	var (
		allowed, denied, other atomic.Int64
		wg                     sync.WaitGroup
	)
	start := make(chan struct{})
	for _, user := range users {
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
				req.Header.Set(identity.UserIDHeader, user)
				rr := httptest.NewRecorder()
				s.ServeHTTP(rr, req)
				switch rr.Code {
				case http.StatusOK:
					allowed.Add(1)
				case http.StatusTooManyRequests:
					denied.Add(1)
				default:
					other.Add(1)
				}
			}()
		}
	}
	close(start)
	wg.Wait()
	return burstResult{allowed.Load(), denied.Load(), other.Load()}
}

// C-04: concurrent requests for one user must never share a limiter result.
// With K tokens left, exactly K of 100 simultaneous requests reach upstream.
func TestSidecar_ConcurrentRequestsEachSpendAToken(t *testing.T) {
	const n = 100
	for _, k := range []int64{0, 1, 5, 50, 100} {
		t.Run(fmt.Sprintf("tokens=%d", k), func(t *testing.T) {
			// 1ns TTL: a cached denial is already expired, so every request reaches the limiter.
			fixture, cleanup := newTestFixture(t, false, time.Nanosecond, false)
			defer cleanup()
			fixture.sidecar.SetLimiterCircuit(nil)

			lim := &tokenLimiter{release: make(chan struct{})}
			lim.tokens.Store(k)
			limSrv := httptest.NewServer(lim)
			defer limSrv.Close()
			fixture.sidecar.limiterURL = limSrv.URL

			go func() {
				// Hold responses until the burst is in flight; requests arriving later pass straight through.
				time.Sleep(50 * time.Millisecond)
				close(lim.release)
			}()
			got := burst(t, fixture.sidecar, n, "user-burst")

			if got.other != 0 {
				t.Fatalf("unexpected non-200/429 responses: %d", got.other)
			}
			if got.allowed != k || got.denied != n-k {
				t.Fatalf("allowed=%d denied=%d, want allowed=%d denied=%d", got.allowed, got.denied, k, n-k)
			}
			if calls := lim.calls.Load(); calls != n {
				t.Fatalf("limiter calls = %d, want %d (one per request)", calls, n)
			}
			if upstream := upstreamCalls(fixture); int64(upstream) != k {
				t.Fatalf("upstream calls = %d, want %d", upstream, k)
			}
		})
	}
}

// Same property end to end: the sidecar in front of the Redis Lua token bucket.
func TestSidecar_ConcurrentBurstAgainstRedisTokenBucket(t *testing.T) {
	const (
		n        = 100
		capacity = 5
	)
	fixture, cleanup := newTestFixture(t, false, 100*time.Millisecond, false)
	defer cleanup()
	fixture.sidecar.SetLimiterCircuit(nil)

	// 0.1 tokens/s refills well under one token during the test, so capacity is all
	// there is. Slower rates store sub-1e-4 refills like "3e-06", which the miniredis
	// Lua engine (gopher-lua) cannot tonumber(), so it resets the bucket. Real Redis is fine.
	bucket := limiter.NewRedisAtomicTokenBucket(redistest.Start(t).Client(t), capacity, 0.1)
	limSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, remaining, err := bucket.Allow(r.Context(), r.Header.Get(identity.UserIDHeader))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-RateLimit-Limit", fmt.Sprint(capacity))
		w.Header().Set("X-RateLimit-Remaining", fmt.Sprint(remaining))
		if !ok {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"allowed":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"allowed":true}`))
	}))
	defer limSrv.Close()
	fixture.sidecar.limiterURL = limSrv.URL

	got := burst(t, fixture.sidecar, n, "user-redis-burst")

	if got.other != 0 {
		t.Fatalf("unexpected non-200/429 responses: %d", got.other)
	}
	if got.allowed != capacity || got.denied != n-capacity {
		t.Fatalf("allowed=%d denied=%d, want allowed=%d denied=%d", got.allowed, got.denied, capacity, n-capacity)
	}
}

// Concurrent misses for a denied user all get 429, none reach upstream, and the
// denial is cached exactly once.
func TestSidecar_ConcurrentDenialCacheMiss(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, time.Hour, false)
	defer cleanup()

	fixture.limiterHandler.allowed = false
	fixture.limiterHandler.limit = 5
	fixture.limiterHandler.remaining = 0
	blockChan := make(chan struct{})
	fixture.limiterHandler.blockChan = blockChan

	const n = 50
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(blockChan)
	}()
	got := burst(t, fixture.sidecar, n, "user-denied-burst")

	if got.other != 0 || got.allowed != 0 || got.denied != n {
		t.Fatalf("allowed=%d denied=%d other=%d, want all %d denied", got.allowed, got.denied, got.other, n)
	}
	calls := limiterCalls(fixture)
	if calls < 1 || calls > n {
		t.Fatalf("limiter calls = %d, want 1..%d", calls, n)
	}
	if upstream := upstreamCalls(fixture); upstream != 0 {
		t.Fatalf("upstream should not be called, got %d", upstream)
	}
	if size := fixture.sidecar.cacheSize.Load(); size != 1 {
		t.Fatalf("cacheSize = %d, want 1 (one key, however many concurrent stores)", size)
	}

	// The cached denial now answers without a limiter call.
	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set(identity.UserIDHeader, "user-denied-burst")
	rr := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("expected cached 429, got %d", rr.Code)
	}
	if after := limiterCalls(fixture); after != calls {
		t.Fatalf("limiter calls went %d -> %d; cached denial should answer", calls, after)
	}
}

// Concurrent requests from different users each make their own limiter call.
func TestSidecar_ConcurrentUsersEachCallLimiter(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 100*time.Millisecond, false)
	defer cleanup()
	fixture.sidecar.SetLimiterCircuit(nil)

	blockChan := make(chan struct{})
	fixture.limiterHandler.blockChan = blockChan
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(blockChan)
	}()

	const n = 100
	got := burst(t, fixture.sidecar, n, "user-A", "user-B")

	if got.other != 0 || got.allowed != 2*n {
		t.Fatalf("allowed=%d denied=%d other=%d, want %d allowed", got.allowed, got.denied, got.other, 2*n)
	}
	if calls := limiterCalls(fixture); calls != 2*n {
		t.Fatalf("limiter calls = %d, want %d (one per request)", calls, 2*n)
	}
}
