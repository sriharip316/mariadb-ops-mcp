package tools

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// GetTopStatementsInput defines inputs for get_top_statements (§5.3).
type GetTopStatementsInput struct {
	ServerName string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID    string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	OrderBy    string `json:"order_by,omitempty" jsonschema:"Sort key: total_time, avg_time, rows_examined, or no_index_used (default total_time)"`
	SchemaName string `json:"schema_name,omitempty" jsonschema:"Optional default schema filter"`
	Limit      *int   `json:"limit,omitempty" jsonschema:"Maximum digest rows to return (default 20)"`
}

// StatementDigest represents a normalized statement digest entry.
type StatementDigest struct {
	SchemaName    *string `json:"schema_name"`
	Digest        string  `json:"digest"`
	DigestText    string  `json:"digest_text"`
	CountStar     uint64  `json:"count_star"`
	TotalTimeMS   float64 `json:"total_time_ms"`
	AvgTimeMS     float64 `json:"avg_time_ms"`
	RowsExamined  uint64  `json:"rows_examined"`
	TmpDiskTables uint64  `json:"tmp_disk_tables"`
	FullScans     uint64  `json:"full_scans"`
	NoIndexUsed   uint64  `json:"no_index_used"`
}

// GetTopStatementsOutput is the data payload for get_top_statements.
type GetTopStatementsOutput struct {
	TelemetryEnabled bool              `json:"telemetry_enabled"`
	Statements       []StatementDigest `json:"statements"`
}

var orderByColumns = map[string]string{
	"total_time":    "SUM_TIMER_WAIT DESC",
	"avg_time":      "AVG_TIMER_WAIT DESC",
	"rows_examined": "SUM_ROWS_EXAMINED DESC",
	"no_index_used": "SUM_NO_INDEX_USED DESC, SUM_TIMER_WAIT DESC",
}

func (r *Runner) GetTopStatements(ctx context.Context, _ *mcp.CallToolRequest, in GetTopStatementsInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	orderKey := in.OrderBy
	if orderKey == "" {
		orderKey = "total_time"
	}
	orderSQL, ok := orderByColumns[orderKey]
	limit := 20
	if in.Limit != nil {
		limit = *in.Limit
	}

	var validateErr error
	if !ok {
		validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("invalid order_by %q: must be total_time, avg_time, rows_examined, or no_index_used", in.OrderBy), nil)
	} else if limit < 1 {
		validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, "limit must be >= 1", nil)
	} else if in.SchemaName != "" {
		validateErr = guardrails.ValidateIdentifier(in.SchemaName)
	}
	if limit > r.cfg.MaxTopStatementsLimit {
		limit = r.cfg.MaxTopStatementsLimit
	}

	return r.runNodeTool(ctx, ToolGetTopStatements, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, probe *pool.ProbeResult) (any, []string, error) {
			if !probe.PerformanceSchema {
				return GetTopStatementsOutput{
					TelemetryEnabled: false,
					Statements:       []StatementDigest{},
				}, []string{"performance_schema is OFF; statement digest telemetry is unavailable"}, nil
			}

			var warnings []string
			where := "DIGEST IS NOT NULL"
			var args []any
			if in.SchemaName != "" {
				where += " AND SCHEMA_NAME = ?"
				args = append(args, in.SchemaName)
				warnings = append(warnings, "SCHEMA_NAME reflects the connection default schema (USE <db>); queries using qualified table names without USE have SCHEMA_NAME = NULL")
			}
			args = append(args, limit)

			q := fmt.Sprintf(`SELECT
    SCHEMA_NAME,
    DIGEST,
    COALESCE(DIGEST_TEXT, ''),
    COUNT_STAR,
    SUM_TIMER_WAIT / 1000000000.0 AS total_time_ms,
    AVG_TIMER_WAIT / 1000000000.0 AS avg_time_ms,
    SUM_ROWS_EXAMINED,
    SUM_CREATED_TMP_DISK_TABLES,
    SUM_SELECT_SCAN,
    SUM_NO_INDEX_USED
FROM performance_schema.events_statements_summary_by_digest
WHERE %s
ORDER BY %s
LIMIT ?`, where, orderSQL)

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, q, args...)
			if err != nil {
				return nil, warnings, err
			}
			defer cancel()
			defer rows.Close()

			stmts := []StatementDigest{}
			for rows.Next() {
				var (
					sd     StatementDigest
					schema sql.NullString
				)
				if err := rows.Scan(
					&schema, &sd.Digest, &sd.DigestText, &sd.CountStar,
					&sd.TotalTimeMS, &sd.AvgTimeMS, &sd.RowsExamined,
					&sd.TmpDiskTables, &sd.FullScans, &sd.NoIndexUsed,
				); err != nil {
					return nil, warnings, err
				}
				if schema.Valid {
					s := schema.String
					sd.SchemaName = &s
				}
				stmts = append(stmts, sd)
			}
			if err := rows.Err(); err != nil {
				return nil, warnings, err
			}

			return GetTopStatementsOutput{
				TelemetryEnabled: true,
				Statements:       stmts,
			}, warnings, nil
		},
	)
}
