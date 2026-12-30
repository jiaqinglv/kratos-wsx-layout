package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"github.com/go-kratos/kratos/v3/transport"
	"golang.org/x/crypto/bcrypt"
)

func TestPrincipalCloneAndHasScope(t *testing.T) {
	var nilPrincipal *Principal
	if nilPrincipal.Clone() != nil {
		t.Fatal("nil Clone() != nil")
	}
	if nilPrincipal.HasScope("read") {
		t.Fatal("nil HasScope() = true")
	}
	if (&Principal{Roles: []string{"read"}}).HasScope("read") {
		t.Fatal("HasScope matched Roles")
	}
	if (&Principal{Scopes: []string{"write"}}).HasScope("read") {
		t.Fatal("HasScope(missing) = true")
	}
	if !(&Principal{Scopes: []string{"read", "write"}}).HasScope("write") {
		t.Fatal("HasScope(existing) = false")
	}
	exp := time.Unix(1234, 0)
	original := &Principal{
		Subject:   "user",
		Roles:     []string{"admin"},
		Scopes:    []string{"read"},
		Extra:     map[string]any{"tenant": "t1", "k": "v"},
		ExpiresAt: exp,
		Provider:  "jwt",
	}
	cloned := original.Clone()
	cloned.Roles[0] = "mutated-role"
	cloned.Scopes[0] = "mutated-scope"
	cloned.Extra["tenant"] = "mutated-tenant"
	cloned.Extra["new"] = "x"
	if original.Roles[0] != "admin" || original.Scopes[0] != "read" ||
		original.Extra["tenant"] != "t1" || len(original.Extra) != 2 {
		t.Fatalf("Clone shared state with original: %+v", original)
	}
	if cloned.Subject != "user" || !cloned.ExpiresAt.Equal(exp) || cloned.Provider != "jwt" {
		t.Fatalf("Clone lost scalar fields: %+v", cloned)
	}
	// nil slices and map clone without panicking
	empty := (&Principal{Subject: "u"}).Clone()
	if empty.Roles != nil || empty.Scopes != nil || empty.Extra != nil {
		t.Fatalf("Clone(nil collections) = %+v", empty)
	}
}

func TestPrincipalContextDefensiveCopy(t *testing.T) {
	p := &Principal{
		Subject: "user-1",
		Roles:   []string{"admin"},
		Scopes:  []string{"read"},
		Extra:   map[string]any{"tenant": "tenant-1"},
	}
	ctx := WithPrincipal(context.Background(), p)
	p.Roles[0] = "mutated"
	p.Scopes[0] = "mutated"
	p.Extra["tenant"] = "mutated"
	p.Extra["added"] = true

	got, ok := PrincipalFromContext(ctx)
	if !ok || got == nil {
		t.Fatal("PrincipalFromContext() missing")
	}
	if got.Roles[0] != "admin" || got.Scopes[0] != "read" || got.Extra["tenant"] != "tenant-1" {
		t.Fatalf("WithPrincipal stored shared state: %+v", got)
	}
	if _, exists := got.Extra["added"]; exists {
		t.Fatalf("WithPrincipal stored shared Extra map: %+v", got)
	}
	if consts.UserIDFromContext(ctx) != "user-1" ||
		consts.TenantIDFromContext(ctx) != "tenant-1" ||
		len(consts.UserRolesFromContext(ctx)) != 1 {
		t.Fatal("WithPrincipal did not populate consts context keys")
	}

	got.Roles[0] = "returned-mutation"
	got.Scopes[0] = "returned-mutation"
	got.Extra["tenant"] = "returned-mutation"
	again, _ := PrincipalFromContext(ctx)
	if again.Roles[0] != "admin" || again.Scopes[0] != "read" || again.Extra["tenant"] != "tenant-1" {
		t.Fatalf("PrincipalFromContext returned shared state: %+v", again)
	}
}

func TestPrincipalContextConcurrent(t *testing.T) {
	ctx := WithPrincipal(context.Background(), &Principal{
		Subject: "user-1",
		Roles:   []string{"admin"},
		Scopes:  []string{"read"},
		Extra:   map[string]any{"tenant": "t1"},
	})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				p, ok := PrincipalFromContext(ctx)
				if !ok || p == nil {
					t.Errorf("PrincipalFromContext() missing")
					return
				}
				p.Roles[0] = "mutated"
				p.Scopes[0] = "mutated"
				p.Extra["tenant"] = "mutated"
				if roles := consts.UserRolesFromContext(ctx); len(roles) != 1 || roles[0] != "admin" {
					t.Errorf("context roles mutated: %v", roles)
				}
			}
		}()
	}
	wg.Wait()
}

func TestWhitelistStrictMatching(t *testing.T) {
	cases := []struct {
		path      string
		whitelist []string
		want      bool
	}{
		{"", []string{"*"}, false},
		{"/any", []string{"*"}, true},
		{"/x", []string{"/x"}, true},
		{"/x", []string{""}, false},
		{"/public", []string{"/public/*"}, false},
		{"/public/", []string{"/public/*"}, true},
		{"/public/x/y", []string{"/public/*"}, true},
		{"/public", []string{"/public*"}, true},
		{"/public/x", []string{"/public*"}, true},
		{"/publicx", []string{"/public*"}, false},
		{"/x/y", []string{"/x"}, false},
	}
	for _, tc := range cases {
		if got := matchWhitelist(tc.path, tc.whitelist); got != tc.want {
			t.Errorf("matchWhitelist(%q, %v) = %v, want %v", tc.path, tc.whitelist, got, tc.want)
		}
	}

	// Operation takes precedence.
	if !isWhitelisted(&testTransport{operation: "/op", path: "/template"}, []string{"/op"}) {
		t.Fatal("isWhitelisted(operation) = false")
	}
	// PathTemplate matches when operation does not.
	if !isWhitelisted(&testTransport{operation: "/op", path: "/template"}, []string{"/template"}) {
		t.Fatal("isWhitelisted(path template) = false")
	}
	// Canonical route info exists but does not match: raw request path must not bypass.
	req := httptest.NewRequest(http.MethodGet, "/public/x", nil)
	if isWhitelisted(&testTransport{operation: "/private", path: "/private/{id}", request: req}, []string{"/public/*"}) {
		t.Fatal("isWhitelisted used raw URL.Path despite canonical route info")
	}
	// Both canonical fields empty: fall back to canonical request path.
	if !isWhitelisted(&testTransport{request: req}, []string{"/public/*"}) {
		t.Fatal("isWhitelisted(request path fallback) = false")
	}
	if isWhitelisted(&testTransport{request: req}, []string{"/private/*"}) {
		t.Fatal("isWhitelisted(request path mismatch) = true")
	}
	if isWhitelisted(&testTransport{}, []string{"/public/*"}) {
		t.Fatal("isWhitelisted(nil request) = true")
	}
	// Transport without PathTemplate/Request interfaces.
	if isWhitelisted(&plainTransport{}, []string{"/public/*"}) {
		t.Fatal("isWhitelisted(plain transport empty) = true")
	}
	if !isWhitelisted(&plainTransport{operation: "/pub"}, []string{"/pub"}) {
		t.Fatal("isWhitelisted(plain transport operation) = false")
	}
}

func TestCanonicalPath(t *testing.T) {
	cases := []struct {
		name string
		req  *http.Request
		want bool
	}{
		{"nil request", nil, false},
		{"nil url", &http.Request{}, false},
		{"empty path", &http.Request{URL: &url.URL{}}, false},
		{"relative path", &http.Request{URL: &url.URL{Path: "public/x"}}, false},
		{"raw path present", &http.Request{URL: &url.URL{Path: "/public/x", RawPath: "/public%2Fx"}}, false},
		{"backslash", &http.Request{URL: &url.URL{Path: "/public\\x"}}, false},
		{"traversal", &http.Request{URL: &url.URL{Path: "/public/../private"}}, false},
		{"canonical", &http.Request{URL: &url.URL{Path: "/public/x"}}, true},
	}
	for _, tc := range cases {
		if got := isCanonicalPath(tc.req); got != tc.want {
			t.Errorf("%s: isCanonicalPath() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

type plainTransport struct {
	operation string
	header    testHeader
	reply     testHeader
}

func (t *plainTransport) Kind() transport.Kind            { return transport.KindHTTP }
func (t *plainTransport) Endpoint() string                { return "http://example" }
func (t *plainTransport) Operation() string               { return t.operation }
func (t *plainTransport) RequestHeader() transport.Header { return t.header }
func (t *plainTransport) ReplyHeader() transport.Header   { return t.reply }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type errorReadCloser struct{}

func (errorReadCloser) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errorReadCloser) Close() error             { return nil }

func TestOAuth2NoRedirect(t *testing.T) {
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "attacker"})
	}))
	defer target.Close()
	var gotAuth atomic.Bool
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		gotAuth.Store(ok && user == "client" && pass == "secret")
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()

	verifier, err := NewOAuth2Verifier(OAuth2Options{
		Endpoint:     origin.URL,
		ClientID:     "client",
		ClientSecret: "secret",
		Timeout:      time.Second,
	})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}
	if _, err := verifier.Verify(context.Background(), "tok"); err == nil || !IsUnavailable(err) {
		t.Fatalf("Verify(redirect) error = %v, unavailable=%v", err, IsUnavailable(err))
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target hits = %d, want 0", targetHits.Load())
	}
	if !gotAuth.Load() {
		t.Fatal("origin did not receive same-host BasicAuth")
	}
}

func TestOAuth2ResponseLimitsAndInjectedClient(t *testing.T) {
	t.Run("response too large", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("a", maxOAuth2ResponseBytes+1)))
		}))
		defer server.Close()
		inflight := &http.Client{} // zero timeout is populated from options
		verifier, err := NewOAuth2Verifier(OAuth2Options{
			Endpoint: server.URL,
			Client:   inflight,
			Timeout:  100 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewOAuth2Verifier() error = %v", err)
		}
		if inflight.CheckRedirect != nil {
			t.Fatal("NewOAuth2Verifier mutated injected client")
		}
		if _, err := verifier.Verify(context.Background(), "tok"); err == nil || !IsUnavailable(err) {
			t.Fatalf("Verify(oversized) error = %v, unavailable=%v", err, IsUnavailable(err))
		}
	})
	t.Run("read error", func(t *testing.T) {
		client := &http.Client{
			Timeout: time.Second,
			Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Status:     "200 OK",
					Header:     make(http.Header),
					Body:       errorReadCloser{},
				}, nil
			}),
		}
		verifier, err := NewOAuth2Verifier(OAuth2Options{
			Endpoint: "http://idp.test/introspect",
			Client:   client,
		})
		if err != nil {
			t.Fatalf("NewOAuth2Verifier() error = %v", err)
		}
		if _, err := verifier.Verify(context.Background(), "tok"); err == nil || !IsUnavailable(err) {
			t.Fatalf("Verify(read error) error = %v, unavailable=%v", err, IsUnavailable(err))
		}
	})
}

func TestOAuth2CacheAndCleanup(t *testing.T) {
	base := time.Unix(1700000000, 0)
	now := base
	var mu sync.Mutex
	hits := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		token := r.Form.Get("token")
		mu.Lock()
		hits[token]++
		mu.Unlock()
		var resp map[string]any
		switch token {
		case "cached":
			resp = map[string]any{
				"active": true, "sub": "alice", "roles": []string{"admin"},
				"scope": "read write", "client_id": "cid",
				"exp": base.Add(10 * time.Minute).Unix(),
			}
		case "short":
			resp = map[string]any{"active": true, "sub": "short", "exp": base.Add(5 * time.Second).Unix()}
		case "long":
			resp = map[string]any{"active": true, "sub": "long", "exp": base.Add(time.Hour).Unix()}
		case "noexp":
			resp = map[string]any{"active": true, "sub": "noexp"}
		default:
			resp = map[string]any{"active": false}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()
	hitCount := func(token string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[token]
	}

	verifier, err := NewOAuth2Verifier(OAuth2Options{
		Endpoint: server.URL,
		CacheTTL: 30 * time.Second,
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}

	p, err := verifier.Verify(context.Background(), "cached")
	if err != nil || p.Subject != "alice" || !p.HasRole("admin") || !p.HasScope("read") ||
		!p.HasScope("write") || p.Extra["client_id"] != "cid" {
		t.Fatalf("Verify(cached) = %+v, %v", p, err)
	}
	p.Roles[0] = "mutated"
	p.Scopes[0] = "mutated"
	p.Extra["client_id"] = "mutated"
	again, err := verifier.Verify(context.Background(), "cached")
	if err != nil || again.Roles[0] != "admin" || again.Scopes[0] != "read" || again.Extra["client_id"] != "cid" {
		t.Fatalf("Verify(cached again) = %+v, %v", again, err)
	}
	if hitCount("cached") != 1 {
		t.Fatalf("cached token introspected %d times, want 1", hitCount("cached"))
	}

	// Shorter token exp caps cache entry lifetime.
	if _, err := verifier.Verify(context.Background(), "short"); err != nil {
		t.Fatalf("Verify(short) error = %v", err)
	}
	// Token exp longer than cache TTL and token without exp.
	if _, err := verifier.Verify(context.Background(), "long"); err != nil {
		t.Fatalf("Verify(long) error = %v", err)
	}
	if _, err := verifier.Verify(context.Background(), "noexp"); err != nil {
		t.Fatalf("Verify(noexp) error = %v", err)
	}
	if hitCount("short") != 1 || hitCount("long") != 1 || hitCount("noexp") != 1 {
		t.Fatal("expected one introspection per token before cache expiry")
	}

	// Move past cache TTL: lookup deletes expired entry, then store sweeps stale entries.
	now = base.Add(31 * time.Second)
	if _, err := verifier.Verify(context.Background(), "cached"); err != nil {
		t.Fatalf("Verify(cached expired) error = %v", err)
	}
	if hitCount("cached") != 2 {
		t.Fatalf("cached token introspected %d times, want 2", hitCount("cached"))
	}
	if _, err := verifier.Verify(context.Background(), "long"); err != nil {
		t.Fatalf("Verify(long after cleanup) error = %v", err)
	}
	if hitCount("long") != 2 {
		t.Fatalf("long token introspected %d times, want 2", hitCount("long"))
	}
}

func TestOAuth2CacheConcurrent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"active": true, "sub": "u", "roles": []string{"admin"},
			"exp": time.Now().Add(time.Hour).Unix(),
		})
	}))
	defer server.Close()
	verifier, err := NewOAuth2Verifier(OAuth2Options{Endpoint: server.URL})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				p, err := verifier.Verify(context.Background(), "same")
				if err != nil || p == nil {
					t.Errorf("Verify() = %+v, %v", p, err)
					return
				}
				p.Roles[0] = "mutated"
				p.Extra["client_id"] = "mutated"
			}
		}()
	}
	wg.Wait()
}

func TestSessionManagerCleanupAndConcurrency(t *testing.T) {
	now := time.Unix(2000, 0)
	manager := NewSessionManager(2 * time.Minute)
	if manager.cleanupInterval != maxSessionCleanupInterval {
		t.Fatalf("cleanupInterval = %v, want %v", manager.cleanupInterval, maxSessionCleanupInterval)
	}
	manager.now = func() time.Time { return now }
	token1, err := manager.Create("u1", []string{"admin"})
	if err != nil {
		t.Fatalf("Create(u1) error = %v", err)
	}
	token2, err := manager.Create("u2", nil)
	if err != nil {
		t.Fatalf("Create(u2) error = %v", err)
	}
	p, err := manager.Verify(context.Background(), token1)
	if err != nil {
		t.Fatalf("Verify(token1) error = %v", err)
	}
	p.Roles[0] = "mutated"
	again, err := manager.Verify(context.Background(), token1)
	if err != nil || again.Roles[0] != "admin" {
		t.Fatalf("Verify(token1 again) = %+v, %v", again, err)
	}
	now = now.Add(3 * time.Minute)
	token3, err := manager.Create("u3", nil)
	if err != nil {
		t.Fatalf("Create(u3) error = %v", err)
	}
	if _, err := manager.Verify(context.Background(), token1); err == nil {
		t.Fatal("Verify(token1 after cleanup) error = nil")
	}
	if _, err := manager.Verify(context.Background(), token2); err == nil {
		t.Fatal("Verify(token2 after cleanup) error = nil")
	}
	if _, err := manager.Verify(context.Background(), token3); err != nil {
		t.Fatalf("Verify(token3) error = %v", err)
	}
	if manager.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", manager.Len())
	}

	concurrent := NewSessionManager(time.Hour)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				token, err := concurrent.Create("user", []string{"role"})
				if err != nil {
					t.Errorf("Create() error = %v", err)
					continue
				}
				if _, err := concurrent.Verify(context.Background(), token); err != nil {
					t.Errorf("Verify() error = %v", err)
				}
				concurrent.Revoke(token)
				_ = concurrent.Len()
			}
		}()
	}
	wg.Wait()
}

func TestJWTSigningMethods(t *testing.T) {
	for _, method := range []string{"HS384", "HS512"} {
		manager, err := NewJWTManager(JWTOptions{
			Secret:        []byte("secret"),
			Issuer:        "issuer",
			SigningMethod: method,
		})
		if err != nil {
			t.Fatalf("NewJWTManager(%s) error = %v", method, err)
		}
		token, err := manager.Generate("user", nil, nil)
		if err != nil {
			t.Fatalf("Generate(%s) error = %v", method, err)
		}
		if p, err := manager.Verify(context.Background(), token); err != nil || p.Subject != "user" {
			t.Fatalf("Verify(%s) = %+v, %v", method, p, err)
		}
	}
	hs384, err := NewJWTManager(JWTOptions{Secret: []byte("secret"), Issuer: "issuer", SigningMethod: "HS384"})
	if err != nil {
		t.Fatal(err)
	}
	hs256, err := NewJWTManager(JWTOptions{Secret: []byte("secret"), Issuer: "issuer"})
	if err != nil {
		t.Fatal(err)
	}
	token256, err := hs256.Generate("user", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hs384.Verify(context.Background(), token256); err == nil {
		t.Fatal("Verify(HS256 with HS384 manager) error = nil")
	}
	if _, err := NewJWTManager(JWTOptions{
		Secret: []byte("secret"), Issuer: "issuer", SigningMethod: "RS256",
	}); err == nil {
		t.Fatal("NewJWTManager(RS256) error = nil")
	}
}

func TestPasswordCost(t *testing.T) {
	hash, err := HashPasswordWithCost("s3cret", bcrypt.MinCost)
	if err != nil {
		t.Fatalf("HashPasswordWithCost() error = %v", err)
	}
	if !VerifyPassword(hash, "s3cret") {
		t.Fatal("VerifyPassword(custom cost hash) = false")
	}
	if _, err := HashPasswordWithCost("s3cret", bcrypt.MaxCost+1); err == nil {
		t.Fatal("HashPasswordWithCost(invalid cost) error = nil")
	}
	if _, err := HashPasswordWithCost("", bcrypt.MinCost); err == nil {
		t.Fatal("HashPasswordWithCost(empty) error = nil")
	}
}

type unavailableVerifier struct{ err error }

func (v unavailableVerifier) Verify(context.Context, string) (*Principal, error) {
	return nil, fmt.Errorf("%w: %w", ErrUnavailable, v.err)
}

func TestChainUnavailable(t *testing.T) {
	invalid := chainErrorVerifier{err: errors.New("invalid token")}
	unavailable := unavailableVerifier{err: errors.New("timeout")}
	_, err := (Chain{Verifiers: []Verifier{invalid, unavailable}}).Verify(context.Background(), "x")
	if err == nil || !IsUnavailable(err) || !errors.Is(err, unavailable.err) || !errors.Is(err, invalid.err) {
		t.Fatalf("Chain.Verify() error = %v, unavailable=%v", err, IsUnavailable(err))
	}
	if IsUnavailable(invalid.err) || IsUnavailable(nil) {
		t.Fatal("IsUnavailable() misclassified plain error")
	}
}
