package server

import (
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

// NewHTTPMux builds the hardened HTTP handler serving /mcp, /healthz, and /readyz (§7.1, §7.3).
func NewHTTPMux(
	cfg *config.Config,
	mcpServer *mcp.Server,
	cmdbStore *cmdb.Store,
	m *metrics.Metrics,
	logger *slog.Logger,
) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}

	opts := &mcp.StreamableHTTPOptions{
		JSONResponse:                 cfg.MCPJSONResponse,
		Logger:                       logger,
		SessionTimeout:               cfg.MCPSessionTimeout,
		MaxRequestBodyBytes:          cfg.MCPMaxRequestBytes,
		PropagateRequestCancellation: true,
	}
	if len(cfg.MCPAllowedHosts) > 0 {
		// Custom allowlist replaces localhost-only protection for gateway proxies (§7.1).
		opts.DisableLocalhostProtection = true
	}

	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return mcpServer
	}, opts)

	protectedMCP := hostAllowlistMiddleware(cfg.MCPAllowedHosts,
		callerLoggingMiddleware(cfg.TrustProxy, cfg.MCPCallerHeader, logger, mcpHandler),
	)

	mux := http.NewServeMux()
	mux.Handle("/mcp", protectedMCP)

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
		})
	})

	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := cmdbStore.Ping(r.Context()); err != nil {
			logger.Warn("readyz check failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"status": "unavailable",
				"error":  "cmdb unreachable",
			})
			return
		}
		snap := m.Snapshot()
		writeJSON(w, http.StatusOK, map[string]any{
			"status":              "ready",
			"active_pools":        snap.ActivePools,
			"inflight_operations": snap.InflightOperations,
			"audit_queue_depth":   snap.AuditQueueDepth,
			"audit_dropped_total": snap.AuditDropped,
			"cmdb_cache_hits":     snap.CMDBCacheHits,
		})
	})

	return mux
}

func hostAllowlistMiddleware(allowedHosts []string, next http.Handler) http.Handler {
	if len(allowedHosts) == 0 {
		return next
	}
	allowed := make(map[string]struct{}, len(allowedHosts))
	for _, h := range allowedHosts {
		allowed[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqHost := strings.ToLower(strings.TrimSpace(r.Host))
		if _, ok := allowed[reqHost]; !ok {
			hostOnly, _, err := net.SplitHostPort(reqHost)
			if err != nil {
				http.Error(w, "forbidden host", http.StatusForbidden)
				return
			}
			if _, ok2 := allowed[hostOnly]; !ok2 {
				http.Error(w, "forbidden host", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func callerLoggingMiddleware(trustProxy bool, headerName string, logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if trustProxy && headerName != "" {
			if caller := strings.TrimSpace(r.Header.Get(headerName)); caller != "" {
				logger.Info("mcp request", "method", r.Method, "path", r.URL.Path, "caller", caller)
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// NewHTTPServer builds an *http.Server with defensive HTTP timeouts.
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
}
