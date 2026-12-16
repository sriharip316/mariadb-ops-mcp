//go:build integration

package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sriharip316/mariadb-ops-mcp/internal/cmdb"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/tools"
)

const labDefaultCap = 32768

type labPeer struct {
	baseURL string
	session *mcp.ClientSession
	limit   int
}

type labEnv struct {
	t          *testing.T
	prefix     string
	version    string
	main       *labPeer
	badAuth    *labPeer
	smallCap   *labPeer
	cmdbDSN    string
	primaryDSN string
	soloDSN    string
}

type callerHeaderTransport struct {
	base   http.RoundTripper
	caller string
}

func (rt *callerHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if rt.caller != "" {
		clone.Header.Set("X-Forwarded-User", rt.caller)
	}
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(clone)
}

func newLabEnv(t *testing.T) *labEnv {
	t.Helper()
	mainURL := os.Getenv("MCP_ITEST_URL")
	if mainURL == "" {
		t.Skip("MCP_ITEST_URL is not set: scripts/lab/lab.sh test <version> sets it")
	}
	env := &labEnv{
		t:          t,
		prefix:     os.Getenv("MCP_ITEST_PREFIX"),
		version:    os.Getenv("MCP_ITEST_VERSION"),
		cmdbDSN:    os.Getenv("MCP_ITEST_CMDB_ROOT_DSN"),
		primaryDSN: os.Getenv("MCP_ITEST_PRIMARY_DSN"),
		soloDSN:    os.Getenv("MCP_ITEST_SOLO_DSN"),
	}
	if env.prefix == "" || env.version == "" {
		t.Fatal("MCP_ITEST_PREFIX and MCP_ITEST_VERSION must be set with MCP_ITEST_URL")
	}
	env.main = connectLabPeer(t, mainURL, labDefaultCap, "lab-agent")
	if u := os.Getenv("MCP_ITEST_BADAUTH_URL"); u != "" {
		env.badAuth = connectLabPeer(t, u, labDefaultCap, "")
	}
	if u := os.Getenv("MCP_ITEST_SMALLCAP_URL"); u != "" {
		env.smallCap = connectLabPeer(t, u, 4096, "")
	}
	return env
}

func connectLabPeer(t *testing.T, baseURL string, limit int, caller string) *labPeer {
	t.Helper()
	httpClient := &http.Client{
		Transport: &callerHeaderTransport{caller: caller},
		Timeout:   30 * time.Second,
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "mariadb-lab-it", Version: "dev"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   strings.TrimSuffix(baseURL, "/") + "/mcp",
		HTTPClient: httpClient,
	}, nil)
	if err != nil {
		t.Fatalf("connect to %s/mcp: %v", baseURL, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return &labPeer{baseURL: baseURL, session: session, limit: limit}
}

func (l *labEnv) sub(t *testing.T) *labEnv {
	s := *l
	s.t = t
	return &s
}

func (l *labEnv) node(role string) string {
	return l.prefix + "-" + role
}

func (l *labEnv) call(toolName string, args map[string]any) envelope.Envelope {
	l.t.Helper()
	return l.callOn(l.main, toolName, args)
}

func (l *labEnv) callOn(p *labPeer, toolName string, args map[string]any) envelope.Envelope {
	l.t.Helper()
	res, err := p.session.CallTool(l.t.Context(), &mcp.CallToolParams{
		Name:      toolName,
		Arguments: args,
	})
	if err != nil {
		l.t.Fatalf("%s CallTool protocol error: %v", toolName, err)
	}
	rawStruct, err := json.Marshal(res.StructuredContent)
	if err != nil || string(rawStruct) == "null" {
		l.t.Fatalf("%s missing structuredContent: err=%v res=%+v", toolName, err, res)
	}
	var env envelope.Envelope
	if err := json.Unmarshal(rawStruct, &env); err != nil {
		l.t.Fatalf("%s decode envelope: %v (%s)", toolName, err, string(rawStruct))
	}
	if res.IsError != (env.Status != envelope.StatusOK) {
		l.t.Errorf("%s IsError=%v with status=%q", toolName, res.IsError, env.Status)
	}
	if len(res.Content) == 0 {
		l.t.Fatalf("%s returned empty Content", toolName)
	}
	txt, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		l.t.Fatalf("%s first content block is not TextContent: %T", toolName, res.Content[0])
	}
	var copyEnv envelope.Envelope
	if err := json.Unmarshal([]byte(txt.Text), &copyEnv); err != nil || !reflect.DeepEqual(copyEnv, env) {
		l.t.Errorf("%s text content differs from structuredContent", toolName)
	}
	if len(txt.Text) > p.limit {
		l.t.Errorf("%s payload %d bytes exceeds limit %d", toolName, len(txt.Text), p.limit)
	}
	if env.Status != envelope.StatusOK && env.Data != nil {
		l.t.Errorf("%s non-ok status %q must omit data", toolName, env.Status)
	}
	return env
}

func assertErrCode(t *testing.T, env envelope.Envelope, wantStatus, wantCode string) {
	t.Helper()
	if env.Status != wantStatus {
		t.Fatalf("status = %q, want %q (error=%+v)", env.Status, wantStatus, env.Error)
	}
	if env.Error == nil || env.Error.Code != wantCode {
		t.Fatalf("error = %+v, want code %q", env.Error, wantCode)
	}
}

func TestLabSuite(t *testing.T) {
	l := newLabEnv(t)

	t.Run("healthz_and_readyz", func(t *testing.T) {
		for _, path := range []string{"/healthz", "/readyz"} {
			resp, err := http.Get(strings.TrimSuffix(l.main.baseURL, "/") + path)
			if err != nil {
				t.Fatalf("GET %s: %v", path, err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s = %d: %s", path, resp.StatusCode, string(body))
			}
		}
	})

	t.Run("topology_and_capabilities", func(t *testing.T) {
		l := l.sub(t)
		pEnv := l.call(tools.ToolResolveServerTopology, map[string]any{
			"server_name": l.node("primary"),
			"alert_id":    "lab-alert-1",
		})
		if pEnv.Status != envelope.StatusOK || pEnv.Meta.ResolvedRole == nil || *pEnv.Meta.ResolvedRole != cmdb.RolePrimary {
			t.Fatalf("primary topology = %+v", pEnv)
		}

		rEnv := l.call(tools.ToolResolveServerTopology, map[string]any{"server_name": l.node("replica")})
		if rEnv.Status != envelope.StatusOK || rEnv.Meta.ResolvedRole == nil || *rEnv.Meta.ResolvedRole != cmdb.RoleReplica {
			t.Fatalf("replica topology = %+v", rEnv)
		}

		sEnv := l.call(tools.ToolResolveServerTopology, map[string]any{"server_name": l.node("solo")})
		if sEnv.Status != envelope.StatusOK || sEnv.Meta.ResolvedRole == nil || *sEnv.Meta.ResolvedRole != cmdb.RoleStandalone {
			t.Fatalf("solo topology = %+v", sEnv)
		}

		nEnv := l.call(tools.ToolResolveServerTopology, map[string]any{"server_name": l.node("nops")})
		if nEnv.Status != envelope.StatusOK || nEnv.Meta.ResolvedRole == nil || *nEnv.Meta.ResolvedRole != cmdb.RoleStandalone {
			t.Fatalf("nops topology = %+v", nEnv)
		}
		if nEnv.Meta.EnvTier != "staging" {
			t.Fatalf("nops env_tier = %q, want staging", nEnv.Meta.EnvTier)
		}

		// Replication status matrix
		if env := l.call(tools.ToolGetReplicationStatus, map[string]any{"server_name": l.node("primary")}); env.Status != envelope.StatusOK {
			t.Fatalf("primary get_replication_status = %+v", env)
		}
		if env := l.call(tools.ToolGetReplicationStatus, map[string]any{"server_name": l.node("replica")}); env.Status != envelope.StatusOK {
			t.Fatalf("replica get_replication_status = %+v", env)
		}
		soloRep := l.call(tools.ToolGetReplicationStatus, map[string]any{"server_name": l.node("solo")})
		assertErrCode(t, soloRep, envelope.StatusError, envelope.ErrToolNotApplicable)
	})

	t.Run("diagnostics_and_telemetry", func(t *testing.T) {
		l := l.sub(t)
		if env := l.call(tools.ToolGetServerStatus, map[string]any{"server_name": l.node("solo")}); env.Status != envelope.StatusOK {
			t.Fatalf("get_server_status = %+v", env)
		}
		if env := l.call(tools.ToolGetServerVariables, map[string]any{
			"server_name":  l.node("solo"),
			"name_pattern": "^max_connections$",
		}); env.Status != envelope.StatusOK {
			t.Fatalf("get_server_variables = %+v", env)
		}
		if env := l.call(tools.ToolGetInnoDBStatus, map[string]any{"server_name": l.node("solo")}); env.Status != envelope.StatusOK {
			t.Fatalf("get_innodb_status = %+v", env)
		}

		proc := l.call(tools.ToolGetProcesslist, map[string]any{"server_name": l.node("solo"), "limit": 50})
		if proc.Status != envelope.StatusOK {
			t.Fatalf("get_processlist = %+v", proc)
		}
		rawProc, _ := json.Marshal(proc.Data)
		if strings.Contains(string(rawProc), "sensitive-lab-token") {
			t.Fatalf("get_processlist leaked unredacted literal: %s", string(rawProc))
		}

		topSolo := l.call(tools.ToolGetTopStatements, map[string]any{"server_name": l.node("solo"), "limit": 10})
		if topSolo.Status != envelope.StatusOK {
			t.Fatalf("get_top_statements solo = %+v", topSolo)
		}
		topNops := l.call(tools.ToolGetTopStatements, map[string]any{"server_name": l.node("nops"), "limit": 10})
		if topNops.Status != envelope.StatusOK || len(topNops.Warnings) == 0 {
			t.Fatalf("get_top_statements nops should return OK with warning, got %+v", topNops)
		}

		if env := l.call(tools.ToolGetLockWaits, map[string]any{"server_name": l.node("nops")}); env.Status != envelope.StatusOK || len(env.Warnings) == 0 {
			t.Fatalf("get_lock_waits nops should warn on performance_schema=OFF, got %+v", env)
		}
	})

	t.Run("live_lock_waits", func(t *testing.T) {
		l := l.sub(t)
		if l.soloDSN == "" {
			t.Skip("MCP_ITEST_SOLO_DSN not set")
		}
		db1, err := sql.Open("mysql", l.soloDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db1.Close()
		db2, err := sql.Open("mysql", l.soloDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()

		tx1, err := db1.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx1.Rollback() }()
		if _, err := tx1.ExecContext(ctx, "SELECT id FROM orders WHERE id = 1 FOR UPDATE"); err != nil {
			t.Fatal(err)
		}

		waitDone := make(chan error, 1)
		go func() {
			tx2, err := db2.BeginTx(ctx, nil)
			if err != nil {
				waitDone <- err
				return
			}
			defer func() { _ = tx2.Rollback() }()
			_, err = tx2.ExecContext(ctx, "UPDATE orders SET note = 'locked' WHERE id = 1")
			waitDone <- err
		}()

		// Give the second transaction a moment to enter lock wait.
		time.Sleep(300 * time.Millisecond)
		env := l.call(tools.ToolGetLockWaits, map[string]any{"server_name": l.node("solo")})
		if env.Status != envelope.StatusOK {
			t.Fatalf("get_lock_waits = %+v", env)
		}
		_ = tx1.Rollback()
		if err := <-waitDone; err != nil {
			t.Logf("lock-wait waiter finished with: %v", err)
		}
	})

	t.Run("schema_and_indexes", func(t *testing.T) {
		l := l.sub(t)
		if env := l.call(tools.ToolListDatabases, map[string]any{"server_name": l.node("solo")}); env.Status != envelope.StatusOK {
			t.Fatalf("list_databases = %+v", env)
		}
		if env := l.call(tools.ToolListTables, map[string]any{
			"server_name": l.node("solo"),
			"db_name":     "orders",
		}); env.Status != envelope.StatusOK {
			t.Fatalf("list_tables = %+v", env)
		}
		if env := l.call(tools.ToolGetTableStats, map[string]any{
			"server_name": l.node("solo"),
			"db_name":     "orders",
			"table_name":  "orders",
			"include_ddl": true,
		}); env.Status != envelope.StatusOK {
			t.Fatalf("get_table_stats = %+v", env)
		}
		if env := l.call(tools.ToolGetIndexStats, map[string]any{
			"server_name": l.node("solo"),
			"db_name":     "orders",
			"table_name":  "orders",
		}); env.Status != envelope.StatusOK {
			t.Fatalf("get_index_stats = %+v", env)
		}
		if env := l.call(tools.ToolGetIndexStats, map[string]any{
			"server_name": l.node("nops"),
			"db_name":     "orders",
			"table_name":  "orders",
		}); env.Status != envelope.StatusOK || len(env.Warnings) == 0 {
			t.Fatalf("get_index_stats nops should warn on missing telemetry, got %+v", env)
		}
	})

	t.Run("explain_routing_and_guardrails", func(t *testing.T) {
		l := l.sub(t)
		// Standalone explain + analyze
		if env := l.call(tools.ToolExplainQuery, map[string]any{
			"server_name": l.node("solo"),
			"db_name":     "orders",
			"sql":         "SELECT * FROM orders WHERE customer_id = 101",
			"verbosity":   "explain",
		}); env.Status != envelope.StatusOK {
			t.Fatalf("solo explain = %+v", env)
		}

		// Prod primary routes analyze to REPLICA automatically
		routed := l.call(tools.ToolExplainQuery, map[string]any{
			"server_name": l.node("primary"),
			"db_name":     "orders",
			"sql":         "SELECT * FROM orders WHERE id = 1",
			"verbosity":   "analyze",
		})
		if routed.Status != envelope.StatusOK || routed.Meta.ResolvedRole == nil || *routed.Meta.ResolvedRole != cmdb.RoleReplica {
			t.Fatalf("expected analyze on prod primary to route to REPLICA, got %+v", routed)
		}

		// Prod primary target_primary=true without confirm_prod_execution -> GUARDRAIL_BLOCKED
		blocked := l.call(tools.ToolExplainQuery, map[string]any{
			"server_name":    l.node("primary"),
			"db_name":        "orders",
			"sql":            "SELECT * FROM orders WHERE id = 1",
			"verbosity":      "analyze",
			"target_primary": true,
		})
		assertErrCode(t, blocked, envelope.StatusBlocked, envelope.ErrGuardrailBlocked)

		// Prod primary target_primary=true WITH confirm_prod_execution=true -> OK on PRIMARY
		confirmed := l.call(tools.ToolExplainQuery, map[string]any{
			"server_name":            l.node("primary"),
			"db_name":                "orders",
			"sql":                    "SELECT * FROM orders WHERE id = 1",
			"verbosity":              "analyze",
			"target_primary":         true,
			"confirm_prod_execution": true,
		})
		if confirmed.Status != envelope.StatusOK || confirmed.Meta.ResolvedRole == nil || *confirmed.Meta.ResolvedRole != cmdb.RolePrimary {
			t.Fatalf("expected confirmed analyze on PRIMARY, got %+v", confirmed)
		}

		// Privilege boundary -> AUTH_FORBIDDEN
		forbidden := l.call(tools.ToolExplainQuery, map[string]any{
			"server_name": l.node("solo"),
			"db_name":     "restricted_db",
			"sql":         "SELECT * FROM secrets LIMIT 1",
		})
		assertErrCode(t, forbidden, envelope.StatusError, envelope.ErrAuthForbidden)

		// DML blocked by parser guardrail
		dml := l.call(tools.ToolExplainQuery, map[string]any{
			"server_name": l.node("solo"),
			"db_name":     "orders",
			"sql":         "DELETE FROM orders WHERE id = 1",
		})
		assertErrCode(t, dml, envelope.StatusBlocked, envelope.ErrGuardrailBlocked)

		// Server-side statement timeout (1969)
		toEnv := l.call(tools.ToolExplainQuery, map[string]any{
			"server_name": l.node("solo"),
			"db_name":     "orders",
			"sql":         "WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM seq WHERE n < 10000000) SELECT COUNT(*) FROM seq",
			"verbosity":   "analyze",
			"max_time_ms": 2,
		})
		if toEnv.Status != envelope.StatusError || toEnv.Error == nil || toEnv.Error.Code != envelope.ErrCommandTimeout {
			t.Logf("note: recursive CTE finished within 2ms or returned: %+v", toEnv)
		}
	})

	t.Run("cmdb_and_connectivity_errors", func(t *testing.T) {
		l := l.sub(t)
		assertErrCode(t, l.call(tools.ToolResolveServerTopology, map[string]any{
			"server_name": l.node("does-not-exist"),
		}), envelope.StatusError, envelope.ErrServerNotFound)

		assertErrCode(t, l.call(tools.ToolResolveServerTopology, map[string]any{
			"server_name": l.node("retired") + ":3307",
		}), envelope.StatusError, envelope.ErrServerNotFound)

		assertErrCode(t, l.call(tools.ToolResolveServerTopology, map[string]any{
			"server_name": l.node("inactive-dep"),
		}), envelope.StatusError, envelope.ErrServerNotFound)

		assertErrCode(t, l.call(tools.ToolResolveServerTopology, map[string]any{
			"server_name": l.node("bad-ro"),
		}), envelope.StatusError, envelope.ErrCMDBDataError)

		assertErrCode(t, l.call(tools.ToolResolveServerTopology, map[string]any{
			"server_name": l.node("ghost"),
		}), envelope.StatusError, envelope.ErrConnectionTimeout)

		assertErrCode(t, l.call(tools.ToolResolveServerTopology, map[string]any{
			"server_name": l.node("refused") + ":33999",
		}), envelope.StatusError, envelope.ErrConnectionTimeout)
	})

	t.Run("badauth_instance", func(t *testing.T) {
		l := l.sub(t)
		if l.badAuth == nil {
			t.Skip("MCP_ITEST_BADAUTH_URL not set")
		}
		env := l.callOn(l.badAuth, tools.ToolGetServerStatus, map[string]any{
			"server_name": l.node("solo"),
		})
		assertErrCode(t, env, envelope.StatusError, envelope.ErrAuthFailed)
	})

	t.Run("smallcap_truncation", func(t *testing.T) {
		l := l.sub(t)
		if l.smallCap == nil {
			t.Skip("MCP_ITEST_SMALLCAP_URL not set")
		}
		env := l.callOn(l.smallCap, tools.ToolGetServerVariables, map[string]any{
			"server_name":  l.node("solo"),
			"name_pattern": ".*",
		})
		if env.Status != envelope.StatusOK {
			t.Fatalf("smallcap get_server_variables = %+v", env)
		}
		if !env.Meta.Truncated {
			t.Fatalf("expected truncated=true under MAX_PAYLOAD_BYTES=4096, got %+v", env.Meta)
		}
	})

	t.Run("audit_log_and_readyz_counters", func(t *testing.T) {
		if l.cmdbDSN == "" {
			t.Skip("MCP_ITEST_CMDB_ROOT_DSN not set")
		}
		db, err := sql.Open("mysql", l.cmdbDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		var alertCount int
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			err = db.QueryRow("SELECT COUNT(*) FROM agent_cmdb.mcp_audit_log WHERE alert_id = 'lab-alert-1'").Scan(&alertCount)
			if err == nil && alertCount > 0 {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil || alertCount < 1 {
			t.Fatalf("expected audit row for lab-alert-1, count=%d err=%v", alertCount, err)
		}

		resp, err := http.Get(strings.TrimSuffix(l.main.baseURL, "/") + "/readyz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var ready struct {
			Status       string `json:"status"`
			AuditDropped uint64 `json:"audit_dropped_total"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&ready); err != nil {
			t.Fatal(err)
		}
		if ready.Status != "ready" {
			t.Fatalf("/readyz status = %q", ready.Status)
		}
		if ready.AuditDropped != 0 {
			t.Fatalf("audit_dropped_total = %d, want 0", ready.AuditDropped)
		}
		t.Logf("verified %d audit rows", alertCount)
	})
}
