package consts

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestStringContextValues(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		get  func(context.Context) string
		set  func(context.Context, string) context.Context
		want string
	}{
		{"request_id", RequestIDFromContext, WithRequestID, "req-1"},
		{"user_id", UserIDFromContext, WithUserID, "user-1"},
		{"tenant_id", TenantIDFromContext, WithTenantID, "tenant-1"},
		{"trace_id", TraceIDFromContext, WithTraceID, "trace-1"},
		{"client_ip", ClientIPFromContext, WithClientIP, "127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.get(ctx); got != "" {
				t.Fatalf("empty context %s = %q", tc.name, got)
			}
			got := tc.set(ctx, tc.want)
			if value := tc.get(got); value != tc.want {
				t.Fatalf("%s = %q, want %q", tc.name, value, tc.want)
			}
			// 非字符串值不会被误读
			badCtx := context.WithValue(ctx, ContextKeyRequestID, 123)
			if tc.name == "request_id" && RequestIDFromContext(badCtx) != "" {
				t.Fatal("non-string request_id should return empty")
			}
		})
	}
}

func TestUserRoles(t *testing.T) {
	ctx := context.Background()
	if roles := UserRolesFromContext(ctx); roles != nil {
		t.Fatalf("empty roles = %v", roles)
	}
	roles := []string{"admin", "user"}
	ctx = WithUserRoles(ctx, roles)
	// 修改原切片不应影响 context 内值
	roles[0] = "guest"
	got := UserRolesFromContext(ctx)
	if len(got) != 2 || got[0] != "admin" || got[1] != "user" {
		t.Fatalf("roles = %v", got)
	}
	got[0] = "mutated"
	if again := UserRolesFromContext(ctx); again[0] != "admin" {
		t.Fatalf("roles mutated via returned slice: %v", again)
	}
	badCtx := context.WithValue(context.Background(), ContextKeyUserRoles, "admin")
	if got := UserRolesFromContext(badCtx); got != nil {
		t.Fatalf("non-slice roles = %v", got)
	}
}

func TestContextCarrier(t *testing.T) {
	base := WithContext(context.Background())
	_ = WithRequestID(base, "req-1")
	_ = WithUserID(base, "user-1")
	_ = WithTenantID(base, "tenant-1")
	_ = WithTraceID(base, "trace-1")
	_ = WithClientIP(base, "127.0.0.1")
	_ = WithUserRoles(base, []string{"admin"})
	if RequestIDFromContext(base) != "req-1" || UserIDFromContext(base) != "user-1" ||
		TenantIDFromContext(base) != "tenant-1" || TraceIDFromContext(base) != "trace-1" ||
		ClientIPFromContext(base) != "127.0.0.1" || len(UserRolesFromContext(base)) != 1 {
		t.Fatal("carrier values not visible from outer context")
	}
	// carrier 未写入的键回退到父 context
	parent := context.WithValue(context.Background(), ContextKeyRequestID, "parent-req")
	if got := RequestIDFromContext(WithContext(parent)); got != "parent-req" {
		t.Fatalf("carrier fallback = %q", got)
	}
	if got := UserIDFromContext(base); got != "user-1" {
		t.Fatalf("user_id = %q", got)
	}
	nested := WithContext(base)
	if got := RequestIDFromContext(nested); got != "req-1" {
		t.Fatalf("nested WithContext lost carrier value: %q", got)
	}
}

func TestCarrierSeedingAndNilSafety(t *testing.T) {
	roles := []string{"admin", "user"}
	parent := WithRequestID(context.Background(), "pre-req")
	parent = WithUserRoles(parent, roles)
	carrierCtx := WithContext(parent)
	// 修改原始切片不应影响 carrier 中的副本
	roles[0] = "guest"
	if RequestIDFromContext(carrierCtx) != "pre-req" {
		t.Fatalf("seeded request_id = %q", RequestIDFromContext(carrierCtx))
	}
	if got := UserRolesFromContext(carrierCtx); len(got) != 2 || got[0] != "admin" {
		t.Fatalf("seeded roles = %v", got)
	}
	carrier := carrierFromContext(carrierCtx)
	if value, ok := carrier.get(ContextKeyUserRoles); !ok {
		t.Fatal("seeded roles missing from carrier")
	} else if got := value.([]string); got[0] != "admin" {
		t.Fatalf("carrier seeded roles mutated: %v", got)
	}
	// nil context 安全处理
	if carrierFromContext(nil) != nil {
		t.Fatal("carrierFromContext(nil) != nil")
	}
	if RequestIDFromContext(nil) != "" || UserRolesFromContext(nil) != nil {
		t.Fatal("nil context read returned values")
	}
	fromNil := WithRequestID(nil, "nil-req")
	if RequestIDFromContext(fromNil) != "nil-req" {
		t.Fatalf("WithRequestID(nil) = %q", RequestIDFromContext(fromNil))
	}
	if WithContext(nil) == nil || RequestIDFromContext(WithContext(nil)) != "" {
		t.Fatal("WithContext(nil) failed")
	}
	// 普通 context 保持不可变
	base := context.Background()
	childA := WithRequestID(base, "a")
	childB := WithUserID(base, "b")
	if RequestIDFromContext(base) != "" || UserIDFromContext(base) != "" {
		t.Fatal("background context mutated")
	}
	if UserIDFromContext(childA) != "" || RequestIDFromContext(childB) != "" {
		t.Fatal("sibling contexts leaked values")
	}
}

func TestCarrierConcurrency(t *testing.T) {
	base := WithContext(context.Background())
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			ctx := WithRequestID(base, fmt.Sprintf("req-%d", n))
			ctx = WithUserID(ctx, fmt.Sprintf("user-%d", n))
			ctx = WithUserRoles(ctx, []string{"r1", "r2"})
			for j := 0; j < 50; j++ {
				_ = RequestIDFromContext(ctx)
				_ = UserIDFromContext(base)
				roles := UserRolesFromContext(ctx)
				if len(roles) != 2 {
					t.Errorf("roles length = %d", len(roles))
				}
				roles[0] = "mutated"
			}
		}(i)
	}
	wg.Wait()
}

func TestLanguage(t *testing.T) {
	if got := LanguageFromContext(nil); got != "" {
		t.Fatalf("LanguageFromContext(nil) = %q", got)
	}
	ctx := WithLanguage(context.Background(), "zh-CN")
	if got := LanguageFromContext(ctx); got != "zh-CN" {
		t.Fatalf("LanguageFromContext() = %q", got)
	}
	// Carrier seeding keeps language visible to outer middleware.
	seeded := WithLanguage(context.Background(), "en")
	carrierCtx := WithContext(seeded)
	if got := LanguageFromContext(carrierCtx); got != "en" {
		t.Fatalf("carrier language = %q", got)
	}
	if got := LanguageFromContext(WithContext(nil)); got != "" {
		t.Fatalf("empty carrier language = %q", got)
	}
}
