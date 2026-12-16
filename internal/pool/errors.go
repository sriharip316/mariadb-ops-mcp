package pool

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

// ClassifyError maps go-sql-driver/mysql and network/context errors into standard error codes (§6.2).
func ClassifyError(err error, duringConnect bool) *envelope.ToolError {
	if err == nil {
		return nil
	}
	if te, ok := errors.AsType[*envelope.ToolError](err); ok {
		return te
	}

	if errors.Is(err, context.DeadlineExceeded) {
		if duringConnect {
			return envelope.NewToolError(envelope.ErrConnectionTimeout, "connection to target MariaDB timed out", err)
		}
		return envelope.NewToolError(envelope.ErrCommandTimeout, "query execution exceeded deadline", err)
	}

	if mysqlErr, ok := errors.AsType[*mysql.MySQLError](err); ok {
		msg := fmt.Sprintf("Error %d (%s): %s", mysqlErr.Number, string(mysqlErr.SQLState[:]), mysqlErr.Message)
		switch mysqlErr.Number {
		case 1045:
			return envelope.NewToolError(envelope.ErrAuthFailed, msg, err)
		case 1142, 1227, 1044:
			return envelope.NewToolError(envelope.ErrAuthForbidden, msg, err)
		case 1969:
			return envelope.NewToolError(envelope.ErrCommandTimeout, msg, err)
		case 1792:
			return envelope.NewToolError(envelope.ErrGuardrailBlocked, msg, err)
		case 1064, 1054, 1049, 1146:
			return envelope.NewToolError(envelope.ErrInvalidArgument, msg, err)
		default:
			return envelope.NewToolError(envelope.ErrMariaDBError, msg, err)
		}
	}

	var opErr *net.OpError
	var netErr net.Error
	if errors.As(err, &opErr) || errors.As(err, &netErr) || duringConnect || errors.Is(err, driver.ErrBadConn) {
		return envelope.NewToolError(envelope.ErrConnectionTimeout, err.Error(), err)
	}

	if strings.Contains(err.Error(), "TLS") || strings.Contains(err.Error(), "i/o timeout") || strings.Contains(err.Error(), "connection refused") {
		return envelope.NewToolError(envelope.ErrConnectionTimeout, err.Error(), err)
	}

	return envelope.NewToolError(envelope.ErrMariaDBError, err.Error(), err)
}

// IsNotFoundMySQLError returns true for 1049 (ER_BAD_DB_ERROR) or 1146 (ER_NO_SUCH_TABLE).
func IsNotFoundMySQLError(err error) bool {
	if mysqlErr, ok := errors.AsType[*mysql.MySQLError](err); ok {
		return mysqlErr.Number == 1049 || mysqlErr.Number == 1146
	}
	return false
}
