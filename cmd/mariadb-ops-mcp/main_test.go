package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
)

func TestOpenHardenedCMDB(t *testing.T) {
	cfg, err := config.Load(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}

	cfg.CMDBDSN = "invalid-dsn-without-slash"
	if _, err := openHardenedCMDB(cfg); err == nil {
		t.Fatalf("expected parse error for invalid DSN")
	}

	cfg.CMDBDSN = "mcp_ops:secret@tcp(127.0.0.1:3306)/agent_cmdb"
	db, err := openHardenedCMDB(cfg)
	if err != nil {
		t.Fatalf("unexpected openHardenedCMDB error: %v", err)
	}
	defer db.Close()
	if stats := db.Stats(); stats.MaxOpenConnections != 4 {
		t.Fatalf("expected MaxOpenConnections=4, got %d", stats.MaxOpenConnections)
	}
}

func TestRunWithValidationAndTransports(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("config load failure", func(t *testing.T) {
		err := runWith(t.Context(), func(k string) (string, bool) {
			if k == "MCP_TRANSPORT" {
				return "grpc", true
			}
			return "", false
		}, openHardenedCMDB, nil, logger)
		if err == nil || !strings.Contains(err.Error(), "load config") {
			t.Fatalf("expected load config error, got %v", err)
		}
	})

	t.Run("runtime validation failure", func(t *testing.T) {
		err := runWith(t.Context(), func(string) (string, bool) { return "", false }, openHardenedCMDB, nil, logger)
		if err == nil || !strings.Contains(err.Error(), "validate config") {
			t.Fatalf("expected validate config error, got %v", err)
		}
	})

	t.Run("open CMDB failure", func(t *testing.T) {
		err := runWith(t.Context(), func(k string) (string, bool) {
			switch k {
			case "CMDB_DSN":
				return "mcp_ops:secret@tcp(127.0.0.1:3306)/agent_cmdb", true
			case "MARIADB_USERNAME":
				return "svc", true
			case "MARIADB_PASSWORD":
				return "pw", true
			}
			return "", false
		}, func(*config.Config) (*sql.DB, error) {
			return nil, errors.New("dial err")
		}, nil, logger)
		if err == nil || !strings.Contains(err.Error(), "open CMDB pool") {
			t.Fatalf("expected open CMDB pool error, got %v", err)
		}
	})

	t.Run("pool manager init failure", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		err = runWith(t.Context(), func(k string) (string, bool) {
			switch k {
			case "CMDB_DSN":
				return "mcp_ops:secret@tcp(127.0.0.1:3306)/agent_cmdb", true
			case "MARIADB_USERNAME":
				return "svc", true
			case "MARIADB_PASSWORD":
				return "pw", true
			case "MARIADB_TLS_CA_FILE":
				return "/nonexistent/ca.pem", true
			}
			return "", false
		}, func(*config.Config) (*sql.DB, error) {
			return db, nil
		}, nil, logger)
		if err == nil || !strings.Contains(err.Error(), "init pool manager") {
			t.Fatalf("expected init pool manager error, got %v", err)
		}
	})

	t.Run("stdio transport runs and exits on cancel", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t1, t2 := mcp.NewInMemoryTransports()
		ctx, cancel := context.WithCancel(t.Context())

		done := make(chan error, 1)
		go func() {
			done <- runWith(ctx, func(k string) (string, bool) {
				switch k {
				case "CMDB_DSN":
					return "mcp_ops:secret@tcp(127.0.0.1:3306)/agent_cmdb", true
				case "MARIADB_USERNAME":
					return "svc", true
				case "MARIADB_PASSWORD":
					return "pw", true
				case "MCP_TRANSPORT":
					return "stdio", true
				}
				return "", false
			}, func(*config.Config) (*sql.DB, error) {
				return db, nil
			}, t1, logger)
		}()

		client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
		sess, err := client.Connect(ctx, t2, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = sess.Close()
		cancel()

		if err := <-done; err != nil {
			t.Fatalf("expected clean exit on cancel, got %v", err)
		}
	})

	t.Run("http transport shuts down on cancel", func(t *testing.T) {
		db, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		err = runWith(ctx, func(k string) (string, bool) {
			switch k {
			case "CMDB_DSN":
				return "mcp_ops:secret@tcp(127.0.0.1:3306)/agent_cmdb", true
			case "MARIADB_USERNAME":
				return "svc", true
			case "MARIADB_PASSWORD":
				return "pw", true
			case "MCP_TRANSPORT":
				return "http", true
			case "LISTEN_ADDR":
				return "127.0.0.1:0", true
			}
			return "", false
		}, func(*config.Config) (*sql.DB, error) {
			return db, nil
		}, nil, logger)
		if err != nil {
			t.Fatalf("expected clean HTTP shutdown on cancel, got %v", err)
		}
	})
}
