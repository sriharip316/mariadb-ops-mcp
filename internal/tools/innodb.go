package tools

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
	"github.com/sriharip316/mariadb-ops-mcp/internal/redact"
)

// GetInnoDBStatusInput defines inputs for get_innodb_status (§5.1).
type GetInnoDBStatusInput struct {
	ServerName         string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID            string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	IncludeDeadlockRaw *bool  `json:"include_deadlock_raw,omitempty" jsonschema:"Include literal-redacted LATEST DETECTED DEADLOCK section (default true)"`
}

// GetInnoDBStatusOutput is the data payload for get_innodb_status.
type GetInnoDBStatusOutput struct {
	HistoryListLength  int64          `json:"history_list_length"`
	LogSequenceNumber  *uint64        `json:"log_sequence_number"`
	LastCheckpointAt   *uint64        `json:"last_checkpoint_at"`
	CheckpointAgeBytes *uint64        `json:"checkpoint_age_bytes"`
	ActiveTransactions int64          `json:"active_transactions"`
	SemaphoreWaits     []string       `json:"semaphore_waits"`
	BufferPoolStats    map[string]any `json:"buffer_pool_stats"`
	LatestDeadlockRaw  string         `json:"latest_deadlock_raw,omitempty"`
}

var (
	lsnRegex        = regexp.MustCompile(`(?m)^Log sequence number\s+(\d+)`)
	checkpointRegex = regexp.MustCompile(`(?m)^Last checkpoint at\s+(\d+)`)
)

func (r *Runner) GetInnoDBStatus(ctx context.Context, _ *mcp.CallToolRequest, in GetInnoDBStatusInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	includeDeadlock := true
	if in.IncludeDeadlockRaw != nil {
		includeDeadlock = *in.IncludeDeadlockRaw
	}

	return r.runNodeTool(ctx, ToolGetInnoDBStatus, in.ServerName, in.AlertID, in, nil,
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, _ *pool.ProbeResult) (any, []string, error) {
			var warnings []string

			metricsMap, err := queryInnoDBMetrics(ctx, db, []string{"trx_rseg_history_len"}, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
			if err != nil {
				warnings = append(warnings, "could not read INNODB_METRICS: "+err.Error())
			}

			bpStats, err := queryBufferPoolStats(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
			if err != nil {
				warnings = append(warnings, "could not read INNODB_BUFFER_POOL_STATS: "+err.Error())
				bpStats = map[string]any{}
			}

			var activeTrx int64
			trxRows, trxCancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, "SELECT COUNT(*) FROM information_schema.INNODB_TRX")
			if err != nil {
				warnings = append(warnings, "could not query INNODB_TRX: "+err.Error())
			} else {
				if trxRows.Next() {
					_ = trxRows.Scan(&activeTrx)
				}
				trxRows.Close()
				trxCancel()
			}

			statusText, err := queryShowEngineInnoDBStatus(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
			if err != nil {
				return nil, warnings, err
			}

			parsed := parseInnoDBStatus(statusText, includeDeadlock, r.cfg.MaxInnoDBDeadlockBytes)

			return GetInnoDBStatusOutput{
				HistoryListLength:  metricsMap["trx_rseg_history_len"],
				LogSequenceNumber:  parsed.lsn,
				LastCheckpointAt:   parsed.checkpoint,
				CheckpointAgeBytes: parsed.checkpointAge,
				ActiveTransactions: activeTrx,
				SemaphoreWaits:     parsed.semaphoreWaits,
				BufferPoolStats:    bpStats,
				LatestDeadlockRaw:  parsed.deadlockRaw,
			}, warnings, nil
		},
	)
}

func queryShowEngineInnoDBStatus(ctx context.Context, db *sql.DB, maxTimeMS, overheadMS int) (string, error) {
	rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, maxTimeMS, overheadMS, "SHOW ENGINE INNODB STATUS")
	if err != nil {
		return "", err
	}
	defer cancel()
	defer rows.Close()

	if rows.Next() {
		var typ, name, status string
		if err := rows.Scan(&typ, &name, &status); err != nil {
			return "", err
		}
		return status, nil
	}
	return "", rows.Err()
}

type parsedInnoDBStatus struct {
	lsn            *uint64
	checkpoint     *uint64
	checkpointAge  *uint64
	semaphoreWaits []string
	deadlockRaw    string
}

func parseInnoDBStatus(raw string, includeDeadlock bool, maxDeadlockBytes int) parsedInnoDBStatus {
	var out parsedInnoDBStatus
	out.semaphoreWaits = []string{}

	if m := lsnRegex.FindStringSubmatch(raw); len(m) == 2 {
		if v, err := strconv.ParseUint(m[1], 10, 64); err == nil {
			out.lsn = &v
		}
	}
	if m := checkpointRegex.FindStringSubmatch(raw); len(m) == 2 {
		if v, err := strconv.ParseUint(m[1], 10, 64); err == nil {
			out.checkpoint = &v
		}
	}
	if out.lsn != nil && out.checkpoint != nil && *out.lsn >= *out.checkpoint {
		age := *out.lsn - *out.checkpoint
		out.checkpointAge = &age
	}

	// Extract SEMAPHORES section wait lines (omit per-session TRANSACTIONS list).
	if semBody := extractInnoDBSection(raw, "SEMAPHORES"); semBody != "" {
		for line := range strings.SplitSeq(semBody, "\n") {
			t := strings.TrimSpace(line)
			if strings.Contains(t, "wait") || strings.Contains(t, "WAIT") || strings.HasPrefix(t, "--Thread") {
				out.semaphoreWaits = append(out.semaphoreWaits, redact.RedactSQL(t, 250))
				if len(out.semaphoreWaits) >= 25 {
					break
				}
			}
		}
	}

	if includeDeadlock {
		if dl := extractInnoDBSection(raw, "LATEST DETECTED DEADLOCK"); dl != "" {
			out.deadlockRaw = redact.RedactBlock(strings.TrimSpace(dl), maxDeadlockBytes)
		}
	}

	return out
}

func extractInnoDBSection(raw, sectionName string) string {
	lines := strings.Split(raw, "\n")
	inSection := false
	var buf []string
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], "\r")
		if !inSection {
			if strings.TrimSpace(line) == sectionName {
				inSection = true
				// Skip the dashed underline line if present
				if i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "---") {
					i++
				}
			}
			continue
		}
		// Detect start of next section: a line of dashes followed by an uppercase header and dashes.
		if strings.HasPrefix(line, "---") && i+2 < len(lines) && strings.HasPrefix(lines[i+2], "---") {
			break
		}
		buf = append(buf, line)
	}
	return strings.Join(buf, "\n")
}
