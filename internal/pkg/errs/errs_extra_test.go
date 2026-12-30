package errs

import (
	"errors"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
)

func TestConstructors(t *testing.T) {
	tests := []struct {
		name   string
		err    *Error
		code   int
		reason string
	}{
		{"new", New(418, "TEAPOT", "short and stout"), 418, "TEAPOT"},
		{"newf", Newf(422, "UNPROCESSABLE", "bad %s", "input"), 422, "UNPROCESSABLE"},
		{"bad_request", BadRequest("BAD_REQUEST", "bad request"), 400, "BAD_REQUEST"},
		{"unauthorized", Unauthorized("UNAUTHORIZED", "unauthorized"), 401, "UNAUTHORIZED"},
		{"forbidden", Forbidden("FORBIDDEN", "forbidden"), 403, "FORBIDDEN"},
		{"not_found", NotFound("NOT_FOUND", "not found"), 404, "NOT_FOUND"},
		{"conflict", Conflict("CONFLICT", "conflict"), 409, "CONFLICT"},
		{"too_many_requests", TooManyRequests("TOO_MANY_REQUESTS", "slow down"), 429, "TOO_MANY_REQUESTS"},
		{"internal_server", InternalServer("INTERNAL", "internal"), 500, "INTERNAL"},
		{"service_unavailable", ServiceUnavailable("UNAVAILABLE", "unavailable"), 503, "UNAVAILABLE"},
		{"gateway_timeout", GatewayTimeout("TIMEOUT", "timeout"), 504, "TIMEOUT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.err.Code() != tt.code {
				t.Fatalf("Code() = %d, want %d", tt.err.Code(), tt.code)
			}
			if tt.err.Reason() != tt.reason {
				t.Fatalf("Reason() = %q, want %q", tt.err.Reason(), tt.reason)
			}
			if tt.err.Message() == "" {
				t.Fatal("Message() is empty")
			}
			if kratoserrors.Code(tt.err) != tt.code || kratoserrors.Reason(tt.err) != tt.reason {
				t.Fatalf("kratos status mismatch: code=%d reason=%q", kratoserrors.Code(tt.err), kratoserrors.Reason(tt.err))
			}
		})
	}
}

func TestWrapf(t *testing.T) {
	base := Conflict("TODO_CONFLICT", "todo conflict")
	err := Wrapf(base, "TODO_WRITE_FAILED", "write %s failed", "todo")
	if err.Code() != 409 {
		t.Fatalf("code = %d, want 409", err.Code())
	}
	if err.Reason() != "TODO_WRITE_FAILED" || err.Message() != "write todo failed" {
		t.Fatalf("unexpected status: reason=%q message=%q", err.Reason(), err.Message())
	}
	if !errors.Is(err, base) {
		t.Fatal("Wrapf() lost the original cause")
	}
}

func TestWithCauseAndMetadata(t *testing.T) {
	cause := errors.New("database down")
	base := ServiceUnavailable("UNAVAILABLE", "service unavailable")
	err := base.WithCause(cause).WithMetadata(map[string]string{"retry_after": "30"})

	if err.Code() != 503 || err.Reason() != "UNAVAILABLE" {
		t.Fatalf("status changed: code=%d reason=%q", err.Code(), err.Reason())
	}
	if !errors.Is(err, cause) {
		t.Fatal("WithCause() lost the cause")
	}
	if got := kratoserrors.FromError(err).Metadata["retry_after"]; got != "30" {
		t.Fatalf("metadata retry_after = %q, want 30", got)
	}
	merged := err.WithMetadata(map[string]string{"trace": "abc"})
	md := kratoserrors.FromError(merged).Metadata
	if md["retry_after"] != "30" || md["trace"] != "abc" {
		t.Fatalf("merged metadata = %v, want retry_after=30 and trace=abc", md)
	}
}

func TestErrorMethods(t *testing.T) {
	err := NotFound("TODO_NOT_FOUND", "todo not found")
	if got := err.Unwrap(); got == nil {
		t.Fatal("Unwrap() = nil")
	}
	if got, want := err.Error(), err.err.Error(); got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
	if !errors.Is(err, NotFound("TODO_NOT_FOUND", "other message")) {
		t.Fatal("Is() should match errors with the same code and reason")
	}
	if errors.Is(err, BadRequest("TODO_NOT_FOUND", "todo not found")) {
		t.Fatal("Is() matched a different code")
	}
	if errors.Is(err, errors.New("TODO_NOT_FOUND")) {
		t.Fatal("Is() matched an unrelated error")
	}

	var nilErr *Error
	if nilErr.Error() != "<nil>" {
		t.Fatalf("nil Error() = %q", nilErr.Error())
	}
	if nilErr.Unwrap() != nil || nilErr.Is(errors.New("x")) {
		t.Fatal("nil error methods returned unexpected values")
	}
	if nilErr.WithCause(errors.New("x")) != nil || nilErr.WithMetadata(nil) != nil {
		t.Fatal("nil error With methods must return nil")
	}
}

func TestGRPCStatus(t *testing.T) {
	err := NotFound("TODO_NOT_FOUND", "todo not found")
	st := err.GRPCStatus()
	if st.Code() != codes.NotFound {
		t.Fatalf("gRPC code = %v, want NotFound", st.Code())
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetReason() == "TODO_NOT_FOUND" {
			return
		}
	}
	t.Fatalf("gRPC details = %v, want reason TODO_NOT_FOUND", st.Details())
}

func TestNormalizeKratosError(t *testing.T) {
	kratosErr := kratoserrors.Forbidden("FORBIDDEN", "forbidden")
	got := Normalize(kratosErr)
	if got.Code() != 403 || got.Reason() != "FORBIDDEN" {
		t.Fatalf("Normalize() = %+v", got)
	}
	if !errors.Is(got, kratosErr) {
		t.Fatal("Normalize() lost the Kratos error")
	}
}
