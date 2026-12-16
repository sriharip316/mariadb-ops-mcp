package tools

import (
	"context"
	"database/sql"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
	"github.com/sriharip316/mariadb-ops-mcp/internal/redact"
)

// GetLockWaitsInput defines inputs for get_lock_waits (§5.3).
type GetLockWaitsInput struct {
	ServerName string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID    string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	Limit      *int   `json:"limit,omitempty" jsonschema:"Maximum lock wait rows to return (default 25)"`
}

// LockWaitEntry represents one InnoDB row/table lock blocking chain.
type LockWaitEntry struct {
	WaitingTrxID     string `json:"waiting_trx_id"`
	WaitingThreadID  uint64 `json:"waiting_thread_id"`
	WaitingUser      string `json:"waiting_user"`
	WaitingQuery     string `json:"waiting_query"`
	BlockingTrxID    string `json:"blocking_trx_id"`
	BlockingThreadID uint64 `json:"blocking_thread_id"`
	BlockingUser     string `json:"blocking_user"`
	BlockingQuery    string `json:"blocking_query"`
	WaitSecs         int64  `json:"wait_secs"`
	LockMode         string `json:"lock_mode"`
	LockType         string `json:"lock_type"`
	LockTable        string `json:"lock_table"`
	LockIndex        string `json:"lock_index"`
}

// MetadataLockEntry represents a pending/blocking metadata lock wait from performance_schema.metadata_locks.
type MetadataLockEntry struct {
	ObjectType  string  `json:"object_type"`
	ObjectDB    *string `json:"object_schema"`
	ObjectName  *string `json:"object_name"`
	LockType    string  `json:"lock_type"`
	LockStatus  string  `json:"lock_status"`
	ThreadID    uint64  `json:"owner_thread_id"`
	ProcessID   *uint64 `json:"processlist_id"`
	ProcessInfo string  `json:"process_info,omitempty"`
}

// GetLockWaitsOutput is the data payload for get_lock_waits.
type GetLockWaitsOutput struct {
	LockWaits     []LockWaitEntry     `json:"lock_waits"`
	MetadataLocks []MetadataLockEntry `json:"metadata_locks,omitempty"`
}

func (r *Runner) GetLockWaits(ctx context.Context, _ *mcp.CallToolRequest, in GetLockWaitsInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	limit := 25
	if in.Limit != nil {
		limit = *in.Limit
	}
	var validateErr error
	if limit < 1 {
		validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, "limit must be >= 1", nil)
	}
	if limit > r.cfg.MaxLockWaitsLimit {
		limit = r.cfg.MaxLockWaitsLimit
	}

	return r.runNodeTool(ctx, ToolGetLockWaits, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, probe *pool.ProbeResult) (any, []string, error) {
			const q = `SELECT
    w.requesting_trx_id,
    wt.trx_mysql_thread_id,
    COALESCE(wp.USER, ''),
    COALESCE(wp.INFO, wt.trx_query, ''),
    w.blocking_trx_id,
    bt.trx_mysql_thread_id,
    COALESCE(bp.USER, ''),
    COALESCE(bp.INFO, bt.trx_query, ''),
    GREATEST(TIMESTAMPDIFF(SECOND, wt.trx_wait_started, NOW()), 0) AS wait_secs,
    COALESCE(l.lock_mode, ''),
    COALESCE(l.lock_type, ''),
    COALESCE(l.lock_table, ''),
    COALESCE(l.lock_index, '')
FROM information_schema.INNODB_LOCK_WAITS w
JOIN information_schema.INNODB_TRX wt ON wt.trx_id = w.requesting_trx_id
JOIN information_schema.INNODB_TRX bt ON bt.trx_id = w.blocking_trx_id
LEFT JOIN information_schema.INNODB_LOCKS l ON l.lock_id = w.requested_lock_id
LEFT JOIN information_schema.PROCESSLIST wp ON wp.ID = wt.trx_mysql_thread_id
LEFT JOIN information_schema.PROCESSLIST bp ON bp.ID = bt.trx_mysql_thread_id
ORDER BY wait_secs DESC
LIMIT ?`

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, q, limit)
			if err != nil {
				return nil, nil, err
			}
			defer cancel()

			waits := []LockWaitEntry{}
			for rows.Next() {
				var e LockWaitEntry
				var wq, bq string
				if err := rows.Scan(
					&e.WaitingTrxID, &e.WaitingThreadID, &e.WaitingUser, &wq,
					&e.BlockingTrxID, &e.BlockingThreadID, &e.BlockingUser, &bq,
					&e.WaitSecs, &e.LockMode, &e.LockType, &e.LockTable, &e.LockIndex,
				); err != nil {
					rows.Close()
					return nil, nil, err
				}
				e.WaitingQuery = redact.RedactSQL(wq, r.cfg.MaxSQLSummaryChars)
				e.BlockingQuery = redact.RedactSQL(bq, r.cfg.MaxSQLSummaryChars)
				waits = append(waits, e)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, nil, err
			}
			rows.Close()

			var warnings []string
			var mdl []MetadataLockEntry
			if !probe.PerformanceSchema {
				warnings = append(warnings, "performance_schema is OFF; metadata_locks inspection skipped (InnoDB row/table locks are still reported)")
			} else {
				const mdlQ = `SELECT
    m.OBJECT_TYPE, m.OBJECT_SCHEMA, m.OBJECT_NAME,
    m.LOCK_TYPE, m.LOCK_STATUS, m.OWNER_THREAD_ID,
    t.PROCESSLIST_ID, COALESCE(t.PROCESSLIST_INFO, '')
FROM performance_schema.metadata_locks m
LEFT JOIN performance_schema.threads t ON t.THREAD_ID = m.OWNER_THREAD_ID
WHERE m.LOCK_STATUS = 'PENDING'
LIMIT ?`
				mRows, mCancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, mdlQ, limit)
				if err != nil {
					warnings = append(warnings, "could not query performance_schema.metadata_locks: "+err.Error())
				} else {
					for mRows.Next() {
						var me MetadataLockEntry
						var objDB, objName sql.NullString
						var procID sql.NullInt64
						var pInfo string
						if err := mRows.Scan(&me.ObjectType, &objDB, &objName, &me.LockType, &me.LockStatus, &me.ThreadID, &procID, &pInfo); err != nil {
							break
						}
						if objDB.Valid {
							s := objDB.String
							me.ObjectDB = &s
						}
						if objName.Valid {
							s := objName.String
							me.ObjectName = &s
						}
						if procID.Valid {
							u := uint64(procID.Int64)
							me.ProcessID = &u
						}
						me.ProcessInfo = redact.RedactSQL(pInfo, r.cfg.MaxSQLSummaryChars)
						mdl = append(mdl, me)
					}
					mRows.Close()
					mCancel()
				}
			}

			return GetLockWaitsOutput{
				LockWaits:     waits,
				MetadataLocks: mdl,
			}, warnings, nil
		},
	)
}
