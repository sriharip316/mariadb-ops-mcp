package cmdb

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

func TestStoreResolveCacheStaleAndChange(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Unix(1700000000, 0)
	var changedCalls int
	m := metrics.New()
	store := NewStore(db, 300, 3000, m, func(_, _ *ResolvedTarget) {
		changedCalls++
	})
	store.nowFn = func() time.Time { return now }

	// First lookup hits CMDB
	mock.ExpectQuery("SELECT").WithArgs("orders-01", "orders-01", uint16(3306)).
		WillReturnRows(sqlmock.NewRows([]string{"server_name", "fqdn", "port", "deployment_name", "env_tier", "deployment_mode", "ro_endpoint"}).
			AddRow("orders-01", "orders-01.corp.local", 3306, "prod-orders", "prod", "primary_replica", "orders-ro.corp.local:3306"))
	mock.ExpectQuery("SELECT name, fqdn, port").WithArgs("prod-orders").
		WillReturnRows(sqlmock.NewRows([]string{"name", "fqdn", "port"}).
			AddRow("orders-01", "orders-01.corp.local", 3306).
			AddRow("orders-02", "orders-02.corp.local", 3306))

	target, err := store.Resolve(context.Background(), "orders-01", 3306)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if target.DeploymentName != "prod-orders" || len(target.Members) != 2 {
		t.Fatalf("unexpected target: %+v", target)
	}

	// Second lookup within TTL hits cache (no DB call)
	target2, err := store.Resolve(context.Background(), "orders-01", 3306)
	if err != nil || target2.FQDN != "orders-01.corp.local" {
		t.Fatalf("unexpected cached target: %+v, err=%v", target2, err)
	}
	if m.Snapshot().CMDBCacheHits != 1 {
		t.Fatalf("expected 1 cache hit, got %d", m.Snapshot().CMDBCacheHits)
	}

	// Advance past TTL and simulate CMDB outage -> stale-while-revalidate
	now = now.Add(301 * time.Second)
	mock.ExpectQuery("SELECT").WithArgs("orders-01", "orders-01", uint16(3306)).
		WillReturnError(errors.New("dial tcp timeout"))

	stale, err := store.Resolve(context.Background(), "orders-01", 3306)
	if err != nil {
		t.Fatalf("expected stale fallback, got err: %v", err)
	}
	if len(stale.Warnings) == 0 {
		t.Fatalf("expected stale warning")
	}

	// Subsequent refresh succeeds with modified ro_endpoint -> triggers onChange
	mock.ExpectQuery("SELECT").WithArgs("orders-01", "orders-01", uint16(3306)).
		WillReturnRows(sqlmock.NewRows([]string{"server_name", "fqdn", "port", "deployment_name", "env_tier", "deployment_mode", "ro_endpoint"}).
			AddRow("orders-01", "orders-01.corp.local", 3306, "prod-orders", "prod", "primary_replica", "orders-ro2.corp.local:3306"))
	mock.ExpectQuery("SELECT name, fqdn, port").WithArgs("prod-orders").
		WillReturnRows(sqlmock.NewRows([]string{"name", "fqdn", "port"}).
			AddRow("orders-01", "orders-01.corp.local", 3306))

	if _, err := store.Resolve(context.Background(), "orders-01", 3306); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if changedCalls != 1 {
		t.Fatalf("expected onChange to fire once, got %d", changedCalls)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestStoreConsistencyAndNotFound(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store := NewStore(db, 300, 3000, metrics.New(), nil)

	// Missing server -> SERVER_NOT_FOUND
	mock.ExpectQuery("SELECT").WithArgs("missing", "missing", uint16(3306)).
		WillReturnError(sql.ErrNoRows)
	_, err = store.Resolve(context.Background(), "missing", 3306)
	var te *envelope.ToolError
	if !errors.As(err, &te) || te.Code != envelope.ErrServerNotFound {
		t.Fatalf("expected SERVER_NOT_FOUND, got %v", err)
	}

	// Standalone with >1 members -> CMDB_DATA_ERROR
	mock.ExpectQuery("SELECT").WithArgs("solo-01", "solo-01", uint16(3306)).
		WillReturnRows(sqlmock.NewRows([]string{"server_name", "fqdn", "port", "deployment_name", "env_tier", "deployment_mode", "ro_endpoint"}).
			AddRow("solo-01", "solo-01.corp.local", 3306, "dev-solo", "dev", "standalone", nil))
	mock.ExpectQuery("SELECT name, fqdn, port").WithArgs("dev-solo").
		WillReturnRows(sqlmock.NewRows([]string{"name", "fqdn", "port"}).
			AddRow("solo-01", "solo-01.corp.local", 3306).
			AddRow("solo-02", "solo-02.corp.local", 3306))

	_, err = store.Resolve(context.Background(), "solo-01", 3306)
	if !errors.As(err, &te) || te.Code != envelope.ErrCMDBDataError {
		t.Fatalf("expected CMDB_DATA_ERROR, got %v", err)
	}

	// Ping success & failure + NewStore defaults
	defStore := NewStore(db, 0, 0, nil, nil)
	mock.ExpectQuery("SELECT 1").WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))
	if err := defStore.Ping(context.Background()); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	mock.ExpectQuery("SELECT 1").WillReturnError(errors.New("down"))
	if err := defStore.Ping(context.Background()); err == nil {
		t.Fatalf("expected Ping error")
	}

	// Validate edge cases
	ro := "ro.corp.local:3306"
	badRO := "bad-endpoint"
	for _, tc := range []ResolvedTarget{
		{FQDN: "", Port: 3306, DeploymentMode: ModeStandalone},
		{FQDN: "a", Port: 3306, DeploymentMode: "galera"},
		{FQDN: "a", Port: 3306, DeploymentMode: ModeStandalone, ROEndpoint: &ro},
		{FQDN: "a", Port: 3306, DeploymentMode: ModePrimaryReplica, ROEndpoint: &badRO},
	} {
		if err := tc.Validate(); err == nil {
			t.Fatalf("expected Validate error for %+v", tc)
		}
	}
}
