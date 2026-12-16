package tools

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// GetServerStatusInput defines inputs for get_server_status (§5.1).
type GetServerStatusInput struct {
	ServerName string   `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID    string   `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	Sections   []string `json:"sections,omitempty" jsonschema:"Optional status sections to include"`
}

var defaultStatusSections = []string{
	"connections",
	"threads",
	"queries",
	"handlers",
	"innodb_buffer_pool",
	"innodb_io",
	"innodb_locks",
	"tmp_tables",
	"replication",
	"network",
}

var statusSectionVars = map[string][]string{
	"connections": {
		"Connections", "Aborted_connects", "Aborted_clients", "Max_used_connections",
		"Connection_errors_internal", "Connection_errors_max_connections", "Connection_errors_peer_address", "Connection_errors_tcpwrap",
	},
	"threads": {
		"Threads_connected", "Threads_running", "Threads_created", "Threads_cached",
		"Threadpool_threads", "Threadpool_idle_threads",
	},
	"queries": {
		"Questions", "Queries", "Com_select", "Com_insert", "Com_update", "Com_delete", "Slow_queries",
	},
	"handlers": {
		"Handler_read_first", "Handler_read_key", "Handler_read_next", "Handler_read_rnd_next",
		"Handler_write", "Handler_update", "Handler_delete",
	},
	"innodb_buffer_pool": {
		"Innodb_buffer_pool_wait_free",
	},
	"innodb_io": {
		"Innodb_data_reads", "Innodb_data_writes", "Innodb_data_fsyncs",
		"Innodb_os_log_written", "Innodb_log_waits", "Innodb_os_log_fsyncs",
	},
	"innodb_locks": {
		"Innodb_row_lock_waits", "Innodb_row_lock_time", "Innodb_row_lock_current_waits",
	},
	"tmp_tables": {
		"Created_tmp_tables", "Created_tmp_disk_tables", "Sort_merge_passes", "Sort_scan",
	},
	"replication": {
		"Slave_running", "Slaves_connected", "Slaves_running",
		"Slave_retried_transactions", "Slave_skipped_errors", "Binlog_cache_disk_use",
	},
	"network": {
		"Bytes_received", "Bytes_sent",
	},
}

// GetServerStatusOutput is the data payload for get_server_status.
type GetServerStatusOutput struct {
	Version       string                    `json:"version"`
	UptimeSeconds int64                     `json:"uptime_seconds"`
	Sections      map[string]map[string]any `json:"sections"`
}

func (r *Runner) GetServerStatus(ctx context.Context, _ *mcp.CallToolRequest, in GetServerStatusInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	sections := in.Sections
	if len(sections) == 0 {
		sections = defaultStatusSections
	}
	var normalized []string
	var validateErr error
	for _, s := range sections {
		ls := strings.ToLower(strings.TrimSpace(s))
		if _, ok := statusSectionVars[ls]; !ok {
			validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("unknown status section %q", s), nil)
			break
		}
		normalized = append(normalized, ls)
	}

	return r.runNodeTool(ctx, ToolGetServerStatus, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, probe *pool.ProbeResult) (any, []string, error) {
			wanted := map[string]struct{}{"Uptime": {}}
			needBP := false
			needMetrics := false
			for _, sec := range normalized {
				for _, v := range statusSectionVars[sec] {
					wanted[v] = struct{}{}
				}
				if sec == "innodb_buffer_pool" {
					needBP = true
				}
				if sec == "innodb_locks" {
					needMetrics = true
				}
			}

			varNames := make([]string, 0, len(wanted))
			for v := range wanted {
				varNames = append(varNames, v)
			}

			rawStatus, err := queryGlobalStatus(ctx, db, varNames, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
			if err != nil {
				return nil, nil, err
			}

			uptime, _ := strconv.ParseInt(rawStatus["Uptime"], 10, 64)
			outSections := make(map[string]map[string]any, len(normalized))
			var warnings []string

			for _, sec := range normalized {
				m := make(map[string]any)
				for _, v := range statusSectionVars[sec] {
					val, ok := rawStatus[v]
					if !ok {
						if v == "Innodb_os_log_fsyncs" && (probe.Major > 11 || (probe.Major == 11 && probe.Minor >= 4)) {
							continue
						}
						continue
					}
					if num, err := strconv.ParseInt(val, 10, 64); err == nil {
						m[v] = num
					} else {
						m[v] = val
					}
				}
				outSections[sec] = m
			}

			if probe.Major > 11 || (probe.Major == 11 && probe.Minor >= 4) {
				if slices.Contains(normalized, "innodb_io") {
					warnings = append(warnings, "MariaDB 11.4+ omits Innodb_os_log_fsyncs and Innodb_rows_* from GLOBAL_STATUS; Handler_* counters are reported instead")
				}
			}

			if needBP {
				bp, err := queryBufferPoolStats(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
				if err != nil {
					warnings = append(warnings, "could not read INNODB_BUFFER_POOL_STATS: "+err.Error())
				} else {
					maps.Copy(outSections["innodb_buffer_pool"], bp)
				}
			}

			if needMetrics {
				im, err := queryInnoDBMetrics(ctx, db, []string{"lock_deadlocks", "lock_timeouts", "trx_rseg_history_len"}, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
				if err != nil {
					warnings = append(warnings, "could not read INNODB_METRICS: "+err.Error())
				} else {
					for k, v := range im {
						outSections["innodb_locks"][k] = v
					}
				}
			}

			return GetServerStatusOutput{
				Version:       probe.Version,
				UptimeSeconds: uptime,
				Sections:      outSections,
			}, warnings, nil
		},
	)
}

func queryGlobalStatus(ctx context.Context, db *sql.DB, names []string, maxTimeMS, overheadMS int) (map[string]string, error) {
	placeholders := make([]string, len(names))
	args := make([]any, len(names))
	for i, n := range names {
		placeholders[i] = "?"
		args[i] = n
	}
	q := fmt.Sprintf("SELECT VARIABLE_NAME, VARIABLE_VALUE FROM information_schema.GLOBAL_STATUS WHERE VARIABLE_NAME IN (%s)", strings.Join(placeholders, ","))
	rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, maxTimeMS, overheadMS, q, args...)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer rows.Close()

	res := make(map[string]string, len(names))
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		res[k] = v
	}
	return res, rows.Err()
}

func queryBufferPoolStats(ctx context.Context, db *sql.DB, maxTimeMS, overheadMS int) (map[string]any, error) {
	const q = `SELECT
    COALESCE(SUM(POOL_SIZE), 0),
    COALESCE(SUM(FREE_BUFFERS), 0),
    COALESCE(SUM(DATABASE_PAGES), 0),
    COALESCE(SUM(MODIFIED_DATABASE_PAGES), 0),
    COALESCE(SUM(PENDING_READS), 0),
    COALESCE(SUM(PENDING_FLUSH_LRU), 0),
    COALESCE(SUM(PENDING_FLUSH_LIST), 0),
    COALESCE(AVG(HIT_RATE), 0)
FROM information_schema.INNODB_BUFFER_POOL_STATS`
	rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, maxTimeMS, overheadMS, q)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer rows.Close()

	out := map[string]any{}
	if rows.Next() {
		var poolSize, freeBuf, dbPages, modPages, pendReads, pendLRU, pendList int64
		var hitRate float64
		if err := rows.Scan(&poolSize, &freeBuf, &dbPages, &modPages, &pendReads, &pendLRU, &pendList, &hitRate); err != nil {
			return nil, err
		}
		out["POOL_SIZE"] = poolSize
		out["FREE_BUFFERS"] = freeBuf
		out["DATABASE_PAGES"] = dbPages
		out["MODIFIED_DATABASE_PAGES"] = modPages
		out["PENDING_READS"] = pendReads
		out["PENDING_FLUSH_LRU"] = pendLRU
		out["PENDING_FLUSH_LIST"] = pendList
		out["HIT_RATE"] = hitRate
	}
	return out, rows.Err()
}

func queryInnoDBMetrics(ctx context.Context, db *sql.DB, names []string, maxTimeMS, overheadMS int) (map[string]int64, error) {
	placeholders := make([]string, len(names))
	args := make([]any, len(names))
	for i, n := range names {
		placeholders[i] = "?"
		args[i] = n
	}
	q := fmt.Sprintf("SELECT NAME, COUNT FROM information_schema.INNODB_METRICS WHERE NAME IN (%s)", strings.Join(placeholders, ","))
	rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, maxTimeMS, overheadMS, q, args...)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer rows.Close()

	out := make(map[string]int64, len(names))
	for rows.Next() {
		var name string
		var cnt int64
		if err := rows.Scan(&name, &cnt); err != nil {
			return nil, err
		}
		out[name] = cnt
	}
	return out, rows.Err()
}
