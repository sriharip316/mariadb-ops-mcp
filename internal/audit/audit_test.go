package audit

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

func TestWriterPlainInsertAndDrain(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectExec("INSERT INTO agent_cmdb\\.mcp_audit_log").
		WithArgs("inv-1", sqlmock.AnyArg(), sqlmock.AnyArg(), "db-01", "get_server_status", `{"server_name":"db-01"}`, "ok", sqlmock.AnyArg(), uint64(15)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	m := metrics.New()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	w := NewWriter(db, 4, 1000, m, logger)

	alert := "alert-123"
	w.Enqueue(Record{
		InvocationID: "inv-1",
		ExecutedAt:   time.Unix(1700000000, 0),
		AlertID:      &alert,
		ServerName:   "db-01",
		ToolName:     "get_server_status",
		Params:       map[string]string{"server_name": "db-01"},
		Status:       "ok",
		DurationMS:   15,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	w.Shutdown(ctx)

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestWriterOldestDropOnOverflow(t *testing.T) {
	m := metrics.New()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Nil db avoids blocking on SQL while testing queue overflow deterministically
	w := &Writer{
		timeoutMS: 1000,
		metrics:   m,
		logger:    logger,
		ch:        make(chan Record, 2),
		done:      make(chan struct{}),
	}
	w.Enqueue(Record{InvocationID: "1"})
	w.Enqueue(Record{InvocationID: "2"})
	w.Enqueue(Record{InvocationID: "3"})

	if m.Snapshot().AuditDropped != 1 {
		t.Fatalf("expected 1 dropped record, got %d", m.Snapshot().AuditDropped)
	}
	first := <-w.ch
	second := <-w.ch
	if first.InvocationID != "2" || second.InvocationID != "3" {
		t.Fatalf("expected oldest record dropped (kept 2,3), got %s,%s", first.InvocationID, second.InvocationID)
	}
}

func TestWriterEdgeCasesAndNilSafety(t *testing.T) {
	var nilW *Writer
	nilW.Enqueue(Record{InvocationID: "noop"})
	nilW.Shutdown(context.Background())

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Test defaults (queueSize <= 0, timeoutMS <= 0, logger == nil), truncation, unmarshalable Params, and DB failure path.
	w := NewWriter(db, 0, 0, nil, nil)
	w.logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	mock.ExpectExec("INSERT INTO agent_cmdb\\.mcp_audit_log").
		WillReturnError(errors.New("insert failed"))

	longAlert := strings.Repeat("a", 140)
	longErr := strings.Repeat("e", 80)
	w.Enqueue(Record{
		InvocationID: "inv-long",
		ExecutedAt:   time.Now(),
		AlertID:      &longAlert,
		ServerName:   strings.Repeat("s", 270),
		ToolName:     strings.Repeat("t", 80),
		Params:       make(chan int), // triggers json.Marshal fallback to "{}"
		Status:       "error",
		ErrorCode:    &longErr,
		DurationMS:   5,
	})
	w.Shutdown(context.Background())

	// Enqueue after Shutdown is a no-op
	w.Enqueue(Record{InvocationID: "after-close"})
	// Calling writeOne with nil db returns cleanly
	(&Writer{timeoutMS: 100}).writeOne(Record{InvocationID: "nil-db"})

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
