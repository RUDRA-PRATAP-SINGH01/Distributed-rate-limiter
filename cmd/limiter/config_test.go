package main

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	redisclient "github.com/RUDRA-PRATAP-SINGH01/Distributed-Rate-Limiter/internal/redis"
)

func TestValidateSecurity(t *testing.T) {
	const (
		goodInternal = "prod-internal-secret"
		goodAdmin    = "prod-admin-secret"
	)
	tests := []struct {
		name     string
		cfg      Config
		wantErr  string
		wantWeak []string
	}{
		{"empty internal key", Config{InternalAPIKey: "", EnableAdminAPI: true, AdminAPIKey: goodAdmin}, "INTERNAL_API_KEY", nil},
		{"default internal key", Config{InternalAPIKey: "dev-internal-key-change-in-prod", EnableAdminAPI: true, AdminAPIKey: goodAdmin}, "INTERNAL_API_KEY", nil},
		{"admin key reused as internal key", Config{InternalAPIKey: "dev-key-change-in-prod"}, "INTERNAL_API_KEY", nil},
		{"default admin key with admin on", Config{InternalAPIKey: goodInternal, EnableAdminAPI: true, AdminAPIKey: "dev-key-change-in-prod"}, "ADMIN_API_KEY", nil},
		{"empty admin key with admin on", Config{InternalAPIKey: goodInternal, EnableAdminAPI: true, AdminAPIKey: ""}, "ADMIN_API_KEY", nil},
		{"default admin key with admin off", Config{InternalAPIKey: goodInternal, EnableAdminAPI: false, AdminAPIKey: "dev-key-change-in-prod"}, "", nil},
		{"good keys", Config{InternalAPIKey: goodInternal, EnableAdminAPI: true, AdminAPIKey: goodAdmin}, "", nil},
		{"good keys strict", Config{InternalAPIKey: goodInternal, EnableAdminAPI: true, AdminAPIKey: goodAdmin, StrictSecurity: true}, "", nil},
		{"strict with empty internal key", Config{StrictSecurity: true}, "INTERNAL_API_KEY", nil},
		{"dev mode with dev keys", Config{
			InternalAPIKey: "dev-internal-key-change-in-prod", EnableAdminAPI: true, AdminAPIKey: "dev-key-change-in-prod", InsecureDevMode: true,
		}, "", []string{"INTERNAL_API_KEY", "ADMIN_API_KEY"}},
		{"strict and dev mode", Config{
			InternalAPIKey: goodInternal, EnableAdminAPI: true, AdminAPIKey: goodAdmin, StrictSecurity: true, InsecureDevMode: true,
		}, "mutually exclusive", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			weak, err := validateSecurity(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected ok, got error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if !slices.Equal(weak, tc.wantWeak) {
				t.Fatalf("weak keys = %v, want %v", weak, tc.wantWeak)
			}
		})
	}
}

// loadConfigEnv lists every env var LoadConfig's security and strict-config checks read.
// The child process gets each one explicitly so the developer's shell cannot leak in.
var loadConfigEnv = []string{
	"INTERNAL_API_KEY", "ADMIN_API_KEY", "ENABLE_ADMIN_API", "STRICT_SECURITY",
	"INSECURE_DEV_MODE", "STRICT_CONFIG", "CAPACITY", "TLS_CERT_FILE", "TLS_KEY_FILE",
}

// TestLoadConfigChild is the subprocess body for TestLoadConfig_StartupGate.
func TestLoadConfigChild(t *testing.T) {
	if os.Getenv("BE_LOADCONFIG_CHILD") != "1" {
		t.Skip("subprocess helper")
	}
	LoadConfig()
}

// TestLoadConfig_StartupGate runs LoadConfig in a child process to prove the
// process really exits 1 (or starts, with a warning) for each configuration.
func TestLoadConfig_StartupGate(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		wantExit int
		wantOut  []string
	}{
		{"empty internal key refuses", map[string]string{"ADMIN_API_KEY": "prod-admin"}, 1, []string{"refusing to start", "INTERNAL_API_KEY"}},
		{"default internal key refuses", map[string]string{"INTERNAL_API_KEY": "dev-internal-key-change-in-prod", "ADMIN_API_KEY": "prod-admin"}, 1, []string{"INTERNAL_API_KEY"}},
		{"unset admin key refuses when admin on", map[string]string{"INTERNAL_API_KEY": "prod-internal"}, 1, []string{"ADMIN_API_KEY"}},
		{"default admin key refuses when admin on", map[string]string{"INTERNAL_API_KEY": "prod-internal", "ADMIN_API_KEY": "dev-key-change-in-prod"}, 1, []string{"ADMIN_API_KEY"}},
		{"default admin key ok when admin off", map[string]string{"INTERNAL_API_KEY": "prod-internal", "ADMIN_API_KEY": "dev-key-change-in-prod", "ENABLE_ADMIN_API": "false"}, 0, nil},
		{"good keys start", map[string]string{"INTERNAL_API_KEY": "prod-internal", "ADMIN_API_KEY": "prod-admin", "STRICT_SECURITY": "true"}, 0, nil},
		{"dev mode starts and names weak keys", map[string]string{
			"INTERNAL_API_KEY": "dev-internal-key-change-in-prod", "ADMIN_API_KEY": "dev-key-change-in-prod", "INSECURE_DEV_MODE": "true",
		}, 0, []string{"INSECURE_DEV_MODE", "weak_key=INTERNAL_API_KEY", "weak_key=ADMIN_API_KEY"}},
		{"strict plus dev mode refuses", map[string]string{
			"INTERNAL_API_KEY": "prod-internal", "ADMIN_API_KEY": "prod-admin", "STRICT_SECURITY": "true", "INSECURE_DEV_MODE": "true",
		}, 1, []string{"mutually exclusive"}},
		{"strict config malformed param refuses", map[string]string{
			"INTERNAL_API_KEY": "prod-internal", "ADMIN_API_KEY": "prod-admin", "STRICT_CONFIG": "true", "CAPACITY": "abc",
		}, 1, []string{"CAPACITY"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestLoadConfigChild$")
			cmd.Env = append(os.Environ(), "BE_LOADCONFIG_CHILD=1")
			for _, k := range loadConfigEnv {
				cmd.Env = append(cmd.Env, k+"="+tc.env[k])
			}
			out, err := cmd.CombinedOutput()
			exit := 0
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				exit = exitErr.ExitCode()
			} else if err != nil {
				t.Fatalf("running child: %v", err)
			}
			if exit != tc.wantExit {
				t.Fatalf("exit code = %d, want %d; output:\n%s", exit, tc.wantExit, out)
			}
			for _, want := range tc.wantOut {
				if !strings.Contains(string(out), want) {
					t.Errorf("output missing %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestHierarchicalAllowedOn_RejectsCluster(t *testing.T) {
	err := hierarchicalAllowedOn(redisclient.ModeCluster)
	if err == nil {
		t.Fatal("expected error for hierarchical limiting on ModeCluster, got nil")
	}
}

func TestHierarchicalAllowedOn_AllowsStandaloneAndSentinel(t *testing.T) {
	for _, mode := range []redisclient.Mode{redisclient.ModeStandalone, redisclient.ModeSentinel, ""} {
		if err := hierarchicalAllowedOn(mode); err != nil {
			t.Errorf("expected nil error for mode %q, got: %v", mode, err)
		}
	}
}

func TestConfig_AdminHostDefaultLoopback(t *testing.T) {
	t.Setenv("INTERNAL_API_KEY", "test-internal-key")
	t.Setenv("ADMIN_API_KEY", "test-admin-key")
	t.Setenv("STRICT_SECURITY", "")
	t.Setenv("INSECURE_DEV_MODE", "")
	t.Setenv("ADMIN_HOST", "")
	t.Setenv("ADMIN_PORT", "8082")
	cfg := LoadConfig()
	if cfg.AdminHost != "127.0.0.1" {
		t.Fatalf("expected default AdminHost 127.0.0.1, got %q", cfg.AdminHost)
	}
	if addr := cfg.AdminAddr(); addr != "127.0.0.1:8082" {
		t.Fatalf("expected AdminAddr 127.0.0.1:8082, got %q", addr)
	}

	t.Setenv("ADMIN_HOST", "0.0.0.0")
	cfg2 := LoadConfig()
	if addr := cfg2.AdminAddr(); addr != "0.0.0.0:8082" {
		t.Fatalf("expected AdminAddr 0.0.0.0:8082, got %q", addr)
	}
}
