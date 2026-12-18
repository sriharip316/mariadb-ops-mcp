package guardrails

import (
	"errors"
	"regexp"
	"testing"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

func assertAllowed(t *testing.T, sql string) {
	t.Helper()
	if err := ValidateExplainSQL(sql, 16384); err != nil {
		t.Errorf("expected %q to be allowed, got %v", sql, err)
	}
}

// assertAllowedOrUnparsable accepts INVALID_ARGUMENT: the parser rejects some valid MariaDB syntax,
// which fails closed and is not the function allowlist's concern.
func assertAllowedOrUnparsable(t *testing.T, sql string) {
	t.Helper()
	err := ValidateExplainSQL(sql, 16384)
	if err == nil {
		return
	}
	var te *envelope.ToolError
	if !errors.As(err, &te) || te.Code != envelope.ErrInvalidArgument {
		t.Errorf("expected %q to be allowed, got %v", sql, err)
	}
}

func assertBlocked(t *testing.T, sql string) {
	t.Helper()
	err := ValidateExplainSQL(sql, 16384)
	var te *envelope.ToolError
	if !errors.As(err, &te) || te.Code != envelope.ErrGuardrailBlocked {
		t.Errorf("expected GUARDRAIL_BLOCKED for %q, got %v", sql, err)
	}
}

func assertRejected(t *testing.T, sql string) {
	t.Helper()
	if err := ValidateExplainSQL(sql, 16384); err == nil {
		t.Errorf("expected %q to be rejected", sql)
	}
}

func TestValidateExplainSQLFunctionAllowlist(t *testing.T) {
	blocked := []string{
		// Every statement the old name blocklist let through, and the functions it never named.
		"SELECT NEXT VALUE FOR seq1",
		"SELECT NEXTVAL(seq1)",
		"SELECT SETVALUE(seq1, 100)",
		"SELECT GETVAL(seq1)",
		"SELECT LASTVAL(seq1)",
		"SELECT app_schema.some_stored_fn(1)",
		"SELECT `app_schema`.`some_stored_fn`(1)",
		"SELECT `app_schema`.some_stored_fn(1)",
		"SELECT app_schema.`some_stored_fn`(1)",
		"SELECT some_stored_fn(1)",
		"SELECT `some_stored_fn`(1)",
		// A schema-qualified name is a stored routine even when a built-in has that name.
		"SELECT app_schema.lower(name) FROM orders",
		"SELECT `app_schema`.`coalesce`(a, b) FROM orders",
		"SELECT app_schema.`count`(id) FROM orders",
		"SELECT mysql.sleep(1)",
		"SELECT * FROM orders WHERE id = app_schema.ifnull(a, 1)",
		"SELECT sys_eval('id')",
		"SELECT lib_mysqludf_sys_sys_exec('id')",
		"SELECT master_gtid_wait('0-1-1', 10)",
		"SELECT MASTER_POS_WAIT('m.000001', 4, 10)",
		"SELECT RELEASE_ALL_LOCKS()",
		"SELECT BINLOG_GTID_POS('m.000001', 4)",
		"SELECT WSREP_SYNC_WAIT_UPTO_GTID('0-1-1')",
		"SELECT LAST_INSERT_ID(1)",
		// MariaDB evaluates a stored function in a constant position under plain EXPLAIN as well.
		"SELECT * FROM orders WHERE id = some_stored_fn(1)",
		"SELECT * FROM orders WHERE id = app_schema.some_stored_fn(1)",
		"SELECT * FROM orders WHERE id IN (some_stored_fn(1), 2)",
		// A built-in name that is not a built-in on every supported release resolves to a routine there.
		"SELECT crc32c('a')",
		"SELECT json_overlaps('[1]', '[1]')",
		"SELECT json_equals('1', '1')",
		"SELECT format_bytes(1024)",
		"SELECT format_pico_time(1)",
		"SELECT vec_totext(1)",
		"SELECT random_bytes(8)",
		"SELECT sformat('%s', 1)",
		"SELECT natural_sort_key('b')",
		// Obsolete password schemes.
		"SELECT password('x')",
		"SELECT old_password('x')",
		"SELECT encode('a', 'b')",
		"SELECT decode('a', 'b')",
		"SELECT encrypt('a', 'b')",
		// Not MariaDB functions.
		"SELECT grouping(region) FROM orders GROUP BY region",
		"SELECT regexp_like('a', 'a')",
		"SELECT tidb_shard(1)",
		"SELECT approx_count_distinct(id) FROM orders",
		"SELECT approx_percentile(id, 0.5) FROM orders",
	}
	for _, sql := range blocked {
		assertBlocked(t, sql)
	}

	allowed := []string{
		"SELECT * FROM orders WHERE id = 1 AND status = coalesce(NULL, 'new') AND created_at > now() - interval 7 day",
		"SELECT date_format(created_at, '%Y-%m') AS month, count(*) AS n, sum(total) AS total FROM orders GROUP BY 1",
		"SELECT concat(first_name, ' ', last_name), ifnull(nick, 'n/a'), nullif(a, b), greatest(a, b), least(a, b) FROM users",
		"SELECT id, json_extract(attrs, '$.type') AS type, attrs->>'$.tags[0]' AS tag FROM orders WHERE attrs->'$.type' = 'x'",
		"SELECT id FROM orders WHERE lower(name) like 'a%' and id between 1 and 10 order by id desc limit 20",
		"SELECT id, row_number() OVER (PARTITION BY region ORDER BY total DESC) AS rn FROM orders",
		"SELECT region, rank() OVER (ORDER BY sum(total) DESC), avg(total), min(id), max(id), group_concat(distinct status) FROM orders GROUP BY region",
		"SELECT id FROM orders where created_at + interval 30 minute < utc_timestamp() and created_at - interval 1 day > curdate()",
		"SELECT cast(id AS char), convert(name using utf8mb4), binary name, default(status) FROM orders",
		"SELECT id, char(65), insert(name, 1, 1, 'x'), replace(name, 'a', 'b'), left(name, 3), right(name, 4) FROM orders",
		"SELECT id, date(created_at), year(created_at), month(created_at), day(created_at), hour(created_at) FROM orders",
		"SELECT id, date_add(created_at, interval (1+1) day), datediff(created_at, curdate()), timestampdiff(second, created_at, now()) FROM orders",
		"SELECT id, extract(year from created_at), substring(name from 2 for 3), trim(both ' ' from name), position('a' in name) FROM orders",
		"SELECT md5(name), sha2(name, 256), aes_encrypt(name, 'k'), compress(name), hex(id), to_base64(name) FROM orders",
		"SELECT DATE '2026-01-01', TIME '10:00:00', TIMESTAMP '2026-01-01 10:00:00', interval(2, 1, 3), weight_string(name)",
		"SELECT st_distance(point(lon, lat), point(10, 20)) AS d FROM places WHERE st_contains(polygon(point(0, 0), point(1, 1), point(1, 0)), pt) ORDER BY d",
		"SELECT id, connection_id(), database(), version(), uuid(), rand() FROM orders",
	}
	for _, sql := range allowed {
		assertAllowed(t, sql)
	}
}

func TestValidateExplainSQLFunctionWrittenForm(t *testing.T) {
	// MariaDB resolves a backtick-quoted name, and for grammar-defined functions also a name separated
	// from its parenthesis by whitespace or a comment, to a stored routine in the default database.
	blocked := []string{
		"SELECT `lower`(name) FROM orders",
		"SELECT lower (name) FROM orders",
		"SELECT lower/**/(name) FROM orders",
		"SELECT lower\n(name) FROM orders",
		"SELECT `Date`('2026-01-01')",
		"SELECT `CURRENT_TIMESTAMP`(3)",
		"SELECT current_timestamp (3)",
		"SELECT `now`(3)",
		"SELECT `if`(1, 2, 3)",
		"SELECT `left`(name, 1)",
		"SELECT `ascii`(name)",
		"SELECT `point`(1, 2)",
		"SELECT point (1, 2)",
		"SELECT `polygon`(point(0, 0))",
		"SELECT `st_astext`(point(1, 2))",
		"SELECT char (65)",
		"SELECT insert (name, 1, 1, 'x')",
		"SELECT `char`(65)",
		"SELECT `character`(65)",
		"SELECT `insert`(name, 1, 1, 'x')",
		"SELECT count (1) FROM orders",
		"SELECT count/**/(distinct id) FROM orders",
		"SELECT `count`(id) FROM orders",
		"SELECT rank () OVER (ORDER BY id) FROM orders",
		"SELECT * FROM orders WHERE id = `app_schema`.`some_stored_fn` (1)",
	}
	for _, sql := range blocked {
		assertRejected(t, sql)
	}
	// The forms above are the only ones the guardrail must reject: written non-strictly.
	for _, sql := range []string{
		"SELECT `lower`(name) FROM orders",
		"SELECT lower (name) FROM orders",
		"SELECT `Date`('2026-01-01')",
		"SELECT `now`(3)",
		"SELECT `if`(1, 2, 3)",
		"SELECT `point`(1, 2)",
		"SELECT point (1, 2)",
		"SELECT char (65)",
		"SELECT insert (name, 1, 1, 'x')",
		"SELECT count (1) FROM orders",
		"SELECT `count`(id) FROM orders",
		"SELECT rank () OVER (ORDER BY id) FROM orders",
	} {
		assertBlocked(t, sql)
	}

	allowed := []string{
		// An identifier followed by a parenthesis is only a call when the AST says so.
		"WITH x (a, b) AS (SELECT 1 AS a, 2 AS b) SELECT * FROM x",
		"SELECT DATE_ADD(created_at, INTERVAL (1+1) DAY) FROM orders",
		"SELECT * FROM orders o LEFT JOIN (SELECT 1 AS id) AS d ON d.id = o.id",
		"SELECT * FROM orders o RIGHT OUTER JOIN (SELECT 1 AS id) AS d ON d.id = o.id",
		"SELECT * FROM orders WHERE a = b MOD (c)",
		"SELECT * FROM ft WHERE MATCH(title) AGAINST ('word' IN NATURAL LANGUAGE MODE)",
		"SELECT `name`, `orders`.`id` FROM `orders` WHERE `note` = 'count (1) and `sleep`(1)'",
		"SELECT * FROM orders WHERE note = \"`lower`(x)\" AND name = 'it''s `now`()'",
		"SELECT * FROM orders WHERE note = 'a\\' , sleep (1)'",
		"SELECT _utf8mb4'count (1)', x'0A', N'a (b)', 0x41",
		"SELECT id FROM orders -- count (1)\n",
		"SELECT id FROM orders # `now`()\n",
		"SELECT /* count (1) */ id FROM orders",
		"SELECT a--(1) FROM orders",
		// Text inside a comment or string is not a call site, even next to a real call of that name.
		"SELECT count(1) FROM orders -- count (1)\n",
		"SELECT /* `lower`(x) */ lower(name) FROM orders",
		"SELECT lower(name) FROM orders WHERE note = '`lower`(x) AND lower (y)'",
	}
	for _, sql := range allowed {
		assertAllowed(t, sql)
	}
}

func TestValidateExplainSQLGeometryConstructorArity(t *testing.T) {
	// With any other argument count MariaDB's parser falls back to routine resolution.
	allowed := []string{
		"SELECT point(1, 2)",
		"SELECT polygon(point(0, 0), point(1, 1), point(2, 2))",
		"SELECT linestring(point(0, 0), point(1, 1))",
		"SELECT multipoint(point(0, 0))",
		"SELECT multilinestring(linestring(point(0, 0)))",
		"SELECT multipolygon(polygon(point(0, 0)))",
		"SELECT geometrycollection(point(0, 0))",
	}
	for _, sql := range allowed {
		assertAllowed(t, sql)
	}
	blocked := []string{
		"SELECT point()",
		"SELECT point(1)",
		"SELECT point(1, 2, 3)",
		"SELECT polygon()",
		"SELECT linestring()",
		"SELECT multipoint()",
		"SELECT multilinestring()",
		"SELECT multipolygon()",
		"SELECT geometrycollection()",
		"SELECT st_astext(point(1))",
	}
	for _, sql := range blocked {
		assertBlocked(t, sql)
	}
}

// TestFunctionAllowlistProperties walks the allowlists themselves, so a name added later is covered.
func TestFunctionAllowlistProperties(t *testing.T) {
	bare := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	for name := range scalarFunctions {
		if !bare.MatchString(name) {
			if _, internal := parserLiteralNames[name]; !internal {
				t.Errorf("scalar name %q is not a lowercase bare identifier", name)
			}
			continue // parser-internal literal names never appear in SQL text
		}
		// Every scalar name must be usable when written strictly (if the parser accepts the call).
		call := name + "(1)"
		switch name {
		case "point":
			call = "point(1, 2)"
		case "char_func":
			call = "char(65)"
		case "insert_func":
			call = "insert('a', 1, 1, 'b')"
		}
		assertAllowedOrUnparsable(t, "SELECT "+call)
		// ...and must not be accepted when written non-strictly.
		written := name
		if alias, ok := parserNameAsWritten[name]; ok {
			written = alias
		}
		assertRejected(t, "SELECT "+written+" (1)")
		assertRejected(t, "SELECT `"+written+"`(1)")
	}
	for name := range aggregateFunctions {
		if !bare.MatchString(name) {
			t.Errorf("aggregate name %q is not a lowercase bare identifier", name)
		}
		args := "id"
		if name == "json_objectagg" {
			args = "id, id"
		}
		assertAllowed(t, "SELECT "+name+"("+args+") FROM orders")
		assertRejected(t, "SELECT "+name+" ("+args+") FROM orders")
		assertRejected(t, "SELECT `"+name+"`("+args+") FROM orders")
	}
	args := map[string]string{"cume_dist": "", "dense_rank": "", "percent_rank": "", "rank": "", "row_number": "", "nth_value": "id, 1", "ntile": "2"}
	for name := range windowFunctions {
		if !bare.MatchString(name) {
			t.Errorf("window name %q is not a lowercase bare identifier", name)
		}
		arg := args[name]
		if arg == "" {
			if _, zeroArg := args[name]; !zeroArg {
				arg = "id"
			}
		}
		assertAllowed(t, "SELECT "+name+"("+arg+") OVER () FROM orders")
		assertRejected(t, "SELECT "+name+" ("+arg+") OVER () FROM orders")
		assertRejected(t, "SELECT `"+name+"`("+arg+") OVER () FROM orders")
	}

	// The parser emits each name for exactly one node type, so the tables must not overlap.
	for name := range scalarFunctions {
		if _, ok := aggregateFunctions[name]; ok {
			t.Errorf("%q is both scalar and aggregate", name)
		}
		if _, ok := windowFunctions[name]; ok {
			t.Errorf("%q is both scalar and window", name)
		}
	}
	for name := range windowFunctions {
		if _, ok := aggregateFunctions[name]; ok {
			t.Errorf("%q is both aggregate and window", name)
		}
	}
	if name := "point"; constructorArity[name] != [2]int{2, 2} {
		t.Errorf("point must take exactly 2 arguments, got %v", constructorArity[name])
	}
	for _, name := range []string{"polygon", "linestring", "multipoint", "multilinestring", "multipolygon", "geometrycollection"} {
		if arity, ok := constructorArity[name]; !ok || arity != [2]int{1, -1} {
			t.Errorf("%s must take at least 1 argument, got %v", name, arity)
		}
	}

	// The side-effect functions SPEC §4.2 names, and their relatives, are in no table.
	for _, name := range []string{
		"sleep", "benchmark", "get_lock", "release_lock", "is_free_lock", "is_used_lock", "release_all_locks",
		"load_file", "sys_exec", "nextval", "setvalue", "getval", "lastval", "master_gtid_wait",
		"master_pos_wait", "binlog_gtid_pos", "last_insert_id", "password", "old_password",
		"wsrep_last_seen_gtid", "wsrep_last_written_gtid", "wsrep_sync_wait_upto_gtid",
		// like_range_min/max are in MariaDB's function table but not callable: a call resolves to a routine.
		"like_range_min", "like_range_max",
	} {
		for _, set := range []map[string]struct{}{scalarFunctions, aggregateFunctions, windowFunctions} {
			if _, ok := set[name]; ok {
				t.Errorf("%q must not be allowlisted", name)
			}
		}
	}
}

func TestNonStrictFunctionNames(t *testing.T) {
	cases := []struct {
		sql  string
		want []string
	}{
		{"SELECT count(1)", nil},
		{"SELECT count (1)", []string{"count"}},
		{"SELECT count/**/(1)", []string{"count"}},
		{"SELECT count\n\t(1)", []string{"count"}},
		{"SELECT count -- c\n(1)", []string{"count"}},
		{"SELECT `count`(1)", []string{"count"}},
		{"SELECT `count` (1)", []string{"count"}},
		{"SELECT COUNT(1), SUM (x), `Avg`(y), min /* c */ (z)", []string{"sum", "avg", "min"}},
		{"SELECT `a``b`(1)", []string{"a``b"}},
		// Keywords and comments only yield candidates; the visitor matches them against the AST.
		{"SELECT `name`, `t`.`id` FROM `t` WHERE `a` IN (1)", []string{"in"}},
		{"SELECT count(DISTINCT a)/*x*/OVER () FROM t", []string{"over"}},
		{"SELECT 'count (1)', \"`now`()\" FROM t", nil},
		{"SELECT 'it''s count (1)' FROM t", nil},
		{`SELECT 'a\', sleep (1) FROM t`, nil},
		{"SELECT a FROM t -- count (1)\n", nil},
		{"SELECT a FROM t # `now`()\n", nil},
		{"SELECT /* count (1) */ a FROM t", nil},
		{"SELECT a--(1) FROM t", nil},
		{"SELECT _utf8mb4'count (1)', x'0A', N'a (b)', 0x41", nil},
		{"SELECT COUNT/*x*/(1), `now`/**/(3)", []string{"count", "now"}},
		// Unterminated quotes and comments must not panic; the parser rejects such input anyway.
		{"SELECT `count(1)", nil},
		{"SELECT `", nil},
		{"SELECT 'unterminated", nil},
		{"SELECT /* unterminated count (1)", nil},
		{"SELECT count", nil},
	}
	for _, c := range cases {
		got := nonStrictFunctionNames(c.sql)
		if len(got) != len(c.want) {
			t.Errorf("nonStrictFunctionNames(%q) = %v, want %v", c.sql, got, c.want)
			continue
		}
		for _, name := range c.want {
			if _, ok := got[name]; !ok {
				t.Errorf("nonStrictFunctionNames(%q) = %v, missing %q", c.sql, got, name)
			}
		}
	}
}
