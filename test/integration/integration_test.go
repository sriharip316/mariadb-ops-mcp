//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/audit"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
	"github.com/sriharip316/mariadb-ops-mcp/internal/tools"
)

// Integration tests expect Podman MariaDB instances configured via environment variables
// (see test/integration/run_podman.sh):
//
//	IT_CMDB_DSN, IT_STANDALONE_SERVERS (csv name:host:port), IT_PRIMARY_NAME, IT_REPLICA_NAME, IT_MARIADB_USER, IT_MARIADB_PASS
func TestLiveMariaDBFleet(t *testing.T) {
	cmdbDSN := os.Getenv("IT_CMDB_DSN")
	if cmdbDSN == "" {
		t.Skip("IT_CMDB_DSN not set; run via test/integration/run_podman.sh")
	}

	mcfg, err := mysql.ParseDSN(cmdbDSN)
	if err != nil {
		t.Fatal(err)
	}
	mcfg.ParseTime = true
	conn, err := mysql.NewConnector(mcfg)
	if err != nil {
		t.Fatal(err)
	}
	cmdbDB := sql.OpenDB(conn)
	defer cmdbDB.Close()

	cfg, err := config.Load(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}

	m := metrics.New()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pm, err := pool.NewManager(cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	defer pm.CloseAll()

	store := cmdb.NewStore(cmdbDB, 300, 3000, m, pm.InvalidateForTarget)
	lim := guardrails.NewConcurrencyLimiter(8, 2, m)
	aw := audit.NewWriter(cmdbDB, 256, 2000, m, logger)
	defer aw.Shutdown(context.Background())

	runner := tools.NewRunner(cfg, store, pm, lim, aw, m, logger)
	srv := mcp.NewServer(&mcp.Implementation{Name: "mariadb-ops-mcp-it", Version: "test"}, nil)
	tools.RegisterAll(srv, runner)

	t1, t2 := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	go func() { _ = srv.Run(ctx, t1) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "it-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	call := func(toolName string, args map[string]any) envelope.Envelope {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: toolName, Arguments: args})
		if err != nil {
			t.Fatalf("%s CallTool err: %v", toolName, err)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var env envelope.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatalf("%s decode envelope: %v (%s)", toolName, err, string(raw))
		}
		return env
	}

	if standalones := os.Getenv("IT_STANDALONE_SERVERS"); standalones != "" {
		for _, srvName := range strings.Split(standalones, ",") {
			srvName = strings.TrimSpace(srvName)
			if srvName == "" {
				continue
			}
			t.Run("standalone_"+srvName, func(t *testing.T) {
				env := call(tools.ToolResolveServerTopology, map[string]any{"server_name": srvName})
				if env.Status != envelope.StatusOK || env.Meta.ResolvedRole == nil || *env.Meta.ResolvedRole != cmdb.RoleStandalone {
					t.Fatalf("unexpected topology result: %+v", env)
				}

				if repEnv := call(tools.ToolGetReplicationStatus, map[string]any{"server_name": srvName}); repEnv.Error == nil || repEnv.Error.Code != envelope.ErrToolNotApplicable {
					t.Fatalf("expected TOOL_NOT_APPLICABLE on standalone, got %+v", repEnv)
				}

				if stEnv := call(tools.ToolGetServerStatus, map[string]any{"server_name": srvName}); stEnv.Status != envelope.StatusOK {
					t.Fatalf("get_server_status failed: %+v", stEnv)
				}

				if exEnv := call(tools.ToolExplainQuery, map[string]any{
					"server_name": srvName,
					"db_name":     "orders",
					"sql":         "SELECT * FROM orders WHERE id = 1",
					"verbosity":   "analyze",
				}); exEnv.Status != envelope.StatusOK {
					t.Fatalf("explain_query analyze failed: %+v", exEnv)
				}

				// Statement timeout test (1969) via tight max_time_ms on heavy recursive/cross join
				if toEnv := call(tools.ToolExplainQuery, map[string]any{
					"server_name": srvName,
					"db_name":     "orders",
					"sql":         "WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < 10000000) SELECT COUNT(*) FROM seq",
					"verbosity":   "analyze",
					"max_time_ms": 5,
				}); toEnv.Status != envelope.StatusError || toEnv.Error == nil || toEnv.Error.Code != envelope.ErrCommandTimeout {
					t.Logf("note: recursive CTE finished within 5ms or returned: %+v", toEnv)
				}

				// Privilege boundary (1142 -> AUTH_FORBIDDEN) on table without SELECT grant
				if privEnv := call(tools.ToolExplainQuery, map[string]any{
					"server_name": srvName,
					"db_name":     "restricted_db",
					"sql":         "SELECT * FROM secrets LIMIT 1",
				}); privEnv.Status != envelope.StatusError || privEnv.Error == nil || privEnv.Error.Code != envelope.ErrAuthForbidden {
					t.Fatalf("expected AUTH_FORBIDDEN on restricted_db, got %+v", privEnv)
				}
			})
		}
	}

	if primary := os.Getenv("IT_PRIMARY_NAME"); primary != "" {
		t.Run("primary_replica", func(t *testing.T) {
			pEnv := call(tools.ToolResolveServerTopology, map[string]any{"server_name": primary})
			if pEnv.Status != envelope.StatusOK || pEnv.Meta.ResolvedRole == nil || *pEnv.Meta.ResolvedRole != cmdb.RolePrimary {
				t.Fatalf("expected PRIMARY, got %+v", pEnv)
			}
			if prEnv := call(tools.ToolGetReplicationStatus, map[string]any{"server_name": primary}); prEnv.Status != envelope.StatusOK {
				t.Fatalf("primary get_replication_status failed: %+v", prEnv)
			}
		})
	}

	if replica := os.Getenv("IT_REPLICA_NAME"); replica != "" {
		t.Run("replica", func(t *testing.T) {
			rEnv := call(tools.ToolResolveServerTopology, map[string]any{"server_name": replica})
			if rEnv.Status != envelope.StatusOK || rEnv.Meta.ResolvedRole == nil || *rEnv.Meta.ResolvedRole != cmdb.RoleReplica {
				t.Fatalf("expected REPLICA, got %+v", rEnv)
			}
			if rrEnv := call(tools.ToolGetReplicationStatus, map[string]any{"server_name": replica}); rrEnv.Status != envelope.StatusOK {
				t.Fatalf("replica get_replication_status failed: %+v", rrEnv)
			}
			// Role-routed explain_query on prod primary -> routes to replica
			if prodPrimary := os.Getenv("IT_PROD_PRIMARY_NAME"); prodPrimary != "" {
				exEnv := call(tools.ToolExplainQuery, map[string]any{
					"server_name": prodPrimary,
					"db_name":     "orders",
					"sql":         "SELECT * FROM orders WHERE id = 1",
					"verbosity":   "analyze",
				})
				if exEnv.Status != envelope.StatusOK || exEnv.Meta.ResolvedRole == nil || *exEnv.Meta.ResolvedRole != cmdb.RoleReplica {
					t.Fatalf("expected role-routed REPLICA execution, got %+v", exEnv)
				}
			}
		})
	}
}
