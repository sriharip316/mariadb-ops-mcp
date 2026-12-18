package tools

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/sriharip316/mariadb-ops-mcp/internal/audit"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/config"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
	"github.com/sriharip316/mariadb-ops-mcp/internal/pool"
)

type fakeResolver struct {
	target *cmdb.ResolvedTarget
	err    error
	calls  []string
}

func (f *fakeResolver) Resolve(_ context.Context, host string, port uint16) (*cmdb.ResolvedTarget, error) {
	f.calls = append(f.calls, net.JoinHostPort(host, strconv.Itoa(int(port))))
	if f.err != nil {
		return nil, f.err
	}
	return f.target, nil
}

type fakePoolProvider struct {
	dbs             map[string]*sql.DB
	isolatedDB      *sql.DB
	defaultDB       *sql.DB
	getErr          error
	openIsolatedErr error
	getCalls        []string
	isolatedCalls   []string
}

func (f *fakePoolProvider) Get(fqdn string, port uint16, _ string) (*sql.DB, error) {
	key := net.JoinHostPort(fqdn, strconv.Itoa(int(port)))
	f.getCalls = append(f.getCalls, key)
	if f.getErr != nil {
		return nil, f.getErr
	}
	if db, ok := f.dbs[key]; ok {
		return db, nil
	}
	if f.defaultDB != nil {
		return f.defaultDB, nil
	}
	return nil, fmt.Errorf("unexpected pool lookup for %s", key)
}

func (f *fakePoolProvider) OpenIsolated(fqdn string, port uint16, _ string, dbName string) (*sql.DB, error) {
	key := fmt.Sprintf("%s:%d/%s", fqdn, port, dbName)
	f.isolatedCalls = append(f.isolatedCalls, key)
	if f.openIsolatedErr != nil {
		return nil, f.openIsolatedErr
	}
	if f.isolatedDB != nil {
		return f.isolatedDB, nil
	}
	return nil, fmt.Errorf("unexpected isolated pool lookup for %s", key)
}

type fakeLimiter struct {
	err      error
	acquired int
	released int
}

func (f *fakeLimiter) Acquire(_ string) (func(), error) {
	if f.err != nil {
		return nil, f.err
	}
	f.acquired++
	return func() { f.released++ }, nil
}

type fakeAuditSink struct {
	records []audit.Record
}

func (f *fakeAuditSink) Enqueue(rec audit.Record) {
	f.records = append(f.records, rec)
}

type testRig struct {
	runner   *Runner
	cfg      *config.Config
	resolver *fakeResolver
	pools    *fakePoolProvider
	limiter  *fakeLimiter
	audit    *fakeAuditSink
	metrics  *metrics.Metrics
	db       *sql.DB
	mock     sqlmock.Sqlmock
	probe    *pool.ProbeResult
	probeErr error
}

func newTestRig(t *testing.T, overrides ...func(k string) (string, bool)) *testRig {
	t.Helper()
	lookup := func(k string) (string, bool) {
		for _, fn := range overrides {
			if v, ok := fn(k); ok {
				return v, true
			}
		}
		switch k {
		case "MARIADB_USERNAME":
			return "svc_ai_ops_ro", true
		case "MARIADB_PASSWORD":
			return "secret", true
		}
		return "", false
	}
	cfg, err := config.Load(lookup)
	if err != nil {
		t.Fatal(err)
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	rig := &testRig{
		cfg: cfg,
		resolver: &fakeResolver{
			target: &cmdb.ResolvedTarget{
				FQDN:           "db-01.corp.local",
				Port:           3306,
				DeploymentName: "prod-orders",
				DeploymentMode: cmdb.ModePrimaryReplica,
				EnvTier:        "prod",
				Members: []cmdb.Member{
					{Name: "db-01", FQDN: "db-01.corp.local", Port: 3306},
					{Name: "db-02", FQDN: "db-02.corp.local", Port: 3306},
				},
			},
		},
		pools:   &fakePoolProvider{dbs: map[string]*sql.DB{}, defaultDB: db},
		limiter: &fakeLimiter{},
		audit:   &fakeAuditSink{},
		metrics: metrics.New(),
		db:      db,
		mock:    mock,
		probe: &pool.ProbeResult{
			Version:           "11.8.6-MariaDB",
			Major:             11,
			Minor:             8,
			Patch:             6,
			LiveRole:          cmdb.RolePrimary,
			PerformanceSchema: true,
			Userstat:          false,
		},
	}

	rig.runner = NewRunner(
		cfg,
		rig.resolver,
		rig.pools,
		rig.limiter,
		rig.audit,
		rig.metrics,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)
	rig.runner.probe = func(_ context.Context, _ *sql.DB, _ string, _, _ int) (*pool.ProbeResult, error) {
		if rig.probeErr != nil {
			return nil, rig.probeErr
		}
		return rig.probe, nil
	}
	return rig
}

// newPromotedReplicaRig replaces the fake probe with the real pool.Probe on a
// deployment where db-02 was promoted by hand: it is writable and STOP REPLICA
// left its channel configured, while db-01 is now its read-only replica.
func newPromotedReplicaRig(t *testing.T) (*testRig, sqlmock.Sqlmock, sqlmock.Sqlmock) {
	t.Helper()
	rig := newTestRig(t)
	rig.runner.probe = pool.Probe
	rig.resolver.target.FQDN = "db-02.corp.local"

	promotedDB, promotedMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = promotedDB.Close() })
	replicaDB, replicaMock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = replicaDB.Close() })

	rig.pools.dbs["db-02.corp.local:3306"] = promotedDB
	rig.pools.dbs["db-01.corp.local:3306"] = replicaDB
	rig.pools.defaultDB = nil
	return rig, promotedMock, replicaMock
}

// expectProbe queues the two live-probe statements for one node.
func expectProbe(mock sqlmock.Sqlmock, readOnly bool, ioRunning, sqlRunning string) {
	mock.ExpectQuery("SELECT VERSION").
		WillReturnRows(sqlmock.NewRows([]string{"VERSION()", "@@read_only", "@@wsrep_on", "@@performance_schema", "@@userstat"}).
			AddRow("11.4.12-MariaDB", readOnly, false, true, false))
	mock.ExpectQuery("SHOW ALL REPLICAS STATUS").
		WillReturnRows(sqlmock.NewRows([]string{"Connection_name", "Master_Host", "Master_Port", "Slave_IO_Running", "Slave_SQL_Running", "Seconds_Behind_Master"}).
			AddRow("main", "db-01.corp.local", 3306, ioRunning, sqlRunning, nil))
}

func decodeEnvelopeData[T any](t *testing.T, env envelope.Envelope) T {
	t.Helper()
	raw, err := json.Marshal(env.Data)
	if err != nil {
		t.Fatalf("marshal env.Data: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal env.Data into %T: %v (%s)", out, err, string(raw))
	}
	return out
}
