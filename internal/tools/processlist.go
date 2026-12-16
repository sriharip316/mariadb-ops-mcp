package tools

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
	"github.com/sriharip316/mariadb-ops-mcp/internal/redact"
)

// GetProcesslistInput defines inputs for get_processlist (§5.3).
type GetProcesslistInput struct {
	ServerName                string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID                   string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	MinTimeSecs               *int   `json:"min_time_secs,omitempty" jsonschema:"Minimum thread TIME in seconds (default 5)"`
	ActiveOnly                *bool  `json:"active_only,omitempty" jsonschema:"Exclude Sleep threads (default true)"`
	IncludeReplicationThreads *bool  `json:"include_replication_threads,omitempty" jsonschema:"Include system/replication threads (default false)"`
	Limit                     *int   `json:"limit,omitempty" jsonschema:"Maximum rows to return (default 25)"`
}

// ProcessEntry represents one sanitized thread from information_schema.PROCESSLIST.
type ProcessEntry struct {
	ID         uint64  `json:"id"`
	User       string  `json:"user"`
	Host       string  `json:"host"`
	DB         *string `json:"db"`
	Command    string  `json:"command"`
	TimeSecs   int64   `json:"time_secs"`
	State      string  `json:"state"`
	Stage      int64   `json:"stage"`
	Progress   float64 `json:"progress"`
	SQLSummary string  `json:"sql_summary"`
}

// GetProcesslistOutput is the data payload for get_processlist.
type GetProcesslistOutput struct {
	Threads []ProcessEntry `json:"threads"`
	Count   int            `json:"count"`
}

func (r *Runner) GetProcesslist(ctx context.Context, _ *mcp.CallToolRequest, in GetProcesslistInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	minTime := 5
	if in.MinTimeSecs != nil {
		minTime = *in.MinTimeSecs
	}
	activeOnly := true
	if in.ActiveOnly != nil {
		activeOnly = *in.ActiveOnly
	}
	includeRep := false
	if in.IncludeReplicationThreads != nil {
		includeRep = *in.IncludeReplicationThreads
	}
	limit := 25
	if in.Limit != nil {
		limit = *in.Limit
	}

	var validateErr error
	if minTime < 0 {
		validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, "min_time_secs must be >= 0", nil)
	} else if limit < 1 {
		validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, "limit must be >= 1", nil)
	}
	if limit > r.cfg.MaxProcesslistLimit {
		limit = r.cfg.MaxProcesslistLimit
	}

	return r.runNodeTool(ctx, ToolGetProcesslist, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, _ *pool.ProbeResult) (any, []string, error) {
			clauses := []string{"TIME >= ?", "ID <> CONNECTION_ID()"}
			args := []any{minTime}
			if activeOnly {
				clauses = append(clauses, "COMMAND <> 'Sleep'")
			}
			if !includeRep {
				clauses = append(clauses, "USER <> 'system user'", "COMMAND NOT LIKE 'Binlog Dump%'")
			}

			q := fmt.Sprintf(`SELECT
    ID, USER, HOST, DB, COMMAND, TIME,
    COALESCE(STATE, ''), COALESCE(STAGE, 0), COALESCE(PROGRESS, 0), COALESCE(INFO, '')
FROM information_schema.PROCESSLIST
WHERE %s
ORDER BY TIME DESC, ID ASC
LIMIT ?`, strings.Join(clauses, " AND "))
			args = append(args, limit)

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, q, args...)
			if err != nil {
				return nil, nil, err
			}
			defer cancel()
			defer rows.Close()

			threads := []ProcessEntry{}
			for rows.Next() {
				var (
					e      ProcessEntry
					dbNull sql.NullString
					info   string
				)
				if err := rows.Scan(&e.ID, &e.User, &e.Host, &dbNull, &e.Command, &e.TimeSecs, &e.State, &e.Stage, &e.Progress, &info); err != nil {
					return nil, nil, err
				}
				if dbNull.Valid {
					d := dbNull.String
					e.DB = &d
				}
				e.SQLSummary = redact.RedactSQL(info, r.cfg.MaxSQLSummaryChars)
				threads = append(threads, e)
			}
			if err := rows.Err(); err != nil {
				return nil, nil, err
			}

			return GetProcesslistOutput{
				Threads: threads,
				Count:   len(threads),
			}, nil, nil
		},
	)
}
