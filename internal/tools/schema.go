package tools

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"sort"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// ListDatabasesInput defines inputs for list_databases (§5.4).
type ListDatabasesInput struct {
	ServerName    string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID       string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	NamePattern   string `json:"name_pattern,omitempty" jsonschema:"Optional RE2 pattern to filter database names"`
	IncludeSystem *bool  `json:"include_system,omitempty" jsonschema:"Include system schemas (default false)"`
}

// DatabaseSummary summarizes one schema's table count and storage footprint.
type DatabaseSummary struct {
	Name       string `json:"name"`
	TableCount int64  `json:"table_count"`
	DataBytes  uint64 `json:"data_bytes"`
	IndexBytes uint64 `json:"index_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
}

// ListDatabasesOutput is the data payload for list_databases.
type ListDatabasesOutput struct {
	Databases  []DatabaseSummary `json:"databases"`
	TotalBytes *uint64           `json:"total_bytes,omitempty"`
}

func (r *Runner) ListDatabases(ctx context.Context, _ *mcp.CallToolRequest, in ListDatabasesInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	includeSys := false
	if in.IncludeSystem != nil {
		includeSys = *in.IncludeSystem
	}
	var (
		re          *regexp.Regexp
		validateErr error
	)
	if in.NamePattern != "" {
		re, validateErr = guardrails.CompileRE2(in.NamePattern)
	}

	return r.runNodeTool(ctx, ToolListDatabases, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, _ *pool.ProbeResult) (any, []string, error) {
			const q = `SELECT
    s.SCHEMA_NAME,
    COUNT(t.TABLE_NAME) AS table_count,
    CAST(COALESCE(SUM(t.DATA_LENGTH), 0) AS UNSIGNED) AS data_bytes,
    CAST(COALESCE(SUM(t.INDEX_LENGTH), 0) AS UNSIGNED) AS index_bytes
FROM information_schema.SCHEMATA s
LEFT JOIN information_schema.TABLES t ON t.TABLE_SCHEMA = s.SCHEMA_NAME
GROUP BY s.SCHEMA_NAME
ORDER BY s.SCHEMA_NAME ASC`

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, q)
			if err != nil {
				return nil, nil, err
			}
			defer cancel()
			defer rows.Close()

			dbs := []DatabaseSummary{}
			var grandTotal uint64
			for rows.Next() {
				var d DatabaseSummary
				if err := rows.Scan(&d.Name, &d.TableCount, &d.DataBytes, &d.IndexBytes); err != nil {
					return nil, nil, err
				}
				if !includeSys && guardrails.IsSystemSchema(d.Name) {
					continue
				}
				if re != nil && !re.MatchString(d.Name) {
					continue
				}
				d.TotalBytes = d.DataBytes + d.IndexBytes
				grandTotal += d.TotalBytes
				dbs = append(dbs, d)
			}
			if err := rows.Err(); err != nil {
				return nil, nil, err
			}

			out := ListDatabasesOutput{Databases: dbs}
			// §5.4: total_bytes is omitted when name_pattern filters the list.
			if in.NamePattern == "" {
				out.TotalBytes = &grandTotal
			}
			return out, nil, nil
		},
	)
}

// ListTablesInput defines inputs for list_tables (§5.4).
type ListTablesInput struct {
	ServerName  string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID     string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	DBName      string `json:"db_name" jsonschema:"Target database/schema name"`
	NamePattern string `json:"name_pattern,omitempty" jsonschema:"Optional RE2 pattern to filter table names"`
}

// TableSummary summarizes one table in a schema.
type TableSummary struct {
	Name          string `json:"name"`
	TableType     string `json:"table_type"`
	Engine        string `json:"engine"`
	TableRowsEst  uint64 `json:"table_rows_est"`
	DataBytes     uint64 `json:"data_bytes"`
	IndexBytes    uint64 `json:"index_bytes"`
	DataFreeBytes uint64 `json:"data_free_bytes"`
}

// ListTablesOutput is the data payload for list_tables.
type ListTablesOutput struct {
	DB     string         `json:"db"`
	Exists bool           `json:"exists"`
	Tables []TableSummary `json:"tables"`
}

func (r *Runner) ListTables(ctx context.Context, _ *mcp.CallToolRequest, in ListTablesInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	var (
		re          *regexp.Regexp
		validateErr error
	)
	if err := guardrails.ValidateIdentifier(in.DBName); err != nil {
		validateErr = err
	} else if in.NamePattern != "" {
		re, validateErr = guardrails.CompileRE2(in.NamePattern)
	}

	return r.runNodeTool(ctx, ToolListTables, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, _ *pool.ProbeResult) (any, []string, error) {
			exists, err := schemaExists(ctx, db, in.DBName, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
			if err != nil {
				return nil, nil, err
			}
			if !exists {
				return ListTablesOutput{
					DB:     in.DBName,
					Exists: false,
					Tables: []TableSummary{},
				}, []string{fmt.Sprintf("database %q does not exist", in.DBName)}, nil
			}

			const q = `SELECT
    TABLE_NAME,
    COALESCE(TABLE_TYPE, ''),
    COALESCE(ENGINE, ''),
    COALESCE(TABLE_ROWS, 0),
    COALESCE(DATA_LENGTH, 0),
    COALESCE(INDEX_LENGTH, 0),
    COALESCE(DATA_FREE, 0)
FROM information_schema.TABLES
WHERE TABLE_SCHEMA = ?
ORDER BY TABLE_NAME ASC`

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, q, in.DBName)
			if err != nil {
				return nil, nil, err
			}
			defer cancel()
			defer rows.Close()

			tables := []TableSummary{}
			for rows.Next() {
				var ts TableSummary
				if err := rows.Scan(&ts.Name, &ts.TableType, &ts.Engine, &ts.TableRowsEst, &ts.DataBytes, &ts.IndexBytes, &ts.DataFreeBytes); err != nil {
					return nil, nil, err
				}
				if re != nil && !re.MatchString(ts.Name) {
					continue
				}
				tables = append(tables, ts)
			}
			if err := rows.Err(); err != nil {
				return nil, nil, err
			}

			return ListTablesOutput{
				DB:     in.DBName,
				Exists: true,
				Tables: tables,
			}, nil, nil
		},
	)
}

// GetTableStatsInput defines inputs for get_table_stats (§5.4).
type GetTableStatsInput struct {
	ServerName string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID    string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	DBName     string `json:"db_name" jsonschema:"Database/schema name"`
	TableName  string `json:"table_name" jsonschema:"Table name"`
	Scale      *int64 `json:"scale,omitempty" jsonschema:"Size divisor between 1 and 2^50 (default 1048576 for MiB); avg_row_length stays in bytes"`
	IncludeDDL *bool  `json:"include_ddl,omitempty" jsonschema:"Include SHOW CREATE TABLE output (default false)"`
}

// GetTableStatsOutput is the data payload for get_table_stats.
type GetTableStatsOutput struct {
	DB             string  `json:"db"`
	Table          string  `json:"table"`
	Exists         bool    `json:"exists"`
	Scale          int64   `json:"scale"`
	Engine         string  `json:"engine,omitempty"`
	RowFormat      string  `json:"row_format,omitempty"`
	TableRowsEst   uint64  `json:"table_rows_est,omitempty"`
	AvgRowLength   uint64  `json:"avg_row_length_bytes,omitempty"`
	DataSize       float64 `json:"data_size,omitempty"`
	IndexSize      float64 `json:"index_size,omitempty"`
	DataFree       float64 `json:"data_free,omitempty"`
	AutoIncrement  *uint64 `json:"auto_increment,omitempty"`
	Collation      string  `json:"collation,omitempty"`
	CreateTableDDL string  `json:"create_table_ddl,omitempty"`
}

const maxScale = int64(1) << 50

func (r *Runner) GetTableStats(ctx context.Context, _ *mcp.CallToolRequest, in GetTableStatsInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	scale := int64(1048576)
	if in.Scale != nil {
		scale = *in.Scale
	}
	includeDDL := false
	if in.IncludeDDL != nil {
		includeDDL = *in.IncludeDDL
	}

	var validateErr error
	if err := guardrails.ValidateIdentifier(in.DBName); err != nil {
		validateErr = err
	} else if err := guardrails.ValidateIdentifier(in.TableName); err != nil {
		validateErr = err
	} else if scale < 1 || scale > maxScale {
		validateErr = envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("scale must be between 1 and %d", maxScale), nil)
	}

	return r.runNodeTool(ctx, ToolGetTableStats, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, _ *pool.ProbeResult) (any, []string, error) {
			const q = `SELECT
    COALESCE(ENGINE, ''),
    COALESCE(ROW_FORMAT, ''),
    COALESCE(TABLE_ROWS, 0),
    COALESCE(AVG_ROW_LENGTH, 0),
    COALESCE(DATA_LENGTH, 0),
    COALESCE(INDEX_LENGTH, 0),
    COALESCE(DATA_FREE, 0),
    AUTO_INCREMENT,
    COALESCE(TABLE_COLLATION, '')
FROM information_schema.TABLES
WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
LIMIT 1`

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, q, in.DBName, in.TableName)
			if err != nil {
				return nil, nil, err
			}

			if !rows.Next() {
				rowsErr := rows.Err()
				rows.Close()
				cancel()
				if rowsErr != nil {
					return nil, nil, rowsErr
				}
				return GetTableStatsOutput{
					DB:     in.DBName,
					Table:  in.TableName,
					Exists: false,
					Scale:  scale,
				}, []string{fmt.Sprintf("table %s.%s does not exist", in.DBName, in.TableName)}, nil
			}

			var (
				engine, rowFormat, collation        string
				tableRows, avgRow, dataB, idxB, frB uint64
				autoInc                             sql.NullInt64
			)
			if err := rows.Scan(&engine, &rowFormat, &tableRows, &avgRow, &dataB, &idxB, &frB, &autoInc, &collation); err != nil {
				rows.Close()
				cancel()
				return nil, nil, err
			}
			rows.Close()
			cancel()

			out := GetTableStatsOutput{
				DB:           in.DBName,
				Table:        in.TableName,
				Exists:       true,
				Scale:        scale,
				Engine:       engine,
				RowFormat:    rowFormat,
				TableRowsEst: tableRows,
				AvgRowLength: avgRow, // Never scaled (§5.4)
				DataSize:     float64(dataB) / float64(scale),
				IndexSize:    float64(idxB) / float64(scale),
				DataFree:     float64(frB) / float64(scale),
				Collation:    collation,
			}
			if autoInc.Valid && autoInc.Int64 >= 0 {
				u := uint64(autoInc.Int64)
				out.AutoIncrement = &u
			}

			var warnings []string
			if includeDDL {
				qDB, _ := guardrails.QuoteIdent(in.DBName)
				qTbl, _ := guardrails.QuoteIdent(in.TableName)
				ddlRows, ddlCancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, fmt.Sprintf("SHOW CREATE TABLE %s.%s", qDB, qTbl))
				if err != nil {
					if pool.IsNotFoundMySQLError(err) {
						out.Exists = false
						warnings = append(warnings, fmt.Sprintf("table %s.%s disappeared before SHOW CREATE TABLE", in.DBName, in.TableName))
					} else {
						warnings = append(warnings, "could not fetch SHOW CREATE TABLE: "+err.Error())
					}
				} else {
					if ddlRows.Next() {
						var tbl, ddl string
						if scanErr := ddlRows.Scan(&tbl, &ddl); scanErr == nil {
							out.CreateTableDDL = ddl
						}
					}
					ddlRows.Close()
					ddlCancel()
				}
			}

			return out, warnings, nil
		},
	)
}

// GetIndexStatsInput defines inputs for get_index_stats (§5.4).
type GetIndexStatsInput struct {
	ServerName string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID    string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	DBName     string `json:"db_name" jsonschema:"Database/schema name"`
	TableName  string `json:"table_name" jsonschema:"Table name"`
}

// IndexStat summarizes an index definition and optional usage counters.
type IndexStat struct {
	Name        string   `json:"name"`
	Unique      bool     `json:"unique"`
	IndexType   string   `json:"index_type"`
	Columns     []string `json:"columns"`
	Cardinality int64    `json:"cardinality"`
	Reads       *uint64  `json:"reads,omitempty"`
	Writes      *uint64  `json:"writes,omitempty"`
	Fetches     *uint64  `json:"fetches,omitempty"`
}

// GetIndexStatsOutput is the data payload for get_index_stats.
type GetIndexStatsOutput struct {
	DB              string      `json:"db"`
	Table           string      `json:"table"`
	Exists          bool        `json:"exists"`
	TelemetrySource string      `json:"telemetry_source"`
	FullTableScans  *uint64     `json:"full_table_scans,omitempty"`
	Indexes         []IndexStat `json:"indexes"`
}

func (r *Runner) GetIndexStats(ctx context.Context, _ *mcp.CallToolRequest, in GetIndexStatsInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	var validateErr error
	if err := guardrails.ValidateIdentifier(in.DBName); err != nil {
		validateErr = err
	} else if err := guardrails.ValidateIdentifier(in.TableName); err != nil {
		validateErr = err
	}

	return r.runNodeTool(ctx, ToolGetIndexStats, in.ServerName, in.AlertID, in,
		func() error { return validateErr },
		func(ctx context.Context, _ *cmdb.ResolvedTarget, db *sql.DB, probe *pool.ProbeResult) (any, []string, error) {
			exists, err := tableExists(ctx, db, in.DBName, in.TableName, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
			if err != nil {
				return nil, nil, err
			}
			if !exists {
				return GetIndexStatsOutput{
					DB:              in.DBName,
					Table:           in.TableName,
					Exists:          false,
					TelemetrySource: "none",
					Indexes:         []IndexStat{},
				}, []string{fmt.Sprintf("table %s.%s does not exist", in.DBName, in.TableName)}, nil
			}

			const statsQ = `SELECT
    INDEX_NAME, NON_UNIQUE, COALESCE(INDEX_TYPE, ''), COLUMN_NAME, COALESCE(CARDINALITY, 0)
FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?
ORDER BY INDEX_NAME ASC, SEQ_IN_INDEX ASC`

			rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, statsQ, in.DBName, in.TableName)
			if err != nil {
				return nil, nil, err
			}

			idxOrder := []string{}
			idxMap := make(map[string]*IndexStat)
			for rows.Next() {
				var (
					idxName, idxType, colName string
					nonUnique                 int
					card                      int64
				)
				if err := rows.Scan(&idxName, &nonUnique, &idxType, &colName, &card); err != nil {
					rows.Close()
					cancel()
					return nil, nil, err
				}
				entry, ok := idxMap[idxName]
				if !ok {
					entry = &IndexStat{
						Name:        idxName,
						Unique:      nonUnique == 0,
						IndexType:   idxType,
						Cardinality: card,
					}
					idxMap[idxName] = entry
					idxOrder = append(idxOrder, idxName)
				}
				entry.Columns = append(entry.Columns, colName)
				if card > entry.Cardinality {
					entry.Cardinality = card
				}
			}
			rowsErr := rows.Err()
			rows.Close()
			cancel()
			if rowsErr != nil {
				return nil, nil, rowsErr
			}

			out := GetIndexStatsOutput{
				DB:              in.DBName,
				Table:           in.TableName,
				Exists:          true,
				TelemetrySource: "none",
			}
			var warnings []string

			if probe.PerformanceSchema {
				out.TelemetrySource = "performance_schema"
				const psQ = `SELECT INDEX_NAME, COUNT_READ, COUNT_WRITE, COUNT_FETCH
FROM performance_schema.table_io_waits_summary_by_index_usage
WHERE OBJECT_TYPE = 'TABLE' AND OBJECT_SCHEMA = ? AND OBJECT_NAME = ?`
				psRows, psCancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, psQ, in.DBName, in.TableName)
				if err != nil {
					out.TelemetrySource = "none"
					warnings = append(warnings, "could not read table_io_waits_summary_by_index_usage: "+err.Error())
				} else {
					for psRows.Next() {
						var idxName sql.NullString
						var rCnt, wCnt, fCnt uint64
						if err := psRows.Scan(&idxName, &rCnt, &wCnt, &fCnt); err != nil {
							break
						}
						if !idxName.Valid {
							// INDEX_NAME IS NULL tracks heap / full table scans (§5.4).
							ft := fCnt
							if ft == 0 {
								ft = rCnt
							}
							out.FullTableScans = &ft
							continue
						}
						if entry, ok := idxMap[idxName.String]; ok {
							rv, wv, fv := rCnt, wCnt, fCnt
							entry.Reads = &rv
							entry.Writes = &wv
							entry.Fetches = &fv
						}
					}
					psRows.Close()
					psCancel()
					for _, entry := range idxMap {
						if entry.Reads == nil {
							z := uint64(0)
							entry.Reads = &z
							entry.Writes = &z
							entry.Fetches = &z
						}
					}
				}
			} else if probe.Userstat {
				out.TelemetrySource = "userstat"
				const usQ = `SELECT INDEX_NAME, ROWS_READ
FROM information_schema.INDEX_STATISTICS
WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?`
				usRows, usCancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, usQ, in.DBName, in.TableName)
				if err != nil {
					out.TelemetrySource = "none"
					warnings = append(warnings, "could not read information_schema.INDEX_STATISTICS: "+err.Error())
				} else {
					for usRows.Next() {
						var idxName string
						var rowsRead uint64
						if err := usRows.Scan(&idxName, &rowsRead); err != nil {
							break
						}
						if entry, ok := idxMap[idxName]; ok {
							rv := rowsRead
							entry.Reads = &rv
						}
					}
					usRows.Close()
					usCancel()
					for _, entry := range idxMap {
						if entry.Reads == nil {
							z := uint64(0)
							entry.Reads = &z
						}
					}
				}
			} else {
				warnings = append(warnings, "both performance_schema and userstat are OFF; index usage counters are unavailable (only definitions and cardinality are returned)")
			}

			indexes := make([]IndexStat, 0, len(idxOrder))
			for _, name := range idxOrder {
				indexes = append(indexes, *idxMap[name])
			}
			if out.TelemetrySource != "none" {
				sort.SliceStable(indexes, func(i, j int) bool {
					ri := uint64(0)
					rj := uint64(0)
					if indexes[i].Reads != nil {
						ri = *indexes[i].Reads
					}
					if indexes[j].Reads != nil {
						rj = *indexes[j].Reads
					}
					if ri != rj {
						return ri < rj
					}
					return indexes[i].Name < indexes[j].Name
				})
			}
			out.Indexes = indexes
			return out, warnings, nil
		},
	)
}

func schemaExists(ctx context.Context, db *sql.DB, dbName string, maxTimeMS, overheadMS int) (bool, error) {
	rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, maxTimeMS, overheadMS,
		"SELECT 1 FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = ? LIMIT 1", dbName)
	if err != nil {
		return false, err
	}
	defer cancel()
	defer rows.Close()
	return rows.Next(), rows.Err()
}

func tableExists(ctx context.Context, db *sql.DB, dbName, tableName string, maxTimeMS, overheadMS int) (bool, error) {
	rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, maxTimeMS, overheadMS,
		"SELECT 1 FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? LIMIT 1", dbName, tableName)
	if err != nil {
		return false, err
	}
	defer cancel()
	defer rows.Close()
	return rows.Next(), rows.Err()
}
