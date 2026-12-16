package tools

import (
	"context"
	"database/sql"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

// GetReplicationStatusInput defines inputs for get_replication_status (§5.2).
type GetReplicationStatusInput struct {
	ServerName string `json:"server_name" jsonschema:"Target MariaDB server name or host:port"`
	AlertID    string `json:"alert_id,omitempty" jsonschema:"Optional alert correlation ID"`
}

// PrimaryBinlogInfo holds primary binlog/GTID state and connected replicas.
type PrimaryBinlogInfo struct {
	File              string             `json:"file"`
	Position          uint64             `json:"position"`
	GTIDBinlogPos     string             `json:"gtid_binlog_pos"`
	GTIDCurrentPos    string             `json:"gtid_current_pos"`
	ConnectedReplicas []ConnectedReplica `json:"connected_replicas"`
	CMDBPeers         []cmdb.Member      `json:"cmdb_peers"`
}

// GetReplicationStatusOutput is the data payload for get_replication_status.
type GetReplicationStatusOutput struct {
	Role     string                `json:"role"`
	Channels []pool.ReplicaChannel `json:"channels,omitempty"`
	Primary  *PrimaryBinlogInfo    `json:"primary,omitempty"`
}

func (r *Runner) GetReplicationStatus(ctx context.Context, _ *mcp.CallToolRequest, in GetReplicationStatusInput) (*mcp.CallToolResult, envelope.Envelope, error) {
	return r.runNodeTool(ctx, ToolGetReplicationStatus, in.ServerName, in.AlertID, in, nil,
		func(ctx context.Context, target *cmdb.ResolvedTarget, db *sql.DB, probe *pool.ProbeResult) (any, []string, error) {
			if probe.LiveRole == cmdb.RoleReplica {
				channels := probe.ReplicaChannels
				if channels == nil {
					channels = []pool.ReplicaChannel{}
				}
				return GetReplicationStatusOutput{
					Role:     cmdb.RoleReplica,
					Channels: channels,
				}, nil, nil
			}

			// PRIMARY path: SHOW BINLOG STATUS + @@gtid_binlog_pos + @@gtid_current_pos + Binlog Dump threads
			info := PrimaryBinlogInfo{
				CMDBPeers: target.Members,
			}
			var warnings []string

			binlogRows, cancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, "SHOW BINLOG STATUS")
			if err != nil {
				return nil, nil, err
			}
			cols, err := binlogRows.Columns()
			if err == nil && binlogRows.Next() {
				vals := make([]sql.RawBytes, len(cols))
				args := make([]any, len(cols))
				for i := range vals {
					args[i] = &vals[i]
				}
				if scanErr := binlogRows.Scan(args...); scanErr == nil {
					for i, c := range cols {
						switch c {
						case "File":
							info.File = string(vals[i])
						case "Position":
							var pos uint64
							for _, b := range vals[i] {
								if b >= '0' && b <= '9' {
									pos = pos*10 + uint64(b-'0')
								}
							}
							info.Position = pos
						}
					}
				}
			}
			binlogRows.Close()
			cancel()

			gtidRows, gCancel, err := pool.QueryContextWithDeadline(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS, "SELECT COALESCE(@@gtid_binlog_pos, ''), COALESCE(@@gtid_current_pos, '')")
			if err != nil {
				warnings = append(warnings, "could not read GTID positions: "+err.Error())
			} else {
				if gtidRows.Next() {
					_ = gtidRows.Scan(&info.GTIDBinlogPos, &info.GTIDCurrentPos)
				}
				gtidRows.Close()
				gCancel()
			}

			reps, err := queryConnectedReplicas(ctx, db, r.cfg.DefaultMaxTimeMS(), r.cfg.OPOverheadMS)
			if err != nil {
				warnings = append(warnings, "could not query Binlog Dump threads: "+err.Error())
				reps = []ConnectedReplica{}
			}
			info.ConnectedReplicas = reps

			return GetReplicationStatusOutput{
				Role:    cmdb.RolePrimary,
				Primary: &info,
			}, warnings, nil
		},
	)
}
