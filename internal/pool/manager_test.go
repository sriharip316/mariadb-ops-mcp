package pool

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

func TestParseMariaDBVersion(t *testing.T) {
	maj, min, pat, ok := ParseMariaDBVersion("10.6.28-MariaDB-1:10.6.28+maria~ubu2204")
	if !ok || maj != 10 || min != 6 || pat != 28 {
		t.Fatalf("unexpected version parse: (%d,%d,%d,%v)", maj, min, pat, ok)
	}
	if _, _, _, ok := ParseMariaDBVersion("8.0.39"); ok {
		t.Fatalf("expected MySQL version to fail -MariaDB check")
	}
}

func TestProbeRolesAndRejections(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Galera rejected
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("11.4.12-MariaDB", 0, 1, 0, 0))
	_, err = Probe(context.Background(), db, cmdb.ModeStandalone, 3000, 2000)
	var te *envelope.ToolError
	if !errors.As(err, &te) || te.Code != envelope.ErrToolNotApplicable {
		t.Fatalf("expected TOOL_NOT_APPLICABLE for Galera, got %v", err)
	}

	// Unsupported version 10.5
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("10.5.20-MariaDB", 0, 0, 0, 0))
	_, err = Probe(context.Background(), db, cmdb.ModeStandalone, 3000, 2000)
	if !errors.As(err, &te) || te.Code != envelope.ErrUnsupportedVersion {
		t.Fatalf("expected UNSUPPORTED_VERSION, got %v", err)
	}

	// Primary/replica with writable replica -> REPLICA + warning
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("11.8.6-MariaDB", 0, 0, 1, 0))
	mock.ExpectQuery("SHOW ALL REPLICAS STATUS").
		WillReturnRows(sqlmock.NewRows([]string{"Connection_name", "Master_Host", "Master_Port", "Slave_IO_Running", "Slave_SQL_Running", "Seconds_Behind_Master"}).
			AddRow("", "db-01.corp.local", 3306, "Yes", "Yes", 0))
	res, err := Probe(context.Background(), db, cmdb.ModePrimaryReplica, 3000, 2000)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.LiveRole != cmdb.RoleReplica || len(res.Warnings) == 0 {
		t.Fatalf("expected REPLICA with writable warning, got %+v", res)
	}
}

func TestClassifyError(t *testing.T) {
	if te := ClassifyError(&mysql.MySQLError{Number: 1045, Message: "denied"}, false); te.Code != envelope.ErrAuthFailed {
		t.Fatalf("expected AUTH_FAILED, got %s", te.Code)
	}
	if te := ClassifyError(&mysql.MySQLError{Number: 1142, Message: "forbidden"}, false); te.Code != envelope.ErrAuthForbidden {
		t.Fatalf("expected AUTH_FORBIDDEN, got %s", te.Code)
	}
	if te := ClassifyError(&mysql.MySQLError{Number: 1969, Message: "timeout"}, false); te.Code != envelope.ErrCommandTimeout {
		t.Fatalf("expected COMMAND_TIMEOUT, got %s", te.Code)
	}
	if te := ClassifyError(&mysql.MySQLError{Number: 1792, Message: "read only"}, false); te.Code != envelope.ErrGuardrailBlocked {
		t.Fatalf("expected GUARDRAIL_BLOCKED, got %s", te.Code)
	}
	if te := ClassifyError(&net.OpError{Op: "dial", Err: errors.New("refused")}, true); te.Code != envelope.ErrConnectionTimeout {
		t.Fatalf("expected CONNECTION_TIMEOUT, got %s", te.Code)
	}
	if ClassifyError(nil, false) != nil {
		t.Fatalf("expected nil for nil error")
	}
	origTE := envelope.NewToolError(envelope.ErrServerBusy, "busy", nil)
	if te := ClassifyError(origTE, false); te != origTE {
		t.Fatalf("expected ToolError passthrough, got %+v", te)
	}
	if te := ClassifyError(context.DeadlineExceeded, true); te.Code != envelope.ErrConnectionTimeout {
		t.Fatalf("expected CONNECTION_TIMEOUT on connect deadline, got %s", te.Code)
	}
	if te := ClassifyError(context.DeadlineExceeded, false); te.Code != envelope.ErrCommandTimeout {
		t.Fatalf("expected COMMAND_TIMEOUT on query deadline, got %s", te.Code)
	}
	if te := ClassifyError(&mysql.MySQLError{Number: 1064, Message: "syntax"}, false); te.Code != envelope.ErrInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT for 1064, got %s", te.Code)
	}
	if te := ClassifyError(&mysql.MySQLError{Number: 9999, Message: "other"}, false); te.Code != envelope.ErrMariaDBError {
		t.Fatalf("expected MARIADB_ERROR for 9999, got %s", te.Code)
	}
	if te := ClassifyError(driver.ErrBadConn, false); te.Code != envelope.ErrConnectionTimeout {
		t.Fatalf("expected CONNECTION_TIMEOUT for ErrBadConn, got %s", te.Code)
	}
	if te := ClassifyError(errors.New("TLS handshake failed"), false); te.Code != envelope.ErrConnectionTimeout {
		t.Fatalf("expected CONNECTION_TIMEOUT for TLS string error, got %s", te.Code)
	}
	if te := ClassifyError(errors.New("plain error"), false); te.Code != envelope.ErrMariaDBError {
		t.Fatalf("expected MARIADB_ERROR for generic error, got %s", te.Code)
	}
	if !IsNotFoundMySQLError(&mysql.MySQLError{Number: 1146}) || !IsNotFoundMySQLError(&mysql.MySQLError{Number: 1049}) || IsNotFoundMySQLError(errors.New("other")) {
		t.Fatalf("unexpected IsNotFoundMySQLError behavior")
	}
}

func TestManagerInvalidateOpenIsolatedAndQueryDeadline(t *testing.T) {
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "CLIENT_POOL_MAX":
			return "2", true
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
	m := metrics.New()
	mgr, err := NewManager(cfg, m)
	if err != nil {
		t.Fatal(err)
	}

	// Cache hit moves to front
	db1, err := mgr.Get("h1", 3306, "prod")
	if err != nil {
		t.Fatal(err)
	}
	db1Again, err := mgr.Get("h1", 3306, "prod")
	if err != nil || db1 != db1Again {
		t.Fatalf("expected cached pool hit, got %v %v", db1Again, err)
	}
	if _, err := mgr.Get("h2", 3306, "prod"); err != nil {
		t.Fatal(err)
	}

	ro := "ro.corp.local:3306"
	mgr.InvalidateForTarget(&cmdb.ResolvedTarget{
		FQDN:       "h1",
		Port:       3306,
		ROEndpoint: &ro,
		Members:    []cmdb.Member{{FQDN: "h2", Port: 3306}},
	}, nil)
	if m.Snapshot().ActivePools != 0 {
		t.Fatalf("expected 0 active pools after InvalidateForTarget, got %d", m.Snapshot().ActivePools)
	}

	iso, err := mgr.OpenIsolated("h1", 3306, "prod", "orders")
	if err != nil {
		t.Fatalf("OpenIsolated error: %v", err)
	}
	if err := iso.Close(); err != nil {
		t.Fatal(err)
	}

	// Nil-safe receivers
	var nilMgr *Manager
	nilMgr.InvalidateForTarget(&cmdb.ResolvedTarget{FQDN: "h1", Port: 3306}, nil)
	nilMgr.CloseAll()
	mgr.CloseAll()

	// QueryContextWithDeadline with sqlmock
	mockDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer mockDB.Close()

	mock.ExpectQuery("SET STATEMENT max_statement_time=0\\.001 FOR SELECT 1").
		WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	rows, cancel, err := QueryContextWithDeadline(context.Background(), mockDB, 0, 100, "SELECT 1")
	if err != nil {
		t.Fatalf("QueryContextWithDeadline failed: %v", err)
	}
	rows.Close()
	cancel()

	mock.ExpectQuery("SET STATEMENT max_statement_time=1\\.000 FOR SELECT 2").
		WillReturnError(&mysql.MySQLError{Number: 1969, Message: "max_statement_time exceeded"})
	_, _, err = QueryContextWithDeadline(context.Background(), mockDB, 1000, 100, "SELECT 2")
	var te *envelope.ToolError
	if !errors.As(err, &te) || te.Code != envelope.ErrCommandTimeout {
		t.Fatalf("expected COMMAND_TIMEOUT, got %v", err)
	}
}

func TestLRUPoolEvictionAndConfig(t *testing.T) {
	cfg, err := config.Load(func(k string) (string, bool) {
		switch k {
		case "CLIENT_POOL_MAX":
			return "2", true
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
	m := metrics.New()
	mgr, err := NewManager(cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.CloseAll()

	if _, err := mgr.Get("h1", 3306, "prod"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Get("h2", 3306, "prod"); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Get("h3", 3306, "prod"); err != nil {
		t.Fatal(err)
	}
	if m.Snapshot().ActivePools != 2 {
		t.Fatalf("expected max 2 active pools after LRU eviction, got %d", m.Snapshot().ActivePools)
	}

	mcfg := mgr.buildMySQLConfig("h1", 3306, "secret", "")
	if mcfg.MultiStatements || mcfg.InterpolateParams || mcfg.AllowAllFiles || mcfg.AllowCleartextPasswords || !mcfg.ParseTime {
		t.Fatalf("unexpected mysql.Config security flags: %+v", mcfg)
	}
}
