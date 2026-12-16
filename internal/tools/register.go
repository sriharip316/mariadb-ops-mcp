package tools

import "github.com/modelcontextprotocol/go-sdk/mcp"

// RegisterAll registers all 13 read-only MariaDB diagnostic tools on s (§5, §7.1).
func RegisterAll(s *mcp.Server, r *Runner) {
	falseVal := false
	trueVal := true
	annotations := &mcp.ToolAnnotations{
		ReadOnlyHint:    true,
		IdempotentHint:  true,
		DestructiveHint: &falseVal,
		OpenWorldHint:   &trueVal,
	}

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolResolveServerTopology,
		Description: "Resolve a MariaDB server via CMDB and live probe its version, role (STANDALONE/PRIMARY/REPLICA), telemetry flags, and peers.",
		Annotations: annotations,
	}, r.ResolveServerTopology)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetServerStatus,
		Description: "Retrieve curated MariaDB GLOBAL_STATUS, INNODB_METRICS, and INNODB_BUFFER_POOL_STATS diagnostic sections.",
		Annotations: annotations,
	}, r.GetServerStatus)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetServerVariables,
		Description: "Retrieve selected MariaDB system variables filtered by curated groups and/or RE2 name_pattern.",
		Annotations: annotations,
	}, r.GetServerVariables)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetInnoDBStatus,
		Description: "Inspect InnoDB engine health: history list length, LSN/checkpoint age, semaphore waits, buffer pool stats, and redacted deadlock info.",
		Annotations: annotations,
	}, r.GetInnoDBStatus)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetReplicationStatus,
		Description: "Inspect replication channels (SHOW ALL REPLICAS STATUS) on a REPLICA or binlog/GTID state and connected replicas on a PRIMARY.",
		Annotations: annotations,
	}, r.GetReplicationStatus)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetProcesslist,
		Description: "List active longest-running MariaDB threads from information_schema.PROCESSLIST with literal-redacted SQL summaries.",
		Annotations: annotations,
	}, r.GetProcesslist)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetLockWaits,
		Description: "Inspect InnoDB row/table lock blocking chains and pending performance_schema metadata locks with literal-redacted queries.",
		Annotations: annotations,
	}, r.GetLockWaits)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetTopStatements,
		Description: "Retrieve top normalized SQL digests from performance_schema.events_statements_summary_by_digest.",
		Annotations: annotations,
	}, r.GetTopStatements)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolListDatabases,
		Description: "List MariaDB databases with table counts and data/index byte sizes.",
		Annotations: annotations,
	}, r.ListDatabases)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolListTables,
		Description: "List tables in a MariaDB database with engine, row estimates, and byte sizes.",
		Annotations: annotations,
	}, r.ListTables)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetTableStats,
		Description: "Retrieve detailed storage stats and optional SHOW CREATE TABLE DDL for a MariaDB table.",
		Annotations: annotations,
	}, r.GetTableStats)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolGetIndexStats,
		Description: "Inspect table indexes, cardinality, and index usage counters (performance_schema or userstat) sorted least-used first.",
		Annotations: annotations,
	}, r.GetIndexStats)

	mcp.AddTool(s, &mcp.Tool{
		Name:        ToolExplainQuery,
		Description: "Validate and run EXPLAIN or ANALYZE FORMAT=JSON on a single read-only SELECT query with role routing and production guardrails.",
		Annotations: annotations,
	}, r.ExplainQuery)
}
