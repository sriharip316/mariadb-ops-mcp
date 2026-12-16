package tools

import (
	"errors"
	"slices"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

func TestResolveServerTopology(t *testing.T) {
	t.Run("primary with connected replicas", func(t *testing.T) {
		rig := newTestRig(t)
		ro := "ro.corp.local:3306"
		rig.resolver.target.ROEndpoint = &ro
		rig.mock.ExpectQuery("SELECT ID, USER, HOST, COMMAND").
			WillReturnRows(sqlmock.NewRows([]string{"ID", "USER", "HOST", "COMMAND", "STATE", "TIME"}).
				AddRow(12, "repl", " 10.0.0.2:54321 ", "Binlog Dump GTID", "Master has sent all binlog to slave", 300))

		res, env, err := rig.runner.ResolveServerTopology(t.Context(), nil, ResolveServerTopologyInput{ServerName: "db-01"})
		if err != nil || res.IsError {
			t.Fatalf("unexpected err: res=%+v err=%v", res, err)
		}
		out := decodeEnvelopeData[ResolveServerTopologyOutput](t, env)
		if out.LiveRole != cmdb.RolePrimary || len(out.ConnectedReplicas) != 1 || out.ConnectedReplicas[0].Host != "10.0.0.2:54321" {
			t.Fatalf("unexpected output: %+v", out)
		}
		if !slices.Contains(out.SupportedTools, ToolGetReplicationStatus) {
			t.Fatalf("expected replication tool on primary")
		}
	})

	t.Run("primary with binlog dump query error emits warning", func(t *testing.T) {
		rig := newTestRig(t)
		rig.mock.ExpectQuery("SELECT ID, USER, HOST, COMMAND").
			WillReturnError(errors.New("processlist denied"))

		res, env, err := rig.runner.ResolveServerTopology(t.Context(), nil, ResolveServerTopologyInput{ServerName: "db-01"})
		if err != nil || res.IsError {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(env.Warnings) == 0 {
			t.Fatalf("expected warning on processlist failure")
		}
	})

	t.Run("replica and standalone", func(t *testing.T) {
		rig := newTestRig(t)
		rig.probe.LiveRole = cmdb.RoleReplica
		rig.probe.ReadOnly = true
		rig.probe.ReplicaChannels = []pool.ReplicaChannel{{ConnectionName: "", MasterHost: "db-01.corp.local", MasterPort: 3306}}

		_, env, _ := rig.runner.ResolveServerTopology(t.Context(), nil, ResolveServerTopologyInput{ServerName: "db-02"})
		out := decodeEnvelopeData[ResolveServerTopologyOutput](t, env)
		if out.LiveRole != cmdb.RoleReplica || len(out.ReplicaChannels) != 1 {
			t.Fatalf("unexpected replica output: %+v", out)
		}

		rig.probe.LiveRole = cmdb.RoleStandalone
		rig.probe.ReplicaChannels = nil
		_, env2, _ := rig.runner.ResolveServerTopology(t.Context(), nil, ResolveServerTopologyInput{ServerName: "db-03"})
		if env2.Status != envelope.StatusOK {
			t.Fatalf("unexpected standalone status: %+v", env2)
		}
		out2 := decodeEnvelopeData[ResolveServerTopologyOutput](t, env2)
		if slices.Contains(out2.SupportedTools, ToolGetReplicationStatus) {
			t.Fatalf("standalone should not support get_replication_status")
		}
	})
}
