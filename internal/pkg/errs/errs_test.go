package errs

import (
	"context"
	"errors"
	"io"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
)

func TestConstructorsCarryStatus(t *testing.T) {
	err := NotFound("TODO_NOT_FOUND", "todo not found")
	if err.Code() != 404 || err.Reason() != "TODO_NOT_FOUND" || err.Message() != "todo not found" {
		t.Fatalf("unexpected status: code=%d reason=%q message=%q", err.Code(), err.Reason(), err.Message())
	}
	if !kratoserrors.IsNotFound(err) {
		t.Fatal("kratoserrors.IsNotFound() = false, want true")
	}
	if kratoserrors.Code(err) != 404 || kratoserrors.Reason(err) != "TODO_NOT_FOUND" {
		t.Fatalf("kratos status mismatch: code=%d reason=%q", kratoserrors.Code(err), kratoserrors.Reason(err))
	}
}

func TestWrapKeepsCodeAndCause(t *testing.T) {
	base := NotFound("TODO_NOT_FOUND", "todo not found")
	err := Wrap(base, "TODO_LOAD_FAILED", "failed to load todo")
	if err.Code() != 404 {
		t.Fatalf("code = %d, want 404", err.Code())
	}
	if err.Reason() != "TODO_LOAD_FAILED" || err.Message() != "failed to load todo" {
		t.Fatalf("unexpected status: reason=%q message=%q", err.Reason(), err.Message())
	}
	if !errors.Is(err, base) {
		t.Fatal("errors.Is(err, base) = false, want true")
	}
	if got := kratoserrors.FromError(err); got.Code != 404 || got.Reason != "TODO_LOAD_FAILED" {
		t.Fatalf("FromError() = %+v", got)
	}
}

func TestWrapUnknownCauseIsInternal(t *testing.T) {
	cause := io.ErrUnexpectedEOF
	err := Wrap(cause, "READ_FAILED", "failed to read input")
	if err.Code() != 500 {
		t.Fatalf("code = %d, want 500", err.Code())
	}
	if !errors.Is(err, cause) {
		t.Fatal("errors.Is(err, cause) = false, want true")
	}
	if err.Message() == cause.Error() {
		t.Fatal("wrap leaked the raw cause as the client message")
	}
}

func TestNormalizeHidesUnknownError(t *testing.T) {
	cause := errors.New("mysql: connection refused")
	err := Normalize(cause)
	if err.Code() != kratoserrors.UnknownCode {
		t.Fatalf("code = %d, want %d", err.Code(), kratoserrors.UnknownCode)
	}
	if err.Reason() != UnknownReason || err.Message() != UnknownMessage {
		t.Fatalf("unexpected status: reason=%q message=%q", err.Reason(), err.Message())
	}
	if !errors.Is(err, cause) {
		t.Fatal("normalized error lost its cause")
	}

	if got := Normalize(NotFound("TODO_NOT_FOUND", "todo not found")); got.Reason() != "TODO_NOT_FOUND" {
		t.Fatalf("Normalize() changed known error: %+v", got)
	}
	if Normalize(nil) != nil {
		t.Fatal("Normalize(nil) != nil")
	}
}

func TestServerMiddlewareNormalizesErrors(t *testing.T) {
	mw := Server()
	h := mw(func(context.Context, any) (any, error) {
		return nil, errors.New("boom")
	})
	_, err := h(context.Background(), nil)
	appErr := Normalize(err)
	if appErr.Code() != 500 || appErr.Reason() != UnknownReason {
		t.Fatalf("middleware returned %+v, want normalized internal error", appErr)
	}
}
