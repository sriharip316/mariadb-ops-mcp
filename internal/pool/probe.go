package pool

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

// ReplicaChannel summarizes one channel from SHOW ALL REPLICAS STATUS.
type ReplicaChannel struct {
	ConnectionName      string `json:"connection_name"`
	MasterHost          string `json:"master_host"`
	MasterPort          uint16 `json:"master_port"`
	IORunning           string `json:"io_running"`
	SQLRunning          string `json:"sql_running"`
	SecondsBehindMaster *int64 `json:"seconds_behind_master"`
	UsingGTID           string `json:"using_gtid"`
	GTIDIOPos           string `json:"gtid_io_pos"`
	GTIDSlavePos        string `json:"gtid_slave_pos"`
	LastIOError         string `json:"last_io_error"`
	LastSQLError        string `json:"last_sql_error"`
	RetriedTransactions int64  `json:"retried_transactions"`
}

// ProbeResult carries live version, Galera rejection status, role, and telemetry flags (§2.2 step 4).
type ProbeResult struct {
	Version           string
	Major             int
	Minor             int
	Patch             int
	ReadOnly          bool
	WsrepOn           bool
	PerformanceSchema bool
	Userstat          bool
	LiveRole          string
	ReplicaChannels   []ReplicaChannel
	Warnings          []string
}

// Probe executes the lightweight live role probe against a target MariaDB instance (§2.2 step 4).
func Probe(ctx context.Context, db *sql.DB, deploymentMode string, maxTimeMS, overheadMS int) (*ProbeResult, error) {
	if maxTimeMS < 1 {
		maxTimeMS = 3000
	}
	pctx, cancel := context.WithTimeout(ctx, time.Duration(maxTimeMS+overheadMS)*time.Millisecond)
	defer cancel()

	var (
		version  string
		readOnly bool
		wsrepOn  bool
		perfSch  bool
		userstat bool
	)
	probeSQL := WrapStatementTimeout("SELECT VERSION(), @@read_only, @@wsrep_on, @@performance_schema, @@userstat", maxTimeMS)
	if err := db.QueryRowContext(pctx, probeSQL).Scan(&version, &readOnly, &wsrepOn, &perfSch, &userstat); err != nil {
		return nil, ClassifyError(err, true)
	}

	major, minor, patch, ok := ParseMariaDBVersion(version)
	if !ok || major < 10 || (major == 10 && minor < 6) {
		return nil, envelope.NewToolError(
			envelope.ErrUnsupportedVersion,
			fmt.Sprintf("unsupported server version %q: MariaDB >= 10.6.0 is required", version),
			nil,
		)
	}

	if wsrepOn {
		return nil, envelope.NewToolError(
			envelope.ErrToolNotApplicable,
			"Galera cluster nodes are not supported by mariadb-ops-mcp",
			nil,
		)
	}

	res := &ProbeResult{
		Version:           version,
		Major:             major,
		Minor:             minor,
		Patch:             patch,
		ReadOnly:          readOnly,
		WsrepOn:           wsrepOn,
		PerformanceSchema: perfSch,
		Userstat:          userstat,
	}

	if deploymentMode == cmdb.ModePrimaryReplica {
		channels, err := queryAllReplicasStatus(pctx, db, maxTimeMS)
		if err != nil {
			return nil, ClassifyError(err, false)
		}
		res.ReplicaChannels = channels
	}

	// SHOW ALL REPLICAS STATUS keeps a row for a channel after STOP REPLICA, so only
	// a live replication thread makes the node a REPLICA.
	hasLiveChannel := slices.ContainsFunc(res.ReplicaChannels, channelRunning)

	switch {
	case hasLiveChannel:
		res.LiveRole = cmdb.RoleReplica
		if !readOnly {
			res.Warnings = append(res.Warnings, "replica reports @@read_only = 0 (writable replica)")
		}
	case deploymentMode == cmdb.ModeStandalone:
		res.LiveRole = cmdb.RoleStandalone
		if readOnly {
			res.Warnings = append(res.Warnings, "standalone node reports @@read_only = 1")
		}
	case deploymentMode == cmdb.ModePrimaryReplica && readOnly:
		res.LiveRole = cmdb.RoleReplica
		res.Warnings = append(res.Warnings, "replica reports @@read_only = 1 with no active replication channel in SHOW ALL REPLICAS STATUS")
	default:
		res.LiveRole = cmdb.RolePrimary
		if len(res.ReplicaChannels) > 0 {
			res.Warnings = append(res.Warnings, "replica channels configured but no replication thread is running; @@read_only = 0, treating as PRIMARY")
		}
	}

	return res, nil
}

// channelRunning reports whether any replication thread on ch is live. MariaDB
// reports Slave_IO_Running as Yes, No or Connecting and Slave_SQL_Running as Yes
// or No; an unrecognised state does not count as live.
func channelRunning(ch ReplicaChannel) bool {
	ioRunning := strings.ToLower(strings.TrimSpace(ch.IORunning))
	sqlRunning := strings.ToLower(strings.TrimSpace(ch.SQLRunning))
	return ioRunning == "yes" || ioRunning == "connecting" || sqlRunning == "yes"
}

// ParseMariaDBVersion checks for '-MariaDB' and extracts major.minor.patch.
func ParseMariaDBVersion(version string) (int, int, int, bool) {
	if !strings.Contains(version, "-MariaDB") {
		return 0, 0, 0, false
	}
	base, _, _ := strings.Cut(version, "-")
	parts := strings.Split(base, ".")
	if len(parts) < 2 {
		return 0, 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, 0, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, 0, false
	}
	patch := 0
	if len(parts) >= 3 {
		patch, err = strconv.Atoi(parts[2])
		if err != nil {
			return 0, 0, 0, false
		}
	}
	return major, minor, patch, true
}

func queryAllReplicasStatus(ctx context.Context, db *sql.DB, maxTimeMS int) ([]ReplicaChannel, error) {
	rows, err := db.QueryContext(ctx, WrapStatementTimeout("SHOW ALL REPLICAS STATUS", maxTimeMS))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	var channels []ReplicaChannel
	for rows.Next() {
		rawVals := make([]sql.RawBytes, len(cols))
		scanArgs := make([]any, len(cols))
		for i := range rawVals {
			scanArgs[i] = &rawVals[i]
		}
		if err := rows.Scan(scanArgs...); err != nil {
			return nil, err
		}

		rowMap := make(map[string]string, len(cols))
		nullMap := make(map[string]bool, len(cols))
		for i, c := range cols {
			lc := strings.ToLower(c)
			if rawVals[i] == nil {
				nullMap[lc] = true
			} else {
				rowMap[lc] = string(rawVals[i])
			}
		}

		var ch ReplicaChannel
		ch.ConnectionName = rowMap["connection_name"]
		ch.MasterHost = rowMap["master_host"]
		if p, err := strconv.Atoi(rowMap["master_port"]); err == nil && p > 0 {
			ch.MasterPort = uint16(p)
		}
		ch.IORunning = rowMap["slave_io_running"]
		ch.SQLRunning = rowMap["slave_sql_running"]
		if !nullMap["seconds_behind_master"] && rowMap["seconds_behind_master"] != "" {
			if sbm, err := strconv.ParseInt(rowMap["seconds_behind_master"], 10, 64); err == nil {
				ch.SecondsBehindMaster = &sbm
			}
		}
		ch.UsingGTID = rowMap["using_gtid"]
		ch.GTIDIOPos = rowMap["gtid_io_pos"]
		ch.GTIDSlavePos = rowMap["gtid_slave_pos"]
		ch.LastIOError = rowMap["last_io_error"]
		ch.LastSQLError = rowMap["last_sql_error"]
		if rt, err := strconv.ParseInt(rowMap["retried_transactions"], 10, 64); err == nil {
			ch.RetriedTransactions = rt
		}
		channels = append(channels, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return channels, nil
}
