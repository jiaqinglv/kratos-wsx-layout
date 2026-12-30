package errs

import (
	"errors"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"google.golang.org/grpc/codes"
)

func TestCodeNormalization(t *testing.T) {
	for _, code := range []int{0, -1} {
		err := New(code, "BAD_CODE", "bad code")
		if err.Code() != kratoserrors.UnknownCode {
			t.Fatalf("New(%d).Code() = %d", code, err.Code())
		}
		if got := kratoserrors.Code(err); got != kratoserrors.UnknownCode {
			t.Fatalf("New(%d) kratos code = %d", code, got)
		}
	}
	if Newf(0, "R", "m %d", 1).Code() != 500 {
		t.Fatal("Newf(0) not normalized")
	}
	// raw kratos error with code <= 0 is normalized with metadata and cause preserved
	cause := errors.New("root cause")
	raw := kratoserrors.New(0, "RAW", "raw message").
		WithMetadata(map[string]string{"k": "v"}).
		WithCause(cause)
	got := Normalize(raw)
	if got.Code() != 500 || got.Reason() != "RAW" || got.Message() != "raw message" {
		t.Fatalf("Normalize(code 0) = %+v", got)
	}
	if md := kratoserrors.FromError(got).Metadata; md["k"] != "v" {
		t.Fatalf("Normalize(code 0) metadata = %v", md)
	}
	if !errors.Is(got, cause) {
		t.Fatal("Normalize(code 0) lost cause")
	}
	if !errors.Is(got, raw) {
		t.Fatal("Normalize(code 0) lost original kratos error")
	}
	// app Error wrapping code 0 kratos error
	appZero := &Error{err: kratoserrors.New(0, "Z", "z")}
	got = Normalize(appZero)
	if got.Code() != 500 || got.Reason() != "Z" {
		t.Fatalf("Normalize(app code 0) = %+v", got)
	}
	// nil typed app error and zero-value app error
	var nilApp *Error
	if got := Normalize(nilApp); got.Code() != 500 || got.Reason() != UnknownReason {
		t.Fatalf("Normalize(typed nil) = %+v", got)
	}
	if got := Normalize(&Error{}); got.Code() != 500 || got.Message() != UnknownMessage {
		t.Fatalf("Normalize(zero value) = %+v", got)
	}
	// direct nil internal helper
	if fixed := normalizeKratosError(nil); fixed.Code != 500 {
		t.Fatalf("normalizeKratosError(nil) = %+v", fixed)
	}
	// kratos error with no metadata and code <= 0
	noMeta := Normalize(kratoserrors.New(0, "R", "m"))
	if noMeta.Code() != 500 || len(kratoserrors.FromError(noMeta).Metadata) != 0 {
		t.Fatalf("Normalize(no metadata) = %+v", noMeta)
	}
	// Wrap kratos error with code 0 falls back to internal
	wrapped := Wrap(kratoserrors.New(0, "R", "m"), "W", "wrapped")
	if wrapped.Code() != 500 {
		t.Fatalf("Wrap(code 0) = %d", wrapped.Code())
	}
}

func TestNilAndZeroValueReceiver(t *testing.T) {
	var nilErr *Error
	if nilErr.Code() != 500 || nilErr.Reason() != UnknownReason || nilErr.Message() != UnknownMessage {
		t.Fatalf("nil receiver = %d %q %q", nilErr.Code(), nilErr.Reason(), nilErr.Message())
	}
	if st := nilErr.GRPCStatus(); st.Code() != codes.Internal {
		t.Fatalf("nil GRPCStatus = %v", st.Code())
	}
	zero := &Error{}
	if zero.Code() != 500 || zero.Reason() != UnknownReason || zero.Message() != UnknownMessage {
		t.Fatalf("zero receiver = %d %q %q", zero.Code(), zero.Reason(), zero.Message())
	}
	if zero.Unwrap() != nil || !zero.Is(nil) || zero.Error() != "<nil>" {
		t.Fatal("zero receiver basic methods unexpected")
	}
	if st := zero.GRPCStatus(); st.Code() != codes.Internal {
		t.Fatalf("zero GRPCStatus = %v", st.Code())
	}
	withCause := zero.WithCause(errors.New("x"))
	if withCause == nil || withCause.Code() != 500 || !errors.Is(withCause, withCause) {
		t.Fatalf("zero WithCause = %+v", withCause)
	}
	withMeta := zero.WithMetadata(map[string]string{"k": "v"})
	if withMeta == nil || kratoserrors.FromError(withMeta).Metadata["k"] != "v" {
		t.Fatalf("zero WithMetadata = %+v", withMeta)
	}
	// Error wrapping a kratos error with code 0 still reports 500 via Code()
	zeroCode := &Error{err: kratoserrors.New(0, "R", "m")}
	if zeroCode.Code() != 500 || zeroCode.Reason() != "R" || zeroCode.Message() != "m" {
		t.Fatalf("zero-code receiver = %d %q %q", zeroCode.Code(), zeroCode.Reason(), zeroCode.Message())
	}
}
