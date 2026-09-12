package auth

import (
	"slices"
	"testing"
)

func TestIsWeakKey(t *testing.T) {
	tests := []struct {
		key  string
		want bool
	}{
		{"", true},
		{"dev-key-change-in-prod", true},
		{"dev-internal-key-change-in-prod", true},
		{"change-me-internal-key", true},
		{"change-me-admin-key", true},
		{"pick-a-strong-internal-key", true},
		{"pick-a-strong-admin-key", true},
		{"a-real-production-secret", false},
		{"dev-key-change-in-prod ", false},
	}
	for _, tc := range tests {
		if got := IsWeakKey(tc.key); got != tc.want {
			t.Errorf("IsWeakKey(%q) = %v, want %v", tc.key, got, tc.want)
		}
	}
}

func TestCheckSecrets(t *testing.T) {
	good := Secret{Env: "INTERNAL_API_KEY", Value: "s3cret-internal"}
	empty := Secret{Env: "INTERNAL_API_KEY", Value: ""}
	dflt := Secret{Env: "ADMIN_API_KEY", Value: "dev-key-change-in-prod"}

	tests := []struct {
		name     string
		strict   bool
		devMode  bool
		secrets  []Secret
		wantErr  bool
		wantWeak []string
	}{
		{"good keys", false, false, []Secret{good}, false, nil},
		{"no secrets", false, false, nil, false, nil},
		{"empty key", false, false, []Secret{empty}, true, nil},
		{"default key", false, false, []Secret{good, dflt}, true, nil},
		{"strict with good keys", true, false, []Secret{good}, false, nil},
		{"strict with weak key", true, false, []Secret{empty}, true, nil},
		{"dev mode reports weak keys", false, true, []Secret{empty, dflt}, false, []string{"INTERNAL_API_KEY", "ADMIN_API_KEY"}},
		{"dev mode with good keys", false, true, []Secret{good}, false, nil},
		{"strict and dev mode", true, true, []Secret{good}, true, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			weak, err := CheckSecrets(tc.strict, tc.devMode, tc.secrets...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !slices.Equal(weak, tc.wantWeak) {
				t.Fatalf("weak = %v, want %v", weak, tc.wantWeak)
			}
		})
	}
}
