package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

const sampleInnoDBStatus = `
=====================================
2026-12-16 10:00:00 0x7f InnoDB Monitor Output
=====================================
----------
SEMAPHORES
----------
OS WAIT ARRAY INFO: reservation count 12
--Thread 140123 has waited at btr0cur.cc line 123 for 1.00 seconds
WAIT on mutex SELECT * FROM users WHERE secret = 'abc123'
------------------------
LATEST DETECTED DEADLOCK
------------------------
2026-12-16 09:59:00 0x7f
*** (1) TRANSACTION:
TRANSACTION 1001, ACTIVE 1 sec starting index read
UPDATE orders SET note = 'pii-secret' WHERE id = 42
---
LOG
---
Log sequence number 500000
Last checkpoint at  490000
------------
TRANSACTIONS
------------
Trx id counter 1002
`

func TestGetInnoDBStatus(t *testing.T) {
	t.Run("full status with deadlock redaction", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_METRICS").
			WillReturnRows(sqlmock.NewRows([]string{"NAME", "COUNT"}).AddRow("trx_rseg_history_len", 42))
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_BUFFER_POOL_STATS").
			WillReturnRows(sqlmock.NewRows([]string{"p", "f", "d", "m", "pr", "pl", "pf", "hr"}).
				AddRow(4096, 10, 4000, 86, 0, 0, 0, 999.0))
		rig.mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM information_schema\\.INNODB_TRX").
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(3))
		rig.mock.ExpectQuery("SHOW ENGINE INNODB STATUS").
			WillReturnRows(sqlmock.NewRows([]string{"Type", "Name", "Status"}).
				AddRow("InnoDB", "", sampleInnoDBStatus))

		res, env, err := rig.runner.GetInnoDBStatus(t.Context(), nil, GetInnoDBStatusInput{ServerName: "db-01"})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[GetInnoDBStatusOutput](t, env)
		if out.HistoryListLength != 42 || out.ActiveTransactions != 3 {
			t.Fatalf("unexpected counts: %+v", out)
		}
		if out.LogSequenceNumber == nil || *out.LogSequenceNumber != 500000 {
			t.Fatalf("unexpected LSN: %+v", out.LogSequenceNumber)
		}
		if out.CheckpointAgeBytes == nil || *out.CheckpointAgeBytes != 10000 {
			t.Fatalf("unexpected checkpoint age: %+v", out.CheckpointAgeBytes)
		}
		if len(out.SemaphoreWaits) != 3 {
			t.Fatalf("expected 3 semaphore wait lines, got %v", out.SemaphoreWaits)
		}
		if strings.Contains(out.LatestDeadlockRaw, "pii-secret") || !strings.Contains(out.LatestDeadlockRaw, "?") {
			t.Fatalf("expected deadlock SQL literals redacted, got %q", out.LatestDeadlockRaw)
		}
	})

	t.Run("include_deadlock_raw=false and partial query warnings", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_METRICS").WillReturnError(errors.New("no metrics"))
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_BUFFER_POOL_STATS").WillReturnError(errors.New("no bp"))
		rig.mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM information_schema\\.INNODB_TRX").WillReturnError(errors.New("no trx"))
		rig.mock.ExpectQuery("SHOW ENGINE INNODB STATUS").
			WillReturnRows(sqlmock.NewRows([]string{"Type", "Name", "Status"}).
				AddRow("InnoDB", "", sampleInnoDBStatus))

		inc := false
		res, env, _ := rig.runner.GetInnoDBStatus(t.Context(), nil, GetInnoDBStatusInput{
			ServerName:         "db-01",
			IncludeDeadlockRaw: &inc,
		})
		if res.IsError {
			t.Fatalf("unexpected error: %+v", env)
		}
		out := decodeEnvelopeData[GetInnoDBStatusOutput](t, env)
		if out.LatestDeadlockRaw != "" {
			t.Fatalf("expected empty deadlock when disabled, got %q", out.LatestDeadlockRaw)
		}
		if len(env.Warnings) != 3 {
			t.Fatalf("expected 3 partial warnings, got %v", env.Warnings)
		}
	})

	t.Run("SHOW ENGINE INNODB STATUS failure", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_METRICS").
			WillReturnRows(sqlmock.NewRows([]string{"NAME", "COUNT"}))
		rig.mock.ExpectQuery("FROM information_schema\\.INNODB_BUFFER_POOL_STATS").
			WillReturnRows(sqlmock.NewRows([]string{"p", "f", "d", "m", "pr", "pl", "pf", "hr"}))
		rig.mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM information_schema\\.INNODB_TRX").
			WillReturnRows(sqlmock.NewRows([]string{"COUNT(*)"}).AddRow(0))
		rig.mock.ExpectQuery("SHOW ENGINE INNODB STATUS").WillReturnError(errors.New("denied"))

		res, env, _ := rig.runner.GetInnoDBStatus(t.Context(), nil, GetInnoDBStatusInput{ServerName: "db-01"})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrMariaDBError {
			t.Fatalf("expected MARIADB_ERROR, got %+v", env)
		}
	})
}
