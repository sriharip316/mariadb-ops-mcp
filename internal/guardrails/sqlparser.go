package guardrails

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

var intoFileClauseRegex = regexp.MustCompile(`(?i)\bINTO\s+(OUTFILE|DUMPFILE|@)`)

var blockedFunctions = map[string]struct{}{
	"sleep":        {},
	"benchmark":    {},
	"get_lock":     {},
	"release_lock": {},
	"is_free_lock": {},
	"is_used_lock": {},
	"load_file":    {},
	"sys_exec":     {},
}

// ValidateExplainSQL enforces the strict SQL AST allowlist for explain_query (§4.2)
// without touching MariaDB.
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

	v := &explainVisitor{}
	root.Accept(v)
	if v.err != nil {
		return v.err
	}
	return nil
}

type explainVisitor struct {
	err error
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
		fn := strings.ToLower(node.FnName.L)
		if _, blocked := blockedFunctions[fn]; blocked {
			v.err = envelope.NewToolError(envelope.ErrGuardrailBlocked, fmt.Sprintf("function %s() is blocked", strings.ToUpper(fn)), nil)
			return n, true
		}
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
