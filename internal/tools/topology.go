package tools

import (
	"context"
	"database/sql"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// ResolveServerTopologyInput defines inputs for resolve_server_topology (§5.1).
type ResolveServerTopologyInput struct {
	ServerName string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID    string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
}

// TelemetryFlags reports live telemetry availability on the node.
type TelemetryFlags struct {
	PerformanceSchema bool `json:"performance_schema"`
	Userstat          bool `json:"userstat"`
}

// ConnectedReplica summarizes a Binlog Dump connection seen on a PRIMARY.
type ConnectedReplica struct {
	ThreadID uint64 `json:"thread_id"`
	User     string `json:"user"`
	Host     string `json:"host"`
	Command  string `json:"command"`
	State    string `json:"state"`
	TimeSecs int64  `json:"time_secs"`
}

// ResolveServerTopologyOutput is the data payload for resolve_server_topology.
type ResolveServerTopologyOutput struct {
	DeploymentName    string                `json:"deployment_name"`
	DeploymentMode    string                `json:"deployment_mode"`
	EnvTier           string                `json:"env_tier"`
	ROEndpoint        *string               `json:"ro_endpoint"`
	Version           string                `json:"version"`
	LiveRole          string                `json:"live_role"`
	ReadOnly          bool                  `json:"read_only"`
	Telemetry         TelemetryFlags        `json:"telemetry"`
	Peers             []cmdb.Member         `json:"peers"`
	ConnectedReplicas []ConnectedReplica    `json:"connected_replicas,omitempty"`
	ReplicaChannels   []pool.ReplicaChannel `json:"replica_channels,omitempty"`
	SupportedTools    []string              `json:"supported_tools"`
}

func (r *Runner) ResolveServerTopology(ctx context.Context, _ *mcp.CallToolRequest, in ResolveServerTopologyInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	return r.runNodeTool(ctx, ToolResolveServerTopology, in.ServerName, in.AlertID, in, nil,
		func(ctx context.Context, target *cmdb.ResolvedTarget, db *sql.DB, probe *pool.ProbeResult) (any, []string, error) {
			out := ResolveServerTopologyOutput{
				DeploymentName: target.DeploymentName,
				DeploymentMode: target.DeploymentMode,
				EnvTier:        target.EnvTier,
				ROEndpoint:     target.ROEndpoint,
				Version:        probe.Version,
				LiveRole:       probe.LiveRole,
				ReadOnly:       probe.ReadOnly,
				Telemetry: TelemetryFlags{
					PerformanceSchema: probe.PerformanceSchema,
					Userstat:          probe.Userstat,
				},
				Peers:           target.Members,
				ReplicaChannels: probe.ReplicaChannels,
				SupportedTools:  SupportedTools(probe.LiveRole),
			}

			var warnings []string
			if probe.LiveRole == cmdb.RolePrimary {
				reps, err := queryConnectedReplicas(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
				if err != nil {
					warnings = append(warnings, "could not query Binlog Dump threads from PROCESSLIST: "+err.Error())
				} else {
					out.ConnectedReplicas = reps
				}
			}
			return out, warnings, nil
		},
	)
}

func queryConnectedReplicas(ctx context.Context, db *sql.DB, maxTimeMS, overheadMS int) ([]ConnectedReplica, error) {
	const q = `SELECT ID, USER, HOST, COMMAND, COALESCE(STATE, ''), TIME
FROM information_schema.PROCESSLIST
WHERE COMMAND LIKE 'Binlog Dump%'
ORDER BY ID ASC`
	rows, cancel, err := pool.QueryContextWithDeadline(ctx, db, maxTimeMS, overheadMS, q)
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer rows.Close()

	var out []ConnectedReplica
	for rows.Next() {
		var cr ConnectedReplica
		if err := rows.Scan(&cr.ThreadID, &cr.User, &cr.Host, &cr.Command, &cr.State, &cr.TimeSecs); err != nil {
			return nil, err
		}
		cr.Host = strings.TrimSpace(cr.Host)
		out = append(out, cr)
	}
	return out, rows.Err()
}
