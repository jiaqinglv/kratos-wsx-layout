package errs

import (
	"context"
	"errors"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestErrorsIsBoundaries 固化 errors.Is 的匹配边界：
// Kratos 的 Error.Is 只比较 Code 与 Reason；Message、Metadata、cause 不参与
// “自身同类”匹配，但 cause 链可用于匹配底层原始错误。
func TestErrorsIsBoundaries(t *testing.T) {
	base := New(404, "TODO_NOT_FOUND", "todo not found")
	sameCodeReason := New(404, "TODO_NOT_FOUND", "another message")
	if !errors.Is(base, sameCodeReason) || !errors.Is(sameCodeReason, base) {
		t.Fatal("same code+reason errors should match regardless of message")
	}

	// Message/Metadata do not affect identity.
	withMetadata := base.WithMetadata(map[string]string{"k": "v"})
	if !errors.Is(base, withMetadata) {
		t.Fatal("metadata changed errors.Is identity")
	}

	if errors.Is(base, New(404, "OTHER_REASON", "todo not found")) {
		t.Fatal("same code with different reason matched")
	}
	if errors.Is(base, New(400, "TODO_NOT_FOUND", "todo not found")) {
		t.Fatal("same reason with different code matched")
	}

	// A Kratos error target with the same code+reason also matches.
	kratosTarget := kratoserrors.New(404, "TODO_NOT_FOUND", "ignored")
	if !errors.Is(base, kratosTarget) {
		t.Fatal("Kratos target with same code+reason did not match")
	}
	if errors.Is(base, kratoserrors.New(404, "TODO_INVALID_ARGUMENT", "ignored")) {
		t.Fatal("Kratos target with different reason matched")
	}

	// Cause chain remains matchable, including errors.Join.
	driverErrA := errors.New("driver A")
	driverErrB := errors.New("driver B")
	wrapped := base.WithCause(driverErrA)
	if !errors.Is(wrapped, driverErrA) {
		t.Fatal("cause chain did not match driver error")
	}
	if !errors.Is(wrapped, base) {
		t.Fatal("wrapped error lost its own identity")
	}
	joined := base.WithCause(errors.Join(driverErrA, driverErrB))
	if !errors.Is(joined, driverErrB) {
		t.Fatal("errors.Join cause chain did not match")
	}

	// Normalized gRPC status: ErrorInfo reason maps to the business identity.
	detailed, err := status.New(codes.NotFound, "missing todo").
		WithDetails(&errdetails.ErrorInfo{Reason: "TODO_NOT_FOUND"})
	if err != nil {
		t.Fatal(err)
	}
	normalized := Normalize(detailed.Err())
	if !errors.Is(normalized, base) {
		t.Fatal("normalized gRPC status did not match same code+reason")
	}
	// The original gRPC status remains in the cause chain.
	if !errors.Is(normalized, detailed.Err()) {
		t.Fatal("normalized gRPC status lost original cause")
	}

	// Context errors normalized by code mapping remain matchable via cause.
	canceled := Normalize(context.Canceled)
	if !errors.Is(canceled, context.Canceled) {
		t.Fatal("normalized context.Canceled lost cause")
	}

	// nil semantics follow the standard library.
	if errors.Is(nil, nil) != true {
		t.Fatal("errors.Is(nil, nil) != true")
	}
	if errors.Is(base, nil) {
		t.Fatal("errors.Is(non-nil, nil) = true")
	}
	var nilErr *Error
	if errors.Is(nilErr, nil) {
		t.Fatal("errors.Is(typed nil, nil) = true")
	}
}

func TestWithMessagePreservesIdentity(t *testing.T) {
	cause := errors.New("root cause")
	original := New(503, "SERVICE_UNAVAILABLE", "default message").
		WithCause(cause).
		WithMetadata(map[string]string{"retry_after": "5"})
	localized := original.WithMessage("服务暂不可用")
	if localized.Code() != 503 || localized.Reason() != "SERVICE_UNAVAILABLE" || localized.Message() != "服务暂不可用" {
		t.Fatalf("WithMessage() = %+v", localized)
	}
	if !errors.Is(localized, original) || !errors.Is(localized, cause) {
		t.Fatal("WithMessage() lost matching identity/cause")
	}
	if md := kratoserrors.FromError(localized).Metadata["retry_after"]; md != "5" {
		t.Fatalf("WithMessage() metadata = %q", md)
	}
	grpcOriginal := &Error{err: kratoserrors.New(409, "ALREADY_EXISTS", "exists"), grpcCode: codes.AlreadyExists}
	grpcLocalized := grpcOriginal.WithMessage("已存在")
	if st := grpcLocalized.GRPCStatus(); st.Code() != codes.AlreadyExists || st.Message() != "已存在" {
		t.Fatalf("WithMessage() gRPC = %v %q", st.Code(), st.Message())
	}
	var nilErr *Error
	if got := nilErr.WithMessage("ignored"); got != nil {
		t.Fatal("nil WithMessage() != nil")
	}
	if got := (&Error{}).WithMessage("ignored"); got == nil || got.Code() != 500 {
		t.Fatal("zero WithMessage() unexpected")
	}
}
