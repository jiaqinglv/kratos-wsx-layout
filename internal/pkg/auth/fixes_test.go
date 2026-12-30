package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	"github.com/go-kratos/kratos/v3/transport"
	"google.golang.org/grpc"
)

type verifierFunc func(context.Context, string) (*Principal, error)

func (f verifierFunc) Verify(ctx context.Context, token string) (*Principal, error) {
	return f(ctx, token)
}

func authTestContext(t *testing.T, token string) context.Context {
	t.Helper()
	tr := &testTransport{
		operation: "/private",
		header:    testHeader{"Authorization": {"Bearer " + token}},
		reply:     testHeader{},
		request:   httptest.NewRequest(http.MethodGet, "/private", nil),
	}
	return transport.NewServerContext(context.Background(), tr)
}

func TestAuthMiddlewareErrorSemantics(t *testing.T) {
	unavailableCause := errors.New("idp-secret-detail")
	unavailableVerifier := verifierFunc(func(context.Context, string) (*Principal, error) {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, unavailableCause)
	})
	// Unary middleware maps infrastructure failures to 503 and keeps the cause.
	_, err := Server(MiddlewareOptions{Enabled: true, Verifier: unavailableVerifier})(
		func(context.Context, any) (any, error) { return "ok", nil },
	)(authTestContext(t, "tok"), nil)
	if err == nil {
		t.Fatal("unavailable verifier error = nil")
	}
	if !IsUnavailable(err) || !errors.Is(err, unavailableCause) {
		t.Fatalf("unavailable cause lost: %v", err)
	}
	appErr := errs.Normalize(err)
	if appErr.Code() != http.StatusServiceUnavailable {
		t.Fatalf("unavailable code = %d, want 503", appErr.Code())
	}
	if appErr.Reason() != "AUTH_VERIFIER_UNAVAILABLE" {
		t.Fatalf("unavailable reason = %q", appErr.Reason())
	}
	if strings.Contains(appErr.Message(), "idp-secret-detail") {
		t.Fatalf("unavailable message leaked cause: %q", appErr.Message())
	}

	// Plain verifier errors stay 401 and do not attach/leak signature details.
	invalidCause := errors.New("jwt signature mismatch secret-detail")
	invalidVerifier := verifierFunc(func(context.Context, string) (*Principal, error) {
		return nil, invalidCause
	})
	_, err = Server(MiddlewareOptions{Enabled: true, Verifier: invalidVerifier})(
		func(context.Context, any) (any, error) { return "ok", nil },
	)(authTestContext(t, "tok"), nil)
	if err == nil {
		t.Fatal("invalid verifier error = nil")
	}
	appErr = errs.Normalize(err)
	if appErr.Code() != http.StatusUnauthorized || appErr.Reason() != "UNAUTHORIZED" {
		t.Fatalf("invalid token error = %d %q", appErr.Code(), appErr.Reason())
	}
	if errors.Is(err, invalidCause) || strings.Contains(err.Error(), "secret-detail") {
		t.Fatalf("unauthorized error leaked cause: %v", err)
	}
	if strings.Contains(appErr.Message(), "signature") {
		t.Fatalf("unauthorized message leaked cause: %q", appErr.Message())
	}

	// Stream interceptor must have identical semantics.
	streamUnavailable := &testServerStream{ctx: authTestContext(t, "tok")}
	err = StreamServer(MiddlewareOptions{Enabled: true, Verifier: unavailableVerifier})(
		nil, streamUnavailable, &grpc.StreamServerInfo{FullMethod: "/private"},
		func(any, grpc.ServerStream) error { return nil },
	)
	if err == nil || errs.Normalize(err).Code() != http.StatusServiceUnavailable || !errors.Is(err, unavailableCause) {
		t.Fatalf("StreamServer(unavailable) = %v", err)
	}
	streamInvalid := &testServerStream{ctx: authTestContext(t, "tok")}
	err = StreamServer(MiddlewareOptions{Enabled: true, Verifier: invalidVerifier})(
		nil, streamInvalid, &grpc.StreamServerInfo{FullMethod: "/private"},
		func(any, grpc.ServerStream) error { return nil },
	)
	if err == nil || errs.Normalize(err).Code() != http.StatusUnauthorized {
		t.Fatalf("StreamServer(invalid) = %v", err)
	}
	if errors.Is(err, invalidCause) || strings.Contains(err.Error(), "secret-detail") {
		t.Fatalf("StreamServer(invalid) leaked cause: %v", err)
	}
}

func TestPrincipalDeepClone(t *testing.T) {
	original := &Principal{
		Subject: "user-1",
		Roles:   []string{"admin"},
		Scopes:  []string{"read"},
		Extra: map[string]any{
			"tenant":  "tenant-1",
			"nil":     nil,
			"nilMap":  map[string]any(nil),
			"nilList": []string(nil),
			"scalar":  42,
			"nested": map[string]any{
				"a":    "b",
				"list": []any{"x", map[string]any{"c": "d"}},
				"nil":  nil,
			},
			"typedMap": map[string]string{"k": "v"},
			"typedList": []map[string]any{
				{"inner": "value"},
			},
			"array": [2]any{"first", []any{"second", map[string]any{"third": "value"}}},
		},
	}
	cloned := original.Clone()
	cloned.Extra["nested"].(map[string]any)["a"] = "mutated"
	cloned.Extra["nested"].(map[string]any)["list"].([]any)[1].(map[string]any)["c"] = "mutated"
	cloned.Extra["typedMap"].(map[string]string)["k"] = "mutated"
	cloned.Extra["typedList"].([]map[string]any)[0]["inner"] = "mutated"
	cloned.Extra["array"].([2]any)[1].([]any)[1].(map[string]any)["third"] = "mutated"
	if original.Extra["nested"].(map[string]any)["a"] != "b" ||
		original.Extra["nested"].(map[string]any)["list"].([]any)[1].(map[string]any)["c"] != "d" ||
		original.Extra["typedMap"].(map[string]string)["k"] != "v" ||
		original.Extra["typedList"].([]map[string]any)[0]["inner"] != "value" ||
		original.Extra["array"].([2]any)[1].([]any)[1].(map[string]any)["third"] != "value" {
		t.Fatalf("Clone shared nested state: %+v", original.Extra)
	}
	if cloned.Extra["nil"] != nil || cloned.Extra["nilMap"].(map[string]any) != nil || cloned.Extra["nilList"].([]string) != nil {
		t.Fatalf("nil values changed: %+v", cloned.Extra)
	}
	if cloned.Extra["scalar"] != 42 {
		t.Fatalf("scalar lost: %#v", cloned.Extra["scalar"])
	}
	// Reverse direction: mutating original must not affect the clone.
	original.Extra["nested"].(map[string]any)["a"] = "original-mutated"
	if cloned.Extra["nested"].(map[string]any)["a"] != "mutated" {
		t.Fatalf("clone aliased original map: %+v", cloned.Extra)
	}
	// Context stores a deep copy of nested Extra as well.
	ctx := WithPrincipal(context.Background(), original)
	got, ok := PrincipalFromContext(ctx)
	if !ok {
		t.Fatal("PrincipalFromContext() missing")
	}
	got.Extra["nested"].(map[string]any)["a"] = "returned-mutated"
	again, _ := PrincipalFromContext(ctx)
	if again.Extra["nested"].(map[string]any)["a"] == "returned-mutated" {
		t.Fatalf("PrincipalFromContext returned shared nested map: %+v", again.Extra)
	}
	// Ensure reflect clone preserves concrete container kinds.
	if reflect.TypeOf(again.Extra["array"]) != reflect.TypeOf([2]any{}) {
		t.Fatalf("array type changed: %T", again.Extra["array"])
	}
	if cloneReflectValue(reflect.Value{}).IsValid() {
		t.Fatal("invalid reflect.Value should stay invalid")
	}
}

func TestWithPrincipalClearsResidualIdentity(t *testing.T) {
	base := consts.WithContext(context.Background())
	base = consts.WithRequestID(base, "req-1")
	base = consts.WithTraceID(base, "trace-1")
	base = consts.WithUserID(base, "old-user")
	base = consts.WithTenantID(base, "old-tenant")
	base = consts.WithUserRoles(base, []string{"old-role"})

	cleared := WithPrincipal(base, nil)
	if p, ok := PrincipalFromContext(cleared); !ok || p != nil {
		t.Fatalf("nil principal = %+v, ok=%v", p, ok)
	}
	if consts.UserIDFromContext(cleared) != "" ||
		consts.TenantIDFromContext(cleared) != "" ||
		len(consts.UserRolesFromContext(cleared)) != 0 {
		t.Fatalf("nil principal did not clear identity keys: user=%q tenant=%q roles=%v",
			consts.UserIDFromContext(cleared), consts.TenantIDFromContext(cleared), consts.UserRolesFromContext(cleared))
	}
	if consts.RequestIDFromContext(cleared) != "req-1" || consts.TraceIDFromContext(cleared) != "trace-1" {
		t.Fatalf("request context lost: req=%q trace=%q",
			consts.RequestIDFromContext(cleared), consts.TraceIDFromContext(cleared))
	}

	// Plain context (without carrier) must also shadow residual identity keys.
	plain := consts.WithRequestID(context.Background(), "req-2")
	plain = consts.WithUserID(plain, "old-user")
	plain = consts.WithTenantID(plain, "old-tenant")
	plain = consts.WithUserRoles(plain, []string{"old-role"})
	replaced := WithPrincipal(plain, &Principal{
		Subject: "new-user",
		Roles:   []string{"admin"},
	})
	if consts.UserIDFromContext(replaced) != "new-user" ||
		consts.TenantIDFromContext(replaced) != "" ||
		len(consts.UserRolesFromContext(replaced)) != 1 ||
		consts.UserRolesFromContext(replaced)[0] != "admin" {
		t.Fatalf("replaced identity = user=%q tenant=%q roles=%v",
			consts.UserIDFromContext(replaced), consts.TenantIDFromContext(replaced), consts.UserRolesFromContext(replaced))
	}
	if consts.RequestIDFromContext(replaced) != "req-2" {
		t.Fatalf("request_id lost: %q", consts.RequestIDFromContext(replaced))
	}

	// New principal with tenant overrides all identity keys.
	tenantCtx := WithPrincipal(plain, &Principal{
		Subject: "tenant-user",
		Roles:   []string{"reader"},
		Extra:   map[string]any{"tenant": "tenant-2"},
	})
	if consts.TenantIDFromContext(tenantCtx) != "tenant-2" ||
		consts.UserIDFromContext(tenantCtx) != "tenant-user" {
		t.Fatalf("tenant identity = user=%q tenant=%q",
			consts.UserIDFromContext(tenantCtx), consts.TenantIDFromContext(tenantCtx))
	}

	// Nil context is handled safely.
	nilCtx := WithPrincipal(nil, nil)
	if p, ok := PrincipalFromContext(nilCtx); !ok || p != nil {
		t.Fatalf("WithPrincipal(nil) = %+v, ok=%v", p, ok)
	}
}
