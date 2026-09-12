package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
)

func TestCheckHandler_TokenBucket(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.Algorithm = "token"
		c.Capacity = 3
		c.RefillRate = 0.1 // very slow refill so it's deterministic
	})
	defer cleanup()

	// 1. Successive requests within capacity
	for i := 0; i < 3; i++ {
		req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check", nil)
		if err != nil {
			t.Fatalf("failed to create request: %v", err)
		}
		req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
		req.Header.Set("X-User-ID", "alice-token")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("failed to perform request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected HTTP 200 OK, got %d", resp.StatusCode)
		}

		var body map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("failed to decode JSON response: %v", err)
		}
		if body["allowed"] != true {
			t.Errorf("expected allowed=true, got allowed=%v", body["allowed"])
		}

		remHeader := resp.Header.Get("X-RateLimit-Remaining")
		if remHeader == "" {
			t.Error("missing X-RateLimit-Remaining header")
		}
	}

	// 2. Denied request (Limit Exceeded)
	req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
	req.Header.Set("X-User-ID", "alice-token")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed to perform request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("expected HTTP 429 Too Many Requests, got %d", resp.StatusCode)
	}

	retryAfter := resp.Header.Get("Retry-After")
	if retryAfter == "" {
		t.Error("expected Retry-After header on 429 response")
	}

	// 3. Prove correct algorithm key in Redis (rate:flat:alice-token)
	exists, err := fixture.rdb.Exists(context.Background(), "rate:flat:alice-token").Result()
	if err != nil {
		t.Fatalf("failed to check Redis key: %v", err)
	}
	if exists == 0 {
		t.Error("expected Token Bucket key 'rate:flat:alice-token' to exist in Redis, but it does not")
	}
}

func TestCheckHandler_SlidingWindow(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.Algorithm = "sliding"
		c.Capacity = 2
		c.WindowSec = 60
	})
	defer cleanup()

	for i := 0; i < 2; i++ {
		req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check", nil)
		if err != nil {
			t.Fatalf("failed to create request: %v", err)
		}
		req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
		req.Header.Set("X-User-ID", "bob-sliding")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("failed to perform request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected HTTP 200 OK, got %d", resp.StatusCode)
		}
	}

	// Denied request
	req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
	req.Header.Set("X-User-ID", "bob-sliding")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed to perform request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("expected HTTP 429, got %d", resp.StatusCode)
	}

	// Prove correct algorithm key in Redis (sw:bob-sliding)
	exists, err := fixture.rdb.Exists(context.Background(), "sw:bob-sliding").Result()
	if err != nil {
		t.Fatalf("failed to check Redis key: %v", err)
	}
	if exists == 0 {
		t.Error("expected Sliding Window key 'sw:bob-sliding' to exist in Redis, but it does not")
	}
}

func TestCheckHandler_BadRequests(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	t.Run("missing_identity", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check", nil)
		if err != nil {
			t.Fatalf("failed to create request: %v", err)
		}
		req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
		// Missing X-User-ID header

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("failed to perform request: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("expected HTTP 400 Bad Request, got %d", resp.StatusCode)
		}
	})

	t.Run("duplicate_query_params", func(t *testing.T) {
		// If query params are duplicate, ResolveUserID might use the first or error
		req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check?user_id=alice&user_id=bob", nil)
		if err != nil {
			t.Fatalf("failed to create request: %v", err)
		}
		req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("failed to perform request: %v", err)
		}
		defer resp.Body.Close()

		// Should either error (400) or resolve to one. Let's verify actual behavior.
		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
			t.Errorf("expected 200 or 400, got %d", resp.StatusCode)
		}
	})

	t.Run("malformed_url_encoding", func(t *testing.T) {
		// Path with percent signs that aren't followed by hex
		u, _ := url.Parse(fixture.mainURL + "/check?user_id=%zz")
		req := &http.Request{
			Method: http.MethodGet,
			URL:    u,
			Header: make(http.Header),
		}
		req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)

		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("expected HTTP 400 on malformed URL encoding, got %d", resp.StatusCode)
			}
		}
	})
}

// TestCheckHandlers_IdempotentReplayParamConsumesQuota proves ?idempotent_replay=true
// is not a free pass: with capacity N, the (N+1)th request carrying the param is
// denied on both /check and /check_hierarchical.
func TestCheckHandlers_IdempotentReplayParamConsumesQuota(t *testing.T) {
	const capacity = 3
	tests := []struct {
		name string
		path string
	}{
		{"flat check", "/check?idempotent_replay=true"},
		{"hierarchical check", "/check_hierarchical?endpoint=/api/replay&idempotent_replay=true"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, func(c *Config) {
				c.Capacity = capacity
				c.RefillRate = 0.001
				c.EnableHierarchical = true
				c.GlobalCapacity = 1000
				c.TenantCapacity = 1000
				c.UserCapacity = capacity
				c.UserRefillRate = 0.001
				c.EndpointCapacity = 1000
			})
			defer cleanup()

			headers := map[string]string{"X-User-ID": "replay-user", "X-Tenant-ID": "t1"}
			for i := 1; i <= capacity; i++ {
				if got := fixture.get(t, tc.path, headers); got != http.StatusOK {
					t.Fatalf("request %d: expected 200, got %d", i, got)
				}
			}
			if got := fixture.get(t, tc.path, headers); got != http.StatusTooManyRequests {
				t.Fatalf("request %d with idempotent_replay=true: expected 429, got %d", capacity+1, got)
			}
		})
	}
}

// TestCheckHandlers_InvalidUserIDRejected proves a user ID that fails
// identity.ValidateID gets 400 on both check paths before any Redis access:
// no bucket is created, no quota is consumed and no audit event is written.
func TestCheckHandlers_InvalidUserIDRejected(t *testing.T) {
	invalid := []string{
		strings.Repeat("a", identity.MaxIDLength+1),
		"a b",
		"a{b}",
		"{audit}x",
		"a|{b}",
		"a/b",
		"a\tb",
	}
	paths := []string{"/check", "/check_hierarchical?endpoint=/api/x"}
	for _, path := range paths {
		for _, id := range invalid {
			for _, viaQuery := range []bool{false, true} {
				name := fmt.Sprintf("%s/%q/query=%v", path, id, viaQuery)
				t.Run(name, func(t *testing.T) {
					fixture, cleanup := newTestFixture(t, nil)
					defer cleanup()

					u := fixture.mainURL + path
					req, err := http.NewRequest(http.MethodGet, u, nil)
					if err != nil {
						t.Fatal(err)
					}
					if viaQuery {
						q := req.URL.Query()
						q.Set("user_id", id)
						req.URL.RawQuery = q.Encode()
					} else {
						req.Header.Set("X-User-ID", id)
					}
					req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					defer resp.Body.Close()

					if resp.StatusCode != http.StatusBadRequest {
						t.Fatalf("expected 400, got %d", resp.StatusCode)
					}
					var body map[string]string
					if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || !strings.Contains(body["error"], "user id") {
						t.Fatalf("expected JSON error naming the user id, got %v (%v)", body, err)
					}
					if keys := fixture.mr.Keys(); len(keys) != 0 {
						t.Fatalf("invalid user ID must not touch Redis, found keys %v", keys)
					}
				})
			}
		}
	}
}

// TestCheckHandlers_EmailStyleUserIDAllowed keeps '@' and '+' IDs and IdP
// subjects with '|' (Auth0 "auth0|...") working.
func TestCheckHandlers_EmailStyleUserIDAllowed(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()
	for _, path := range []string{"/check", "/check_hierarchical?endpoint=/api/x"} {
		for _, id := range []string{"bob@example.com", "x+y@z.io", "auth0|abc"} {
			if got := fixture.get(t, path, map[string]string{"X-User-ID": id}); got != http.StatusOK {
				t.Errorf("%s user %q: expected 200, got %d", path, id, got)
			}
		}
	}
	if !fixture.mr.Exists("rate:user:default|bob@example.com") {
		t.Errorf("expected hierarchical user bucket for bob@example.com, keys: %v", fixture.mr.Keys())
	}
	if !fixture.mr.Exists("rate:user:default|auth0|abc") {
		t.Errorf("expected hierarchical user bucket for auth0|abc, keys: %v", fixture.mr.Keys())
	}
}
