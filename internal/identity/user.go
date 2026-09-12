// Package identity resolves who is consuming quota on a request.
//
// Production traffic should arrive with X-User-ID set by an auth gateway (JWT validated
// upstream). Query-string user_id / tenant_id is opt-in for local demos only.
package identity

import (
	"fmt"
	"net/http"
	"strings"
	"unicode"
)

const (
	UserIDHeader   = "X-User-ID"
	TenantIDHeader = "X-Tenant-ID"
	DefaultTenant  = "default"
	MaxIDLength    = 128
)

// errMissingUserID is returned by ResolveUserID when no user identity was sent.
var errMissingUserID = fmt.Errorf("missing trusted user identity: set %s header", UserIDHeader)

// ResolveUserID returns a trusted, validated user identifier. The ID ends up in
// Redis keys, cache keys, idempotency scopes and audit events, so it must pass
// ValidateUserID. allowQuery enables ?user_id= for development; disable it anywhere
// clients are untrusted.
func ResolveUserID(r *http.Request, allowQuery bool) (string, error) {
	userID := strings.TrimSpace(r.Header.Get(UserIDHeader))
	if userID == "" && allowQuery {
		userID = strings.TrimSpace(r.URL.Query().Get("user_id"))
	}
	if userID == "" {
		return "", errMissingUserID
	}
	if err := ValidateUserID(userID); err != nil {
		return "", err
	}
	return userID, nil
}

// ResolveTenantID returns the hierarchical tenant. Query ?tenant_id= is gated by
// the same allowQuery flag as user identity (N-07). Missing tenant is "default".
func ResolveTenantID(r *http.Request, allowQuery bool) (string, error) {
	raw := strings.TrimSpace(r.Header.Get(TenantIDHeader))
	if raw == "" && allowQuery {
		raw = strings.TrimSpace(r.URL.Query().Get("tenant_id"))
	}
	if raw == "" {
		return DefaultTenant, nil
	}
	if err := ValidateID("tenant id", raw); err != nil {
		return "", err
	}
	return raw, nil
}

// ValidateID rejects empty, oversized, or charset-unsafe identifiers so they
// cannot inject Redis keys or hash tags. It is the tenant ID rule. Allowed:
// Unicode letters, combining marks and digits plus - _ . : @ + (so email-style
// IDs work), at most MaxIDLength bytes of UTF-8. Never allowed: '|' (the
// tenant|user key separator, so a tenant ID never contains it), '{' '}' (Redis
// Cluster hash tags), '/', whitespace and control characters.
func ValidateID(kind, id string) error {
	return validateID(kind, id, false)
}

// ValidateUserID is ValidateID for user IDs, which may also contain '|' (IdP
// subjects such as "auth0|5f7c..."). Keys stay unambiguous because the tenant
// always comes first and cannot contain '|'.
func ValidateUserID(id string) error {
	return validateID("user id", id, true)
}

func validateID(kind, id string, allowPipe bool) error {
	if id == "" {
		return fmt.Errorf("empty %s", kind)
	}
	if len(id) > MaxIDLength {
		return fmt.Errorf("%s exceeds maximum length %d bytes", kind, MaxIDLength)
	}
	for _, r := range id {
		if !isAllowedIDRune(r) && (!allowPipe || r != '|') {
			return fmt.Errorf("invalid %s", kind)
		}
	}
	return nil
}

func isAllowedIDRune(r rune) bool {
	switch {
	case unicode.IsLetter(r), unicode.IsMark(r), unicode.IsDigit(r):
		return true
	case r == '-' || r == '_' || r == '.' || r == ':' || r == '@' || r == '+':
		return true
	default:
		return false
	}
}
