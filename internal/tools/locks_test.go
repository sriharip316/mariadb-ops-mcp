package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func TestGetLockWaits(t *testing.T) {
	t.Run("invalid limit", func(t *testing.T) {
		rig := newTestRig(t)
		zero := 0
		_, env, _ := rig.runner.GetLockWaits(t.Context(), nil, GetLockWaitsInput{ServerName: "db-01", Limit: &zero})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT, got %+v", env)
		}
	})

	t.Run("performance_schema ON returns InnoDB and metadata locks", func(t *testing.T) {
		rig := newTestRig(t)
		huge := 99999
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_LOCK_WAITS").
			WithArgs(rig.cfg.MaxLockWaitsLimit).
			WillReturnRows(sqlmock.NewRows([]string{
				"w1", "w2", "w3", "w4", "b1", "b2", "b3", "b4", "ws", "lm", "lt", "ltbl", "lidx",
			}).AddRow("trx1", 11, "app", "UPDATE t SET x = 'secret' WHERE id = 1", "trx2", 22, "admin", "SELECT * FROM t WHERE y = 9", 14, "X", "RECORD", "`db`.`t`", "PRIMARY"))

		rig.mock.ExpectQuery("FROM performance_schema\\.metadata_locks").
			WithArgs(rig.cfg.MaxLockWaitsLimit).
			WillReturnRows(sqlmock.NewRows([]string{
				"OBJECT_TYPE", "OBJECT_SCHEMA", "OBJECT_NAME", "LOCK_TYPE", "LOCK_STATUS", "OWNER_THREAD_ID", "PROCESSLIST_ID", "PROCESSLIST_INFO",
			}).AddRow("TABLE", "orders", "invoices", "SHARED_WRITE", "PENDING", 77, 88, "ALTER TABLE invoices ADD COLUMN note VARCHAR(10)"))

		res, env, err := rig.runner.GetLockWaits(t.Context(), nil, GetLockWaitsInput{ServerName: "db-01", Limit: &huge})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[GetLockWaitsOutput](t, env)
		if len(out.LockWaits) != 1 || len(out.MetadataLocks) != 1 {
			t.Fatalf("unexpected lock waits output: %+v", out)
		}
		if strings.Contains(out.LockWaits[0].WaitingQuery, "secret") {
			t.Fatalf("expected waiting query redaction, got %q", out.LockWaits[0].WaitingQuery)
		}
		if out.MetadataLocks[0].ObjectDB == nil || *out.MetadataLocks[0].ObjectDB != "orders" || out.MetadataLocks[0].ProcessID == nil || *out.MetadataLocks[0].ProcessID != 88 {
			t.Fatalf("unexpected metadata lock entry: %+v", out.MetadataLocks[0])
		}
	})

	t.Run("performance_schema OFF skips metadata_locks with warning", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.PerformanceSchema = false
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_LOCK_WAITS").
			WithArgs(25).
			WillReturnRows(sqlmock.NewRows([]string{"w1", "w2", "w3", "w4", "b1", "b2", "b3", "b4", "ws", "lm", "lt", "ltbl", "lidx"}))

		res, env, _ := rig.runner.GetLockWaits(t.Context(), nil, GetLockWaitsInput{ServerName: "db-01"})
		if res.IsError || len(env.Warnings) != 1 {
			t.Fatalf("expected 1 warning when performance_schema OFF, got res=%+v warnings=%v", res, env.Warnings)
		}
	})

	t.Run("metadata_locks query failure emits warning", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_LOCK_WAITS").
			WillReturnRows(sqlmock.NewRows([]string{"w1", "w2", "w3", "w4", "b1", "b2", "b3", "b4", "ws", "lm", "lt", "ltbl", "lidx"}))
		rig.mock.ExpectQuery("FROM performance_schema\\.metadata_locks").
			WillReturnError(errors.New("mdl denied"))

		res, env, _ := rig.runner.GetLockWaits(t.Context(), nil, GetLockWaitsInput{ServerName: "db-01"})
		if res.IsError || len(env.Warnings) != 1 {
			t.Fatalf("expected mdl warning, got res=%+v warnings=%v", res, env.Warnings)
		}
	})

	t.Run("INNODB_LOCK_WAITS failure returns error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_LOCK_WAITS").WillReturnError(errors.New("query err"))
		res, env, _ := rig.runner.GetLockWaits(t.Context(), nil, GetLockWaitsInput{ServerName: "db-01"})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrMariaDBError {
			t.Fatalf("expected MARIADB_ERROR, got %+v", env)
		}
	})
}
