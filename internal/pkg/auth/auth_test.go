package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"github.com/go-kratos/kratos/v3/transport"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
)

type testHeader map[string][]string

func (h testHeader) Get(key string) string {
	if v := h[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (h testHeader) Set(key, value string) { h[key] = []string{value} }
func (h testHeader) Add(key, value string) { h[key] = append(h[key], value) }
func (h testHeader) Keys() []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	return keys
}
func (h testHeader) Values(key string) []string { return h[key] }

type testTransport struct {
	operation string
	path      string
	header    testHeader
	reply     testHeader
	request   *http.Request
}

func (t *testTransport) Kind() transport.Kind { return transport.KindHTTP }
func (t *testTransport) Endpoint() string     { return "http://example" }
func (t *testTransport) Operation() string    { return t.operation }
func (t *testTransport) PathTemplate() string { return t.path }
func (t *testTransport) Request() *http.Request {
	return t.request
}
func (t *testTransport) RequestHeader() transport.Header { return t.header }
func (t *testTransport) ReplyHeader() transport.Header   { return t.reply }

func TestJWTManager(t *testing.T) {
	now := time.Unix(1700000000, 0)
	manager, err := NewJWTManager(JWTOptions{
		Secret: []byte("test-secret"),
		Issuer: "test-issuer",
		TTL:    time.Hour,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewJWTManager() error = %v", err)
	}
	token, err := manager.Generate("user-1", []string{"admin"}, map[string]any{"tenant": "t1"})
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	principal, err := manager.Verify(context.Background(), token)
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if principal.Subject != "user-1" || !principal.HasRole("admin") || principal.Provider != "jwt" {
		t.Fatalf("unexpected principal: %+v", principal)
	}
	if principal.Extra["tenant"] != "t1" {
		t.Fatalf("extra = %v", principal.Extra)
	}
	if _, err := manager.Verify(context.Background(), token+"x"); err == nil {
		t.Fatal("Verify(tampered) error = nil")
	}
	if _, err := manager.Verify(context.Background(), ""); err == nil {
		t.Fatal("Verify(empty) error = nil")
	}
	now = now.Add(2 * time.Hour)
	if _, err := manager.Verify(context.Background(), token); err == nil {
		t.Fatal("Verify(expired) error = nil")
	}
	// token with empty subject is rejected
	now = time.Unix(1700000000, 0)
	emptySubject, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "test-issuer",
			Subject:   "",
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
	}).SignedString([]byte("test-secret"))
	if err != nil {
		t.Fatalf("sign empty subject token: %v", err)
	}
	if p, err := manager.Verify(context.Background(), emptySubject); err == nil || p != nil {
		t.Fatalf("Verify(empty subject) = %+v, %v", p, err)
	}
	if _, err := NewJWTManager(JWTOptions{}); err == nil {
		t.Fatal("NewJWTManager(empty) error = nil")
	}
	if _, err := NewJWTManager(JWTOptions{Secret: []byte("x")}); err == nil {
		t.Fatal("NewJWTManager(no issuer) error = nil")
	}
	if _, err := manager.Generate("", nil, nil); err == nil {
		t.Fatal("Generate(empty subject) error = nil")
	}
}

func TestAuthMiddleware(t *testing.T) {
	manager, err := NewJWTManager(JWTOptions{Secret: []byte("secret"), Issuer: "issuer", TTL: time.Hour})
	if err != nil {
		t.Fatalf("NewJWTManager() error = %v", err)
	}
	token, _ := manager.Generate("user", []string{"admin"}, nil)
	handler := func(ctx context.Context, req any) (any, error) {
		p, ok := PrincipalFromContext(ctx)
		if !ok {
			return "anon", nil
		}
		if p.Subject != "user" {
			t.Fatalf("unexpected principal: %+v", p)
		}
		if got := consts.UserIDFromContext(ctx); got != "user" {
			t.Fatalf("user_id = %q", got)
		}
		if roles := consts.UserRolesFromContext(ctx); len(roles) != 1 || roles[0] != "admin" {
			t.Fatalf("roles = %v", roles)
		}
		return "ok", nil
	}
	mw := Server(MiddlewareOptions{Enabled: true, Whitelist: []string{"/public/*"}, Verifier: manager})
	wrapped := mw(handler)

	// disabled passes through
	if _, err := Server(MiddlewareOptions{})(func(ctx context.Context, req any) (any, error) { return "pass", nil })(context.Background(), nil); err != nil {
		t.Fatalf("disabled middleware error = %v", err)
	}
	// no transport context fails closed
	if _, err := wrapped(context.Background(), nil); err == nil {
		t.Fatal("no transport error = nil")
	}

	call := func(op, path, authHeader string) (any, error) {
		tr := &testTransport{
			operation: op,
			path:      path,
			header:    testHeader{},
			reply:     testHeader{},
			request:   httptest.NewRequest(http.MethodGet, path, nil),
		}
		if authHeader != "" {
			tr.header.Set("Authorization", authHeader)
		}
		ctx := transport.NewServerContext(context.Background(), tr)
		return wrapped(ctx, nil)
	}

	if reply, err := call("/public/x", "/public/x", ""); err != nil || reply != "anon" {
		t.Fatalf("whitelisted call = %v, %v", reply, err)
	}
	if reply, err := call("/private", "/private", "Bearer "+token); err != nil || reply != "ok" {
		t.Fatalf("authorized call = %v, %v", reply, err)
	}
	if _, err := call("/private", "/private", ""); err == nil {
		t.Fatal("missing token error = nil")
	}
	if _, err := call("/private", "/private", "Basic abc"); err == nil {
		t.Fatal("non-bearer token error = nil")
	}
	if _, err := call("/private", "/private", "Bearer invalid"); err == nil {
		t.Fatal("invalid token error = nil")
	}
	if _, err := Server(MiddlewareOptions{Enabled: true})(handler)(transport.NewServerContext(context.Background(), &testTransport{
		operation: "/private", header: testHeader{"Authorization": {"Bearer x"}}, reply: testHeader{},
		request: httptest.NewRequest(http.MethodGet, "/private", nil),
	}), nil); err == nil {
		t.Fatal("missing verifier error = nil")
	}
}

func TestSessionManager(t *testing.T) {
	now := time.Unix(1000, 0)
	manager := NewSessionManager(time.Minute)
	manager.now = func() time.Time { return now }
	token, err := manager.Create("user", []string{"admin"})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	p, err := manager.Verify(context.Background(), token)
	if err != nil || p.Subject != "user" || p.Provider != "session" {
		t.Fatalf("Verify() = %+v, %v", p, err)
	}
	if manager.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", manager.Len())
	}
	manager.Revoke(token)
	if _, err := manager.Verify(context.Background(), token); err == nil {
		t.Fatal("Verify(revoked) error = nil")
	}
	token2, _ := manager.Create("user2", nil)
	now = now.Add(2 * time.Minute)
	if _, err := manager.Verify(context.Background(), token2); err == nil {
		t.Fatal("Verify(expired) error = nil")
	}
	if _, err := manager.Verify(context.Background(), ""); err == nil {
		t.Fatal("Verify(empty) error = nil")
	}
	if _, err := manager.Create("", nil); err == nil {
		t.Fatal("Create(empty) error = nil")
	}
	if _, err := manager.Verify(context.Background(), "missing"); err == nil {
		t.Fatal("Verify(missing) error = nil")
	}
	defaultManager := NewSessionManager(0)
	if defaultManager == nil {
		t.Fatal("NewSessionManager(0) = nil")
	}
}

func TestPassword(t *testing.T) {
	hash, err := HashPassword("s3cret")
	if err != nil {
		t.Fatalf("HashPassword() error = %v", err)
	}
	if !VerifyPassword(hash, "s3cret") {
		t.Fatal("VerifyPassword(correct) = false")
	}
	if VerifyPassword(hash, "wrong") {
		t.Fatal("VerifyPassword(wrong) = true")
	}
	if VerifyPassword("", "x") || VerifyPassword("x", "") {
		t.Fatal("VerifyPassword(empty) should be false")
	}
	if _, err := HashPassword(""); err == nil {
		t.Fatal("HashPassword(empty) error = nil")
	}
}

func TestOAuth2Verifier(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		user, pass, ok := r.BasicAuth()
		if !ok || user != "client" || pass != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = r.ParseForm()
		resp := map[string]any{"active": false}
		switch r.Form.Get("token") {
		case "good":
			resp = map[string]any{"active": true, "sub": "alice", "scope": "read write", "exp": time.Now().Add(time.Hour).Unix()}
		case "username":
			resp = map[string]any{"active": true, "username": "bob", "roles": []string{"admin"}}
		case "clientonly":
			resp = map[string]any{"active": true, "client_id": "svc-client"}
		case "nosubject":
			resp = map[string]any{"active": true}
		case "expired":
			resp = map[string]any{"active": true, "sub": "alice", "exp": time.Now().Add(-time.Hour).Unix()}
		case "badjson":
			_, _ = w.Write([]byte("not-json"))
			return
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	verifier, err := NewOAuth2Verifier(OAuth2Options{Endpoint: server.URL, ClientID: "client", ClientSecret: "secret", Timeout: time.Second})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}
	p, err := verifier.Verify(context.Background(), "good")
	if err != nil || p.Subject != "alice" || !p.HasScope("read") || p.HasRole("read") || p.Provider != "oauth2" {
		t.Fatalf("Verify(good) = %+v, %v", p, err)
	}
	p, err = verifier.Verify(context.Background(), "username")
	if err != nil || p.Subject != "bob" || !p.HasRole("admin") {
		t.Fatalf("Verify(username) = %+v, %v", p, err)
	}
	if _, err := verifier.Verify(context.Background(), "nope"); err == nil {
		t.Fatal("Verify(inactive) error = nil")
	}
	if _, err := verifier.Verify(context.Background(), "badjson"); err == nil {
		t.Fatal("Verify(badjson) error = nil")
	}
	if p, err := verifier.Verify(context.Background(), "clientonly"); err != nil || p.Subject != "svc-client" {
		t.Fatalf("Verify(clientonly) = %+v, %v", p, err)
	}
	if _, err := verifier.Verify(context.Background(), "nosubject"); err == nil {
		t.Fatal("Verify(nosubject) error = nil")
	}
	if _, err := verifier.Verify(context.Background(), "expired"); err == nil {
		t.Fatal("Verify(expired) error = nil")
	}
	if _, err := verifier.Verify(context.Background(), ""); err == nil {
		t.Fatal("Verify(empty) error = nil")
	}
	if _, err := NewOAuth2Verifier(OAuth2Options{}); err == nil {
		t.Fatal("NewOAuth2Verifier(empty) error = nil")
	}
	unauthorized, _ := NewOAuth2Verifier(OAuth2Options{Endpoint: server.URL, ClientID: "wrong"})
	if _, err := unauthorized.Verify(context.Background(), "good"); err == nil {
		t.Fatal("Verify(unauthorized) error = nil")
	}
}

func TestChain(t *testing.T) {
	manager, _ := NewJWTManager(JWTOptions{Secret: []byte("s"), Issuer: "i", TTL: time.Hour})
	chain := Chain{Verifiers: []Verifier{nil, manager}}
	token, _ := manager.Generate("u", nil, nil)
	if p, err := chain.Verify(context.Background(), token); err != nil || p.Subject != "u" {
		t.Fatalf("Chain.Verify() = %+v, %v", p, err)
	}
	if _, err := (Chain{}).Verify(context.Background(), token); err == nil {
		t.Fatal("empty Chain.Verify() error = nil")
	}
}

type testServerStream struct {
	ctx context.Context
}

func (s *testServerStream) SetHeader(metadata.MD) error  { return nil }
func (s *testServerStream) SendHeader(metadata.MD) error { return nil }
func (s *testServerStream) SetTrailer(metadata.MD)       {}
func (s *testServerStream) Context() context.Context     { return s.ctx }
func (s *testServerStream) SendMsg(any) error            { return nil }
func (s *testServerStream) RecvMsg(any) error            { return nil }

func TestStreamServer(t *testing.T) {
	manager, err := NewJWTManager(JWTOptions{Secret: []byte("secret"), Issuer: "issuer", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	token, err := manager.Generate("stream-user", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	tr := &testTransport{
		operation: "/svc/Stream",
		header:    testHeader{"Authorization": {"Bearer " + token}},
		reply:     testHeader{},
		request:   httptest.NewRequest(http.MethodGet, "/svc/Stream", nil),
	}
	stream := &testServerStream{ctx: transport.NewServerContext(context.Background(), tr)}
	seen := false
	handler := func(_ any, ss grpc.ServerStream) error {
		p, ok := PrincipalFromContext(ss.Context())
		if !ok || p.Subject != "stream-user" {
			return errors.New("stream principal missing")
		}
		seen = true
		return nil
	}
	interceptor := StreamServer(MiddlewareOptions{Enabled: true, Verifier: manager})
	if err := interceptor(nil, stream, &grpc.StreamServerInfo{FullMethod: "/svc/Stream"}, handler); err != nil || !seen {
		t.Fatalf("StreamServer(authorized) = %v, seen=%v", err, seen)
	}
	// missing token
	noToken := &testServerStream{ctx: transport.NewServerContext(context.Background(), &testTransport{
		operation: "/svc/Stream", header: testHeader{}, reply: testHeader{},
	})}
	if err := interceptor(nil, noToken, &grpc.StreamServerInfo{FullMethod: "/svc/Stream"}, func(any, grpc.ServerStream) error { return nil }); err == nil {
		t.Fatal("StreamServer(no token) error = nil")
	}
	// whitelisted
	whitelisted := &testServerStream{ctx: transport.NewServerContext(context.Background(), &testTransport{
		operation: "/svc/Stream", header: testHeader{}, reply: testHeader{},
	})}
	if err := StreamServer(MiddlewareOptions{Enabled: true, Whitelist: []string{"/svc/Stream"}, Verifier: manager})(nil, whitelisted, &grpc.StreamServerInfo{FullMethod: "/svc/Stream"}, func(any, grpc.ServerStream) error { return nil }); err != nil {
		t.Fatalf("StreamServer(whitelisted) = %v", err)
	}
}
