package envelope

import (
	"errors"
	"testing"
)

func TestToolErrorAndHelpers(t *testing.T) {
	cause := errors.New("underlying")
	te := NewToolError(ErrCMDBUnavailable, "cmdb down", cause)
	if !te.Retryable {
		t.Fatalf("expected CMDB_UNAVAILABLE to be retryable")
	}
	if te.Error() != "CMDB_UNAVAILABLE: cmdb down" {
		t.Fatalf("unexpected Error(): %q", te.Error())
	}
	if !errors.Is(te, cause) || te.Unwrap() != cause {
		t.Fatalf("expected Unwrap to return cause")
	}

	noMsg := NewToolError(ErrInternalError, "", nil)
	if noMsg.Retryable || noMsg.Error() != ErrInternalError {
		t.Fatalf("unexpected noMsg ToolError: retryable=%v err=%q", noMsg.Retryable, noMsg.Error())
	}

	if StatusForErrorCode(ErrGuardrailBlocked) != StatusBlocked {
		t.Fatalf("expected blocked status for GUARDRAIL_BLOCKED")
	}
	if StatusForErrorCode(ErrInvalidArgument) != StatusError {
		t.Fatalf("expected error status for INVALID_ARGUMENT")
	}

	for _, retryCode := range []string{ErrCMDBUnavailable, ErrServerBusy, ErrConnectionTimeout} {
		if !IsRetryableCode(retryCode) {
			t.Fatalf("expected %s retryable", retryCode)
		}
	}
	if IsRetryableCode(ErrAuthFailed) {
		t.Fatalf("expected AUTH_FAILED not retryable")
	}

	if id := NewInvocationID(); id == "" {
		t.Fatalf("expected non-empty invocation ID")
	}
	p := new("hello")
	if p == nil || *p != "hello" {
		t.Fatalf("unexpected StringPtr: %v", p)
	}
}
