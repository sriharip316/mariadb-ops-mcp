package tools

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

func TestGetReplicationStatus(t *testing.T) {
	t.Run("replica returns probe channels", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.LiveRole = cmdb.RoleReplica
		rig.probe.ReplicaChannels = []pool.ReplicaChannel{
			{ConnectionName: "main", MasterHost: "db-01.corp.local", MasterPort: 3306, IORunning: "Yes", SQLRunning: "Yes"},
		}

		res, env, err := rig.runner.GetReplicationStatus(t.Context(), nil, GetReplicationStatusInput{ServerName: "db-02"})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[GetReplicationStatusOutput](t, env)
		if out.Role != cmdb.RoleReplica || len(out.Channels) != 1 || out.Channels[0].ConnectionName != "main" {
			t.Fatalf("unexpected replica output: %+v", out)
		}
	})

	t.Run("replica with nil channels returns empty slice", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.LiveRole = cmdb.RoleReplica
		rig.probe.ReplicaChannels = nil

		_, env, _ := rig.runner.GetReplicationStatus(t.Context(), nil, GetReplicationStatusInput{ServerName: "db-02"})
		out, ok := env.Data.(GetReplicationStatusOutput)
		if !ok || out.Channels == nil || len(out.Channels) != 0 {
			t.Fatalf("expected non-nil empty channels, got %+v", env.Data)
		}
	})

	t.Run("primary returns binlog, GTID, and connected replicas", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SHOW BINLOG STATUS").
			WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB"}).
				AddRow("mariadb-bin.000014", "98765", ""))
		rig.mock.ExpectQuery("SELECT COALESCE\\(@@gtid_binlog_pos").
			WillReturnRows(sqlmock.NewRows([]string{"gb", "gc"}).AddRow("0-1-42", "0-1-42"))
		rig.mock.ExpectQuery("SELECT ID, USER, HOST, COMMAND").
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "HOST", "COMMAND", "STATE", "TIME"}).
				AddRow(55, "repl", "db-02:44000", "Binlog Dump", "Sending", 10))

		res, env, _ := rig.runner.GetReplicationStatus(t.Context(), nil, GetReplicationStatusInput{ServerName: "db-01"})
		if res.IsError {
			t.Fatalf("unexpected err: %+v", env)
		}
		out := decodeEnvelopeData[GetReplicationStatusOutput](t, env)
		if out.Role != cmdb.RolePrimary || out.Primary == nil {
			t.Fatalf("expected primary info, got %+v", out)
		}
		if out.Primary.File != "mariadb-bin.000014" || out.Primary.Position != 98765 || out.Primary.GTIDBinlogPos != "0-1-42" || len(out.Primary.ConnectedReplicas) != 1 {
			t.Fatalf("unexpected primary details: %+v", out.Primary)
		}
	})

	t.Run("hand-promoted replica reports PRIMARY, not its stopped channel", func(t *testing.T) {
		rig, promoted, _ := newPromotedReplicaRig(t)
		expectProbe(promoted, false, "No", "No")
		promoted.ExpectQuery("SHOW BINLOG STATUS").
			WillReturnRows(sqlmock.NewRows([]string{"File", "Position", "Binlog_Do_DB"}).
				AddRow("mariadb-bin.000014", "98765", ""))
		promoted.ExpectQuery("SELECT COALESCE\\(@@gtid_binlog_pos").
			WillReturnRows(sqlmock.NewRows([]string{"gb", "gc"}).AddRow("0-1-42", "0-1-42"))
		promoted.ExpectQuery("SELECT ID, USER, HOST, COMMAND").
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "HOST", "COMMAND", "STATE", "TIME"}).
				AddRow(55, "repl", "db-01:44000", "Binlog Dump", "Sending", 10))

		res, env, _ := rig.runner.GetReplicationStatus(t.Context(), nil, GetReplicationStatusInput{ServerName: "db-02"})
		if res.IsError {
			t.Fatalf("unexpected err: %+v", env)
		}
		out := decodeEnvelopeData[GetReplicationStatusOutput](t, env)
		if out.Role != cmdb.RolePrimary || out.Primary == nil || out.Primary.File != "mariadb-bin.000014" || len(out.Channels) != 0 {
			t.Fatalf("expected primary info without stopped channels, got %+v", out)
		}
		if err := promoted.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("primary partial failures emit warnings", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SHOW BINLOG STATUS").
			WillReturnRows(sqlmock.NewRows([]string{"File", "Position"}).AddRow("bin.001", "10"))
		rig.mock.ExpectQuery("SELECT COALESCE\\(@@gtid_binlog_pos").WillReturnError(errors.New("gtid fail"))
		rig.mock.ExpectQuery("SELECT ID, USER, HOST, COMMAND").WillReturnError(errors.New("dump fail"))

		res, env, _ := rig.runner.GetReplicationStatus(t.Context(), nil, GetReplicationStatusInput{ServerName: "db-01"})
		if res.IsError || len(env.Warnings) != 2 {
			t.Fatalf("expected 2 warnings, got res=%+v warnings=%v", res, env.Warnings)
		}
	})

	t.Run("primary SHOW BINLOG STATUS error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SHOW BINLOG STATUS").WillReturnError(errors.New("binlog denied"))
		res, env, _ := rig.runner.GetReplicationStatus(t.Context(), nil, GetReplicationStatusInput{ServerName: "db-01"})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrMariaDBError {
			t.Fatalf("expected MARIADB_ERROR, got %+v", env)
		}
	})
}
