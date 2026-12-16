package pool

import (
	"context"
	"errors"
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
