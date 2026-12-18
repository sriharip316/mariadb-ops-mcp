package guardrails

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

var intoFileClauseRegex = regexp.MustCompile(`(?i)\bINTO\s+(OUTFILE|DUMPFILE|@)`)

// ValidateExplainSQL enforces the strict SQL AST allowlist for explain_query (§4.2)
// without touching MariaDB. Function calls must additionally satisfy the rules in sqlfunctions.go.
func ValidateExplainSQL(sqlText string, maxSQLBytes int) error {
	trimmed := strings.TrimSpace(sqlText)
	if trimmed == "" {
		return envelope.NewToolError(envelope.ErrInvalidArgument, "sql must be non-empty", nil)
	}
	if maxSQLBytes > 0 && len(sqlText) > maxSQLBytes {
		return envelope.NewToolError(
			envelope.ErrInvalidArgument,
			fmt.Sprintf("sql exceeds MAX_SQL_BYTES (%d > %d)", len(sqlText), maxSQLBytes),
			nil,
		)
	}

	if hasConditionalComment(sqlText) {
		return envelope.NewToolError(envelope.ErrGuardrailBlocked, "conditional comments (/*!...*/ or /*M!...*/) are blocked", nil)
	}
	if intoFileClauseRegex.MatchString(stripQuotedAndComments(sqlText)) {
		return envelope.NewToolError(envelope.ErrGuardrailBlocked, "SELECT ... INTO OUTFILE/DUMPFILE is blocked", nil)
	}

	p := parser.New()
	stmts, _, err := p.Parse(sqlText, "", "")
	if err != nil {
		return envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("invalid SQL syntax: %v", err), err)
	}
	if len(stmts) != 1 {
		return envelope.NewToolError(envelope.ErrGuardrailBlocked, fmt.Sprintf("expected exactly 1 SQL statement, got %d", len(stmts)), nil)
	}

	root := stmts[0]
	switch root.(type) {
	case *ast.SelectStmt, *ast.SetOprStmt:
	default:
		return envelope.NewToolError(envelope.ErrGuardrailBlocked, fmt.Sprintf("statement type %T is not allowed; only SELECT or set operations are permitted", root), nil)
	}

	v := &explainVisitor{nonStrict: nonStrictFunctionNames(sqlText)}
	root.Accept(v)
	if v.err != nil {
		return v.err
	}
	return nil
}

type explainVisitor struct {
	err error
	// nonStrict holds the names of calls written as `name`(, `name` ( or name ( instead of name(.
	nonStrict map[string]struct{}
}

func (v *explainVisitor) block(format string, args ...any) {
	v.err = envelope.NewToolError(envelope.ErrGuardrailBlocked, fmt.Sprintf(format, args...), nil)
}

func (v *explainVisitor) Enter(n ast.Node) (ast.Node, bool) {
	if v.err != nil {
		return n, true
	}

	switch node := n.(type) {
	case *ast.SelectStmt:
		if node.Kind == ast.SelectStmtKindTable {
			v.err = envelope.NewToolError(envelope.ErrGuardrailBlocked, "TABLE statements are not allowed; use SELECT", nil)
			return n, true
		}
		if node.SelectIntoOpt != nil {
			v.err = envelope.NewToolError(envelope.ErrGuardrailBlocked, "SELECT ... INTO OUTFILE/DUMPFILE/variable is blocked", nil)
			return n, true
		}
		if node.LockInfo != nil && node.LockInfo.LockType != ast.SelectLockNone {
			v.err = envelope.NewToolError(envelope.ErrGuardrailBlocked, "row-locking clauses (FOR UPDATE / LOCK IN SHARE MODE / WAIT / NOWAIT) are blocked", nil)
			return n, true
		}
	case *ast.FuncCallExpr:
		v.checkFunction(node.Schema.L, node.FnName.L, len(node.Args), scalarFunctions)
	case *ast.AggregateFuncExpr:
		v.checkFunction("", strings.ToLower(node.F), len(node.Args), aggregateFunctions)
	case *ast.WindowFuncExpr:
		v.checkFunction("", strings.ToLower(node.Name), len(node.Args), windowFunctions, aggregateFunctions)
	case *ast.VariableExpr:
		if !node.IsSystem && node.Value != nil {
			v.err = envelope.NewToolError(envelope.ErrGuardrailBlocked, "user variable assignments are blocked", nil)
			return n, true
		}
	case *ast.TableName:
		if node.Schema.L != "" && IsSystemSchema(node.Schema.L) {
			v.err = envelope.NewToolError(envelope.ErrGuardrailBlocked, fmt.Sprintf("system schema %q cannot be queried by explain_query", node.Schema.O), nil)
			return n, true
		}
	}
	return n, false
}

func (v *explainVisitor) Leave(n ast.Node) (ast.Node, bool) {
	return n, v.err == nil
}

// parserNameAsWritten maps parser-internal function names back to the name as it appears in the SQL,
// for the written-form check.
var parserNameAsWritten = map[string]string{
	"char_func":   "char",
	"insert_func": "insert",
}

// checkFunction applies the explain_query function rules (§4.2) to one call. allowed are the name
// tables valid for the node type the call was found in.
func (v *explainVisitor) checkFunction(schema, name string, argc int, allowed ...map[string]struct{}) {
	if schema != "" {
		v.block("schema-qualified function call %s.%s() is blocked; explain_query only permits unqualified built-in functions", schema, name)
		return
	}
	written := name
	if alias, ok := parserNameAsWritten[name]; ok {
		written = alias
	}
	if _, bad := v.nonStrict[written]; bad {
		v.block("function %s() must be written as %s( with no whitespace, comment or backtick between the name and the parenthesis", strings.ToUpper(written), strings.ToUpper(written))
		return
	}
	permitted := false
	for _, set := range allowed {
		if _, ok := set[name]; ok {
			permitted = true
			break
		}
	}
	if !permitted {
		v.block("function %s() is not allowed; explain_query only permits pure MariaDB built-in functions", strings.ToUpper(written))
		return
	}
	if arity, ctor := constructorArity[name]; ctor && (argc < arity[0] || (arity[1] >= 0 && argc > arity[1])) {
		v.block("geometry constructor %s() takes %s argument(s), got %d", strings.ToUpper(written), arityText(arity), argc)
	}
}

func arityText(arity [2]int) string {
	if arity[0] == arity[1] {
		return strconv.Itoa(arity[0])
	}
	if arity[0] == 1 && arity[1] < 0 {
		return "at least 1"
	}
	return fmt.Sprintf("%d to %d", arity[0], arity[1])
}

// nonStrictFunctionNames returns the lower-cased names of the function calls in sqlText that are not
// written strictly as name(...): a backtick-quoted name, or a name separated from its parenthesis by
// whitespace or a comment. It only reports candidates; the visitor rejects one when the AST holds a
// function of that name, so identifiers that are not calls (e.g. a CTE column list) do not match.
func nonStrictFunctionNames(sqlText string) map[string]struct{} {
	var names map[string]struct{}
	add := func(name string) {
		if names == nil {
			names = make(map[string]struct{})
		}
		names[strings.ToLower(name)] = struct{}{}
	}
	i, n := 0, len(sqlText)
	for i < n {
		switch c := sqlText[i]; {
		case c == '\'' || c == '"':
			i = skipQuoted(sqlText, i)
		case c == '`':
			end := skipQuoted(sqlText, i)
			if end > i+2 && parenAfterGap(sqlText, end) {
				add(sqlText[i+1 : end-1])
			}
			i = end
		case isIdentStart(c):
			j := i + 1
			for j < n && isIdentPart(sqlText[j]) {
				j++
			}
			if (j >= n || sqlText[j] != '(') && parenAfterGap(sqlText, j) {
				add(sqlText[i:j])
			}
			i = j
		default:
			if end := commentEnd(sqlText, i); end > i {
				i = end
			} else {
				i++
			}
		}
	}
	return names
}

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

// skipQuoted returns the index just past the token that starts with a quote at sqlText[i]: a string
// literal for ' and " (backslash escapes and doubled quotes), or a quoted identifier for `.
func skipQuoted(sqlText string, i int) int {
	quote := sqlText[i]
	n := len(sqlText)
	for i++; i < n; i++ {
		switch {
		case sqlText[i] == '\\' && quote != '`' && i+1 < n:
			i++
		case sqlText[i] == quote:
			if i+1 < n && sqlText[i+1] == quote {
				i++
			} else {
				return i + 1
			}
		}
	}
	return n
}

// commentEnd returns the index just past the comment starting at sqlText[i], or i when there is none.
// A line comment needs whitespace or a control character after "--", as in MariaDB.
func commentEnd(sqlText string, i int) int {
	n := len(sqlText)
	switch {
	case sqlText[i] == '#':
	case sqlText[i] == '-' && i+1 < n && sqlText[i+1] == '-' && (i+2 >= n || sqlText[i+2] <= ' '):
	case sqlText[i] == '/' && i+1 < n && sqlText[i+1] == '*':
		for i += 2; i+1 < n; i++ {
			if sqlText[i] == '*' && sqlText[i+1] == '/' {
				return i + 2
			}
		}
		return n
	default:
		return i
	}
	for i < n && sqlText[i] != '\n' {
		i++
	}
	return i
}

// parenAfterGap reports whether an opening parenthesis follows sqlText[i:] once whitespace and
// comments are skipped.
func parenAfterGap(sqlText string, i int) bool {
	n := len(sqlText)
	for i < n {
		switch {
		case sqlText[i] <= ' ':
			i++
		default:
			if end := commentEnd(sqlText, i); end > i {
				i = end
				continue
			}
			return sqlText[i] == '('
		}
	}
	return false
}

// hasConditionalComment scans SQL outside string/identifier quotes and line comments
// for MySQL/MariaDB conditional comments (/*!...*/ or /*M!...*/).
func hasConditionalComment(sql string) bool {
	n := len(sql)
	for i := 0; i < n; i++ {
		c := sql[i]
		switch c {
		case '\'', '"', '`':
			quote := c
			i++
			for i < n {
				if sql[i] == '\\' && quote != '`' && i+1 < n {
					i++
				} else if sql[i] == quote {
					if i+1 < n && sql[i+1] == quote {
						i++
					} else {
						break
					}
				}
				i++
			}
		case '#':
			for i < n && sql[i] != '\n' {
				i++
			}
		case '-':
			if i+1 < n && sql[i+1] == '-' && (i+2 >= n || sql[i+2] == ' ' || sql[i+2] == '\t' || sql[i+2] == '\n' || sql[i+2] == '\r') {
				for i < n && sql[i] != '\n' {
					i++
				}
			}
		case '/':
			if i+1 < n && sql[i+1] == '*' {
				if i+2 < n && sql[i+2] == '!' {
					return true
				}
				if i+3 < n && (sql[i+2] == 'm' || sql[i+2] == 'M') && sql[i+3] == '!' {
					return true
				}
				i += 2
				for i+1 < n && (sql[i] != '*' || sql[i+1] != '/') {
					i++
				}
				i++
			}
		}
	}
	return false
}

func stripQuotedAndComments(sql string) string {
	var out strings.Builder
	out.Grow(len(sql))
	n := len(sql)
	for i := 0; i < n; i++ {
		c := sql[i]
		switch c {
		case '\'', '"', '`':
			quote := c
			i++
			for i < n {
				if sql[i] == '\\' && quote != '`' && i+1 < n {
					i++
				} else if sql[i] == quote {
					if i+1 < n && sql[i+1] == quote {
						i++
					} else {
						break
					}
				}
				i++
			}
			out.WriteByte(' ')
		case '#':
			for i < n && sql[i] != '\n' {
				i++
			}
			out.WriteByte(' ')
		case '-':
			if i+1 < n && sql[i+1] == '-' && (i+2 >= n || sql[i+2] == ' ' || sql[i+2] == '\t' || sql[i+2] == '\n' || sql[i+2] == '\r') {
				for i < n && sql[i] != '\n' {
					i++
				}
				out.WriteByte(' ')
				continue
			}
			out.WriteByte(c)
		case '/':
			if i+1 < n && sql[i+1] == '*' {
				i += 2
				for i+1 < n && (sql[i] != '*' || sql[i+1] != '/') {
					i++
				}
				i++
				out.WriteByte(' ')
				continue
			}
			out.WriteByte(c)
		default:
			out.WriteByte(c)
		}
	}
	return out.String()
}
