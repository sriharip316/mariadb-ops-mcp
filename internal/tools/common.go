package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/audit"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// All 13 tool names registered by mariadb-ops-mcp (§5).
const (
	ToolResolveServerTopology = "resolve_server_topology"
	ToolGetServerStatus       = "get_server_status"
	ToolGetServerVariables    = "get_server_variables"
	ToolGetInnoDBStatus       = "get_innodb_status"
	ToolGetReplicationStatus  = "get_replication_status"
	ToolGetProcesslist        = "get_processlist"
	ToolGetLockWaits          = "get_lock_waits"
	ToolGetTopStatements      = "get_top_statements"
	ToolListDatabases         = "list_databases"
	ToolListTables            = "list_tables"
	ToolGetTableStats         = "get_table_stats"
	ToolGetIndexStats         = "get_index_stats"
	ToolExplainQuery          = "explain_query"
)

type (
	targetResolver interface {
		Resolve(ctx context.Context, host string, port uint16) (*cmdb.ResolvedTarget, error)
	}
	poolProvider interface {
		Get(fqdn string, port uint16, envTier string) (*sql.DB, error)
		OpenIsolated(fqdn string, port uint16, envTier, dbName string) (*sql.DB, error)
	}
	concurrencyLimiter interface {
		Acquire(deployment string) (func(), error)
	}
	auditSink interface {
		Enqueue(rec audit.Record)
	}
	probeFunc func(ctx context.Context, db *sql.DB, deploymentMode string, maxTimeMS, overheadMS int) (*pool.ProbeResult, error)
)

// Runner coordinates validation, CMDB lookup, concurrency limiting, probing,
// tool execution, payload truncation, metrics, and audit logging.
type Runner struct {
	cfg     *config.Config
	cmdb    targetResolver
	pools   poolProvider
	limiter concurrencyLimiter
	audit   auditSink
	probe   probeFunc
	metrics *metrics.Metrics
	logger  *slog.Logger
}

// NewRunner constructs a Runner.
func NewRunner(
	cfg *config.Config,
	cmdbStore targetResolver,
	pools poolProvider,
	limiter concurrencyLimiter,
	auditWriter auditSink,
	m *metrics.Metrics,
	logger *slog.Logger,
) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		cfg:     cfg,
		cmdb:    cmdbStore,
		pools:   pools,
		limiter: limiter,
		audit:   auditWriter,
		probe:   pool.Probe,
		metrics: m,
		logger:  logger,
	}
}

// SupportedTools returns the tools allowed for liveRole per §2.2 step 5 capability matrix.
func SupportedTools(liveRole string) []string {
	tools := []string{
		ToolResolveServerTopology,
		ToolGetServerStatus,
		ToolGetServerVariables,
		ToolGetInnoDBStatus,
		ToolGetProcesslist,
		ToolGetLockWaits,
		ToolGetTopStatements,
		ToolListDatabases,
		ToolListTables,
		ToolGetTableStats,
		ToolGetIndexStats,
	}
	if liveRole != cmdb.RoleStandalone {
		tools = append(tools, ToolGetReplicationStatus)
	}
	tools = append(tools, ToolExplainQuery)
	return tools
}

// IsToolSupported checks whether toolName is permitted for liveRole (§2.2 step 5).
func IsToolSupported(toolName, liveRole string) bool {
	if toolName == ToolGetReplicationStatus && liveRole == cmdb.RoleStandalone {
		return false
	}
	return true
}

type nodeExecFunc func(ctx context.Context, target *cmdb.ResolvedTarget, db *sql.DB, probe *pool.ProbeResult) (any, []string, error)

func (r *Runner) runNodeTool(
	ctx context.Context,
	toolName string,
	serverName string,
	alertID string,
	params any,
	validateFn func() error,
	execFn nodeExecFunc,
) (*mcp.CallToolResult, envelope.Envelope, error) {
	invID := envelope.NewInvocationID()
	start := time.Now()
	meta := envelope.NewMeta(invID, toolName, serverName, start)
	var warnings []string

	finalizeResult := func(data any, execErr error) (*mcp.CallToolResult, envelope.Envelope, error) {
		durMS := max(time.Since(start).Milliseconds(), 0)
		meta.DurationMS = durMS

		env := envelope.Envelope{
			Meta:     meta,
			Warnings: warnings,
		}

		var errCodePtr *string
		errCode := ""
		if execErr != nil {
			te := pool.ClassifyError(execErr, false)
			errCode = te.Code
			errCodePtr = &errCode
			env.Status = envelope.StatusForErrorCode(te.Code)
			env.Error = &envelope.ErrorInfo{
				Code:      te.Code,
				Message:   te.Message,
				Retryable: te.Retryable,
			}
		} else {
			env.Status = envelope.StatusOK
			env.Data = data
		}

		payloadBytes, err := envelope.Finalize(&env, r.cfg.MaxPayloadBytes)
		if err != nil {
			code := envelope.ErrInternalError
			errCodePtr = &code
			env = envelope.Envelope{
				Status: envelope.StatusError,
				Meta:   meta,
				Error: &envelope.ErrorInfo{
					Code:      envelope.ErrInternalError,
					Message:   err.Error(),
					Retryable: false,
				},
				Warnings: []string{},
			}
			payloadBytes, _ = json.Marshal(env)
		}

		r.metrics.RecordToolCall(toolName, errCode, durMS, len(payloadBytes))
		r.logger.Info("tool invocation completed",
			"invocation_id", invID,
			"tool_name", toolName,
			"status", env.Status,
			"error_code", errCode,
			"duration_ms", durMS,
			"response_bytes", len(payloadBytes),
		)

		var alertPtr *string
		if alertID != "" {
			a := alertID
			alertPtr = &a
		}
		r.audit.Enqueue(audit.Record{
			InvocationID: invID,
			ExecutedAt:   start,
			AlertID:      alertPtr,
			ServerName:   serverName,
			ToolName:     toolName,
			Params:       params,
			Status:       env.Status,
			ErrorCode:    errCodePtr,
			DurationMS:   uint64(durMS),
		})

		res := &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: string(payloadBytes)}},
			StructuredContent: json.RawMessage(payloadBytes),
			IsError:           env.Status != envelope.StatusOK,
		}
		return res, env, nil
	}

	if validateFn != nil {
		if err := validateFn(); err != nil {
			return finalizeResult(nil, err)
		}
	}

	host, port, err := guardrails.NormalizeServerInput(serverName)
	if err != nil {
		return finalizeResult(nil, err)
	}

	target, err := r.cmdb.Resolve(ctx, host, port)
	if err != nil {
		return finalizeResult(nil, err)
	}
	meta.FQDN = target.FQDN
	meta.Port = target.Port
	meta.DeploymentName = target.DeploymentName
	meta.EnvTier = target.EnvTier
	warnings = append(warnings, target.Warnings...)

	release, err := r.limiter.Acquire(target.DeploymentName)
	if err != nil {
		return finalizeResult(nil, err)
	}
	defer release()

	db, err := r.pools.Get(target.FQDN, target.Port, target.EnvTier)
	if err != nil {
		return finalizeResult(nil, envelope.NewToolError(envelope.ErrInternalError, err.Error(), err))
	}

	probe, err := r.probe(ctx, db, target.DeploymentMode, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
	if err != nil {
		return finalizeResult(nil, err)
	}
	meta.ResolvedRole = new(probe.LiveRole)
	warnings = append(warnings, probe.Warnings...)

	if !IsToolSupported(toolName, probe.LiveRole) {
		return finalizeResult(nil, envelope.NewToolError(
			envelope.ErrToolNotApplicable,
			toolName+" is not applicable to "+probe.LiveRole+" servers",
			nil,
		))
	}

	data, toolWarnings, err := execFn(ctx, target, db, probe)
	warnings = append(warnings, toolWarnings...)
	return finalizeResult(data, err)
}
