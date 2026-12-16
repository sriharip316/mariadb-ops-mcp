package envelope

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// Status values for the standard JSON envelope (§6.1).
const (
	StatusOK      = "ok"
	StatusError   = "error"
	StatusBlocked = "blocked"
)

// Standard error codes (§6.2).
const (
	ErrInvalidArgument    = "INVALID_ARGUMENT"
	ErrServerNotFound     = "SERVER_NOT_FOUND"
	ErrToolNotApplicable  = "TOOL_NOT_APPLICABLE"
	ErrCMDBUnavailable    = "CMDB_UNAVAILABLE"
	ErrCMDBDataError      = "CMDB_DATA_ERROR"
	ErrConnectionTimeout  = "CONNECTION_TIMEOUT"
	ErrAuthFailed         = "AUTH_FAILED"
	ErrAuthForbidden      = "AUTH_FORBIDDEN"
	ErrCommandTimeout     = "COMMAND_TIMEOUT"
	ErrGuardrailBlocked   = "GUARDRAIL_BLOCKED"
	ErrServerBusy         = "SERVER_BUSY"
	ErrUnsupportedVersion = "UNSUPPORTED_VERSION"
	ErrMariaDBError       = "MARIADB_ERROR"
	ErrInternalError      = "INTERNAL_ERROR"
)

// Envelope is the canonical response structure returned by every MCP tool (§6.1).
type Envelope struct {
	Status   string     `json:"status"`
	Meta     Meta       `json:"meta"`
	Data     any        `json:"data,omitempty"`
	Error    *ErrorInfo `json:"error,omitempty"`
	Warnings []string   `json:"warnings"`
}

// Meta carries invocation metadata for observability and correlation (§6.1).
type Meta struct {
	InvocationID   string   `json:"invocation_id"`
	ToolName       string   `json:"tool_name"`
	ServerName     string   `json:"server_name"`
	FQDN           string   `json:"fqdn,omitempty"`
	Port           uint16   `json:"port,omitempty"`
	DeploymentName string   `json:"deployment_name,omitempty"`
	ResolvedRole   *string  `json:"resolved_role"`
	EnvTier        string   `json:"env_tier,omitempty"`
	ExecutedAt     string   `json:"executed_at"`
	DurationMS     int64    `json:"duration_ms"`
	Truncated      bool     `json:"truncated"`
	Omitted        []string `json:"omitted,omitempty"`
}

// ErrorInfo carries structured error details when status != "ok".
type ErrorInfo struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// ToolError is a domain or driver error mapped to a standard error code.
type ToolError struct {
	Code      string
	Message   string
	Retryable bool
	Cause     error
}

func (e *ToolError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s: %s", e.Code, e.Message)
	}
	return e.Code
}

func (e *ToolError) Unwrap() error {
	return e.Cause
}

// NewToolError creates a ToolError with retryability derived from standard code semantics (§6.2).
func NewToolError(code, msg string, cause error) *ToolError {
	return &ToolError{
		Code:      code,
		Message:   msg,
		Retryable: IsRetryableCode(code),
		Cause:     cause,
	}
}

// StatusForErrorCode maps an error code to envelope status ("blocked" vs "error").
func StatusForErrorCode(code string) string {
	if code == ErrGuardrailBlocked {
		return StatusBlocked
	}
	return StatusError
}

// IsRetryableCode reports whether an agent may retry after a short delay (§6.2).
func IsRetryableCode(code string) bool {
	switch code {
	case ErrCMDBUnavailable, ErrServerBusy, ErrConnectionTimeout:
		return true
	default:
		return false
	}
}

// NewInvocationID generates a UUIDv7 string for invocation correlation (§6.3).
func NewInvocationID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

// NewMeta initializes Meta with a timestamp and invocation ID.
func NewMeta(invocationID, toolName, serverName string, now time.Time) Meta {
	return Meta{
		InvocationID: invocationID,
		ToolName:     toolName,
		ServerName:   serverName,
		ExecutedAt:   now.UTC().Format(time.RFC3339),
	}
}

// StringPtr returns a pointer to s.
//
//go:fix inline
func StringPtr(s string) *string {
	return new(s)
}
