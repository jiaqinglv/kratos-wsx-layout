package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/golang-jwt/jwt/v5"
)

func TestWithPrincipalNil(t *testing.T) {
	ctx := WithPrincipal(context.Background(), nil)
	if p, ok := PrincipalFromContext(ctx); !ok || p != nil {
		t.Fatalf("nil principal = %v, ok=%v", p, ok)
	}
	if consts.UserIDFromContext(ctx) != "" {
		t.Fatal("nil principal wrote user_id")
	}
}

func TestWithPrincipalTenant(t *testing.T) {
	ctx := WithPrincipal(context.Background(), &Principal{
		Subject: "user-1",
		Roles:   []string{"admin"},
		Extra:   map[string]any{"tenant": "tenant-1"},
	})
	if got := consts.TenantIDFromContext(ctx); got != "tenant-1" {
		t.Fatalf("tenant_id = %q", got)
	}
	ctx = WithPrincipal(context.Background(), &Principal{Subject: "user-2"})
	if consts.TenantIDFromContext(ctx) != "" {
		t.Fatal("missing tenant wrote tenant_id")
	}
}

func TestAuthHelperBranches(t *testing.T) {
	var nilPrincipal *Principal
	if nilPrincipal.HasRole("admin") {
		t.Fatal("nil Principal.HasRole = true")
	}
	if (&Principal{Roles: []string{"user"}}).HasRole("admin") {
		t.Fatal("missing role = true")
	}
	if !(&Principal{Roles: []string{"admin"}}).HasRole("admin") {
		t.Fatal("existing role = false")
	}
	if _, err := (Chain{Verifiers: []Verifier{nil}}).Verify(context.Background(), "x"); err == nil {
		t.Fatal("Chain(nil verifiers) error = nil")
	}
	failing := chainErrorVerifier{err: errors.New("verify failed")}
	if _, err := (Chain{Verifiers: []Verifier{failing}}).Verify(context.Background(), "x"); !errors.Is(err, failing.err) {
		t.Fatalf("Chain(failing) error = %v", err)
	}
	if bearerToken(nil) != "" {
		t.Fatal("bearerToken(nil) != empty")
	}
	if equalFold("a", "ab") {
		t.Fatal("equalFold length mismatch = true")
	}
	if equalFold("AbC", "aBc") != true {
		t.Fatal("equalFold case = false")
	}
	if matchWhitelist("", []string{"*"}) {
		t.Fatal("matchWhitelist(empty path) = true")
	}
	if !matchWhitelist("/any", []string{"*"}) {
		t.Fatal("matchWhitelist(*) = false")
	}
	if matchWhitelist("/pub", []string{"/public/*"}) {
		t.Fatal("matchWhitelist(prefix mismatch) = true")
	}
	if !matchWhitelist("/public/x/y", []string{"/public/*"}) {
		t.Fatal("matchWhitelist(prefix match) = false")
	}
	// whitelist from HTTP request path and PathTemplate interfaces
	tr := &testTransport{operation: "/op", path: "/template", header: testHeader{}, reply: testHeader{}}
	if !isWhitelisted(tr, []string{"/template"}) {
		t.Fatal("isWhitelisted(path template) = false")
	}
	tr2 := &noTemplateTransport{testTransport: testTransport{operation: "/op", header: testHeader{}, reply: testHeader{}}}
	if isWhitelisted(tr2, []string{"/nothing"}) {
		t.Fatal("isWhitelisted(none) = true")
	}
	var _ transport.Transporter = tr2
}

type chainErrorVerifier struct{ err error }

func (v chainErrorVerifier) Verify(context.Context, string) (*Principal, error) { return nil, v.err }

type nilPrincipalVerifier struct{}

func (nilPrincipalVerifier) Verify(context.Context, string) (*Principal, error) { return nil, nil }

func TestAuthMiddlewareRejectsNilPrincipal(t *testing.T) {
	tr := &testTransport{operation: "/private", header: testHeader{"Authorization": {"Bearer x"}}, reply: testHeader{}}
	ctx := transport.NewServerContext(context.Background(), tr)
	mw := Server(MiddlewareOptions{Enabled: true, Verifier: nilPrincipalVerifier{}})
	if _, err := mw(func(context.Context, any) (any, error) { return "ok", nil })(ctx, nil); err == nil {
		t.Fatal("middleware accepted nil principal")
	}
}

type noTemplateTransport struct{ testTransport }

func (n *noTemplateTransport) Request() *httpRequestNil { return nil }

// define minimal separate type to avoid Request() *http.Request method from embedded testTransport
func (n *noTemplateTransport) PathTemplate() string { return "" }

type httpRequestNil struct{}

func TestAuthJWTPasswordOAuthBranches(t *testing.T) {
	// HS512 token rejected by verifier
	now := time.Now()
	hs512Token, err := jwt.NewWithClaims(jwt.SigningMethodHS512, jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "i",
			Subject:   "u",
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
	}).SignedString([]byte("s"))
	if err != nil {
		t.Fatal(err)
	}
	hsManager, err := NewJWTManager(JWTOptions{Secret: []byte("s"), Issuer: "i"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hsManager.Verify(context.Background(), hs512Token); err == nil {
		t.Fatal("Verify(HS512 token) error = nil")
	}
	// default ttl
	manager, err := NewJWTManager(JWTOptions{Secret: []byte("s"), Issuer: "i"})
	if err != nil {
		t.Fatalf("NewJWTManager(default ttl) = %v", err)
	}
	if _, err := manager.Generate("u", nil, nil); err != nil {
		t.Fatalf("Generate() = %v", err)
	}
	// password too long triggers bcrypt error
	if _, err := HashPassword(strings.Repeat("a", 73)); err == nil {
		t.Fatal("HashPassword(too long) error = nil")
	}
	// oauth2 invalid endpoint triggers request creation error
	bad, _ := NewOAuth2Verifier(OAuth2Options{Endpoint: "://bad", ClientID: "c"})
	if _, err := bad.Verify(context.Background(), "tok"); err == nil {
		t.Fatal("Verify(invalid endpoint) error = nil")
	}
	// oauth2 connection refused triggers client.Do error
	down, _ := NewOAuth2Verifier(OAuth2Options{Endpoint: "http://127.0.0.1:1", ClientID: "c", Timeout: 100 * time.Millisecond})
	if _, err := down.Verify(context.Background(), "tok"); err == nil {
		t.Fatal("Verify(unreachable) error = nil")
	}
	// session expiring during Len triggers cleanup
	sessionNow := time.Unix(1000, 0)
	sm := NewSessionManager(time.Minute)
	sm.now = func() time.Time { return sessionNow }
	if _, err := sm.Create("u", nil); err != nil {
		t.Fatal(err)
	}
	sessionNow = sessionNow.Add(2 * time.Minute)
	if sm.Len() != 0 {
		t.Fatalf("Len() after expiry = %d, want 0", sm.Len())
	}
}

func TestSessionRandomError(t *testing.T) {
	orig := randRead
	randRead = func([]byte) (int, error) { return 0, errors.New("rand failed") }
	defer func() { randRead = orig }()
	sm := NewSessionManager(time.Minute)
	if _, err := sm.Create("u", nil); err == nil {
		t.Fatal("Create(random error) error = nil")
	}
}
