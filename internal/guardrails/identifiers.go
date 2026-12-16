package guardrails

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sriharip316/mariadb-ops-mcp/internal/envelope"
)

var (
	hostRegex  = regexp.MustCompile(`^[a-z0-9._-]{1,253}$`)
	identRegex = regexp.MustCompile(`^[A-Za-z0-9_$-]{1,64}$`)
)

// NormalizeServerInput trims whitespace and trailing '.', lowercases, splits optional :port,
// defaults port to 3306, and validates host and port (§2.2 step 1).
func NormalizeServerInput(raw string) (string, uint16, error) {
	s := strings.TrimSpace(raw)
	s = strings.ToLower(s)
	if s == "" {
		return "", 0, envelope.NewToolError(envelope.ErrInvalidArgument, "server_name is required", nil)
	}

	host := s
	port := uint16(3306)

	if idx := strings.IndexByte(s, ':'); idx >= 0 {
		hostPart := s[:idx]
		portPart := s[idx+1:]
		if strings.ContainsRune(portPart, ':') {
			return "", 0, envelope.NewToolError(envelope.ErrInvalidArgument, "server_name contains multiple colons", nil)
		}
		if portPart == "" {
			return "", 0, envelope.NewToolError(envelope.ErrInvalidArgument, "server_name port cannot be empty after ':'", nil)
		}
		p, err := strconv.Atoi(portPart)
		if err != nil || p < 1 || p > 65535 {
			return "", 0, envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("invalid port %q: must be 1-65535", portPart), err)
		}
		host = hostPart
		port = uint16(p)
	}

	host = strings.TrimSuffix(host, ".")
	if !hostRegex.MatchString(host) {
		return "", 0, envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("invalid server_name host %q", host), nil)
	}
	return host, port, nil
}

// ValidateEndpoint validates a host:port string stored in mariadb_deployments.ro_endpoint (§2.3).
func ValidateEndpoint(endpoint string) (string, uint16, error) {
	idx := strings.IndexByte(endpoint, ':')
	if idx <= 0 || idx == len(endpoint)-1 {
		return "", 0, fmt.Errorf("endpoint %q must be host:port", endpoint)
	}
	host := endpoint[:idx]
	portStr := endpoint[idx+1:]
	if strings.ContainsRune(portStr, ':') || len(portStr) > 5 {
		return "", 0, fmt.Errorf("endpoint %q has invalid port", endpoint)
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return "", 0, fmt.Errorf("endpoint %q port must be numeric", endpoint)
		}
	}
	if !hostRegex.MatchString(host) {
		return "", 0, fmt.Errorf("endpoint %q has invalid host", endpoint)
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p < 1 || p > 65535 {
		return "", 0, fmt.Errorf("endpoint %q port out of range 1-65535", endpoint)
	}
	return host, uint16(p), nil
}

// ValidateIdentifier validates a MariaDB schema or table identifier (§4.2).
func ValidateIdentifier(ident string) error {
	if !identRegex.MatchString(ident) {
		return envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("invalid identifier %q: must match ^[A-Za-z0-9_$-]{1,64}$", ident), nil)
	}
	return nil
}

// QuoteIdent validates and backtick-quotes a MariaDB identifier.
func QuoteIdent(ident string) (string, error) {
	if err := ValidateIdentifier(ident); err != nil {
		return "", err
	}
	return "`" + ident + "`", nil
}

// IsSystemSchema reports whether db is a MariaDB internal/system schema.
func IsSystemSchema(db string) bool {
	switch strings.ToLower(db) {
	case "mysql", "information_schema", "performance_schema", "sys":
		return true
	default:
		return false
	}
}

// CompileRE2 compiles a regular expression using Go's linear-time RE2 engine (§4.2).
func CompileRE2(pattern string) (*regexp.Regexp, error) {
	if pattern == "" {
		return nil, nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, envelope.NewToolError(envelope.ErrInvalidArgument, fmt.Sprintf("invalid regex pattern: %v", err), err)
	}
	return re, nil
}
