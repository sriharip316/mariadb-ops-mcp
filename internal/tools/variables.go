package tools

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// GetServerVariablesInput defines inputs for get_server_variables (§5.1).
type GetServerVariablesInput struct {
	ServerName  string   `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID     string   `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	Groups      []string `json:"groups,omitempty" jsonschema:"Curated variable groups: memory, innodb, connections, replication, logging, timeouts, optimizer"`
	NamePattern string   `json:"name_pattern,omitempty" jsonschema:"Optional RE2 regular expression to filter variable names"`
}

var variableGroups = map[string][]string{
	"memory": {
		"innodb_buffer_pool_size", "innodb_log_buffer_size", "key_buffer_size",
		"tmp_table_size", "max_heap_table_size", "sort_buffer_size",
		"join_buffer_size", "read_buffer_size", "read_rnd_buffer_size",
		"thread_stack", "query_cache_size", "query_cache_type",
	},
	"innodb": {
		"innodb_buffer_pool_instances", "innodb_flush_log_at_trx_commit", "innodb_flush_method",
		"innodb_io_capacity", "innodb_io_capacity_max", "innodb_log_file_size",
		"innodb_file_per_table", "innodb_lock_wait_timeout", "innodb_deadlock_detect",
		"innodb_adaptive_hash_index", "innodb_max_dirty_pages_pct", "innodb_purge_threads",
		"innodb_read_io_threads", "innodb_write_io_threads", "innodb_strict_mode",
	},
	"connections": {
		"max_connections", "max_user_connections", "max_connect_errors",
		"thread_cache_size", "thread_handling", "thread_pool_size",
		"max_allowed_packet", "back_log", "skip_name_resolve",
	},
	"replication": {
		"server_id", "log_bin", "binlog_format", "binlog_row_image",
		"sync_binlog", "expire_logs_days", "binlog_expire_logs_seconds",
		"gtid_strict_mode", "gtid_domain_id", "read_only", "super_read_only",
		"slave_parallel_threads", "slave_parallel_mode", "log_slave_updates",
	},
	"logging": {
		"slow_query_log", "slow_query_log_file", "long_query_time",
		"log_queries_not_using_indexes", "log_slow_verbosity", "log_error",
		"log_warnings", "general_log", "performance_schema", "userstat",
	},
	"timeouts": {
		"wait_timeout", "interactive_timeout", "net_read_timeout",
		"net_write_timeout", "connect_timeout", "lock_wait_timeout",
		"max_statement_time", "innodb_lock_wait_timeout",
	},
	"optimizer": {
		"optimizer_switch", "optimizer_use_condition_selectivity", "optimizer_search_depth",
		"eq_range_index_dive_limit", "use_stat_tables", "sql_mode", "transaction_isolation",
	},
}

// GetServerVariablesOutput is the data payload for get_server_variables.
type GetServerVariablesOutput struct {
	Variables map[string]string `json:"variables"`
	Count     int               `json:"count"`
}

func (r *Runner) GetServerVariables(ctx context.Context, _ *mcp.CallToolRequest, in GetServerVariablesInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	var (
		re          *regexp.Regexp
		normGroups  []string
		validateErr error
	)
	if len(in.Groups) == 0 && strings.TrimSpace(in.NamePattern) == "" {
		validateErr = envelope.NewToolError(
			envelope.ErrInvalidArgument,
			"at least one of groups or name_pattern must be specified",
			nil,
		)
	}
	if validateErr == nil {
		for _, g := range in.Groups {
			lg := strings.ToLower(strings.TrimSpace(g))
			if _, ok := variableGroups[lg]; !ok {
				validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("unknown variable group %q", g), nil)
				break
			}
			normGroups = append(normGroups, lg)
		}
	}
	if validateErr == nil && in.NamePattern != "" {
		var err error
		re, err = guardrails.CompileRE2(in.NamePattern)
		if err != nil {
			validateErr = err
		}
	}

	return r.runNodeTool(ctx, ToolGetServerVariables, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, _ *pool.ProbeResult) (any, []string, error) {
			var query string
			var args []any

			if len(normGroups) > 0 {
				varSet := make(map[string]struct{})
				for _, g := range normGroups {
					for _, vn := range variableGroups[g] {
						varSet[vn] = struct{}{}
					}
				}
				names := make([]string, 0, len(varSet))
				for vn := range varSet {
					names = append(names, vn)
				}
				sort.Strings(names)
				placeholders := make([]string, len(names))
				for i, n := range names {
					placeholders[i] = "?"
					args = append(args, n)
				}
				query = fmt.Sprintf("SELECT VARIABLE_NAME, VARIABLE_VALUE FROM information_schema.GLOBAL_VARIABLES WHERE VARIABLE_NAME IN (%s) ORDER BY VARIABLE_NAME ASC", strings.Join(placeholders, ","))
			} else {
				// Filter with Go RE2 over GLOBAL_VARIABLES when only name_pattern is given.
				query = "SELECT VARIABLE_NAME, VARIABLE_VALUE FROM information_schema.GLOBAL_VARIABLES ORDER BY VARIABLE_NAME ASC"
			}

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, query, args...)
			if err != nil {
				return nil, nil, err
			}
			defer cancel()
			defer rows.Close()

			vars := make(map[string]string)
			for rows.Next() {
				var k, v string
				if err := rows.Scan(&k, &v); err != nil {
					return nil, nil, err
				}
				if re != nil && !re.MatchString(k) {
					continue
				}
				vars[k] = v
			}
			if err := rows.Err(); err != nil {
				return nil, nil, err
			}

			return GetServerVariablesOutput{
				Variables: vars,
				Count:     len(vars),
			}, nil, nil
		},
	)
}
