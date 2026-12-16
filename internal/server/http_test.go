package server

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

func TestHealthzReadyzAndHostAllowlist(t *testing.T) {
	cfg, err := config.Load(func(k string) (string, bool) {
		if k == "MCP_ALLOWED_HOSTS" {
			return "mcp.corp.local:8080,localhost", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	m := metrics.New()
	store := cmdb.NewStore(db, 300, 3000, m, nil)
	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "mariadb-ops-mcp", Version: "test"}, nil)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	handler := NewHTTPMux(cfg, mcpSrv, store, m, logger)

	// /healthz
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/healthz = %d, want 200", rec.Code)
	}

	// /readyz healthy
	mock.ExpectQuery("SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	req = httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/readyz healthy = %d, want 200", rec.Code)
	}

	// /readyz unhealthy
	mock.ExpectQuery("SELECT 1").WillReturnError(errors.New("down"))
	req = httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz down = %d, want 503", rec.Code)
	}

	// /mcp rejects disallowed Host (DNS rebinding guard)
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Host = "evil.example.com:8080"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("/mcp disallowed host = %d, want 403", rec.Code)
	}

	// /mcp allows host from MCP_ALLOWED_HOSTS (reaches MCP handler, not 403)
	req = httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Host = "mcp.corp.local:8080"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("/mcp allowed host unexpectedly got 403")
	}

	// Method not allowed on /healthz and /readyz
	for _, path := range []string{"/healthz", "/readyz"} {
		req = httptest.NewRequest(http.MethodPost, path, nil)
		rec = httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d, want 405", path, rec.Code)
		}
	}

	// Host allowlist matching host without port + invalid host without port
	req = httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Host = "localhost:9090"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Fatalf("expected localhost:9090 to match localhost in allowlist")
	}

	req = httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Host = "bad-host-without-port"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed host without port, got %d", rec.Code)
	}

	// callerLoggingMiddleware with TrustProxy=true and nil logger fallback
	cfg.TrustProxy = true
	cfg.MCPAllowedHosts = nil
	h2 := NewHTTPMux(cfg, mcpSrv, store, m, nil)
	req = httptest.NewRequest(http.MethodGet, "/mcp", nil)
	req.Host = "127.0.0.1:8080"
	req.Header.Set("X-Forwarded-User", "alice")
	rec = httptest.NewRecorder()
	h2.ServeHTTP(rec, req)

	httpSrv := NewHTTPServer("127.0.0.1:0", h2)
	if httpSrv.Addr != "127.0.0.1:0" || httpSrv.ReadHeaderTimeout == 0 || httpSrv.IdleTimeout == 0 {
		t.Fatalf("unexpected NewHTTPServer settings: %+v", httpSrv)
	}
}
