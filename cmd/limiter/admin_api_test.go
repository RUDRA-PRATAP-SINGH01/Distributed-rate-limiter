package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/identity"
)

func TestAdminAPI_CRUD(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	// 1. GET non-existent override: should return default values and X-Override-Applied: false
	reqGet, _ := http.NewRequest(http.MethodGet, fixture.adminURL+"/admin/limits/user/acme%7Calice", nil)
	reqGet.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
	respGet, err := http.DefaultClient.Do(reqGet)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer respGet.Body.Close()

	if respGet.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", respGet.StatusCode)
	}
	if respGet.Header.Get("X-Override-Applied") != "false" {
		t.Errorf("expected X-Override-Applied: false, got %q", respGet.Header.Get("X-Override-Applied"))
	}

	// 2. POST valid override: capacity=45, refill_rate=2.5
	bodyPost := `{"capacity": 45, "refill_rate": 2.5}`
	reqPost, _ := http.NewRequest(http.MethodPost, fixture.adminURL+"/admin/limits/user/acme%7Calice", bytes.NewBufferString(bodyPost))
	reqPost.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
	respPost, err := http.DefaultClient.Do(reqPost)
	if err != nil {
		t.Fatalf("POST failed: %v", err)
	}
	defer respPost.Body.Close()

	if respPost.StatusCode != http.StatusNoContent {
		t.Errorf("expected 204 NoContent, got %d", respPost.StatusCode)
	}

	// Verify exact Redis state change (hash key should match "config:user:acme|alice")
	data, err := fixture.rdb.HGetAll(context.Background(), "config:user:acme|alice").Result()
	if err != nil {
		t.Fatalf("failed to get Redis override: %v", err)
	}
	if data["capacity"] != "45" || data["refill_rate"] != "2.5" {
		t.Errorf("stored values don't match: got cap=%s, rate=%s", data["capacity"], data["refill_rate"])
	}

	// 3. GET override again: should return applied=true and values
	reqGet2, _ := http.NewRequest(http.MethodGet, fixture.adminURL+"/admin/limits/user/acme%7Calice", nil)
	reqGet2.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
	respGet2, err := http.DefaultClient.Do(reqGet2)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	defer respGet2.Body.Close()

	if respGet2.Header.Get("X-Override-Applied") != "true" {
		t.Errorf("expected X-Override-Applied: true, got %q", respGet2.Header.Get("X-Override-Applied"))
	}
	var retrieved struct {
		Capacity   int     `json:"capacity"`
		RefillRate float64 `json:"refill_rate"`
	}
	json.NewDecoder(respGet2.Body).Decode(&retrieved)
	if retrieved.Capacity != 45 || retrieved.RefillRate != 2.5 {
		t.Errorf("retrieved values don't match: got cap=%d, rate=%f", retrieved.Capacity, retrieved.RefillRate)
	}

	// 4. DELETE override
	reqDel, _ := http.NewRequest(http.MethodDelete, fixture.adminURL+"/admin/limits/user/acme%7Calice", nil)
	reqDel.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
	respDel, err := http.DefaultClient.Do(reqDel)
	if err != nil {
		t.Fatalf("DELETE failed: %v", err)
	}
	defer respDel.Body.Close()

	if respDel.StatusCode != http.StatusNoContent {
		t.Errorf("expected 204, got %d", respDel.StatusCode)
	}

	// Verify deleted from Redis
	exists, _ := fixture.rdb.Exists(context.Background(), "config:user:acme|alice").Result()
	if exists > 0 {
		t.Error("expected override key to be deleted from Redis, but it still exists")
	}
}

func TestAdminAPI_MalformedInputs(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	tests := []struct {
		name string
		body string
	}{
		{"empty_json", ""},
		{"unclosed_brace", "{"},
		{"null_json", "null"},
		{"negative_capacity", `{"capacity":-5}`},
		{"zero_capacity", `{"capacity":0}`},
		{"wrong_type", `{"capacity":"abc"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest(http.MethodPost, fixture.adminURL+"/admin/limits/user/acme%7Calice", bytes.NewBufferString(tt.body))
			req.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("POST failed: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("expected HTTP 400 Bad Request, got %d", resp.StatusCode)
			}
		})
	}
}

// TestAdminAPI_InvalidOverrideIDRejected: user and tenant override IDs follow
// the same rules as the check handlers, so an ID no request could ever carry
// cannot be written to Redis.
func TestAdminAPI_InvalidOverrideIDRejected(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	tests := []struct {
		level, escapedID string
	}{
		{"user", "acme%7Ca%20b"},
		{"user", "acme%7Ca%7Bb%7D"},
		{"user", "acme%7Ca/b"},
		{"user", "acme%7Ca%09b"},
		{"user", "acme%7C" + strings.Repeat("a", identity.MaxIDLength+1)},
		{"user", "alice"},         // no tenant: user overrides are "<tenant>|<user>"
		{"user", "%7Calice"},      // empty tenant
		{"user", "acme%7C"},       // empty user
		{"user", "t%20x%7Calice"}, // tenant part follows the tenant rules
		{"user", "t%7Bx%7D%7Calice"},
		{"tenant", "t%7Bx%7D"},
		{"tenant", "t%20x"},
		{"tenant", "t%7Cx"},       // '|' ends the tenant in keys; user IDs may contain it
		{"user", "acme%7Calice/"}, // a trailing slash is part of the ID, not silently dropped
		{"tenant", "acme/"},
		{"endpoint", "alice"},                   // no tenant: endpoint overrides are "<tenant>|<route>"
		{"endpoint", "acme%7C"},                 // empty route resolves to "/", not ""
		{"endpoint", "acme%7C%2Fitems%2F42"},    // deep path: the limiter only looks up route keys
		{"endpoint", "acme%7C%2Fapi%2Fv1"},      // deep path under a route
		{"endpoint", "acme%7C%2Fitems%2F"},      // trailing slash makes it a deeper path
		{"endpoint", "acme%7C%2Fitems%3Fx%3D1"}, // query text is not part of a route key
	}
	for _, tt := range tests {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			t.Run(tt.level+"/"+tt.escapedID+"/"+method, func(t *testing.T) {
				req, _ := http.NewRequest(method, fixture.adminURL+"/admin/limits/"+tt.level+"/"+tt.escapedID, bytes.NewBufferString(`{"capacity":5}`))
				req.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("request failed: %v", err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusBadRequest {
					t.Fatalf("expected 400, got %d", resp.StatusCode)
				}
				if keys := fixture.mr.Keys(); len(keys) != 0 {
					t.Fatalf("invalid override id must not touch Redis, found keys %v", keys)
				}

				// Without a key the caller learns nothing about the ID rules.
				unauth, _ := http.NewRequest(method, fixture.adminURL+"/admin/limits/"+tt.level+"/"+tt.escapedID, bytes.NewBufferString(`{"capacity":5}`))
				resp2, err := http.DefaultClient.Do(unauth)
				if err != nil {
					t.Fatalf("request failed: %v", err)
				}
				resp2.Body.Close()
				if resp2.StatusCode != http.StatusUnauthorized {
					t.Fatalf("unauthenticated invalid id: expected 401, got %d", resp2.StatusCode)
				}
			})
		}
	}

	req, _ := http.NewRequest(http.MethodPost, fixture.adminURL+"/admin/limits/user/acme%7Cbob@example.com", bytes.NewBufferString(`{"capacity":5}`))
	req.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || !fixture.mr.Exists("config:user:acme|bob@example.com") {
		t.Fatalf("email-style user override: status %d, keys %v", resp.StatusCode, fixture.mr.Keys())
	}

	req, _ = http.NewRequest(http.MethodPost, fixture.adminURL+"/admin/limits/user/acme%7Cauth0%7Cabc", bytes.NewBufferString(`{"capacity":5}`))
	req.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || !fixture.mr.Exists("config:user:acme|auth0|abc") {
		t.Fatalf("IdP-subject user override: status %d, keys %v", resp.StatusCode, fixture.mr.Keys())
	}
}

// TestAdminAPI_RootEndpointOverrideRoundTrip: the override ID for endpoint "/"
// ends in a slash ("acme|/"), so the handler must not trim it away.
func TestAdminAPI_RootEndpointOverrideRoundTrip(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	do := func(method, path, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, fixture.adminURL+path, bytes.NewBufferString(body))
		req.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}

	for _, path := range []string{"/admin/limits/endpoint/acme%7C/", "/admin/limits/endpoint/acme%7C%2F"} {
		if resp := do(http.MethodPost, path, `{"capacity":7,"refill_rate":0.5}`); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("POST %s: expected 204, got %d", path, resp.StatusCode)
		}
		if !fixture.mr.Exists("config:endpoint:acme|/") || fixture.mr.Exists("config:endpoint:acme|") {
			t.Fatalf("POST %s: expected key config:endpoint:acme|/, got %v", path, fixture.mr.Keys())
		}

		resp := do(http.MethodGet, path, "")
		var got struct {
			Capacity int `json:"capacity"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&got)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Override-Applied") != "true" || got.Capacity != 7 {
			t.Fatalf("GET %s: status %d applied %q capacity %d", path, resp.StatusCode, resp.Header.Get("X-Override-Applied"), got.Capacity)
		}

		// The check path reads the same override for endpoint "/".
		caps, _ := effectiveHierarchicalLimits(context.Background(), fixture.cfg, overrideStore, "acme", "alice", "/")
		if caps[3] != 7 {
			t.Fatalf("hierarchical endpoint capacity for acme / = %d, want 7", caps[3])
		}

		if resp := do(http.MethodDelete, path, ""); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("DELETE %s: expected 204, got %d", path, resp.StatusCode)
		}
		if fixture.mr.Exists("config:endpoint:acme|/") {
			t.Fatalf("DELETE %s left config:endpoint:acme|/ behind", path)
		}
	}
}

// TestAdminAPI_OversizedBodyRejected: admin JSON bodies are capped, so one
// large POST cannot make the limiter buffer it, and nothing reaches Redis.
func TestAdminAPI_OversizedBodyRejected(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()

	// Valid JSON with a capacity, padded past the cap by an unknown field.
	body := `{"capacity":5,"pad":"` + strings.Repeat("x", maxAdminBodyBytes) + `"}`
	for _, path := range []string{"/admin/limits/user/acme%7Calice", "/admin/limits/global/", "/admin/routing/gateways/gw1"} {
		req, _ := http.NewRequest(http.MethodPost, fixture.adminURL+path, strings.NewReader(body))
		req.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("POST %s: expected 413, got %d", path, resp.StatusCode)
		}
		if keys := fixture.mr.Keys(); len(keys) != 0 {
			t.Fatalf("POST %s: oversized body must not touch Redis, found keys %v", path, keys)
		}
	}
}

// TestEffectiveHierarchicalLimits_WarmCacheNoRedis: with no overrides set and a
// warm cache, merging overrides for a hierarchical check makes no Redis call
// (no per-request GET config:generation, no HGETALL per level).
func TestEffectiveHierarchicalLimits_WarmCacheNoRedis(t *testing.T) {
	fixture, cleanup := newTestFixture(t, nil)
	defer cleanup()
	ctx := context.Background()

	want, _ := effectiveHierarchicalLimits(ctx, fixture.cfg, overrideStore, "acme", "alice", "/api")
	before := fixture.mr.CommandCount()
	for i := 0; i < 20; i++ {
		caps, _ := effectiveHierarchicalLimits(ctx, fixture.cfg, overrideStore, "acme", "alice", "/api")
		if len(caps) != len(want) || caps[0] != want[0] || caps[3] != want[3] {
			t.Fatalf("caps changed: %v vs %v", caps, want)
		}
	}
	if n := fixture.mr.CommandCount() - before; n != 0 {
		t.Fatalf("20 warm checks made %d override Redis commands, want 0", n)
	}

	// An admin write on this replica is visible on the next check, and the
	// delete reverts it, without waiting for a refresh tick.
	do := func(method, body string) {
		req, _ := http.NewRequest(method, fixture.adminURL+"/admin/limits/user/acme%7Calice", strings.NewReader(body))
		req.Header.Set("X-API-Key", fixture.cfg.AdminAPIKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("%s: expected 204, got %d", method, resp.StatusCode)
		}
	}
	do(http.MethodPost, `{"capacity":3,"refill_rate":0.5}`)
	if caps, _ := effectiveHierarchicalLimits(ctx, fixture.cfg, overrideStore, "acme", "alice", "/api"); caps[2] != 3 {
		t.Fatalf("user capacity after override = %d, want 3", caps[2])
	}
	do(http.MethodDelete, "")
	if caps, _ := effectiveHierarchicalLimits(ctx, fixture.cfg, overrideStore, "acme", "alice", "/api"); caps[2] != fixture.cfg.UserCapacity {
		t.Fatalf("user capacity after delete = %d, want default %d", caps[2], fixture.cfg.UserCapacity)
	}
}
