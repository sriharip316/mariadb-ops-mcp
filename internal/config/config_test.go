package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:8080" {
		t.Fatalf("ListenAddr = %q, want 127.0.0.1:8080", cfg.ListenAddr)
	}
	if cfg.MCPTransport != "http" {
		t.Fatalf("MCPTransport = %q, want http", cfg.MCPTransport)
	}
	if !cfg.MCPJSONResponse {
		t.Fatalf("MCPJSONResponse = false, want true")
	}
	if cfg.MCPMaxRequestBytes != 65536 {
		t.Fatalf("MCPMaxRequestBytes = %d, want 65536", cfg.MCPMaxRequestBytes)
	}
	if cfg.MCPSessionTimeout != 15*time.Minute {
		t.Fatalf("MCPSessionTimeout = %s, want 15m", cfg.MCPSessionTimeout)
	}
	if cfg.CMDBCacheTTLSeconds != 300 || cfg.ClientPoolMax != 50 {
		t.Fatalf("unexpected cache/pool defaults: %+v", cfg)
	}
	if cfg.MariaDBTLSMode != "preferred" {
		t.Fatalf("MariaDBTLSMode = %q, want preferred", cfg.MariaDBTLSMode)
	}
	if cfg.MaxPayloadBytes != 32768 || cfg.MaxTimeMSCeiling != 10000 || cfg.OPOverheadMS != 2000 {
		t.Fatalf("unexpected guardrail defaults: %+v", cfg)
	}
	if cfg.MaxInflightGlobal != 8 || cfg.MaxInflightPerDeployment != 2 {
		t.Fatalf("unexpected concurrency defaults: %+v", cfg)
	}
	if cfg.AuditQueueSize != 1024 || cfg.AuditTimeoutMS != 2000 || cfg.AuditRetentionDays != 90 {
		t.Fatalf("unexpected audit defaults: %+v", cfg)
	}
}

func TestPasswordFileAndTierOverride(t *testing.T) {
	dir := t.TempDir()
	pwFile := filepath.Join(dir, "pw")
	if err := os.WriteFile(pwFile, []byte("base-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"MARIADB_USERNAME":      "svc_ai_ops_ro",
		"MARIADB_PASSWORD_FILE": pwFile,
		"MARIADB_PASSWORD_PROD": "prod-secret",
		"MCP_ALLOWED_HOSTS":     "mcp.internal:8080, localhost:8080",
	}
	cfg, err := Load(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if pw, _ := cfg.PasswordForTier("dev"); pw != "base-secret" {
		t.Fatalf("dev password = %q, want base-secret", pw)
	}
	pwProd, genProd := cfg.PasswordForTier("prod")
	_, genDev := cfg.PasswordForTier("dev")
	if pwProd != "prod-secret" {
		t.Fatalf("prod password = %q, want prod-secret", pwProd)
	}
	if genProd == genDev {
		t.Fatalf("expected distinct credential generation hashes for different passwords")
	}
	if len(cfg.MCPAllowedHosts) != 2 || cfg.MCPAllowedHosts[0] != "mcp.internal:8080" || cfg.MCPAllowedHosts[1] != "localhost:8080" {
		t.Fatalf("unexpected allowed hosts: %v", cfg.MCPAllowedHosts)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"bad transport", map[string]string{"MCP_TRANSPORT": "grpc"}},
		{"bad tls mode", map[string]string{"MARIADB_TLS_MODE": "bogus"}},
		{"bad bool", map[string]string{"MCP_JSON_RESPONSE": "maybe"}},
		{"bad int", map[string]string{"CLIENT_POOL_MAX": "abc"}},
		{"int below min", map[string]string{"CLIENT_POOL_MAX": "0"}},
		{"bad duration", map[string]string{"MCP_SESSION_TIMEOUT": "not-a-dur"}},
		{"non-positive duration", map[string]string{"MCP_SESSION_TIMEOUT": "0s"}},
		{"explain exceeds ceiling", map[string]string{"MAX_TIME_MS_CEILING": "3000", "EXPLAIN_MAX_TIME_MS": "4000"}},
		{"prod explain exceeds explain", map[string]string{"EXPLAIN_MAX_TIME_MS": "2000", "EXPLAIN_PROD_MAX_TIME_MS": "3000"}},
		{"per deployment exceeds global", map[string]string{"MAX_INFLIGHT_GLOBAL": "2", "MAX_INFLIGHT_PER_DEPLOYMENT": "4"}},
		{"missing password file", map[string]string{"MARIADB_PASSWORD_FILE": "/nonexistent/pwfile"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(func(k string) (string, bool) {
				v, ok := tc.env[k]
				return v, ok
			})
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestValidateRuntimeAndHelpers(t *testing.T) {
	cfg, err := Load(func(k string) (string, bool) {
		switch k {
		case "MCP_CALLER_HEADER":
			return "", true
		case "MAX_TIME_MS_CEILING":
			return "1500", true
		case "EXPLAIN_MAX_TIME_MS":
			return "1500", true
		case "EXPLAIN_PROD_MAX_TIME_MS":
			return "1500", true
		case "MARIADB_PASSWORD_STAGING":
			return "stg-pw", true
		case "MARIADB_PASSWORD_DEV":
			return "dev-pw", true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.MCPCallerHeader != "X-Forwarded-User" {
		t.Fatalf("expected default caller header, got %q", cfg.MCPCallerHeader)
	}
	if cfg.DefaultMaxTimeMS() != 1500 {
		t.Fatalf("DefaultMaxTimeMS() = %d, want 1500", cfg.DefaultMaxTimeMS())
	}
	if pw, _ := cfg.PasswordForTier("staging"); pw != "stg-pw" {
		t.Fatalf("staging password = %q, want stg-pw", pw)
	}
	if pw, _ := cfg.PasswordForTier("dev"); pw != "dev-pw" {
		t.Fatalf("dev password = %q, want dev-pw", pw)
	}

	// Missing CMDB_DSN and MARIADB_USERNAME
	if err := cfg.ValidateRuntime(); err == nil {
		t.Fatalf("expected ValidateRuntime error when CMDB_DSN and MARIADB_USERNAME missing")
	}

	cfg.CMDBDSN = "user:pass@tcp(127.0.0.1:3306)/cmdb"
	cfg.MariaDBUsername = "svc"
	if err := cfg.ValidateRuntime(); err != nil {
		t.Fatalf("expected ValidateRuntime to pass with tier override password, got %v", err)
	}

	cfg.MariaDBPasswordStaging = ""
	cfg.MariaDBPasswordDev = ""
	if err := cfg.ValidateRuntime(); err == nil {
		t.Fatalf("expected ValidateRuntime error when all passwords empty")
	}

	cfg.MaxTimeMSCeiling = 10000
	if cfg.DefaultMaxTimeMS() != 3000 {
		t.Fatalf("DefaultMaxTimeMS() = %d, want 3000", cfg.DefaultMaxTimeMS())
	}
}
