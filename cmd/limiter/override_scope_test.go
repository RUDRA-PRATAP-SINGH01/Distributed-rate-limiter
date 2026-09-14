package main

import (
	"net/http"
	"strings"
	"testing"
)

// setOverride POSTs an admin limit override and fails the test unless it is stored.
func (f *testFixture) setOverride(t *testing.T, level, escapedID, body string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.adminURL+"/admin/limits/"+level+"/"+escapedID, strings.NewReader(body))
	req.Header.Set("X-API-Key", f.cfg.AdminAPIKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST override %s/%s: %v", level, escapedID, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("POST override %s/%s: expected 204, got %d", level, escapedID, resp.StatusCode)
	}
}

// check sends an authenticated limiter check and returns the response with its
// body already closed (status and headers stay readable).
func (f *testFixture) check(t *testing.T, path, tenantID, userID string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, f.mainURL+path, nil)
	req.Header.Set("X-API-Key", f.cfg.InternalAPIKey)
	req.Header.Set("X-User-ID", userID)
	if tenantID != "" {
		req.Header.Set("X-Tenant-ID", tenantID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	resp.Body.Close()
	return resp
}

// TestHierarchicalHandler_UserOverrideIsolatedPerTenant: a user override is
// keyed by tenant like the user bucket, so lowering acme's alice to one request
// leaves globex's alice on the static user limit.
func TestHierarchicalHandler_UserOverrideIsolatedPerTenant(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	fixture.setOverride(t, "user", "acme%7Calice", `{"capacity":1,"refill_rate":0.01}`)
	if !fixture.mr.Exists("config:user:acme|alice") {
		t.Fatalf("expected key config:user:acme|alice, got %v", fixture.mr.Keys())
	}
	// A pre-upgrade unscoped override (config:user:<user>) applied to alice in
	// every tenant; after the upgrade it is ignored.
	fixture.mr.HSet("config:user:alice", "capacity", "1", "refill_rate", "0.01")

	const path = "/check_hierarchical?endpoint=/api"
	if resp := fixture.check(t, path, "acme", "alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("acme/alice first check: expected 200, got %d", resp.StatusCode)
	}
	if resp := fixture.check(t, path, "acme", "alice"); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("acme/alice second check: override capacity 1 must deny, got %d", resp.StatusCode)
	}
	for i := 0; i < 3; i++ {
		if resp := fixture.check(t, path, "globex", "alice"); resp.StatusCode != http.StatusOK {
			t.Fatalf("globex/alice check %d: acme's (and the legacy unscoped) override must not apply, got %d", i+1, resp.StatusCode)
		}
	}
}

// TestHierarchicalHandler_RetryAfterUsesOverriddenRate: the hierarchical
// Retry-After follows the refill rates the check ran with. Static rates make it
// ceil(1/0.5)=2; the user override slows the user level to 0.1/s, so 10.
func TestHierarchicalHandler_RetryAfterUsesOverriddenRate(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	fixture.setOverride(t, "user", "acme%7Cbob", `{"capacity":1,"refill_rate":0.1}`)

	const path = "/check_hierarchical?endpoint=/api"
	fixture.check(t, path, "acme", "bob")
	resp := fixture.check(t, path, "acme", "bob")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "10" {
		t.Fatalf("Retry-After = %q, want \"10\" (1 / overridden user rate 0.1)", got)
	}
	if got := resp.Header.Get("X-RateLimit-Limit"); got != "1" {
		t.Fatalf("X-RateLimit-Limit = %q, want \"1\"", got)
	}
}

// TestCheckHandler_HonoursDefaultTenantUserOverride: flat /check carries no
// tenant, so it applies the default tenant's user override to its capacity
// and, for the token bucket, its refill rate (seen in the fallback
// Retry-After). Another tenant's override for the same user does not apply.
func TestCheckHandler_HonoursDefaultTenantUserOverride(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil) // token bucket, capacity 10, rate 1
	defer cleanup()

	fixture.setOverride(t, "user", "default%7Ccarol", `{"capacity":2,"refill_rate":0.01}`)
	fixture.setOverride(t, "user", "acme%7Cdave", `{"capacity":1,"refill_rate":0.01}`)

	for i := 0; i < 2; i++ {
		resp := fixture.check(t, "/check", "", "carol")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("carol check %d: expected 200, got %d", i+1, resp.StatusCode)
		}
		if got := resp.Header.Get("X-RateLimit-Limit"); got != "2" {
			t.Fatalf("carol X-RateLimit-Limit = %q, want the override capacity \"2\"", got)
		}
	}
	resp := fixture.check(t, "/check", "", "carol")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("carol third check: override capacity 2 must deny, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "100" {
		t.Fatalf("carol Retry-After = %q, want \"100\" (1 / overridden rate 0.01)", got)
	}

	for i := 0; i < 3; i++ {
		resp := fixture.check(t, "/check", "", "dave")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("dave check %d: acme's override must not apply to flat /check, got %d", i+1, resp.StatusCode)
		}
		if got := resp.Header.Get("X-RateLimit-Limit"); got != "10" {
			t.Fatalf("dave X-RateLimit-Limit = %q, want the static \"10\"", got)
		}
	}
}

// TestCheckHandler_SlidingWindowHonoursUserOverride: the sliding window takes
// the override capacity as its per-window limit (the window stays WINDOW_SEC).
func TestCheckHandler_SlidingWindowHonoursUserOverride(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) { c.Algorithm = "sliding" })
	defer cleanup()

	fixture.setOverride(t, "user", "default%7Cerin", `{"capacity":1}`)

	if resp := fixture.check(t, "/check", "", "erin"); resp.StatusCode != http.StatusOK {
		t.Fatalf("first check: expected 200, got %d", resp.StatusCode)
	}
	resp := fixture.check(t, "/check", "", "erin")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second check: override limit 1 must deny, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-RateLimit-Limit"); got != "1" {
		t.Fatalf("X-RateLimit-Limit = %q, want \"1\"", got)
	}
}
