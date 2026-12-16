package tools

import (
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func TestGetProcesslist(t *testing.T) {
	t.Run("validation errors", func(t *testing.T) {
		rig := newTestRig(t)

		neg := -1
		_, env, _ := rig.runner.GetProcesslist(t.Context(), nil, GetProcesslistInput{ServerName: "db-01", MinTimeSecs: &neg})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for min_time_secs < 0, got %+v", env)
		}

		zero := 0
		_, env, _ = rig.runner.GetProcesslist(t.Context(), nil, GetProcesslistInput{ServerName: "db-01", Limit: &zero})
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT for limit < 1, got %+v", env)
		}
	})

	t.Run("default filters and redaction", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.PROCESSLIST WHERE TIME >= \\? AND ID <> CONNECTION_ID\\(\\) AND COMMAND <> 'Sleep' AND USER <> 'system user' AND COMMAND NOT LIKE 'Binlog Dump%'").
			WithArgs(5, 25).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "HOST", "DB", "COMMAND", "TIME", "STATE", "STAGE", "PROGRESS", "INFO"}).
				AddRow(101, "app", "10.0.0.5:33100", "orders", "Query", 19, "Sending data", 1, 25.5, "SELECT * FROM orders WHERE token = 'secret123'").
				AddRow(102, "app", "10.0.0.6:33101", nil, "Query", 7, "Locked", 0, 0.0, ""))

		res, env, err := rig.runner.GetProcesslist(t.Context(), nil, GetProcesslistInput{ServerName: "db-01"})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[GetProcesslistOutput](t, env)
		if out.Count != 2 {
			t.Fatalf("expected 2 threads, got %d", out.Count)
		}
		if out.Threads[0].DB == nil || *out.Threads[0].DB != "orders" || out.Threads[1].DB != nil {
			t.Fatalf("unexpected DB null handling: %+v", out.Threads)
		}
		if strings.Contains(out.Threads[0].SQLSummary, "secret123") || !strings.Contains(out.Threads[0].SQLSummary, "?") {
			t.Fatalf("expected SQL redaction, got %q", out.Threads[0].SQLSummary)
		}
	})

	t.Run("active_only=false include_replication_threads=true and limit clamp", func(t *testing.T) {
		rig := newTestRig(t)
		activeOnly := false
		incRep := true
		minT := 0
		hugeLimit := 999999

		rig.mock.ExpectQuery("FROM information_schema\\.PROCESSLIST WHERE TIME >= \\? AND ID <> CONNECTION_ID\\(\\) ORDER BY").
			WithArgs(0, rig.cfg.MaxProcesslistLimit).
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "HOST", "DB", "COMMAND", "TIME", "STATE", "STAGE", "PROGRESS", "INFO"}))

		res, env, _ := rig.runner.GetProcesslist(t.Context(), nil, GetProcesslistInput{
			ServerName:                "db-01",
			MinTimeSecs:               &minT,
			ActiveOnly:                &activeOnly,
			IncludeReplicationThreads: &incRep,
			Limit:                     &hugeLimit,
		})
		if res.IsError {
			t.Fatalf("unexpected err: %+v", env)
		}
	})

	t.Run("query error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("FROM information_schema\\.PROCESSLIST").WillReturnError(errors.New("boom"))
		res, env, _ := rig.runner.GetProcesslist(t.Context(), nil, GetProcesslistInput{ServerName: "db-01"})
		if !res.IsError || env.Error == nil || env.Error.Code != envelope.ErrMariaDBError {
			t.Fatalf("expected MARIADB_ERROR, got %+v", env)
		}
	})
}
