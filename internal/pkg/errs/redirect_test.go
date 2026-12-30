package errs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"kratos-wsx-layout/internal/pkg/redirect"
	"github.com/go-kratos/kratos/v3/transport"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type testRedirect struct {
	location string
	code     int
}

func (e testRedirect) Error() string           { return "redirect" }
func (e testRedirect) Redirect() (string, int) { return e.location, e.code }

func TestIsRedirect(t *testing.T) {
	if IsRedirect(nil) {
		t.Fatal("IsRedirect(nil) = true")
	}
	if IsRedirect(errors.New("plain")) {
		t.Fatal("IsRedirect(plain) = true")
	}
	rd := testRedirect{location: "/v2", code: 308}
	if !IsRedirect(rd) {
		t.Fatal("IsRedirect(direct) = false")
	}
	if !IsRedirect(fmt.Errorf("wrapped: %w", rd)) {
		t.Fatal("IsRedirect(wrapped) = false")
	}
}

func TestServerPreservesRedirect(t *testing.T) {
	rd := testRedirect{location: "/v2/todos", code: 307}
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"direct", rd},
		{"wrapped", fmt.Errorf("wrapped: %w", rd)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Server()(func(context.Context, any) (any, error) {
				return nil, tc.err
			})(context.Background(), nil)
			if !errors.Is(err, rd) {
				t.Fatalf("Server() error = %v, want redirect preserved", err)
			}
			var got testRedirect
			if !errors.As(err, &got) || got.location != "/v2/todos" || got.code != 307 {
				t.Fatalf("Server() redirect = %+v", got)
			}
		})
	}
}

func TestIsRedirectRejectsTypedNilAndInvalidTuple(t *testing.T) {
	var typedNil *redirect.Error
	if IsRedirect(typedNil) {
		t.Fatal("IsRedirect(typed nil *redirect.Error) = true")
	}
	if IsRedirect(testRedirect{location: "", code: 307}) {
		t.Fatal("IsRedirect(empty location) = true")
	}
	if IsRedirect(testRedirect{location: "/v2\r\nX: y", code: 307}) {
		t.Fatal("IsRedirect(control location) = true")
	}
	if IsRedirect(testRedirect{location: "/v2", code: 200}) {
		t.Fatal("IsRedirect(invalid status) = true")
	}
	if !IsRedirect(redirect.TemporaryRedirect("/v2")) {
		t.Fatal("IsRedirect(real redirect) = false")
	}
}

type testTransport struct {
	kind transport.Kind
}

func (testTransport) Endpoint() string                { return "" }
func (testTransport) Operation() string               { return "" }
func (testTransport) RequestHeader() transport.Header { return nil }
func (testTransport) ReplyHeader() transport.Header   { return nil }
func (t testTransport) Kind() transport.Kind          { return t.kind }

func TestServerRedirectTransport(t *testing.T) {
	rd := redirect.TemporaryRedirect("/v2/todos")
	httpCtx := transport.NewServerContext(context.Background(), testTransport{kind: transport.KindHTTP})
	_, err := Server()(func(context.Context, any) (any, error) {
		return nil, rd
	})(httpCtx, nil)
	if err != rd {
		t.Fatalf("Server() HTTP error = %v, want original redirect", err)
	}

	grpcCtx := transport.NewServerContext(context.Background(), testTransport{kind: transport.KindGRPC})
	for _, input := range []error{rd, fmt.Errorf("wrapped: %w", rd)} {
		_, err := Server()(func(context.Context, any) (any, error) {
			return nil, input
		})(grpcCtx, nil)
		var appErr *Error
		if !errors.As(err, &appErr) {
			t.Fatalf("Server() gRPC error type = %T, want *errs.Error", err)
		}
		if appErr.Code() != 501 || appErr.Reason() != RedirectUnsupportedReason {
			t.Fatalf("Server() gRPC error = code=%d reason=%q", appErr.Code(), appErr.Reason())
		}
		if strings.Contains(appErr.Message(), "/v2/todos") {
			t.Fatalf("Server() gRPC message leaked location: %q", appErr.Message())
		}
		st, ok := status.FromError(err)
		if !ok || st.Code() != codes.Unimplemented {
			t.Fatalf("Server() gRPC status = %v, ok=%v", st, ok)
		}
		if strings.Contains(st.Message(), "/v2/todos") {
			t.Fatalf("Server() gRPC status leaked location: %q", st.Message())
		}
	}
}
