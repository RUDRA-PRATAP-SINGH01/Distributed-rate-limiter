package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
)

// Test Suite 7: Denial cache
func TestSidecar_DenialCache(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 50*time.Millisecond, false)
	defer cleanup()

	// Initial denial
	fixture.limiterHandler.allowed = false
	fixture.limiterHandler.limit = 5
	fixture.limiterHandler.remaining = 0

	req1 := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req1.Header.Set(identity.UserIDHeader, "user-denied-cache")
	rr1 := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr1, req1)

	if rr1.Result().StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected HTTP 429, got %d", rr1.Result().StatusCode)
	}
	if fixture.limiterHandler.callCount != 1 {
		t.Fatalf("expected 1 call to central limiter, got %d", fixture.limiterHandler.callCount)
	}

	// Repeated identical request within TTL -> should serve from cache
	req2 := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req2.Header.Set(identity.UserIDHeader, "user-denied-cache")
	rr2 := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr2, req2)

	if rr2.Result().StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected cached denial to return HTTP 429, got %d", rr2.Result().StatusCode)
	}
	if fixture.limiterHandler.callCount != 1 {
		t.Fatalf("expected limiter call count unchanged (1), got %d (served from cache)", fixture.limiterHandler.callCount)
	}

	// Wait past TTL expiry (50ms)
	time.Sleep(70 * time.Millisecond)

	// Post-expiry request -> should query central limiter again
	req3 := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req3.Header.Set(identity.UserIDHeader, "user-denied-cache")
	rr3 := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr3, req3)

	if rr3.Result().StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected post-expiry HTTP 429, got %d", rr3.Result().StatusCode)
	}
	if fixture.limiterHandler.callCount != 2 {
		t.Fatalf("expected limiter called again after expiry, got count %d", fixture.limiterHandler.callCount)
	}
}

// Test Suite 8: Allowance cache (verify it is not implemented for allowances)
func TestSidecar_AllowanceCache(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 50*time.Millisecond, false)
	defer cleanup()

	// Rate limiter allows
	fixture.limiterHandler.allowed = true

	// Call 1
	req1 := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req1.Header.Set(identity.UserIDHeader, "user-allowed-cache")
	rr1 := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr1, req1)

	if rr1.Result().StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d", rr1.Result().StatusCode)
	}
	if fixture.limiterHandler.callCount != 1 {
		t.Fatalf("expected 1 call to central limiter, got %d", fixture.limiterHandler.callCount)
	}

	// Call 2 (identical request, within TTL) -> should NOT serve from cache and call limiter again
	req2 := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req2.Header.Set(identity.UserIDHeader, "user-allowed-cache")
	rr2 := httptest.NewRecorder()
	fixture.sidecar.ServeHTTP(rr2, req2)

	if rr2.Result().StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d", rr2.Result().StatusCode)
	}
	if fixture.limiterHandler.callCount != 2 {
		t.Fatalf("expected limiter called again (2), got %d (allowed responses must not be cached)", fixture.limiterHandler.callCount)
	}
}

// Test Suite 18: Cache key isolation
func TestSidecar_CacheIsolation(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 100*time.Millisecond, true) // useHierarchical = true
	defer cleanup()

	// Verify tenant/user string concatenated collision protection due to pipe separator
	// Case 1: tenant="ab", user="c", path="/v1"
	// Case 2: tenant="a", user="bc", path="/v1"
	reqA := httptest.NewRequest(http.MethodGet, "/v1", nil)
	reqA.Header.Set("X-Tenant-ID", "ab")
	keyA := cacheKeyFor(t, fixture.sidecar, reqA, "c") // "ab|c|/v1"

	reqB := httptest.NewRequest(http.MethodGet, "/v1", nil)
	reqB.Header.Set("X-Tenant-ID", "a")
	keyB := cacheKeyFor(t, fixture.sidecar, reqB, "bc") // "a|bc|/v1"

	if keyA == keyB {
		t.Fatalf("cache key collision: keyA %q equals keyB %q", keyA, keyB)
	}
}

// Test Suite 9: Cache sweeper
func TestSidecar_CacheSweeper(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 50*time.Millisecond, false)
	defer cleanup()

	// Insert unexpired and expired items
	now := time.Now()
	fixture.sidecar.storeDenial("expired-key", CacheEntry{
		Allowed:   false,
		ExpiresAt: now.Add(-10 * time.Millisecond),
	})
	fixture.sidecar.storeDenial("unexpired-key", CacheEntry{
		Allowed:   false,
		ExpiresAt: now.Add(10 * time.Second),
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start sweeper with 5ms interval
	fixture.sidecar.StartCacheSweeper(ctx, 5*time.Millisecond)

	// Wait for a sweep cycle to occur
	time.Sleep(20 * time.Millisecond)

	// Check if expired key is physically removed
	if _, ok := fixture.sidecar.cache.Load("expired-key"); ok {
		t.Error("expired key was not physically removed by cache sweeper")
	}

	// Check if unexpired key is still present
	if _, ok := fixture.sidecar.cache.Load("unexpired-key"); !ok {
		t.Error("unexpired key was incorrectly removed by cache sweeper")
	}
	if n := fixture.sidecar.cacheSize.Load(); n != 1 {
		t.Errorf("cacheSize = %d after sweep, want 1", n)
	}

	// Cancel context to stop sweeper cleanly
	cancel()
	time.Sleep(10 * time.Millisecond)
}

func TestSidecar_AllowsNeverStoredInCache(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 50*time.Millisecond, false)
	defer cleanup()

	fixture.limiterHandler.allowed = true
	fixture.limiterHandler.limit = 10
	fixture.limiterHandler.remaining = 9

	// Send 50 allowed requests for distinct users
	for i := 0; i < 50; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
		req.Header.Set(identity.UserIDHeader, fmt.Sprintf("user-allowed-%d", i))
		rr := httptest.NewRecorder()
		fixture.sidecar.ServeHTTP(rr, req)
		if rr.Result().StatusCode != http.StatusOK {
			t.Fatalf("expected HTTP 200, got %d", rr.Result().StatusCode)
		}
	}

	// Verify that 0 allowed entries entered the cache map (H-02)
	cacheSize := 0
	fixture.sidecar.cache.Range(func(key, value interface{}) bool {
		cacheSize++
		return true
	})
	if cacheSize != 0 {
		t.Fatalf("expected 0 entries in cache for allowed requests, got %d", cacheSize)
	}
}

func TestSidecar_DenialCacheInsertCap(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, time.Hour, false)
	defer cleanup()

	fixture.sidecar.maxCacheSize = 8
	fixture.limiterHandler.allowed = false
	fixture.limiterHandler.limit = 5
	fixture.limiterHandler.remaining = 0

	for i := 0; i < 20; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
		req.Header.Set(identity.UserIDHeader, fmt.Sprintf("user-cap-%d", i))
		rr := httptest.NewRecorder()
		fixture.sidecar.ServeHTTP(rr, req)
		if rr.Result().StatusCode != http.StatusTooManyRequests {
			t.Fatalf("expected HTTP 429, got %d", rr.Result().StatusCode)
		}
	}

	cacheSize := 0
	fixture.sidecar.cache.Range(func(key, value interface{}) bool {
		cacheSize++
		return true
	})
	if cacheSize > 8 {
		t.Fatalf("expected denial cache cap of 8, got %d entries", cacheSize)
	}
}

func cacheEntries(s *Sidecar) int64 {
	var n int64
	s.cache.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}

func denialRequest(s *Sidecar, user string) int {
	req := httptest.NewRequest(http.MethodGet, "/api/data", nil)
	req.Header.Set(identity.UserIDHeader, user)
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, req)
	return rr.Code
}

// Expired denials leave through the lookup path or the sweeper, and both must
// give their slot back.
func TestSidecar_DenialCacheCounterReturnsToZero(t *testing.T) {
	const n = 20
	for _, path := range []string{"lookup", "sweeper"} {
		t.Run(path, func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, false, 20*time.Millisecond, false)
			defer cleanup()
			fixture.sidecar.SetLimiterCircuit(nil)
			fixture.limiterHandler.allowed = false

			for i := 0; i < n; i++ {
				if code := denialRequest(fixture.sidecar, fmt.Sprintf("user-exp-%d", i)); code != http.StatusTooManyRequests {
					t.Fatalf("expected 429, got %d", code)
				}
			}
			if got := fixture.sidecar.cacheSize.Load(); got != n {
				t.Fatalf("cacheSize = %d after %d denials, want %d", got, n, n)
			}

			time.Sleep(30 * time.Millisecond)
			if path == "sweeper" {
				fixture.sidecar.sweepExpiredDenials(time.Now())
			} else {
				fixture.limiterHandler.mu.Lock()
				fixture.limiterHandler.allowed = true
				fixture.limiterHandler.mu.Unlock()
				for i := 0; i < n; i++ {
					if code := denialRequest(fixture.sidecar, fmt.Sprintf("user-exp-%d", i)); code != http.StatusOK {
						t.Fatalf("expected 200 after expiry, got %d", code)
					}
				}
			}

			if got := fixture.sidecar.cacheSize.Load(); got != 0 {
				t.Fatalf("cacheSize = %d after expiry, want 0", got)
			}
			if got := cacheEntries(fixture.sidecar); got != 0 {
				t.Fatalf("cache holds %d entries after expiry, want 0", got)
			}
		})
	}
}

func TestSidecar_StoreDenialCountsKeysNotWrites(t *testing.T) {
	tests := []struct {
		name     string
		keys     int // distinct keys among the writers
		capacity int64
		want     int64
	}{
		{"100 writers one key", 1, 10, 1},
		{"100 writers distinct keys under cap", 100, 1000, 100},
		{"100 writers distinct keys over cap", 100, 10, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Sidecar{maxCacheSize: tt.capacity}
			entry := CacheEntry{ExpiresAt: time.Now().Add(time.Hour)}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := 0; i < 100; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					s.storeDenial(fmt.Sprintf("key-%d", i%tt.keys), entry)
				}()
			}
			close(start)
			wg.Wait()

			if got := s.cacheSize.Load(); got != tt.want {
				t.Fatalf("cacheSize = %d, want %d", got, tt.want)
			}
			if got := cacheEntries(s); got != tt.want {
				t.Fatalf("cache holds %d entries, want %d", got, tt.want)
			}
		})
	}
}

// Once the cap is reached and those denials expire, new denials must be
// cached again instead of the cache staying full until restart.
func TestSidecar_DenialCacheRecoversAfterCapAndExpiry(t *testing.T) {
	fixture, cleanup := newTestFixture(t, false, 20*time.Millisecond, false)
	defer cleanup()
	fixture.sidecar.SetLimiterCircuit(nil)
	fixture.sidecar.maxCacheSize = 4
	fixture.limiterHandler.allowed = false

	for i := 0; i < 4; i++ {
		denialRequest(fixture.sidecar, fmt.Sprintf("user-cap-%d", i))
	}
	if got := fixture.sidecar.cacheSize.Load(); got != 4 {
		t.Fatalf("cacheSize = %d, want cap 4", got)
	}

	// The cap's users come back after expiry and are allowed: their lookups evict.
	time.Sleep(30 * time.Millisecond)
	fixture.limiterHandler.mu.Lock()
	fixture.limiterHandler.allowed = true
	fixture.limiterHandler.mu.Unlock()
	for i := 0; i < 4; i++ {
		denialRequest(fixture.sidecar, fmt.Sprintf("user-cap-%d", i))
	}

	fixture.limiterHandler.mu.Lock()
	fixture.limiterHandler.allowed = false
	fixture.limiterHandler.mu.Unlock()
	fixture.sidecar.ttl = time.Hour
	denialRequest(fixture.sidecar, "user-fresh")
	calls := limiterCalls(fixture)
	if code := denialRequest(fixture.sidecar, "user-fresh"); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", code)
	}
	if after := limiterCalls(fixture); after != calls {
		t.Fatalf("limiter calls went %d -> %d; the fresh denial was not cached", calls, after)
	}
}

func TestSidecar_EvictKeepsFreshEntry(t *testing.T) {
	s := &Sidecar{}
	stale := CacheEntry{ExpiresAt: time.Now().Add(-time.Second)}
	s.storeDenial("k", stale)
	staleVal, _ := s.cache.Load("k")

	// A concurrent request refreshes the denial before the stale eviction lands.
	s.storeDenial("k", CacheEntry{ExpiresAt: time.Now().Add(time.Hour)})
	s.evictCacheEntry("k", staleVal)

	if _, ok := s.cache.Load("k"); !ok {
		t.Fatal("evicting a stale value removed the fresh denial")
	}
	if got := s.cacheSize.Load(); got != 1 {
		t.Fatalf("cacheSize = %d, want 1", got)
	}
}

// Concurrent stores, lookups and sweeps never drive the counter negative or
// let it drift from the real number of keys.
func TestSidecar_DenialCacheCounterUnderChurn(t *testing.T) {
	s := &Sidecar{maxCacheSize: 6}
	var (
		wg       sync.WaitGroup
		negative atomic.Bool
	)
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				key := fmt.Sprintf("key-%d", (g+i)%8)
				switch i % 3 {
				case 0:
					s.storeDenial(key, CacheEntry{ExpiresAt: time.Now().Add(time.Duration(i%2) * time.Hour)})
				case 1:
					if v, ok := s.cache.Load(key); ok && !time.Now().Before(v.(CacheEntry).ExpiresAt) {
						s.evictCacheEntry(key, v)
					}
				default:
					s.sweepExpiredDenials(time.Now())
				}
				if s.cacheSize.Load() < 0 {
					negative.Store(true)
				}
			}
		}()
	}
	wg.Wait()

	if negative.Load() {
		t.Fatal("cacheSize went negative")
	}
	if got, want := s.cacheSize.Load(), cacheEntries(s); got != want {
		t.Fatalf("cacheSize = %d, cache holds %d entries", got, want)
	}
	s.sweepExpiredDenials(time.Now().Add(2 * time.Hour))
	if got := s.cacheSize.Load(); got != 0 {
		t.Fatalf("cacheSize = %d after sweeping everything, want 0", got)
	}
}

// cacheKeyFor resolves the tenant the way ServeHTTP does, then builds the key.
func cacheKeyFor(t *testing.T, s *Sidecar, r *http.Request, userID string) string {
	t.Helper()
	tenantID, err := identity.ResolveTenantID(r, s.allowQueryUserID)
	if err != nil {
		t.Fatalf("resolve tenant: %v", err)
	}
	return s.cacheKey(r, tenantID, userID)
}
