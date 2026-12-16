package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func TestGetServerStatus(t *testing.T) {
	t.Run("unknown section rejected", func(t *testing.T) {
		rig := newTestRig(t)
		res, env, _ := rig.runner.GetServerStatus(t.Context(), nil, GetServerStatusInput{
			ServerName: "db-01",
			Sections:   []string{"nonexistent"},
		})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT, got %+v", env)
		}
	})

	t.Run("specific sections with 11.4+ warning and fallback warnings", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.GLOBAL_STATUS").
			WillReturnRows(sqlmock.NewRows([]string{"VARIABLE_NAME", "VARIABLE_VALUE"}).
				AddRow("Uptime", "86400").
				AddRow("Innodb_buffer_pool_wait_free", "0").
				AddRow("Innodb_data_reads", "123").
				AddRow("Innodb_row_lock_waits", "4").
				AddRow("Slave_running", "ON"))

		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_BUFFER_POOL_STATS").
			WillReturnRows(sqlmock.NewRows([]string{"p", "f", "d", "m", "pr", "pl", "pf", "hr"}).
				AddRow(1024, 100, 900, 24, 1, 2, 3, 998.5))

		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_METRICS").
			WillReturnError(errors.New("metrics unavailable"))

		res, env, err := rig.runner.GetServerStatus(t.Context(), nil, GetServerStatusInput{
			ServerName: "db-01",
			Sections:   []string{"innodb_buffer_pool", "innodb_io", "innodb_locks", "replication"},
		})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[GetServerStatusOutput](t, env)
		if out.UptimeSeconds != 86400 || out.Sections["replication"]["Slave_running"] != "ON" {
			t.Fatalf("unexpected status output: %+v", out)
		}
		if out.Sections["innodb_buffer_pool"]["POOL_SIZE"] != float64(1024) {
			t.Fatalf("expected POOL_SIZE in buffer pool stats, got %+v", out.Sections["innodb_buffer_pool"])
		}
		if len(env.Warnings) < 2 {
			t.Fatalf("expected 11.4+ and INNODB_METRICS warnings, got %v", env.Warnings)
		}
	})

	t.Run("default sections and INNODB_METRICS success", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.Major = 10
		rig.probe.Minor = 11
		rig.mock.ExpectQuery("FROM information_schema\\.GLOBAL_STATUS").
			WillReturnRows(sqlmock.NewRows([]string{"VARIABLE_NAME", "VARIABLE_VALUE"}).
				AddRow("Uptime", "100").
				AddRow("Connections", "42"))
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_BUFFER_POOL_STATS").
			WillReturnError(errors.New("bp denied"))
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_METRICS").
			WillReturnRows(sqlmock.NewRows([]string{"NAME", "COUNT"}).
				AddRow("lock_deadlocks", 2))

		res, env, _ := rig.runner.GetServerStatus(t.Context(), nil, GetServerStatusInput{ServerName: "db-01"})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", env)
		}
		out := decodeEnvelopeData[GetServerStatusOutput](t, env)
		if len(out.Sections) != len(defaultStatusSections) {
			t.Fatalf("expected %d default sections, got %d", len(defaultStatusSections), len(out.Sections))
		}
		if out.Sections["innodb_locks"]["lock_deadlocks"] != float64(2) {
			t.Fatalf("expected lock_deadlocks metric, got %+v", out.Sections["innodb_locks"])
		}
		if len(env.Warnings) != 1 || !strings.Contains(env.Warnings[0], "INNODB_BUFFER_POOL_STATS") {
			t.Fatalf("expected buffer pool warning, got %v", env.Warnings)
		}
	})

	t.Run("global status query error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.GLOBAL_STATUS").
			WillReturnError(errors.New("query failed"))

		res, env, _ := rig.runner.GetServerStatus(t.Context(), nil, GetServerStatusInput{
			ServerName: "db-01",
			Sections:   []string{"queries"},
		})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrMariaDBError {
			t.Fatalf("expected MARIADB_ERROR, got %+v", env)
		}
	})
}
