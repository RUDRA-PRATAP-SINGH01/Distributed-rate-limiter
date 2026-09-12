package auth

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// devPlaceholderKeys are the API keys shipped in docker-compose, the docs, the
// Terraform variable defaults and terraform.tfvars.example. They are public, so
// a process using one is effectively unauthenticated.
var devPlaceholderKeys = []string{
	"dev-key-change-in-prod",
	"dev-internal-key-change-in-prod",
	"change-me-internal-key",
	"change-me-admin-key",
	"pick-a-strong-internal-key",
	"pick-a-strong-admin-key",
}

// IsWeakKey reports whether key is empty or a known dev placeholder.
func IsWeakKey(key string) bool {
	return key == "" || slices.Contains(devPlaceholderKeys, key)
}

// Secret names an API key by its env var so errors and warnings can say which one is weak.
type Secret struct {
	Env   string
	Value string
}

// CheckSecrets enforces that every secret is set and not a dev placeholder.
// With insecureDevMode the weak env names are returned (for the caller to warn
// about) instead of an error. strictSecurity and insecureDevMode together are
// contradictory and always an error.
func CheckSecrets(strictSecurity, insecureDevMode bool, secrets ...Secret) ([]string, error) {
	if strictSecurity && insecureDevMode {
		return nil, errors.New("STRICT_SECURITY=true and INSECURE_DEV_MODE=true are mutually exclusive")
	}
	var weak []string
	for _, s := range secrets {
		if IsWeakKey(s.Value) {
			weak = append(weak, s.Env)
		}
	}
	if len(weak) > 0 && !insecureDevMode {
		return nil, fmt.Errorf("%s must be set to a non-default secret (set INSECURE_DEV_MODE=true only for local development)", strings.Join(weak, ", "))
	}
	return weak, nil
}
