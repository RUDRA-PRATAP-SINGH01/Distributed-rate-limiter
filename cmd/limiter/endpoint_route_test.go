package main

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestEndpointRouteKey(t *testing.T) {
	cases := map[string]string{
		"/":                      "/",
		"":                       "/",
		"/items":                 "/items",
		"/items/":                "/items",
		"/items/1":               "/items",
		"/items/1/sub?x=1":       "/items",
		"/items?id=2#frag":       "/items",
		"/a/../b/9":              "/b",
		"/../..":                 "/",
		"//items//1":             "/items",
		"items/1":                "/items",
		"/it\x00ems/1":           "/it_ems",
		strings.Repeat("a", 500): "/" + strings.Repeat("a", maxEndpointKeyLen),
	}
	for in, want := range cases {
		if got := endpointRouteKey(in); got != want {
			t.Errorf("endpointRouteKey(%.20q) = %.80q, want %.80q", in, got, want)
		}
	}
}

func endpointKeys(t *testing.T, f *testFixture) []string {
	t.Helper()
	var out []string
	for _, k := range f.mr.Keys() {
		if strings.HasPrefix(k, "rate:endpoint:") {
			out = append(out, k)
		}
	}
	return out
}

// TestHierarchicalHandler_EndpointBucketIsPerRoute: paths that differ only in an
// ID share one endpoint bucket; another top-level route has its own.
func TestHierarchicalHandler_EndpointBucketIsPerRoute(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.EnableHierarchical = true
		c.GlobalCapacity = 1000
		c.TenantCapacity = 1000
		c.UserCapacity = 1000
		c.EndpointCapacity = 2
		c.EndpointRefillRate = 0.001
	})
	defer cleanup()

	want := []int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests}
	for i, p := range []string{"/items/1", "/items/2", "/items/3"} {
		if resp := fixture.check(t, "/check_hierarchical?endpoint="+p, "acme", "alice"); resp.StatusCode != want[i] {
			t.Fatalf("%s: status %d, want %d (IDs must share the /items bucket)", p, resp.StatusCode, want[i])
		}
	}
	if resp := fixture.check(t, "/check_hierarchical?endpoint=/orders/1", "acme", "alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("/orders/1: status %d, want 200 (separate route, separate bucket)", resp.StatusCode)
	}
	if !fixture.mr.Exists("rate:endpoint:acme|/items") || !fixture.mr.Exists("rate:endpoint:acme|/orders") {
		t.Fatalf("expected route-keyed endpoint buckets, got %v", fixture.mr.Keys())
	}
}

// TestHierarchicalHandler_EndpointOverrideMatchesRouteKey: an override addressed
// to "<tenant>|/items" applies to every /items/<id> path.
func TestHierarchicalHandler_EndpointOverrideMatchesRouteKey(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.EnableHierarchical = true
		c.EndpointCapacity = 50
	})
	defer cleanup()

	fixture.setOverride(t, "endpoint", "acme%7C%2Fitems", `{"capacity":1,"refill_rate":0.001}`)

	if resp := fixture.check(t, "/check_hierarchical?endpoint=/items/7", "acme", "alice"); resp.StatusCode != http.StatusOK {
		t.Fatalf("first /items/7: %d, want 200", resp.StatusCode)
	}
	if resp := fixture.check(t, "/check_hierarchical?endpoint=/items/8", "acme", "alice"); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("/items/8: %d, want 429 from the /items override", resp.StatusCode)
	}
}

// TestHierarchicalHandler_EndpointKeyCountBounded: 1000 distinct IDs mint one key.
func TestHierarchicalHandler_EndpointKeyCountBounded(t *testing.T) {
	fixture, cleanup := newTestFixture(t, func(c *Config) {
		c.EnableHierarchical = true
	})
	defer cleanup()

	for i := 0; i < 1000; i++ {
		fixture.check(t, "/check_hierarchical?endpoint=/items/"+strings.Repeat("9", 1+i%40)+string(rune('a'+i%26))+strconv.Itoa(i), "acme", "alice")
	}
	if keys := endpointKeys(t, fixture); len(keys) != 1 {
		t.Fatalf("endpoint keys = %d (%v), want 1", len(keys), keys)
	}
}
