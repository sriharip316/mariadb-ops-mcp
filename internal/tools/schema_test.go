package tools

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func TestListDatabases(t *testing.T) {
	t.Run("invalid regex rejected", func(t *testing.T) {
		rig := newTestRig(t)
		_, env, _ := rig.runner.ListDatabases(t.Context(), nil, ListDatabasesInput{ServerName: "db-01", NamePattern: "[bad"})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT, got %+v", env)
		}
	})

	t.Run("default excludes system schemas and computes total_bytes", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.SCHEMATA s").
			WillReturnRows(sqlmock.NewRows([]string{"SCHEMA_NAME", "table_count", "data_bytes", "index_bytes"}).
				AddRow("information_schema", 70, 0, 0).
				AddRow("mysql", 30, 100, 50).
				AddRow("orders", 5, 1000, 500))

		res, env, _ := rig.runner.ListDatabases(t.Context(), nil, ListDatabasesInput{ServerName: "db-01"})
		if res.IsError {
			t.Fatalf("unexpected err: %+v", env)
		}
		out := decodeEnvelopeData[ListDatabasesOutput](t, env)
		if len(out.Databases) != 1 || out.Databases[0].Name != "orders" || out.TotalBytes == nil || *out.TotalBytes != 1500 {
			t.Fatalf("unexpected list_databases output: %+v", out)
		}
	})

	t.Run("include_system and name_pattern omits total_bytes", func(t *testing.T) {
		rig := newTestRig(t)
		inc := true
		rig.mock.ExpectQuery("FROM information_schema\\.SCHEMATA s").
			WillReturnRows(sqlmock.NewRows([]string{"SCHEMA_NAME", "table_count", "data_bytes", "index_bytes"}).
				AddRow("mysql", 30, 100, 50).
				AddRow("orders", 5, 1000, 500))

		_, env, _ := rig.runner.ListDatabases(t.Context(), nil, ListDatabasesInput{
			ServerName:    "db-01",
			IncludeSystem: &inc,
			NamePattern:   "^my",
		})
		out := decodeEnvelopeData[ListDatabasesOutput](t, env)
		if len(out.Databases) != 1 || out.Databases[0].Name != "mysql" || out.TotalBytes != nil {
			t.Fatalf("unexpected filtered output: %+v", out)
		}
	})
}

func TestListTables(t *testing.T) {
	t.Run("missing schema returns exists=false with warning", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SELECT 1 FROM information_schema\\.SCHEMATA").
			WithArgs("missing_db").
			WillReturnRows(sqlmock.NewRows([]string{"1"}))

		res, env, _ := rig.runner.ListTables(t.Context(), nil, ListTablesInput{ServerName: "db-01", DBName: "missing_db"})
		if res.IsError || len(env.Warnings) != 1 {
			t.Fatalf("expected warning for missing schema, got res=%+v warnings=%v", res, env.Warnings)
		}
		out := decodeEnvelopeData[ListTablesOutput](t, env)
		if out.Exists || len(out.Tables) != 0 {
			t.Fatalf("expected exists=false, got %+v", out)
		}
	})

	t.Run("existing schema with name_pattern", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SELECT 1 FROM information_schema\\.SCHEMATA").
			WithArgs("orders").
			WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		rig.mock.ExpectQuery("FROM information_schema\\.TABLES").
			WithArgs("orders").
			WillReturnRows(sqlmock.NewRows([]string{"TABLE_NAME", "TABLE_TYPE", "ENGINE", "TABLE_ROWS", "DATA_LENGTH", "INDEX_LENGTH", "DATA_FREE"}).
				AddRow("orders", "BASE TABLE", "InnoDB", 100, 16384, 8192, 0).
				AddRow("audit", "BASE TABLE", "InnoDB", 50, 8192, 0, 0))

		_, env, _ := rig.runner.ListTables(t.Context(), nil, ListTablesInput{
			ServerName:  "db-01",
			DBName:      "orders",
			NamePattern: "^ord",
		})
		out := decodeEnvelopeData[ListTablesOutput](t, env)
		if !out.Exists || len(out.Tables) != 1 || out.Tables[0].Name != "orders" {
			t.Fatalf("unexpected list_tables output: %+v", out)
		}
	})

	t.Run("invalid db_name", func(t *testing.T) {
		rig := newTestRig(t)
		_, env, _ := rig.runner.ListTables(t.Context(), nil, ListTablesInput{ServerName: "db-01", DBName: "bad;db"})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT, got %+v", env)
		}
	})
}

func TestGetTableStats(t *testing.T) {
	t.Run("validation errors", func(t *testing.T) {
		rig := newTestRig(t)
		badScale := int64(0)
		_, env, _ := rig.runner.GetTableStats(t.Context(), nil, GetTableStatsInput{
			ServerName: "db-01",
			DBName:     "orders",
			TableName:  "items",
			Scale:      &badScale,
		})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for scale=0, got %+v", env)
		}
	})

	t.Run("missing table returns exists=false", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.TABLES").
			WithArgs("orders", "missing").
			WillReturnRows(sqlmock.NewRows([]string{"e", "r", "tr", "ar", "d", "i", "f", "ai", "c"}))

		_, env, _ := rig.runner.GetTableStats(t.Context(), nil, GetTableStatsInput{
			ServerName: "db-01",
			DBName:     "orders",
			TableName:  "missing",
		})
		out := decodeEnvelopeData[GetTableStatsOutput](t, env)
		if out.Exists || len(env.Warnings) != 1 {
			t.Fatalf("expected exists=false + warning, got %+v warnings=%v", out, env.Warnings)
		}
	})

	t.Run("existing table with scale and include_ddl", func(t *testing.T) {
		rig := newTestRig(t)
		scale := int64(1024)
		incDDL := true
		rig.mock.ExpectQuery("FROM information_schema\\.TABLES").
			WithArgs("orders", "items").
			WillReturnRows(sqlmock.NewRows([]string{"e", "r", "tr", "ar", "d", "i", "f", "ai", "c"}).
				AddRow("InnoDB", "Dynamic", 500, 128, 2048, 1024, 512, 501, "utf8mb4_general_ci"))
		rig.mock.ExpectQuery("SHOW CREATE TABLE `orders`\\.`items`").
			WillReturnRows(sqlmock.NewRows([]string{"Table", "Create Table"}).
				AddRow("items", "CREATE TABLE `items` (id INT PRIMARY KEY)"))

		res, env, _ := rig.runner.GetTableStats(t.Context(), nil, GetTableStatsInput{
			ServerName: "db-01",
			DBName:     "orders",
			TableName:  "items",
			Scale:      &scale,
			IncludeDDL: &incDDL,
		})
		if res.IsError {
			t.Fatalf("unexpected err: %+v", env)
		}
		out := decodeEnvelopeData[GetTableStatsOutput](t, env)
		if !out.Exists || out.AvgRowLength != 128 || out.DataSize != 2.0 || out.AutoIncrement == nil || *out.AutoIncrement != 501 || out.CreateTableDDL == "" {
			t.Fatalf("unexpected table stats output: %+v", out)
		}
	})

	t.Run("SHOW CREATE TABLE 1146 disappearance warning", func(t *testing.T) {
		rig := newTestRig(t)
		incDDL := true
		rig.mock.ExpectQuery("FROM information_schema\\.TABLES").
			WillReturnRows(sqlmock.NewRows([]string{"e", "r", "tr", "ar", "d", "i", "f", "ai", "c"}).
				AddRow("InnoDB", "Dynamic", 1, 10, 1024, 0, 0, nil, "utf8mb4_general_ci"))
		rig.mock.ExpectQuery("SHOW CREATE TABLE `orders`\\.`items`").
			WillReturnError(&mysql.MySQLError{Number: 1146, Message: "doesn't exist"})

		_, env, _ := rig.runner.GetTableStats(t.Context(), nil, GetTableStatsInput{
			ServerName: "db-01",
			DBName:     "orders",
			TableName:  "items",
			IncludeDDL: &incDDL,
		})
		out := decodeEnvelopeData[GetTableStatsOutput](t, env)
		if out.Exists || len(env.Warnings) != 1 {
			t.Fatalf("expected Exists=false and disappearance warning, got %+v warnings=%v", out, env.Warnings)
		}
	})
}

func TestGetIndexStats(t *testing.T) {
	t.Run("missing table", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SELECT 1 FROM information_schema\\.TABLES").
			WithArgs("orders", "missing").
			WillReturnRows(sqlmock.NewRows([]string{"1"}))

		_, env, _ := rig.runner.GetIndexStats(t.Context(), nil, GetIndexStatsInput{
			ServerName: "db-01",
			DBName:     "orders",
			TableName:  "missing",
		})
		out := decodeEnvelopeData[GetIndexStatsOutput](t, env)
		if out.Exists || out.TelemetrySource != "none" || len(env.Warnings) != 1 {
			t.Fatalf("unexpected output: %+v", out)
		}
	})

	t.Run("performance_schema telemetry and sorting", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SELECT 1 FROM information_schema\\.TABLES").
			WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		rig.mock.ExpectQuery("FROM information_schema\\.STATISTICS").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "INDEX_TYPE", "COLUMN_NAME", "CARDINALITY"}).
				AddRow("PRIMARY", 0, "BTREE", "id", 1000).
				AddRow("idx_unused", 1, "BTREE", "status", 5))
		rig.mock.ExpectQuery("FROM performance_schema\\.table_io_waits_summary_by_index_usage").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "COUNT_READ", "COUNT_WRITE", "COUNT_FETCH"}).
				AddRow(nil, 10, 0, 25).
				AddRow("PRIMARY", 500, 10, 500))

		_, env, _ := rig.runner.GetIndexStats(t.Context(), nil, GetIndexStatsInput{
			ServerName: "db-01",
			DBName:     "orders",
			TableName:  "items",
		})
		out := decodeEnvelopeData[GetIndexStatsOutput](t, env)
		if out.TelemetrySource != "performance_schema" || out.FullTableScans == nil || *out.FullTableScans != 25 {
			t.Fatalf("unexpected index telemetry: %+v", out)
		}
		if len(out.Indexes) != 2 || out.Indexes[0].Name != "idx_unused" || *out.Indexes[0].Reads != 0 {
			t.Fatalf("expected idx_unused sorted first with zero-filled reads, got %+v", out.Indexes)
		}
	})

	t.Run("userstat fallback and error fallback", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.PerformanceSchema = false
		rig.probe.Userstat = true
		rig.mock.ExpectQuery("SELECT 1 FROM information_schema\\.TABLES").WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		rig.mock.ExpectQuery("FROM information_schema\\.STATISTICS").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "INDEX_TYPE", "COLUMN_NAME", "CARDINALITY"}).
				AddRow("PRIMARY", 0, "BTREE", "id", 100))
		rig.mock.ExpectQuery("FROM information_schema\\.INDEX_STATISTICS").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "ROWS_READ"}).AddRow("PRIMARY", 77))

		_, env, _ := rig.runner.GetIndexStats(t.Context(), nil, GetIndexStatsInput{ServerName: "db-01", DBName: "orders", TableName: "items"})
		out := decodeEnvelopeData[GetIndexStatsOutput](t, env)
		if out.TelemetrySource != "userstat" || out.Indexes[0].Reads == nil || *out.Indexes[0].Reads != 77 {
			t.Fatalf("unexpected userstat output: %+v", out)
		}

		// Userstat query error degrades to telemetry_source=none + warning
		rig.mock.ExpectQuery("SELECT 1 FROM information_schema\\.TABLES").WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		rig.mock.ExpectQuery("FROM information_schema\\.STATISTICS").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "INDEX_TYPE", "COLUMN_NAME", "CARDINALITY"}).
				AddRow("PRIMARY", 0, "BTREE", "id", 100))
		rig.mock.ExpectQuery("FROM information_schema\\.INDEX_STATISTICS").WillReturnError(errors.New("denied"))

		_, env2, _ := rig.runner.GetIndexStats(t.Context(), nil, GetIndexStatsInput{ServerName: "db-01", DBName: "orders", TableName: "items"})
		out2 := decodeEnvelopeData[GetIndexStatsOutput](t, env2)
		if out2.TelemetrySource != "none" || len(env2.Warnings) != 1 {
			t.Fatalf("expected degraded telemetry_source=none, got %+v warnings=%v", out2, env2.Warnings)
		}
	})

	t.Run("both telemetry off emits warning", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.PerformanceSchema = false
		rig.probe.Userstat = false
		rig.mock.ExpectQuery("SELECT 1 FROM information_schema\\.TABLES").WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
		rig.mock.ExpectQuery("FROM information_schema\\.STATISTICS").
			WillReturnRows(sqlmock.NewRows([]string{"INDEX_NAME", "NON_UNIQUE", "INDEX_TYPE", "COLUMN_NAME", "CARDINALITY"}).
				AddRow("PRIMARY", 0, "BTREE", "id", 100))

		_, env, _ := rig.runner.GetIndexStats(t.Context(), nil, GetIndexStatsInput{ServerName: "db-01", DBName: "orders", TableName: "items"})
		out := decodeEnvelopeData[GetIndexStatsOutput](t, env)
		if out.TelemetrySource != "none" || len(env.Warnings) != 1 {
			t.Fatalf("expected none + warning, got %+v warnings=%v", out, env.Warnings)
		}
	})
}
