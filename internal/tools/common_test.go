package tools

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

func TestSupportedToolsAndIsToolSupported(t *testing.T) {
	standalone := SupportedTools(cmdb.RoleStandalone)
	if slices.Contains(standalone, ToolGetReplicationStatus) {
		t.Fatalf("standalone should not include %s", ToolGetReplicationStatus)
	}
	if IsToolSupported(ToolGetReplicationStatus, cmdb.RoleStandalone) {
		t.Fatalf("IsToolSupported should return false for replication status on standalone")
	}

	primary := SupportedTools(cmdb.RolePrimary)
	if !slices.Contains(primary, ToolGetReplicationStatus) {
		t.Fatalf("primary should include %s", ToolGetReplicationStatus)
	}
	if !IsToolSupported(ToolGetReplicationStatus, cmdb.RolePrimary) {
		t.Fatalf("IsToolSupported should return true for replication status on primary")
	}
}

func TestRunNodeToolLifecycleAndErrors(t *testing.T) {
	t.Run("invalid server name before CMDB", func(t *testing.T) {
		rig := newTestRig(t)
		res, env, err := rig.runner.runNodeTool(t.Context(), ToolGetServerStatus, "   ", "alert-1", nil, nil, nil)
		if err != nil || !res.IsError {
			t.Fatalf("expected error envelope, got res=%+v err=%v", res, err)
		}
		if env.Error == nil || env.Error.Code != envelope.ErrInvalidArgument {
			t.Fatalf("expected INVALID_ARGUMENT, got %+v", env.Error)
		}
		if len(rig.resolver.calls) != 0 {
			t.Fatalf("CMDB should not be called on invalid server name")
		}
		if len(rig.audit.records) != 1 || rig.audit.records[0].AlertID == nil || *rig.audit.records[0].AlertID != "alert-1" {
			t.Fatalf("expected audit record with alert_id, got %+v", rig.audit.records)
		}
	})

	t.Run("CMDB error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.resolver.err = envelope.NewToolError(envelope.ErrServerNotFound, "missing", nil)
		_, env, _ := rig.runner.runNodeTool(t.Context(), ToolGetServerStatus, "db-01", "", nil, nil, nil)
		if env.Error == nil || env.Error.Code != envelope.ErrServerNotFound {
			t.Fatalf("expected SERVER_NOT_FOUND, got %+v", env.Error)
		}
	})

	t.Run("limiter SERVER_BUSY", func(t *testing.T) {
		rig := newTestRig(t)
		rig.limiter.err = envelope.NewToolError(envelope.ErrServerBusy, "busy", nil)
		_, env, _ := rig.runner.runNodeTool(t.Context(), ToolGetServerStatus, "db-01", "", nil, nil, nil)
		if env.Error == nil || env.Error.Code != envelope.ErrServerBusy || !env.Error.Retryable {
			t.Fatalf("expected retryable SERVER_BUSY, got %+v", env.Error)
		}
	})

	t.Run("pool Get error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.pools.getErr = errors.New("connector boom")
		_, env, _ := rig.runner.runNodeTool(t.Context(), ToolGetServerStatus, "db-01", "", nil, nil, nil)
		if env.Error == nil || env.Error.Code != envelope.ErrInternalError {
			t.Fatalf("expected INTERNAL_ERROR, got %+v", env.Error)
		}
		if rig.limiter.acquired != 1 || rig.limiter.released != 1 {
			t.Fatalf("expected limiter acquire/release balance, got %+v", rig.limiter)
		}
	})

	t.Run("probe error", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probeErr = envelope.NewToolError(envelope.ErrUnsupportedVersion, "too old", nil)
		_, env, _ := rig.runner.runNodeTool(t.Context(), ToolGetServerStatus, "db-01", "", nil, nil, nil)
		if env.Error == nil || env.Error.Code != envelope.ErrUnsupportedVersion {
			t.Fatalf("expected UNSUPPORTED_VERSION, got %+v", env.Error)
		}
	})

	t.Run("tool not applicable on standalone", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.LiveRole = cmdb.RoleStandalone
		_, env, _ := rig.runner.runNodeTool(t.Context(), ToolGetReplicationStatus, "db-01", "", nil, nil, nil)
		if env.Error == nil || env.Error.Code != envelope.ErrToolNotApplicable {
			t.Fatalf("expected TOOL_NOT_APPLICABLE, got %+v", env.Error)
		}
	})

	t.Run("warnings propagation and unmarshalable data fallback", func(t *testing.T) {
		rig := newTestRig(t)
		rig.resolver.target.Warnings = []string{"cmdb stale"}
		rig.probe.Warnings = []string{"writable replica"}
		res, env, err := rig.runner.runNodeTool(t.Context(), ToolGetServerStatus, "db-01", "", nil, nil,
			func(_ context.Context, _ *cmdb.ResolvedTarget, _ *sql.DB, _ *pool.ProbeResult) (any, []string, error) {
				// channel cannot be JSON marshaled, triggering finalizeResult fallback
				return make(chan int), []string{"tool warn"}, nil
			})
		if err != nil || !res.IsError {
			t.Fatalf("expected fallback error envelope, got res=%+v err=%v", res, err)
		}
		if env.Error == nil || env.Error.Code != envelope.ErrInternalError {
			t.Fatalf("expected INTERNAL_ERROR on marshal failure, got %+v", env.Error)
		}
	})
}
