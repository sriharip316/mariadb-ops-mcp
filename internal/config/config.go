package config

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all startup configuration loaded from environment variables.
type Config struct {
	// MCP Endpoint
	ListenAddr         string
	MCPTransport       string
	MCPJSONResponse    bool
	MCPMaxRequestBytes int64
	MCPSessionTimeout  time.Duration
	TrustProxy         bool
	MCPAllowedHosts    []string
	MCPCallerHeader    string

	// MariaDB CMDB
	CMDBDSN             string
	CMDBCacheTTLSeconds int
	ClientPoolMax       int

	// Target MariaDB credentials & TLS
	MariaDBUsername        string
	MariaDBPassword        string
	MariaDBPasswordFile    string
	MariaDBPasswordProd    string
	MariaDBPasswordStaging string
	MariaDBPasswordDev     string
	MariaDBTLSCAFile       string
	MariaDBTLSMode         string

	// Deadlines & Payload Guardrails
	MaxTimeMSCeiling int
	OPOverheadMS     int
	MaxPayloadBytes  int

	// Per-tool ceilings
	MaxProcesslistLimit    int
	MaxSQLSummaryChars     int
	MaxLockWaitsLimit      int
	MaxTopStatementsLimit  int
	MaxInnoDBDeadlockBytes int
	MaxRawExplainBytes     int
	MaxSQLBytes            int
	ExplainMaxTimeMS       int
	ExplainProdMaxTimeMS   int

	// Concurrency
	MaxInflightGlobal        int
	MaxInflightPerDeployment int

	// Audit
	AuditQueueSize     int
	AuditTimeoutMS     int
	AuditRetentionDays int
}

// Load reads environment variables via lookupEnv (os.LookupEnv when nil) and applies defaults and validation.
func Load(lookupEnv func(string) (string, bool)) (*Config, error) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	var errs []error
	getStr := func(key, def string) string {
		if v, ok := lookupEnv(key); ok {
			return strings.TrimSpace(v)
		}
		return def
	}
	getBool := func(key string, def bool) bool {
		v, ok := lookupEnv(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid boolean %q: %w", key, v, err))
			return def
		}
		return b
	}
	getInt := func(key string, def, minVal int) int {
		v, ok := lookupEnv(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid integer %q: %w", key, v, err))
			return def
		}
		if n < minVal {
			errs = append(errs, fmt.Errorf("%s: must be >= %d, got %d", key, minVal, n))
			return def
		}
		return n
	}
	getDuration := func(key string, def time.Duration) time.Duration {
		v, ok := lookupEnv(key)
		if !ok || strings.TrimSpace(v) == "" {
			return def
		}
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: invalid duration %q: %w", key, v, err))
			return def
		}
		if d <= 0 {
			errs = append(errs, fmt.Errorf("%s: duration must be > 0, got %s", key, d))
			return def
		}
		return d
	}

	cfg := &Config{
		ListenAddr:         getStr("LISTEN_ADDR", "127.0.0.1:8080"),
		MCPTransport:       strings.ToLower(getStr("MCP_TRANSPORT", "http")),
		MCPJSONResponse:    getBool("MCP_JSON_RESPONSE", true),
		MCPMaxRequestBytes: int64(getInt("MCP_MAX_REQUEST_BYTES", 65536, 1024)),
		MCPSessionTimeout:  getDuration("MCP_SESSION_TIMEOUT", 15*time.Minute),
		TrustProxy:         getBool("TRUST_PROXY", false),
		MCPCallerHeader:    getStr("MCP_CALLER_HEADER", "X-Forwarded-User"),

		CMDBDSN:             getStr("CMDB_DSN", ""),
		CMDBCacheTTLSeconds: getInt("CMDB_CACHE_TTL_SECONDS", 300, 1),
		ClientPoolMax:       getInt("CLIENT_POOL_MAX", 50, 1),

		MariaDBUsername:        getStr("MARIADB_USERNAME", ""),
		MariaDBPassword:        getStr("MARIADB_PASSWORD", ""),
		MariaDBPasswordFile:    getStr("MARIADB_PASSWORD_FILE", ""),
		MariaDBPasswordProd:    getStr("MARIADB_PASSWORD_PROD", ""),
		MariaDBPasswordStaging: getStr("MARIADB_PASSWORD_STAGING", ""),
		MariaDBPasswordDev:     getStr("MARIADB_PASSWORD_DEV", ""),
		MariaDBTLSCAFile:       getStr("MARIADB_TLS_CA_FILE", ""),
		MariaDBTLSMode:         strings.ToLower(getStr("MARIADB_TLS_MODE", "preferred")),

		MaxTimeMSCeiling: getInt("MAX_TIME_MS_CEILING", 10000, 100),
		OPOverheadMS:     getInt("OP_OVERHEAD_MS", 2000, 100),
		MaxPayloadBytes:  getInt("MAX_PAYLOAD_BYTES", 32768, 1024),

		MaxProcesslistLimit:    getInt("MAX_PROCESSLIST_LIMIT", 100, 1),
		MaxSQLSummaryChars:     getInt("MAX_SQL_SUMMARY_CHARS", 300, 32),
		MaxLockWaitsLimit:      getInt("MAX_LOCK_WAITS_LIMIT", 50, 1),
		MaxTopStatementsLimit:  getInt("MAX_TOP_STATEMENTS_LIMIT", 50, 1),
		MaxInnoDBDeadlockBytes: getInt("MAX_INNODB_DEADLOCK_BYTES", 4096, 256),
		MaxRawExplainBytes:     getInt("MAX_RAW_EXPLAIN_BYTES", 8192, 256),
		MaxSQLBytes:            getInt("MAX_SQL_BYTES", 16384, 64),
		ExplainMaxTimeMS:       getInt("EXPLAIN_MAX_TIME_MS", 5000, 1),
		ExplainProdMaxTimeMS:   getInt("EXPLAIN_PROD_MAX_TIME_MS", 2000, 1),

		MaxInflightGlobal:        getInt("MAX_INFLIGHT_GLOBAL", 8, 1),
		MaxInflightPerDeployment: getInt("MAX_INFLIGHT_PER_DEPLOYMENT", 2, 1),

		AuditQueueSize:     getInt("AUDIT_QUEUE_SIZE", 1024, 1),
		AuditTimeoutMS:     getInt("AUDIT_TIMEOUT_MS", 2000, 100),
		AuditRetentionDays: getInt("AUDIT_RETENTION_DAYS", 90, 1),
	}

	if rawHosts := getStr("MCP_ALLOWED_HOSTS", ""); rawHosts != "" {
		for part := range strings.SplitSeq(rawHosts, ",") {
			if h := strings.TrimSpace(part); h != "" {
				cfg.MCPAllowedHosts = append(cfg.MCPAllowedHosts, strings.ToLower(h))
			}
		}
	}

	if cfg.MCPTransport != "http" && cfg.MCPTransport != "stdio" {
		errs = append(errs, fmt.Errorf("MCP_TRANSPORT must be 'http' or 'stdio', got %q", cfg.MCPTransport))
	}

	if cfg.MCPCallerHeader == "" {
		cfg.MCPCallerHeader = "X-Forwarded-User"
	}

	if cfg.ExplainMaxTimeMS > cfg.MaxTimeMSCeiling {
		errs = append(errs, fmt.Errorf("EXPLAIN_MAX_TIME_MS (%d) cannot exceed MAX_TIME_MS_CEILING (%d)", cfg.ExplainMaxTimeMS, cfg.MaxTimeMSCeiling))
	}
	if cfg.ExplainProdMaxTimeMS > cfg.ExplainMaxTimeMS {
		errs = append(errs, fmt.Errorf("EXPLAIN_PROD_MAX_TIME_MS (%d) cannot exceed EXPLAIN_MAX_TIME_MS (%d)", cfg.ExplainProdMaxTimeMS, cfg.ExplainMaxTimeMS))
	}
	if cfg.MaxInflightPerDeployment > cfg.MaxInflightGlobal {
		errs = append(errs, fmt.Errorf("MAX_INFLIGHT_PER_DEPLOYMENT (%d) cannot exceed MAX_INFLIGHT_GLOBAL (%d)", cfg.MaxInflightPerDeployment, cfg.MaxInflightGlobal))
	}

	switch cfg.MariaDBTLSMode {
	case "preferred", "required", "skip-verify", "verify-ca", "verify-full", "disable":
	default:
		errs = append(errs, fmt.Errorf("MARIADB_TLS_MODE invalid value %q", cfg.MariaDBTLSMode))
	}

	if cfg.MariaDBPassword == "" && cfg.MariaDBPasswordFile != "" {
		data, err := os.ReadFile(cfg.MariaDBPasswordFile)
		if err != nil {
			errs = append(errs, fmt.Errorf("MARIADB_PASSWORD_FILE read failed: %w", err))
		} else {
			cfg.MariaDBPassword = strings.TrimRight(string(data), "\r\n")
		}
	}

	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return cfg, nil
}

// ValidateRuntime checks fields required to start live CMDB and target DB connections.
func (c *Config) ValidateRuntime() error {
	var errs []error
	if c.CMDBDSN == "" {
		errs = append(errs, errors.New("CMDB_DSN is required"))
	}
	if c.MariaDBUsername == "" {
		errs = append(errs, errors.New("MARIADB_USERNAME is required"))
	}
	if c.MariaDBPassword == "" && c.MariaDBPasswordProd == "" && c.MariaDBPasswordStaging == "" && c.MariaDBPasswordDev == "" {
		errs = append(errs, errors.New("MARIADB_PASSWORD, MARIADB_PASSWORD_FILE, or a tier password override is required"))
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

// PasswordForTier returns the target MariaDB password for env_tier and a stable generation hash
// for connection pool cache keying.
func (c *Config) PasswordForTier(envTier string) (string, uint64) {
	pw := c.MariaDBPassword
	switch strings.ToLower(envTier) {
	case "prod":
		if c.MariaDBPasswordProd != "" {
			pw = c.MariaDBPasswordProd
		}
	case "staging":
		if c.MariaDBPasswordStaging != "" {
			pw = c.MariaDBPasswordStaging
		}
	case "dev":
		if c.MariaDBPasswordDev != "" {
			pw = c.MariaDBPasswordDev
		}
	}
	sum := sha256.Sum256([]byte(c.MariaDBUsername + "\x00" + pw + "\x00" + c.MariaDBTLSMode + "\x00" + c.MariaDBTLSCAFile))
	return pw, binary.BigEndian.Uint64(sum[:8])
}

// DefaultMaxTimeMS returns the default query timeout clamped to MaxTimeMSCeiling.
func (c *Config) DefaultMaxTimeMS() int {
	if c.MaxTimeMSCeiling < 3000 {
		return c.MaxTimeMSCeiling
	}
	return 3000
}
