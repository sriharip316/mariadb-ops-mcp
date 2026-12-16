package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

const insertAuditSQL = `INSERT INTO agent_cmdb.mcp_audit_log
    (invocation_id, executed_at, alert_id, server_name, tool_name, params_json, status, error_code, duration_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`

// Record represents a single invocation row written to agent_cmdb.mcp_audit_log (§6.3).
type Record struct {
	InvocationID string
	ExecutedAt   time.Time
	AlertID      *string
	ServerName   string
	ToolName     string
	Params       any
	Status       string
	ErrorCode    *string
	DurationMS   uint64
}

// Writer asynchronously writes audit records using plain INSERTs with bounded queue
// and oldest-drop overflow handling (§6.3).
type Writer struct {
	db        *sql.DB
	timeoutMS int
	metrics   *metrics.Metrics
	logger    *slog.Logger

	mu     sync.Mutex
	ch     chan Record
	closed bool
	done   chan struct{}
}

// NewWriter creates and starts an async audit writer.
func NewWriter(db *sql.DB, queueSize, timeoutMS int, m *metrics.Metrics, logger *slog.Logger) *Writer {
	if queueSize <= 0 {
		queueSize = 1024
	}
	if timeoutMS <= 0 {
		timeoutMS = 2000
	}
	if logger == nil {
		logger = slog.Default()
	}
	w := &Writer{
		db:        db,
		timeoutMS: timeoutMS,
		metrics:   m,
		logger:    logger,
		ch:        make(chan Record, queueSize),
		done:      make(chan struct{}),
	}
	go w.loop()
	return w
}

// Enqueue adds a record without blocking the tool handler; drops oldest on overflow.
func (w *Writer) Enqueue(rec Record) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	select {
	case w.ch <- rec:
	default:
		select {
		case <-w.ch:
			w.metrics.IncAuditDropped()
		default:
		}
		select {
		case w.ch <- rec:
		default:
			w.metrics.IncAuditDropped()
		}
	}
	w.metrics.SetAuditQueueDepth(len(w.ch))
	w.mu.Unlock()
}

// Shutdown closes the queue and waits for queued audit writes to drain until ctx expires.
func (w *Writer) Shutdown(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.ch)
	}
	w.mu.Unlock()

	select {
	case <-w.done:
	case <-ctx.Done():
	}
}

func (w *Writer) loop() {
	defer close(w.done)
	for rec := range w.ch {
		w.metrics.SetAuditQueueDepth(len(w.ch))
		w.writeOne(rec)
	}
	w.metrics.SetAuditQueueDepth(0)
}

func (w *Writer) writeOne(rec Record) {
	if w.db == nil {
		return
	}
	paramsBytes, err := json.Marshal(rec.Params)
	if err != nil || len(paramsBytes) == 0 {
		paramsBytes = []byte("{}")
	}

	serverName := rec.ServerName
	if len(serverName) > 255 {
		serverName = serverName[:255]
	}
	toolName := rec.ToolName
	if len(toolName) > 64 {
		toolName = toolName[:64]
	}

	var alertID sql.NullString
	if rec.AlertID != nil && *rec.AlertID != "" {
		val := *rec.AlertID
		if len(val) > 128 {
			val = val[:128]
		}
		alertID = sql.NullString{String: val, Valid: true}
	}

	var errCode sql.NullString
	if rec.ErrorCode != nil && *rec.ErrorCode != "" {
		val := *rec.ErrorCode
		if len(val) > 64 {
			val = val[:64]
		}
		errCode = sql.NullString{String: val, Valid: true}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(w.timeoutMS)*time.Millisecond)
	defer cancel()

	_, err = w.db.ExecContext(ctx, insertAuditSQL,
		rec.InvocationID,
		rec.ExecutedAt.UTC(),
		alertID,
		serverName,
		toolName,
		string(paramsBytes),
		rec.Status,
		errCode,
		rec.DurationMS,
	)
	if err != nil {
		w.logger.Warn("audit log insert failed", "invocation_id", rec.InvocationID, "tool_name", toolName, "error", err)
	}
}
