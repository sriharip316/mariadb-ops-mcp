package tools

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func TestGetTopStatements(t *testing.T) {
	t.Run("validation errors", func(t *testing.T) {
		rig := newTestRig(t)

		_, env, _ := rig.runner.GetTopStatements(t.Context(), nil, GetTopStatementsInput{ServerName: "db-01", OrderBy: "bad"})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for bad order_by, got %+v", env)
		}

		zero := 0
		_, env, _ = rig.runner.GetTopStatements(t.Context(), nil, GetTopStatementsInput{ServerName: "db-01", Limit: &zero})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for limit < 1, got %+v", env)
		}

		_, env, _ = rig.runner.GetTopStatements(t.Context(), nil, GetTopStatementsInput{ServerName: "db-01", SchemaName: "bad;schema"})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for bad schema_name, got %+v", env)
		}
	})

	t.Run("performance_schema OFF returns telemetry_enabled=false", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.PerformanceSchema = false

		res, env, err := rig.runner.GetTopStatements(t.Context(), nil, GetTopStatementsInput{ServerName: "db-01"})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[GetTopStatementsOutput](t, env)
		if out.TelemetryEnabled || len(out.Statements) != 0 || len(env.Warnings) != 1 {
			t.Fatalf("unexpected output when telemetry OFF: %+v warnings=%v", out, env.Warnings)
		}
	})

	t.Run("performance_schema ON with schema_name filter and order_by", func(t *testing.T) {
		rig := newTestRig(t)
		huge := 99999
		rig.mock.ExpectQuery("FROM performance_schema\\.events_statements_summary_by_digest WHERE DIGEST IS NOT NULL AND SCHEMA_NAME = \\? ORDER BY AVG_TIMER_WAIT DESC LIMIT \\?").
			WithArgs("orders", rig.cfg.MaxTopStatementsLimit).
			WillReturnRows(sqlmock.NewRows([]string{
				"SCHEMA_NAME", "DIGEST", "DIGEST_TEXT", "COUNT_STAR", "total_time_ms", "avg_time_ms",
				"SUM_ROWS_EXAMINED", "SUM_CREATED_TMP_DISK_TABLES", "SUM_SELECT_SCAN", "SUM_NO_INDEX_USED",
			}).AddRow("orders", "abc123", "SELECT * FROM orders WHERE id = ?", 100, 250.5, 2.505, 1000, 0, 1, 0))

		res, env, _ := rig.runner.GetTopStatements(t.Context(), nil, GetTopStatementsInput{
			ServerName: "db-01",
			OrderBy:    "avg_time",
			SchemaName: "orders",
			Limit:      &huge,
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", env)
		}
		out := decodeEnvelopeData[GetTopStatementsOutput](t, env)
		if !out.TelemetryEnabled || len(out.Statements) != 1 || out.Statements[0].SchemaName == nil || *out.Statements[0].SchemaName != "orders" {
			t.Fatalf("unexpected statements output: %+v", out)
		}
		if len(env.Warnings) != 1 {
			t.Fatalf("expected SCHEMA_NAME caveat warning, got %v", env.Warnings)
		}
	})

	t.Run("query error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM performance_schema\\.events_statements_summary_by_digest").WillReturnError(errors.New("ps failed"))
		res, env, _ := rig.runner.GetTopStatements(t.Context(), nil, GetTopStatementsInput{ServerName: "db-01"})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrMariaDBError {
			t.Fatalf("expected MARIADB_ERROR, got %+v", env)
		}
	})
}
