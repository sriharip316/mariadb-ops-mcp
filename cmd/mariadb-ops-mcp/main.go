package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/audit"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
	"github.com/sriharip316/mariadb-ops-mcp/internal/server"
	"github.com/sriharip316/mariadb-ops-mcp/internal/tools"
)

var serverVersion = "0.1.0"

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := run(logger); err != nil {
		logger.Error("mariadb-ops-mcp exited with error", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWith(ctx, os.LookupEnv, openHardenedCMDB, &mcp.StdioTransport{}, logger)
}

func runWith(
	ctx context.Context,
	lookupEnv func(string) (string, bool),
	openCMDB func(*config.Config) (*sql.DB, error),
	stdioTransport mcp.Transport,
	logger *slog.Logger,
) error {
	cfg, err := config.Load(lookupEnv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := cfg.ValidateRuntime(); err != nil {
		return fmt.Errorf("validate config: %w", err)
	}

	cmdbDB, err := openCMDB(cfg)
	if err != nil {
		return fmt.Errorf("open CMDB pool: %w", err)
	}
	defer cmdbDB.Close()

	m := metrics.New()
	poolMgr, err := pool.NewManager(cfg, m)
	if err != nil {
		return fmt.Errorf("init pool manager: %w", err)
	}
	defer poolMgr.CloseAll()

	cmdbStore := cmdb.NewStore(cmdbDB, cfg.CMDBCacheTTLSeconds, cfg.DefaultMaxTimeMS(), m, poolMgr.InvalidateForTarget)
	limiter := guardrails.NewConcurrencyLimiter(cfg.MaxInflightGlobal, cfg.MaxInflightPerDeployment, m)
	auditWriter := audit.NewWriter(cmdbDB, cfg.AuditQueueSize, cfg.AuditTimeoutMS, m, logger)
	defer func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.AuditTimeoutMS+500)*time.Millisecond)
		defer cancel()
		auditWriter.Shutdown(drainCtx)
	}()

	runner := tools.NewRunner(cfg, cmdbStore, poolMgr, limiter, auditWriter, m, logger)

	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "mariadb-ops-mcp",
		Version: serverVersion,
	}, nil)
	tools.RegisterAll(mcpServer, runner)

	if cfg.MCPTransport == "stdio" {
		logger.Info("starting mariadb-ops-mcp on stdio transport")
		if err := mcpServer.Run(ctx, stdioTransport); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}

	mux := server.NewHTTPMux(cfg, mcpServer, cmdbStore, m, logger)
	httpSrv := server.NewHTTPServer(cfg.ListenAddr, mux)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting mariadb-ops-mcp on streamable HTTP transport", "listen_addr", cfg.ListenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down HTTP server")
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}

func openHardenedCMDB(cfg *config.Config) (*sql.DB, error) {
	mcfg, err := mysql.ParseDSN(cfg.CMDBDSN)
	if err != nil {
		return nil, fmt.Errorf("parse CMDB_DSN: %w", err)
	}
	mcfg.MultiStatements = false
	mcfg.InterpolateParams = false
	mcfg.ParseTime = true
	mcfg.AllowAllFiles = false
	mcfg.AllowCleartextPasswords = false
	if mcfg.Timeout == 0 {
		mcfg.Timeout = 3 * time.Second
	}
	if mcfg.WriteTimeout == 0 {
		mcfg.WriteTimeout = 3 * time.Second
	}
	if mcfg.ReadTimeout == 0 {
		mcfg.ReadTimeout = time.Duration(cfg.DefaultMaxTimeMS()+cfg.OPOverheadMS) * time.Millisecond
	}

	connector, err := mysql.NewConnector(mcfg)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(60 * time.Second)
	db.SetConnMaxLifetime(30 * time.Minute)
	return db, nil
}
