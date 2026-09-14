package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

func TestHierarchicalHandler_Basic(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.EnableHierarchical = true
		c.GlobalCapacity = 100
		c.TenantCapacity = 50
		c.UserCapacity = 5
		c.EndpointCapacity = 2
	})
	defer cleanup()

	// 1. Successive calls within capacity limits
	for i := 0; i < 2; i++ {
		req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check_hierarchical?endpoint=/api/v1/resource", nil)
		if err != nil {
			t.Fatalf("failed to create request: %v", err)
		}
		req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
		req.Header.Set("X-User-ID", "alice-hier")
		req.Header.Set("X-Tenant-ID", "tenant-1")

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
	}

	// 2. Denied request due to Endpoint limit (capacity = 2)
	req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check_hierarchical?endpoint=/api/v1/resource", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
	req.Header.Set("X-User-ID", "alice-hier")
	req.Header.Set("X-Tenant-ID", "tenant-1")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed to perform request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusTooManyRequests {
		t.Errorf("expected HTTP 429 Too Many Requests, got %d", resp.StatusCode)
	}

	// 3. Namespace isolation: another user or endpoint under the same tenant should still have budget
	reqOther, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check_hierarchical?endpoint=/other/v2/thing", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	reqOther.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
	reqOther.Header.Set("X-User-ID", "alice-hier")
	reqOther.Header.Set("X-Tenant-ID", "tenant-1")

	respOther, err := http.DefaultClient.Do(reqOther)
	if err != nil {
		t.Fatalf("failed to perform request: %v", err)
	}
	defer respOther.Body.Close()

	if respOther.StatusCode != http.StatusOK {
		t.Errorf("expected other endpoint to be allowed (HTTP 200), got %d", respOther.StatusCode)
	}
}

func TestHierarchicalHandler_DefaultFallbacks(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.EnableHierarchical = true
	})
	defer cleanup()

	// Missing tenant ID and endpoint path should fall back to defaults
	req, err := http.NewRequest(http.MethodGet, fixture.mainURL+"/check_hierarchical", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
	req.Header.Set("X-User-ID", "user-default-hier")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("failed to perform request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected HTTP 200 OK with defaults, got %d", resp.StatusCode)
	}

	// Verify default keys exist in Redis: rate:tenant:default, rate:user:default|<user> and rate:endpoint:default|/default
	existsTenant, _ := fixture.rdb.Exists(context.Background(), "rate:tenant:default").Result()
	existsEndpoint, _ := fixture.rdb.Exists(context.Background(), "rate:endpoint:default|/default").Result()
	existsUser, _ := fixture.rdb.Exists(context.Background(), "rate:user:default|user-default-hier").Result()

	if existsTenant == 0 {
		t.Error("expected tenant key 'rate:tenant:default' to exist in Redis")
	}
	if existsUser == 0 {
		t.Error("expected user key 'rate:user:default|user-default-hier' to exist in Redis")
	}
	if existsEndpoint == 0 {
		t.Error("expected endpoint key 'rate:endpoint:default|/default' to exist in Redis")
	}
}

func TestHierarchicalHandler_QueryTenantIgnoredWhenDisallowed(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.EnableHierarchical = true
		c.AllowQueryUserID = false
		c.GlobalCapacity = 1000
		c.TenantCapacity = 2
		c.UserCapacity = 100
		c.EndpointCapacity = 100
	})
	defer cleanup()

	do := func(user, tenantHeader, rawQuery string) int {
		u := fixture.mainURL + "/check_hierarchical?endpoint=/api/x"
		if rawQuery != "" {
			u += "&" + rawQuery
		}
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-API-Key", fixture.cfg.InternalAPIKey)
		req.Header.Set("X-User-ID", user)
		if tenantHeader != "" {
			req.Header.Set("X-Tenant-ID", tenantHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if got := do("alice", "victim", ""); got != http.StatusOK {
		t.Fatalf("seed 1: got %d", got)
	}
	if got := do("alice", "victim", ""); got != http.StatusOK {
		t.Fatalf("seed 2: got %d", got)
	}
	if got := do("alice", "victim", ""); got != http.StatusTooManyRequests {
		t.Fatalf("victim tenant should be exhausted, got %d", got)
	}
	if got := do("bob", "", "tenant_id=victim"); got != http.StatusOK {
		t.Fatalf("?tenant_id= must be ignored when ALLOW_QUERY_USER_ID=false, got %d", got)
	}
	if got := do("carol", "bad tenant", ""); got != http.StatusBadRequest {
		t.Fatalf("invalid tenant header must 400, got %d", got)
	}
}

func TestHierarchicalKeys_TenantScopedAndUnambiguous(t *testing.T) {
	tests := []struct {
		name             string
		tenantA, userA   string
		tenantB, userB   string
		endpointA, endpB string
	}{
		{"same user in two tenants", "tenant-a", "alice", "tenant-b", "alice", "/x", "/x"},
		{"colon in tenant vs colon in user", "a:b", "c", "a", "b:c", "/x", "/x"},
		{"colon in tenant vs colon in endpoint", "a:b", "u", "a", "u", "/x", "b:/x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := hierarchicalKeys(tc.tenantA, tc.userA, tc.endpointA)
			b := hierarchicalKeys(tc.tenantB, tc.userB, tc.endpB)
			if a[2] == b[2] && a[3] == b[3] {
				t.Fatalf("keys collide: %v vs %v", a, b)
			}
			if tc.userA == tc.userB && a[2] == b[2] {
				t.Fatalf("user key %q shared across tenants %q and %q", a[2], tc.tenantA, tc.tenantB)
			}
		})
	}
	if got, want := hierarchicalKeys("t1", "u1", "/e")[2], "rate:user:t1|u1"; got != want {
		t.Fatalf("user key = %q, want %q", got, want)
	}
	if got, want := hierarchicalKeys("t1", "u1", "/e")[3], "rate:endpoint:t1|/e"; got != want {
		t.Fatalf("endpoint key = %q, want %q", got, want)
	}
}

// TestHierarchicalHandler_UserBucketIsolatedPerTenant exhausts one tenant's user
// bucket and checks the other identity still has its own quota.
func TestHierarchicalHandler_UserBucketIsolatedPerTenant(t *testing.T) {
	tests := []struct {
		name           string
		tenantA, userA string
		tenantB, userB string
	}{
		{"same user id in two tenants", "tenant-a", "alice", "tenant-b", "alice"},
		{"tenant a:b user c vs tenant a user b:c", "a:b", "c", "a", "b:c"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fixture, cleanup := newTestFixture(t, func(c *Config) {
				c.EnableHierarchical = true
				c.GlobalCapacity = 1000
				c.TenantCapacity = 1000
				c.UserCapacity = 2
				c.UserRefillRate = 0.001
				c.EndpointCapacity = 1000
			})
			defer cleanup()

			path := "/check_hierarchical?endpoint=/api/iso"
			a := map[string]string{"X-Tenant-ID": tc.tenantA, "X-User-ID": tc.userA}
			b := map[string]string{"X-Tenant-ID": tc.tenantB, "X-User-ID": tc.userB}
			for i := 1; i <= 2; i++ {
				if got := fixture.get(t, path, a); got != http.StatusOK {
					t.Fatalf("A request %d: expected 200, got %d", i, got)
				}
			}
			if got := fixture.get(t, path, a); got != http.StatusTooManyRequests {
				t.Fatalf("A should be exhausted, got %d", got)
			}
			if got := fixture.get(t, path, b); got != http.StatusOK {
				t.Fatalf("B must not share A's user bucket, got %d", got)
			}
			keyA := "rate:user:" + tc.tenantA + "|" + tc.userA
			if n, _ := fixture.rdb.Exists(context.Background(), keyA).Result(); n == 0 {
				t.Fatalf("expected user key %q in Redis", keyA)
			}
		})
	}
}
