package pool

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func TestProbeAdditionalModesAndErrors(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Standalone with read_only=1 -> STANDALONE + warning
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("11.4.0-MariaDB", 1, 0, 1, 1))
	res, err := Probe(context.Background(), db, cmdb.ModeStandalone, 0, 100)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.LiveRole != cmdb.RoleStandalone || len(res.Warnings) != 1 {
		t.Fatalf("expected STANDALONE with read_only warning, got %+v", res)
	}

	// Primary-replica with read_only=1 and 0 channels -> REPLICA + warning
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("11.8.6-MariaDB", 1, 0, 1, 0))
	mock.ExpectQuery("SHOW ALL REPLICAS STATUS").
		WillReturnRows(sqlmock.NewRows([]string{"Connection_name"}))
	res, err = Probe(context.Background(), db, cmdb.ModePrimaryReplica, 3000, 100)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if res.LiveRole != cmdb.RoleReplica || len(res.Warnings) != 1 {
		t.Fatalf("expected REPLICA with 0-channel warning, got %+v", res)
	}

	// Primary-replica with read_only=0 and 0 channels -> PRIMARY
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("11.8.6-MariaDB", 0, 0, 1, 0))
	mock.ExpectQuery("SHOW ALL REPLICAS STATUS").
		WillReturnRows(sqlmock.NewRows([]string{"Connection_name"}))
	res, err = Probe(context.Background(), db, cmdb.ModePrimaryReplica, 3000, 100)
	if err != nil || res.LiveRole != cmdb.RolePrimary {
		t.Fatalf("expected PRIMARY, got %+v err=%v", res, err)
	}

	// SHOW ALL REPLICAS STATUS error -> ClassifyError
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("11.8.6-MariaDB", 0, 0, 1, 0))
	mock.ExpectQuery("SHOW ALL REPLICAS STATUS").
		WillReturnError(errors.New("denied"))
	if _, err = Probe(context.Background(), db, cmdb.ModePrimaryReplica, 3000, 100); err == nil {
		t.Fatalf("expected error from SHOW ALL REPLICAS STATUS")
	}

	// Initial query error -> ClassifyError duringConnect=true
	mock.ExpectQuery("SELECT VERSION").WillReturnError(errors.New("connection refused"))
	_, err = Probe(context.Background(), db, cmdb.ModeStandalone, 3000, 100)
	var te *envelope.ToolError
	if !errors.As(err, &te) || te.Code != envelope.ErrConnectionTimeout {
		t.Fatalf("expected CONNECTION_TIMEOUT, got %v", err)
	}

	// Version parse edge cases
	for _, bad := range []string{"11-MariaDB", "x.6.1-MariaDB", "11.y.1-MariaDB", "11.8.z-MariaDB"} {
		if _, _, _, ok := ParseMariaDBVersion(bad); ok {
			t.Fatalf("expected ParseMariaDBVersion(%q) to fail", bad)
		}
	}
}

// A channel row survives STOP REPLICA, so only a live replication thread makes a
// node a REPLICA; a writable node whose channels are all stopped is a PRIMARY.
func TestProbeStoppedReplicaChannels(t *testing.T) {
	statusCols := []string{"Connection_name", "Master_Host", "Master_Port", "Slave_IO_Running", "Slave_SQL_Running", "Seconds_Behind_Master"}
	cases := []struct {
		name     string
		readOnly int
		channels [][]driver.Value
		wantRole string
		wantWarn string
	}{
		{"writable, threads stopped", 0, [][]driver.Value{{"main", "db-01.corp.local", 3306, "No", "No", nil}}, cmdb.RolePrimary, "no replication thread is running"},
		{"writable, two stopped channels", 0, [][]driver.Value{{"old", "db-03.corp.local", 3306, "No", "No", nil}, {"main", "db-01.corp.local", 3306, "No", "No", nil}}, cmdb.RolePrimary, "no replication thread is running"},
		{"writable, unrecognized thread state", 0, [][]driver.Value{{"main", "db-01.corp.local", 3306, "", "", nil}}, cmdb.RolePrimary, "no replication thread is running"},
		{"writable, io thread running", 0, [][]driver.Value{{"main", "db-01.corp.local", 3306, "Yes", "No", nil}}, cmdb.RoleReplica, "writable replica"},
		{"writable, sql thread running", 0, [][]driver.Value{{"main", "db-01.corp.local", 3306, "No", "Yes", nil}}, cmdb.RoleReplica, "writable replica"},
		{"writable, io thread connecting", 0, [][]driver.Value{{"main", "db-01.corp.local", 3306, "Connecting", "No", nil}}, cmdb.RoleReplica, "writable replica"},
		{"writable, stopped and running channel", 0, [][]driver.Value{{"old", "db-03.corp.local", 3306, "No", "No", nil}, {"main", "db-01.corp.local", 3306, "Yes", "Yes", 0}}, cmdb.RoleReplica, "writable replica"},
		{"read-only, threads running", 1, [][]driver.Value{{"main", "db-01.corp.local", 3306, "Yes", "Yes", 0}}, cmdb.RoleReplica, ""},
		{"read-only, threads stopped", 1, [][]driver.Value{{"main", "db-01.corp.local", 3306, "No", "No", nil}}, cmdb.RoleReplica, "no active replication channel"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			mock.ExpectQuery("SELECT VERSION").
				WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@performance_schema", "@@userstat"}).
					AddRow("11.4.12-MariaDB", tc.readOnly, 0, 1, 1))
			status := sqlmock.NewRows(statusCols)
			for _, ch := range tc.channels {
				status.AddRow(ch...)
			}
			mock.ExpectQuery("SHOW ALL REPLICAS STATUS").WillReturnRows(status)

			res, err := Probe(context.Background(), db, cmdb.ModePrimaryReplica, 3000, 100)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if res.LiveRole != tc.wantRole {
				t.Fatalf("expected %s, got %s (warnings=%v)", tc.wantRole, res.LiveRole, res.Warnings)
			}
			if tc.wantWarn == "" {
				if len(res.Warnings) != 0 {
					t.Fatalf("expected no warnings, got %v", res.Warnings)
				}
			} else if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], tc.wantWarn) {
				t.Fatalf("expected warning containing %q, got %v", tc.wantWarn, res.Warnings)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
