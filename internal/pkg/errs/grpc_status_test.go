package errs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type okStatusError struct{}

func (okStatusError) Error() string { return "not really an error" }

func (okStatusError) GRPCStatus() *status.Status {
	return status.New(codes.OK, "secret internal detail")
}

func TestNormalizeGRPCStatusErrors(t *testing.T) {
	// Plain NotFound/Canceled status errors keep their HTTP mapping.
	notFound := status.Error(codes.NotFound, "unknown service")
	got := Normalize(notFound)
	if got.Code() != 404 || got.Reason() != "NOT_FOUND" || got.Message() != "unknown service" {
		t.Fatalf("Normalize(NotFound) = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}
	if !errors.Is(got, notFound) {
		t.Fatal("Normalize(NotFound) lost cause")
	}
	canceled := status.Error(codes.Canceled, "stream has ended")
	got = Normalize(canceled)
	if got.Code() != 499 || got.Reason() != "CANCELED" || got.Message() != "stream has ended" {
		t.Fatalf("Normalize(Canceled) = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}

	// ErrorInfo details preserve Reason and metadata.
	detailed, err := status.New(codes.InvalidArgument, "bad input").WithDetails(
		&errdetails.DebugInfo{Detail: "ignored"},
		&errdetails.ErrorInfo{Reason: "BAD_INPUT", Metadata: map[string]string{"field": "title"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	detailedErr := detailed.Err()
	got = Normalize(detailedErr)
	if got.Code() != 400 || got.Reason() != "BAD_INPUT" || got.Message() != "bad input" {
		t.Fatalf("Normalize(detailed) = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}
	if md := kratoserrors.FromError(got).Metadata; md["field"] != "title" {
		t.Fatalf("Normalize(detailed) metadata = %v", md)
	}
	if !errors.Is(got, detailedErr) {
		t.Fatal("Normalize(detailed) lost cause")
	}

	// ErrorInfo without reason still preserves metadata and falls back to code name.
	metaOnly, err := status.New(codes.InvalidArgument, "meta only").WithDetails(
		&errdetails.ErrorInfo{Metadata: map[string]string{"k": "v"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	got = Normalize(metaOnly.Err())
	if got.Code() != 400 || got.Reason() != "INVALID_ARGUMENT" || got.Message() != "meta only" {
		t.Fatalf("Normalize(meta only) = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}
	if md := kratoserrors.FromError(got).Metadata; md["k"] != "v" {
		t.Fatalf("Normalize(meta only) metadata = %v", md)
	}

	// >=500 hides internal messages while preserving the canonical reason.
	internalErr := status.Error(codes.Internal, "db password leaked")
	got = Normalize(internalErr)
	if got.Code() != 500 || got.Reason() != "INTERNAL" || got.Message() != UnknownMessage {
		t.Fatalf("Normalize(Internal) = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}
	if strings.Contains(got.Message(), "password") {
		t.Fatalf("Normalize(Internal) leaked message: %q", got.Message())
	}
	unavailable, err := status.New(codes.Unavailable, "redis secret").WithDetails(
		&errdetails.ErrorInfo{Reason: "REDIS_DOWN"},
	)
	if err != nil {
		t.Fatal(err)
	}
	got = Normalize(unavailable.Err())
	if got.Code() != 503 || got.Reason() != "REDIS_DOWN" || got.Message() != UnknownMessage {
		t.Fatalf("Normalize(Unavailable) = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}
	if strings.Contains(got.Message(), "redis secret") {
		t.Fatalf("Normalize(Unavailable) leaked message: %q", got.Message())
	}

	// Wrapped gRPC status errors keep their mapped code.
	wrapped := fmt.Errorf("outer context: %w", status.Error(codes.NotFound, "missing"))
	got = Normalize(wrapped)
	if got.Code() != 404 || got.Reason() != "NOT_FOUND" {
		t.Fatalf("Normalize(wrapped) = code=%d reason=%q", got.Code(), got.Reason())
	}

	// A non-error status (codes.OK) is normalized to a hidden internal error.
	got = Normalize(okStatusError{})
	if got.Code() != 500 || got.Reason() != UnknownReason || got.Message() != UnknownMessage {
		t.Fatalf("Normalize(OK status) = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}

	// Server middleware uses Normalize so gRPC status is not collapsed to 500.
	_, mwErr := Server()(func(context.Context, any) (any, error) {
		return nil, status.Error(codes.NotFound, "unknown service")
	})(context.Background(), nil)
	if mwErr == nil || Normalize(mwErr).Code() != 404 {
		t.Fatalf("Server middleware gRPC status = %v", mwErr)
	}
}

func TestNormalizePreservesGRPCCodesAndContext(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		httpCode int
		reason   string
		message  string
		grpcCode codes.Code
	}{
		{
			name:     "already exists",
			err:      status.Error(codes.AlreadyExists, "duplicate"),
			httpCode: 409,
			reason:   "ALREADY_EXISTS",
			message:  "duplicate",
			grpcCode: codes.AlreadyExists,
		},
		{
			name:     "out of range",
			err:      status.Error(codes.OutOfRange, "too far"),
			httpCode: 400,
			reason:   "OUT_OF_RANGE",
			message:  "too far",
			grpcCode: codes.OutOfRange,
		},
		{
			name:     "data loss",
			err:      status.Error(codes.DataLoss, "lost secret"),
			httpCode: 500,
			reason:   "DATA_LOSS",
			message:  UnknownMessage,
			grpcCode: codes.DataLoss,
		},
		{
			name:     "context canceled",
			err:      context.Canceled,
			httpCode: 499,
			reason:   "CANCELED",
			message:  "context canceled",
			grpcCode: codes.Canceled,
		},
		{
			name:     "wrapped context canceled",
			err:      fmt.Errorf("outer: %w", context.Canceled),
			httpCode: 499,
			reason:   "CANCELED",
			message:  "outer: context canceled",
			grpcCode: codes.Canceled,
		},
		{
			name:     "context deadline",
			err:      context.DeadlineExceeded,
			httpCode: 504,
			reason:   "DEADLINE_EXCEEDED",
			message:  UnknownMessage,
			grpcCode: codes.DeadlineExceeded,
		},
		{
			name:     "unavailable without details",
			err:      status.Error(codes.Unavailable, "redis secret"),
			httpCode: 503,
			reason:   "UNAVAILABLE",
			message:  UnknownMessage,
			grpcCode: codes.Unavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Normalize(tc.err)
			if got.Code() != tc.httpCode || got.Reason() != tc.reason || got.Message() != tc.message {
				t.Fatalf("Normalize() = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
			}
			st := got.GRPCStatus()
			if st.Code() != tc.grpcCode {
				t.Fatalf("GRPCStatus().Code() = %v, want %v", st.Code(), tc.grpcCode)
			}
			if tc.httpCode >= 500 && strings.Contains(got.Message(), "secret") {
				t.Fatalf("message leaked internal detail: %q", got.Message())
			}
			// Normalizing an already normalized error as well as WithCause /
			// WithMetadata must keep the original gRPC code.
			for _, variant := range []*Error{
				Normalize(got),
				got.WithCause(errors.New("cause")),
				got.WithMetadata(map[string]string{"k": "v"}),
			} {
				if variant.GRPCStatus().Code() != tc.grpcCode {
					t.Fatalf("variant GRPCStatus().Code() = %v, want %v", variant.GRPCStatus().Code(), tc.grpcCode)
				}
			}
		})
	}
	// ErrorInfo reason and metadata survive the GRPCStatus override.
	detailed, err := status.New(codes.AlreadyExists, "dup").WithDetails(
		&errdetails.ErrorInfo{Reason: "TODO_EXISTS", Metadata: map[string]string{"id": "7"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	got := Normalize(detailed.Err())
	if got.Reason() != "TODO_EXISTS" || got.GRPCStatus().Code() != codes.AlreadyExists {
		t.Fatalf("detailed err = code=%d reason=%q grpc=%v", got.Code(), got.Reason(), got.GRPCStatus().Code())
	}
	found := false
	for _, detail := range got.GRPCStatus().Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetReason() == "TODO_EXISTS" && info.GetMetadata()["id"] == "7" {
			found = true
		}
	}
	if !found {
		t.Fatalf("GRPCStatus details lost: %v", got.GRPCStatus().Details())
	}
}
