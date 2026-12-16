package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/audit"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/guardrails"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// ExplainQueryInput defines inputs for explain_query (§5.5).
type ExplainQueryInput struct {
	ServerName           string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID              string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
	SQL                  string `json:"sql" jsonschema:"Single read-only SELECT or CTE/UNION query to explain"`
	DBName               string `json:"db_name,omitempty" jsonschema:"Optional default database name for unqualified tables"`
	Verbosity            string `json:"verbosity,omitempty" jsonschema:"explain (default, non-executing) or analyze (executes query)"`
	MaxTimeMS            *int   `json:"max_time_ms,omitempty" jsonschema:"Statement timeout in milliseconds (default 2000)"`
	ConfirmProdExecution *bool  `json:"confirm_prod_execution,omitempty" jsonschema:"Orchestrator override allowing analyze on prod primary/standalone"`
	TargetPrimary        *bool  `json:"target_primary,omitempty" jsonschema:"Route to PRIMARY instead of REPLICA (default false)"`
}

// ExplainQueryOutput is the data payload for explain_query.
type ExplainQueryOutput struct {
	Verbosity  string      `json:"verbosity"`
	PlanSteps  []PlanStep  `json:"plan_steps"`
	Summary    PlanSummary `json:"summary"`
	RawExplain string      `json:"raw_explain,omitempty"`
}

func (r *Runner) ExplainQuery(ctx context.Context, _ *mcp.CallToolRequest, in ExplainQueryInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	invID := envelope.NewInvocationID()
	start := time.Now()
	meta := envelope.NewMeta(invID, ToolExplainQuery, in.ServerName, start)
	var warnings []string

	verbosity := strings.ToLower(strings.TrimSpace(in.Verbosity))
	if verbosity == "" {
		verbosity = "explain"
	}
	maxTimeMS := 2000
	if in.MaxTimeMS != nil {
		maxTimeMS = *in.MaxTimeMS
	}
	confirmProd := false
	if in.ConfirmProdExecution != nil {
		confirmProd = *in.ConfirmProdExecution
	}
	targetPrimary := false
	if in.TargetPrimary != nil {
		targetPrimary = *in.TargetPrimary
	}

	finalize := func(data any, execErr error) (*mcp.CallToolResult, envelope.Envelope, error) {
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
					Code:      code,
					Message:   err.Error(),
					Retryable: false,
				},
				Warnings: []string{},
			}
			payloadBytes, _ = json.Marshal(env)
		}

		r.metrics.RecordToolCall(ToolExplainQuery, errCode, durMS, len(payloadBytes))
		r.logger.Info("tool invocation completed",
			"invocation_id", invID,
			"tool_name", ToolExplainQuery,
			"status", env.Status,
			"error_code", errCode,
			"duration_ms", durMS,
			"response_bytes", len(payloadBytes),
		)

		var alertPtr *string
		if in.AlertID != "" {
			a := in.AlertID
			alertPtr = &a
		}
		// Never store raw credentials; confirm_prod_execution is stored for attribution (§6.3).
		r.audit.Enqueue(audit.Record{
			InvocationID: invID,
			ExecutedAt:   start,
			AlertID:      alertPtr,
			ServerName:   in.ServerName,
			ToolName:     ToolExplainQuery,
			Params: map[string]any{
				"server_name":            in.ServerName,
				"db_name":                in.DBName,
				"verbosity":              verbosity,
				"max_time_ms":            maxTimeMS,
				"confirm_prod_execution": confirmProd,
				"target_primary":         targetPrimary,
			},
			Status:     env.Status,
			ErrorCode:  errCodePtr,
			DurationMS: uint64(durMS),
		})

		res := &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: string(payloadBytes)}},
			StructuredContent: json.RawMessage(payloadBytes),
			IsError:           env.Status != envelope.StatusOK,
		}
		return res, env, nil
	}

	// Pre-connection validations (no MariaDB call on failure).
	if verbosity != "explain" && verbosity != "analyze" {
		return finalize(nil, envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("invalid verbosity %q: must be 'explain' or 'analyze'", in.Verbosity), nil))
	}
	if maxTimeMS < 1 {
		return finalize(nil, envelope.NewToolError(envelope.ErrInvalidArgument, "max_time_ms must be >= 1", nil))
	}
	if maxTimeMS > r.cfg.ExplainMaxTimeMS {
		maxTimeMS = r.cfg.ExplainMaxTimeMS
	}
	if in.DBName != "" {
		if err := guardrails.ValidateIdentifier(in.DBName); err != nil {
			return finalize(nil, err)
		}
		if guardrails.IsSystemSchema(in.DBName) {
			return finalize(nil, envelope.NewToolError(envelope.ErrGuardrailBlocked, fmt.Sprintf("system schema %q is blocked for explain_query", in.DBName), nil))
		}
	}
	if err := guardrails.ValidateExplainSQL(in.SQL, r.cfg.MaxSQLBytes); err != nil {
		return finalize(nil, err)
	}

	host, port, err := guardrails.NormalizeServerInput(in.ServerName)
	if err != nil {
		return finalize(nil, err)
	}

	target, err := r.cmdb.Resolve(ctx, host, port)
	if err != nil {
		return finalize(nil, err)
	}
	meta.FQDN = target.FQDN
	meta.Port = target.Port
	meta.DeploymentName = target.DeploymentName
	meta.EnvTier = target.EnvTier
	warnings = append(warnings, target.Warnings...)

	// Enforce prod analyze timeout cap (§4.2).
	if target.EnvTier == "prod" && verbosity == "analyze" && maxTimeMS > r.cfg.ExplainProdMaxTimeMS {
		maxTimeMS = r.cfg.ExplainProdMaxTimeMS
	}

	release, err := r.limiter.Acquire(target.DeploymentName)
	if err != nil {
		return finalize(nil, err)
	}
	defer release()

	// Role-routed target selection (§2.2 step 5 & §4.2).
	chosenFQDN, chosenPort, chosenProbe, routeWarnings, err := r.selectExplainTarget(ctx, target, verbosity, targetPrimary, confirmProd)
	warnings = append(warnings, routeWarnings...)
	if err != nil {
		return finalize(nil, err)
	}

	meta.FQDN = chosenFQDN
	meta.Port = chosenPort
	meta.ResolvedRole = new(chosenProbe.LiveRole)
	warnings = append(warnings, chosenProbe.Warnings...)

	// Production execution gate on PRIMARY/STANDALONE (§4.2).
	if target.EnvTier == "prod" && verbosity == "analyze" && chosenProbe.LiveRole != cmdb.RoleReplica && !confirmProd {
		return finalize(nil, envelope.NewToolError(
			envelope.ErrGuardrailBlocked,
			fmt.Sprintf("analyze execution on prod %s requires confirm_prod_execution=true or a reachable REPLICA", chosenProbe.LiveRole),
			nil,
		))
	}

	var execDB *sql.DB
	if in.DBName != "" {
		// Isolated non-pooled connector so USE <db> never mutates pooled connection state (§5.5, §7.1).
		execDB, err = r.pools.OpenIsolated(chosenFQDN, chosenPort, target.EnvTier, in.DBName)
		if err != nil {
			return finalize(nil, envelope.NewToolError(envelope.ErrInternalError, err.Error(), err))
		}
		defer execDB.Close()
	} else {
		execDB, err = r.pools.Get(chosenFQDN, chosenPort, target.EnvTier)
		if err != nil {
			return finalize(nil, envelope.NewToolError(envelope.ErrInternalError, err.Error(), err))
		}
	}

	verbKW := "EXPLAIN"
	if verbosity == "analyze" {
		verbKW = "ANALYZE"
	}
	rawSQL := fmt.Sprintf("%s FORMAT=JSON %s", verbKW, strings.TrimSpace(in.SQL))
	wrapped := pool.WrapStatementTimeout(rawSQL, maxTimeMS, "tx_read_only=1")

	qctx, cancel := context.WithTimeout(ctx, time.Duration(maxTimeMS+r.cfg.OPOverheadMS)*time.Millisecond)
	defer cancel()

	var rawPlan string
	if err := execDB.QueryRowContext(qctx, wrapped).Scan(&rawPlan); err != nil {
		return finalize(nil, pool.ClassifyError(err, false))
	}

	steps, summary, err := NormalizeExplainJSON(rawPlan)
	if err != nil {
		return finalize(nil, envelope.NewToolError(envelope.ErrInternalError, err.Error(), err))
	}

	rawOut := rawPlan
	if len(rawOut) > r.cfg.MaxRawExplainBytes {
		rawOut = rawOut[:r.cfg.MaxRawExplainBytes]
		warnings = append(warnings, fmt.Sprintf("raw_explain truncated to MAX_RAW_EXPLAIN_BYTES (%d)", r.cfg.MaxRawExplainBytes))
	}

	return finalize(ExplainQueryOutput{
		Verbosity:  verbosity,
		PlanSteps:  steps,
		Summary:    summary,
		RawExplain: rawOut,
	}, nil)
}

func (r *Runner) selectExplainTarget(
	ctx context.Context,
	target *cmdb.ResolvedTarget,
	verbosity string,
	targetPrimary bool,
	confirmProd bool,
) (string, uint16, *pool.ProbeResult, []string, error) {
	type endpoint struct {
		fqdn string
		port uint16
	}
	probeEndpoint := func(fqdn string, port uint16) (*pool.ProbeResult, error) {
		db, err := r.pools.Get(fqdn, port, target.EnvTier)
		if err != nil {
			return nil, err
		}
		return r.probe(ctx, db, target.DeploymentMode, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
	}

	if target.DeploymentMode == cmdb.ModeStandalone {
		pr, err := probeEndpoint(target.FQDN, target.Port)
		if err != nil {
			return "", 0, nil, nil, err
		}
		return target.FQDN, target.Port, pr, nil, nil
	}

	// Build candidate list in §2.2 step 5 priority order.
	var candidates []endpoint
	seen := make(map[string]struct{})
	addCandidate := func(fqdn string, port uint16) {
		key := net.JoinHostPort(fqdn, strconv.Itoa(int(port)))
		if _, ok := seen[key]; !ok {
			seen[key] = struct{}{}
			candidates = append(candidates, endpoint{fqdn: fqdn, port: port})
		}
	}

	if !targetPrimary && target.ROEndpoint != nil && *target.ROEndpoint != "" {
		if h, p, err := guardrails.ValidateEndpoint(*target.ROEndpoint); err == nil {
			addCandidate(h, p)
		}
	}
	addCandidate(target.FQDN, target.Port)
	for _, mem := range target.Members {
		addCandidate(mem.FQDN, mem.Port)
	}

	var (
		primaryCand *endpoint
		primaryPr   *pool.ProbeResult
		lastErr     error
		warnings    []string
	)

	for _, c := range candidates {
		pr, err := probeEndpoint(c.fqdn, c.port)
		if err != nil {
			// Immediately surface version, Galera, or auth errors rather than masking them.
			var te *envelope.ToolError
			if errors.As(err, &te) && (te.Code == envelope.ErrUnsupportedVersion || te.Code == envelope.ErrToolNotApplicable || te.Code == envelope.ErrAuthFailed) {
				return "", 0, nil, warnings, err
			}
			lastErr = err
			continue
		}

		if targetPrimary {
			if pr.LiveRole == cmdb.RolePrimary {
				return c.fqdn, c.port, pr, warnings, nil
			}
			continue
		}

		// target_primary == false: prefer live-verified REPLICA
		if pr.LiveRole == cmdb.RoleReplica {
			return c.fqdn, c.port, pr, warnings, nil
		}
		if pr.LiveRole == cmdb.RolePrimary && primaryCand == nil {
			cp := c
			primaryCand = &cp
			primaryPr = pr
		}
	}

	if targetPrimary {
		if lastErr != nil {
			return "", 0, nil, warnings, lastErr
		}
		return "", 0, nil, warnings, envelope.NewToolError(envelope.ErrToolNotApplicable, "no reachable PRIMARY node found in deployment", nil)
	}

	// No REPLICA reachable: evaluate fallback to PRIMARY (§2.2 step 5).
	if primaryCand != nil {
		if target.EnvTier == "prod" && verbosity == "analyze" && !confirmProd {
			return "", 0, nil, warnings, envelope.NewToolError(
				envelope.ErrGuardrailBlocked,
				"no reachable REPLICA for prod analyze; refusing fallback to PRIMARY without confirm_prod_execution=true",
				nil,
			)
		}
		warnings = append(warnings, "no reachable REPLICA found; falling back to PRIMARY node "+primaryCand.fqdn)
		return primaryCand.fqdn, primaryCand.port, primaryPr, warnings, nil
	}

	if lastErr != nil {
		return "", 0, nil, warnings, lastErr
	}
	return "", 0, nil, warnings, envelope.NewToolError(envelope.ErrConnectionTimeout, "no reachable node found in deployment", nil)
}
