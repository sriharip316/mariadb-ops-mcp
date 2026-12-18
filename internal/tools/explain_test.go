package tools

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

const sampleExplainPlan = `{
  "query_block": {
    "select_id": 1,
    "table": {
      "table_name": "orders",
      "access_type": "ref",
      "key": "idx_customer",
      "rows": 12,
      "filtered": 100
    }
  }
}`

func TestExplainQueryValidations(t *testing.T) {
	rig := newTestRig(t)

	_, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
		ServerName: "db-01",
		SQL:        "SELECT 1",
		Verbosity:  "invalid",
	})
	if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT for verbosity, got %+v", env)
	}

	zero := 0
	_, env, _ = rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
		ServerName: "db-01",
		SQL:        "SELECT 1",
		MaxTimeMS:  &zero,
	})
	if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT for max_time_ms, got %+v", env)
	}

	_, env, _ = rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
		ServerName: "db-01",
		SQL:        "SELECT 1",
		DBName:     "mysql",
	})
	if env.Status != envelope.StatusBlocked || env.Error == nil || env.Error.Code != envelope.ErrGuardrailBlocked {
		t.Fatalf("expected GUARDRAIL_BLOCKED for system db_name, got %+v", env)
	}

	_, env, _ = rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
		ServerName: "db-01",
		SQL:        "SELECT 1",
		DBName:     "bad;db",
	})
	if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT for invalid db_name, got %+v", env)
	}
}

func TestExplainQueryHandPromotedReplica(t *testing.T) {
	t.Run("prod analyze skips the promoted node for the live replica", func(t *testing.T) {
		rig, promoted, replica := newPromotedReplicaRig(t)
		expectProbe(promoted, false, "No", "No")
		expectProbe(replica, true, "Yes", "Yes")
		replica.ExpectQuery("ANALYZE FORMAT=JSON SELECT 1").
			WillReturnRows(sqlmock.NewRows([]string{"ANALYZE"}).AddRow(sampleExplainPlan))

		res, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName: "db-02",
			SQL:        "SELECT 1",
			Verbosity:  "analyze",
		})
		if res.IsError || env.Meta.FQDN != "db-01.corp.local" || env.Meta.ResolvedRole == nil || *env.Meta.ResolvedRole != cmdb.RoleReplica {
			t.Fatalf("expected analyze to run on the live replica db-01, got fqdn=%s status=%s role=%v error=%+v",
				env.Meta.FQDN, env.Status, env.Meta.ResolvedRole, env.Error)
		}
		if err := promoted.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		if err := replica.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("target_primary needs confirm_prod_execution on the promoted node", func(t *testing.T) {
		rig, promoted, replica := newPromotedReplicaRig(t)
		tp, confirm := true, true
		expectProbe(promoted, false, "No", "No")

		_, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName:    "db-02",
			SQL:           "SELECT 1",
			Verbosity:     "analyze",
			TargetPrimary: &tp,
		})
		if env.Status != envelope.StatusBlocked || env.Error == nil || env.Error.Code != envelope.ErrGuardrailBlocked {
			t.Fatalf("expected GUARDRAIL_BLOCKED on the promoted node, got status=%s error=%+v", env.Status, env.Error)
		}

		// Confirmed, the promoted node is reachable as the PRIMARY.
		expectProbe(promoted, false, "No", "No")
		promoted.ExpectQuery("ANALYZE FORMAT=JSON SELECT 1").
			WillReturnRows(sqlmock.NewRows([]string{"ANALYZE"}).AddRow(sampleExplainPlan))
		res, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName:           "db-02",
			SQL:                  "SELECT 1",
			Verbosity:            "analyze",
			TargetPrimary:        &tp,
			ConfirmProdExecution: &confirm,
		})
		if res.IsError || env.Meta.FQDN != "db-02.corp.local" || env.Meta.ResolvedRole == nil || *env.Meta.ResolvedRole != cmdb.RolePrimary {
			t.Fatalf("expected confirmed analyze on the promoted node as PRIMARY, got fqdn=%s status=%s role=%v error=%+v",
				env.Meta.FQDN, env.Status, env.Meta.ResolvedRole, env.Error)
		}
		if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "no replication thread is running") {
			t.Fatalf("expected the stale replica configuration warning, got %v", env.Warnings)
		}
		if err := promoted.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
		if err := replica.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestExplainQueryRoutingAndExecution(t *testing.T) {
	t.Run("routes via ro_endpoint to replica with isolated db_name", func(t *testing.T) {
		rig := newTestRig(t)
		ro := "ro.corp.local:3306"
		rig.resolver.target.ROEndpoint = &ro

		roDB, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = roDB.Close() })
		isoDB, isoMock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = isoDB.Close() })

		rig.pools.dbs["ro.corp.local:3306"] = roDB
		rig.pools.isolatedDB = isoDB
		rig.runner.probe = func(_ context.Context, db *sql.DB, _ string, _, _ int) (*pool.ProbeResult, error) {
			if db == roDB {
				return &pool.ProbeResult{Version: "11.8.6-MariaDB", Major: 11, Minor: 8, LiveRole: cmdb.RoleReplica}, nil
			}
			return &pool.ProbeResult{Version: "11.8.6-MariaDB", Major: 11, Minor: 8, LiveRole: cmdb.RolePrimary}, nil
		}

		isoMock.ExpectQuery("SET STATEMENT max_statement_time=2\\.000, tx_read_only=1 FOR EXPLAIN FORMAT=JSON SELECT \\* FROM orders").
			WillReturnRows(sqlmock.NewRows([]string{"EXPLAIN"}).AddRow(sampleExplainPlan))

		res, env, err := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName: "db-01",
			DBName:     "orders_db",
			SQL:        "SELECT * FROM orders",
		})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		if env.Meta.FQDN != "ro.corp.local" || len(rig.pools.isolatedCalls) != 1 {
			t.Fatalf("expected isolated call on ro.corp.local, got fqdn=%s isolated=%v", env.Meta.FQDN, rig.pools.isolatedCalls)
		}
		out := decodeEnvelopeData[ExplainQueryOutput](t, env)
		if out.Verbosity != "explain" || len(out.PlanSteps) != 1 {
			t.Fatalf("unexpected explain output: %+v", out)
		}
	})

	t.Run("prod analyze blocked when only primary reachable without confirm_prod_execution", func(t *testing.T) {
		rig := newTestRig(t)
		rig.runner.probe = func(_ context.Context, _ *sql.DB, _ string, _, _ int) (*pool.ProbeResult, error) {
			return &pool.ProbeResult{Version: "11.8.6-MariaDB", Major: 11, Minor: 8, LiveRole: cmdb.RolePrimary}, nil
		}

		res, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName: "db-01",
			SQL:        "SELECT * FROM orders",
			Verbosity:  "analyze",
		})
		if !res.IsError || env.Status != envelope.StatusBlocked || env.Error.Code != envelope.ErrGuardrailBlocked {
			t.Fatalf("expected GUARDRAIL_BLOCKED, got %+v", env)
		}
	})

	t.Run("fallback to primary with warning and raw_explain truncation", func(t *testing.T) {
		rig := newTestRig(t)
		rig.cfg.MaxRawExplainBytes = 20
		rig.resolver.target.EnvTier = "staging"

		pDB, pMock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pDB.Close() })
		rDB, _, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rDB.Close() })
		rig.pools.dbs["db-01.corp.local:3306"] = pDB
		rig.pools.dbs["db-02.corp.local:3306"] = rDB

		rig.runner.probe = func(_ context.Context, db *sql.DB, _ string, _, _ int) (*pool.ProbeResult, error) {
			if db == rDB {
				return nil, envelope.NewToolError(envelope.ErrConnectionTimeout, "replica down", nil)
			}
			return &pool.ProbeResult{Version: "11.8.6-MariaDB", Major: 11, Minor: 8, LiveRole: cmdb.RolePrimary}, nil
		}

		pMock.ExpectQuery("SET STATEMENT max_statement_time=2\\.000, tx_read_only=1 FOR ANALYZE FORMAT=JSON SELECT 1").
			WillReturnRows(sqlmock.NewRows([]string{"EXPLAIN"}).AddRow(sampleExplainPlan))

		res, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName: "db-01",
			SQL:        "SELECT 1",
			Verbosity:  "analyze",
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", env)
		}
		out := decodeEnvelopeData[ExplainQueryOutput](t, env)
		if len(out.RawExplain) != 20 || len(env.Warnings) < 2 {
			t.Fatalf("expected fallback + truncation warnings, got raw_len=%d warnings=%v", len(out.RawExplain), env.Warnings)
		}
	})

	t.Run("target_primary=true and standalone and immediate probe error propagation", func(t *testing.T) {
		rig := newTestRig(t)
		tp := true
		rig.resolver.target.DeploymentMode = cmdb.ModeStandalone
		rig.probe.LiveRole = cmdb.RoleStandalone
		rig.mock.ExpectQuery("EXPLAIN FORMAT=JSON SELECT 1").
			WillReturnRows(sqlmock.NewRows([]string{"EXPLAIN"}).AddRow(sampleExplainPlan))

		// Standalone non-prod analyze executes directly
		res, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName:    "db-01",
			SQL:           "SELECT 1",
			TargetPrimary: &tp,
		})
		if res.IsError || env.Meta.ResolvedRole == nil || *env.Meta.ResolvedRole != cmdb.RoleStandalone {
			t.Fatalf("unexpected standalone explain result: %+v", env)
		}

		// Primary-replica target_primary=true when no primary reachable -> TOOL_NOT_APPLICABLE
		rig.resolver.target.DeploymentMode = cmdb.ModePrimaryReplica
		rig.runner.probe = func(_ context.Context, _ *sql.DB, _ string, _, _ int) (*pool.ProbeResult, error) {
			return &pool.ProbeResult{Version: "11.8.6-MariaDB", Major: 11, Minor: 8, LiveRole: cmdb.RoleReplica}, nil
		}
		_, env2, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName:    "db-01",
			SQL:           "SELECT 1",
			TargetPrimary: &tp,
		})
		if env2.Error == nil || env2.Error.Code != envelope.ErrToolNotApplicable {
			t.Fatalf("expected TOOL_NOT_APPLICABLE when no primary found, got %+v", env2)
		}

		// Auth failed surfaces immediately instead of trying next candidate
		rig.runner.probe = func(_ context.Context, _ *sql.DB, _ string, _, _ int) (*pool.ProbeResult, error) {
			return nil, envelope.NewToolError(envelope.ErrAuthFailed, "bad password", nil)
		}
		_, env3, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{
			ServerName: "db-01",
			SQL:        "SELECT 1",
		})
		if env3.Error == nil || env3.Error.Code != envelope.ErrAuthFailed {
			t.Fatalf("expected AUTH_FAILED immediately, got %+v", env3)
		}
	})

	t.Run("invalid explain JSON and SQL error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.resolver.target.DeploymentMode = cmdb.ModeStandalone
		rig.probe.LiveRole = cmdb.RoleStandalone
		rig.mock.ExpectQuery("EXPLAIN FORMAT=JSON SELECT 1").
			WillReturnRows(sqlmock.NewRows([]string{"EXPLAIN"}).AddRow("not-json"))

		res, env, _ := rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{ServerName: "db-01", SQL: "SELECT 1"})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrInternalError {
			t.Fatalf("expected INTERNAL_ERROR for invalid explain JSON, got %+v", env)
		}

		rig.mock.ExpectQuery("EXPLAIN FORMAT=JSON SELECT 1").WillReturnError(errors.New("syntax"))
		res, env, _ = rig.runner.ExplainQuery(t.Context(), nil, ExplainQueryInput{ServerName: "db-01", SQL: "SELECT 1"})
		if !res.IsError || env.Error == nil || !strings.Contains(env.Error.Message, "syntax") {
			t.Fatalf("expected query error in envelope, got %+v", env)
		}
	})
}
