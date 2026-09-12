package identity

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestResolveUserID_HeaderOnlyWhenQueryDisabled(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequest(http.MethodGet, "/check?user_id=query-user", nil)
	if _, err := ResolveUserID(req, false); err == nil {
		t.Fatal("expected missing identity when query is disabled")
	}
	req.Header.Set(UserIDHeader, "header-user")
	got, err := ResolveUserID(req, false)
	if err != nil || got != "header-user" {
		t.Fatalf("got %q %v", got, err)
	}
}

func TestResolveTenantID_QueryGatedAndValidated(t *testing.T) {
	t.Parallel()

	req := httptest.NewRequest(http.MethodGet, "/check_hierarchical?tenant_id=from-query", nil)
	got, err := ResolveTenantID(req, false)
	if err != nil || got != DefaultTenant {
		t.Fatalf("query tenant must be ignored when gated off, got %q %v", got, err)
	}

	got, err = ResolveTenantID(req, true)
	if err != nil || got != "from-query" {
		t.Fatalf("query tenant allowed, got %q %v", got, err)
	}

	req = httptest.NewRequest(http.MethodGet, "/check_hierarchical", nil)
	req.Header.Set(TenantIDHeader, "acme-prod")
	got, err = ResolveTenantID(req, false)
	if err != nil || got != "acme-prod" {
		t.Fatalf("header tenant, got %q %v", got, err)
	}

	req = httptest.NewRequest(http.MethodGet, "/check_hierarchical?tenant_id=ignored", nil)
	req.Header.Set(TenantIDHeader, "header-wins")
	got, err = ResolveTenantID(req, true)
	if err != nil || got != "header-wins" {
		t.Fatalf("header must beat query, got %q %v", got, err)
	}

	req = httptest.NewRequest(http.MethodGet, "/check_hierarchical", nil)
	req.Header.Set(TenantIDHeader, "bad tenant")
	if _, err := ResolveTenantID(req, false); err == nil {
		t.Fatal("expected invalid tenant id")
	}

	req = httptest.NewRequest(http.MethodGet, "/check_hierarchical", nil)
	req.Header.Set(TenantIDHeader, "inject{audit}")
	if _, err := ResolveTenantID(req, false); err == nil {
		t.Fatal("expected hash-tag injection rejected")
	}

	req = httptest.NewRequest(http.MethodGet, "/check_hierarchical", nil)
	req.Header.Set(TenantIDHeader, strings.Repeat("a", MaxIDLength+1))
	if _, err := ResolveTenantID(req, false); err == nil {
		t.Fatal("expected oversize tenant rejected")
	}
}

// validIDs and invalidIDs pin the shared identifier charset used for user and
// tenant IDs (finding 5). userOnlyIDs are valid user IDs but invalid tenant IDs.
var (
	validIDs = []string{
		"alice",
		"user-123",
		"a.b:c_d",
		"bob@example.com",
		"x+y@z.io",
		"ünïcødé",
		"राम",   // Devanagari: U+093E is a spacing combining mark (Mc)
		"José", // NFD "José": U+0301 is a nonspacing mark (Mn)
		strings.Repeat("a", MaxIDLength),
		strings.Repeat("я", MaxIDLength/2), // limit is in bytes: 2 bytes per rune
	}
	userOnlyIDs = []string{
		"auth0|5f7c8ec7c33c6c004bbafe82",
		"google-oauth2|1234",
	}
	invalidIDs = []string{
		"",
		strings.Repeat("a", MaxIDLength+1),
		strings.Repeat("я", MaxIDLength/2+1),
		"a b",
		"a{b}",
		"{tag}",
		"a/b",
		"a|{b}",
		"\t",
		"a\tb",
		"a\x00b",
		"a\nb",
		"a\xc2\xa0b", // no-break space
	}
)

func TestValidateID(t *testing.T) {
	t.Parallel()
	for _, id := range validIDs {
		if err := ValidateID("user id", id); err != nil {
			t.Errorf("ValidateID(%q) = %v, want nil", id, err)
		}
	}
	for _, id := range invalidIDs {
		if err := ValidateID("user id", id); err == nil {
			t.Errorf("ValidateID(%q) = nil, want error", id)
		}
		if err := ValidateUserID(id); err == nil {
			t.Errorf("ValidateUserID(%q) = nil, want error", id)
		}
	}
	for _, id := range append(append([]string{}, validIDs...), userOnlyIDs...) {
		if err := ValidateUserID(id); err != nil {
			t.Errorf("ValidateUserID(%q) = %v, want nil", id, err)
		}
	}
	for _, id := range userOnlyIDs {
		if err := ValidateID("tenant id", id); err == nil {
			t.Errorf("ValidateID(%q) = nil, want error: '|' ends the tenant in keys", id)
		}
	}
}

func TestResolveUserID_Validates(t *testing.T) {
	t.Parallel()
	for _, id := range append(append([]string{}, validIDs...), userOnlyIDs...) {
		header := httptest.NewRequest(http.MethodGet, "/check", nil)
		header.Header.Set(UserIDHeader, id)
		if got, err := ResolveUserID(header, false); err != nil || got != id {
			t.Errorf("header %q: got %q, %v", id, got, err)
		}
		query := httptest.NewRequest(http.MethodGet, "/check?"+url.Values{"user_id": {id}}.Encode(), nil)
		if got, err := ResolveUserID(query, true); err != nil || got != id {
			t.Errorf("query %q: got %q, %v", id, got, err)
		}
	}
	for _, id := range invalidIDs {
		if strings.TrimSpace(id) == "" {
			continue // blank IDs are the missing-identity case below
		}
		header := httptest.NewRequest(http.MethodGet, "/check", nil)
		header.Header.Set(UserIDHeader, id)
		if got, err := ResolveUserID(header, false); err == nil || errors.Is(err, errMissingUserID) {
			t.Errorf("header %q: got %q, %v; want validation error", id, got, err)
		}
		query := httptest.NewRequest(http.MethodGet, "/check?"+url.Values{"user_id": {id}}.Encode(), nil)
		if got, err := ResolveUserID(query, true); err == nil || errors.Is(err, errMissingUserID) {
			t.Errorf("query %q: got %q, %v; want validation error", id, got, err)
		}
	}
	for _, blank := range []string{"", "   ", "\t"} {
		req := httptest.NewRequest(http.MethodGet, "/check", nil)
		req.Header.Set(UserIDHeader, blank)
		if _, err := ResolveUserID(req, true); !errors.Is(err, errMissingUserID) {
			t.Errorf("blank header %q: err = %v, want errMissingUserID", blank, err)
		}
	}
}
