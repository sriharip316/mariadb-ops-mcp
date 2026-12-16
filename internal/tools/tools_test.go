package tools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/audit"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

func newTestRunner(t *testing.T) (*Runner, sqlmock.Sqlmock, func()) {
	t.Helper()
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "MARIADB_USERNAME":
			return "svc_ai_ops_ro", true
		case "MARIADB_PASSWORD":
			return "secret", true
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

	m := metrics.New()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pm, err := pool.NewManager(cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	store := cmdb.NewStore(db, 300, 3000, m, pm.InvalidateForTarget)
	lim := guardrails.NewConcurrencyLimiter(8, 2, m)
	aw := audit.NewWriter(db, 16, 1000, m, logger)
	runner := NewRunner(cfg, store, pm, lim, aw, m, logger)

	cleanup := func() {
		ctx := context.Background()
		aw.Shutdown(ctx)
		pm.CloseAll()
		_ = db.Close()
	}
	return runner, mock, cleanup
}

func TestMCPToolRegistrationSchemasAndCalls(t *testing.T) {
	runner, mock, cleanup := newTestRunner(t)
	defer cleanup()

	// Expect two audit inserts from the two tool calls below (best-effort async)
	mock.ExpectExec("INSERT INTO agent_cmdb\\.mcp_audit_log").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO agent_cmdb\\.mcp_audit_log").WillReturnResult(sqlmock.NewResult(0, 1))

	srv := mcp.NewServer(&mcp.Implementation{Name: "mariadb-ops-mcp", Version: "test"}, nil)
	RegisterAll(srv, runner)

	t1, t2 := mcp.NewInMemoryTransports()
	ctx := t.Context()

	go func() {
		_ = srv.Run(ctx, t1)
	}()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	session, err := client.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(listRes.Tools) != 13 {
		t.Fatalf("expected 13 registered tools, got %d", len(listRes.Tools))
	}
	for _, tool := range listRes.Tools {
		if tool.Annotations == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("tool %q missing ReadOnlyHint=true", tool.Name)
		}
		if tool.OutputSchema == nil {
			t.Fatalf("tool %q missing OutputSchema", tool.Name)
		}
		rawSchema, _ := json.Marshal(tool.InputSchema)
		var schemaMap map[string]any
		_ = json.Unmarshal(rawSchema, &schemaMap)
		if ap, ok := schemaMap["additionalProperties"].(bool); !ok || ap {
			t.Fatalf("tool %q InputSchema must have additionalProperties=false, got %s", tool.Name, string(rawSchema))
		}
	}

	// Unknown field rejected by schema validation before handler runs
	resUnknown, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolGetServerStatus,
		Arguments: map[string]any{
			"server_name": "db-01",
			"bogus_field": true,
		},
	})
	if err != nil {
		t.Fatalf("unexpected protocol err: %v", err)
	}
	if !resUnknown.IsError {
		t.Fatalf("expected IsError=true for unknown field")
	}

	// get_server_variables with neither groups nor name_pattern -> INVALID_ARGUMENT envelope
	resVars, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolGetServerVariables,
		Arguments: map[string]any{
			"server_name": "db-01",
		},
	})
	if err != nil {
		t.Fatalf("unexpected protocol err: %v", err)
	}
	if !resVars.IsError {
		t.Fatalf("expected IsError=true")
	}
	var env envelope.Envelope
	rawSC, _ := json.Marshal(resVars.StructuredContent)
	if err := json.Unmarshal(rawSC, &env); err != nil {
		t.Fatalf("expected envelope in StructuredContent: %v (%s)", err, string(rawSC))
	}
	if env.Status != envelope.StatusError || env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT envelope, got %+v", env)
	}

	// explain_query with DML -> GUARDRAIL_BLOCKED envelope with status="blocked"
	resBlocked, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: ToolExplainQuery,
		Arguments: map[string]any{
			"server_name": "db-01",
			"sql":         "DELETE FROM orders WHERE id = 1",
		},
	})
	if err != nil {
		t.Fatalf("unexpected protocol err: %v", err)
	}
	if !resBlocked.IsError {
		t.Fatalf("expected IsError=true")
	}
	rawBlocked, _ := json.Marshal(resBlocked.StructuredContent)
	if err := json.Unmarshal(rawBlocked, &env); err != nil {
		t.Fatal(err)
	}
	if env.Status != envelope.StatusBlocked || env.Error == nil || env.Error.Code != envelope.ErrGuardrailBlocked {
		t.Fatalf("expected GUARDRAIL_BLOCKED envelope, got %+v", env)
	}
}
