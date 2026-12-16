package guardrails

import (
	"errors"
	"strings"
	"testing"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
	"github.com/sriharip316/mariadb-ops-mcp/internal/metrics"
)

func TestNormalizeServerInput(t *testing.T) {
	h, p, err := NormalizeServerInput("  MariaDB-Prod-01.corp.local.  ")
	if err != nil || h != "mariadb-prod-01.corp.local" || p != 3306 {
		t.Fatalf("got (%q, %d, %v)", h, p, err)
	}
	h, p, err = NormalizeServerInput("db01:3307")
	if err != nil || h != "db01" || p != 3307 {
		t.Fatalf("got (%q, %d, %v)", h, p, err)
	}
	bad := []string{"", "host:0", "host:70000", "host:", "bad/host", "a:1:2", strings.Repeat("a", 254)}
	for _, b := range bad {
		if _, _, err := NormalizeServerInput(b); err == nil {
			t.Fatalf("expected error for %q", b)
		}
	}
}

func TestValidateExplainSQL(t *testing.T) {
	allowed := []string{
		"SELECT * FROM orders WHERE id = 1",
		"WITH cte AS (SELECT id FROM orders) SELECT * FROM cte",
		"SELECT id FROM a UNION ALL SELECT id FROM b",
		"SELECT '/*!50000 harmless string */' FROM orders",
	}
	for _, sql := range allowed {
		if err := ValidateExplainSQL(sql, 16384); err != nil {
			t.Fatalf("expected allowed for %q, got %v", sql, err)
		}
	}

	blocked := []string{
		"SELECT 1; SELECT 2",
		"INSERT INTO orders VALUES (1)",
		"UPDATE orders SET x = 1",
		"DELETE FROM orders",
		"DROP TABLE orders",
		"CALL my_proc()",
		"DO SLEEP(1)",
		"SET GLOBAL max_connections = 10",
		"SHOW PROCESSLIST",
		"SELECT * FROM orders INTO OUTFILE '/tmp/x'",
		"SELECT * FROM orders INTO DUMPFILE '/tmp/x'",
		"SELECT id INTO @x FROM orders LIMIT 1",
		"SELECT * FROM orders FOR UPDATE",
		"SELECT * FROM orders LOCK IN SHARE MODE",
		"SELECT * FROM orders FOR UPDATE NOWAIT",
		"SELECT SLEEP(5)",
		"SELECT BENCHMARK(1000000, SHA1('a'))",
		"SELECT GET_LOCK('foo', 1)",
		"SELECT LOAD_FILE('/etc/passwd')",
		"SELECT /*M!100001 1 */ * FROM orders",
		"SELECT /*!50000 1 */ * FROM orders",
		"SELECT * FROM mysql.user",
		"SELECT * FROM information_schema.tables",
		"SELECT (@x := 1) FROM orders",
	}
	for _, sql := range blocked {
		err := ValidateExplainSQL(sql, 16384)
		if err == nil {
			t.Fatalf("expected error for %q", sql)
		}
		var te *envelope.ToolError
		if !errors.As(err, &te) || te.Code != envelope.ErrGuardrailBlocked {
			t.Fatalf("expected GUARDRAIL_BLOCKED for %q, got %v", sql, err)
		}
	}

	// Syntax error -> INVALID_ARGUMENT
	err := ValidateExplainSQL("SELECT FROM WHERE", 16384)
	var te *envelope.ToolError
	if !errors.As(err, &te) || te.Code != envelope.ErrInvalidArgument {
		t.Fatalf("expected INVALID_ARGUMENT for syntax error, got %v", err)
	}
}

func TestConcurrencyLimiter(t *testing.T) {
	m := metrics.New()
	lim := NewConcurrencyLimiter(3, 2, m)

	r1, err := lim.Acquire("dep-a")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := lim.Acquire("dep-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lim.Acquire("dep-a"); err == nil {
		t.Fatalf("expected per-deployment SERVER_BUSY")
	}
	r3, err := lim.Acquire("dep-b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lim.Acquire("dep-c"); err == nil {
		t.Fatalf("expected global SERVER_BUSY")
	}
	r1()
	r2()
	r3()
	if m.Snapshot().InflightOperations != 0 {
		t.Fatalf("expected 0 inflight after release")
	}

	// Non-positive limits default to 8/2 and nil metrics is safe
	limDef := NewConcurrencyLimiter(0, 0, nil)
	rel, err := limDef.Acquire("dep-x")
	if err != nil {
		t.Fatal(err)
	}
	rel()
}

func TestIdentifiersAndSQLParserEdgeCases(t *testing.T) {
	if h, p, err := ValidateEndpoint("db-01.corp.local:3306"); err != nil || h != "db-01.corp.local" || p != 3306 {
		t.Fatalf("unexpected ValidateEndpoint result: %q %d %v", h, p, err)
	}
	for _, bad := range []string{"", "no-port", ":3306", "host:", "host:abc", "host:0", "host:70000", "host:1:2", "bad/host:3306"} {
		if _, _, err := ValidateEndpoint(bad); err == nil {
			t.Fatalf("expected ValidateEndpoint error for %q", bad)
		}
	}

	if err := ValidateIdentifier("orders_2026-a$"); err != nil {
		t.Fatalf("expected valid identifier, got %v", err)
	}
	for _, bad := range []string{"", "bad;name", "bad.name", strings.Repeat("a", 65)} {
		if err := ValidateIdentifier(bad); err == nil {
			t.Fatalf("expected ValidateIdentifier error for %q", bad)
		}
	}

	if q, err := QuoteIdent("orders"); err != nil || q != "`orders`" {
		t.Fatalf("QuoteIdent = (%q, %v)", q, err)
	}
	if _, err := QuoteIdent("bad;name"); err == nil {
		t.Fatalf("expected QuoteIdent error")
	}

	for _, sys := range []string{"mysql", "information_schema", "performance_schema", "sys", "MYSQL"} {
		if !IsSystemSchema(sys) {
			t.Fatalf("expected IsSystemSchema(%q)=true", sys)
		}
	}
	if IsSystemSchema("orders") {
		t.Fatalf("expected IsSystemSchema(orders)=false")
	}

	if re, err := CompileRE2(""); err != nil || re != nil {
		t.Fatalf("expected nil, nil for empty regex, got %v %v", re, err)
	}
	if re, err := CompileRE2("^ord"); err != nil || !re.MatchString("orders") {
		t.Fatalf("expected compiled regex to match orders")
	}
	if _, err := CompileRE2("[bad"); err == nil {
		t.Fatalf("expected regex compile error")
	}

	// Empty, oversized, and comment/quoted SQL edge cases
	if err := ValidateExplainSQL("   ", 16384); err == nil {
		t.Fatalf("expected error for empty SQL")
	}
	if err := ValidateExplainSQL("SELECT '"+strings.Repeat("a", 100)+"'", 32); err == nil {
		t.Fatalf("expected error for oversized SQL")
	}
	if err := ValidateExplainSQL("SELECT `a``b`, \"c\\\"d\", 'e''f' -- line comment\n# hash comment\n/* block comment */ FROM orders", 16384); err != nil {
		t.Fatalf("expected quoted/commented SELECT to pass, got %v", err)
	}
}
