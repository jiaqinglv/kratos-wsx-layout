package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	"github.com/golang-jwt/jwt/v5"
)

func TestDefaultTokenShape(t *testing.T) {
	cases := []struct {
		token string
		want  TokenShape
	}{
		{"", TokenShapeOpaque},
		{"opaque-token", TokenShapeOpaque},
		{"a.b", TokenShapeOpaque},
		{"a.b.c", TokenShapeJWT},
		{".b.c", TokenShapeOpaque},
		{"a..c", TokenShapeOpaque},
		{"a.b.", TokenShapeOpaque},
		{"a.b.c.d", TokenShapeOpaque},
		{"a+b.c.d", TokenShapeOpaque},
		{"a.b.c=", TokenShapeOpaque},
		{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1In0.c2lnXzEyMy1YWJj", TokenShapeJWT},
	}
	for _, tc := range cases {
		if got := DefaultTokenShape(tc.token); got != tc.want {
			t.Errorf("DefaultTokenShape(%q) = %v, want %v", tc.token, got, tc.want)
		}
	}
}

func TestOAuth2SupportsTokenShape(t *testing.T) {
	verifier, err := NewOAuth2Verifier(OAuth2Options{Endpoint: "http://idp.test/introspect"})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}
	if !verifier.SupportsTokenShape(TokenShapeOpaque) {
		t.Fatal("OAuth2Verifier rejected opaque token")
	}
	if verifier.SupportsTokenShape(TokenShapeJWT) {
		t.Fatal("OAuth2Verifier accepted JWT-shaped token")
	}
}

func TestChainJWTShapedSkipsOAuth2(t *testing.T) {
	var oauthHits atomic.Int64
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauthHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "alice"})
	}))
	defer idp.Close()
	oauth, err := NewOAuth2Verifier(OAuth2Options{Endpoint: idp.URL})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}
	manager, err := NewJWTManager(JWTOptions{Secret: []byte("secret"), Issuer: "issuer", TTL: time.Hour})
	if err != nil {
		t.Fatalf("NewJWTManager() error = %v", err)
	}
	var jwtCalls, sessionCalls atomic.Int64
	jwtFail := verifierFunc(func(context.Context, string) (*Principal, error) {
		jwtCalls.Add(1)
		return nil, errors.New("invalid jwt")
	})
	sessionFail := verifierFunc(func(context.Context, string) (*Principal, error) {
		sessionCalls.Add(1)
		return nil, errors.New("invalid session")
	})
	chain := Chain{Verifiers: []Verifier{jwtFail, sessionFail, oauth}}

	jwtShapedInvalid := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1In0.invalidsig"
	_, err = chain.Verify(context.Background(), jwtShapedInvalid)
	if err == nil {
		t.Fatal("Chain.Verify(invalid JWT) error = nil")
	}
	if oauthHits.Load() != 0 {
		t.Fatalf("OAuth2 introspection hits = %d, want 0 for JWT-shaped token", oauthHits.Load())
	}
	if jwtCalls.Load() != 1 || sessionCalls.Load() != 1 {
		t.Fatalf("local verifier calls = jwt:%d session:%d, want 1/1", jwtCalls.Load(), sessionCalls.Load())
	}
	if IsUnavailable(err) {
		t.Fatalf("invalid JWT error classified unavailable: %v", err)
	}

	// Server must map the JWT-shaped failure to 401, never leak cause.
	_, err = Server(MiddlewareOptions{Enabled: true, Verifier: chain})(
		func(context.Context, any) (any, error) { return "ok", nil },
	)(authTestContext(t, jwtShapedInvalid), nil)
	if err == nil || errs.Normalize(err).Code() != http.StatusUnauthorized {
		t.Fatalf("Server(invalid JWT) = %v, code=%d", err, errs.Normalize(err).Code())
	}

	// Real JWT verifier still authenticates valid tokens through the chain.
	valid, err := manager.Generate("bob", nil, nil)
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	realChain := Chain{Verifiers: []Verifier{manager, sessionFail, oauth}}
	if p, err := realChain.Verify(context.Background(), valid); err != nil || p.Subject != "bob" {
		t.Fatalf("Chain.Verify(valid JWT) = %+v, %v", p, err)
	}
	if oauthHits.Load() != 0 {
		t.Fatalf("OAuth2 introspection hits after valid JWT = %d, want 0", oauthHits.Load())
	}
}

func TestChainOpaqueUsesOAuth2(t *testing.T) {
	var oauthHits atomic.Int64
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauthHits.Add(1)
		_ = r.ParseForm()
		if r.Form.Get("token") == "good-opaque" {
			_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "alice"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
	}))
	defer idp.Close()
	oauth, err := NewOAuth2Verifier(OAuth2Options{Endpoint: idp.URL})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}
	localFail := verifierFunc(func(context.Context, string) (*Principal, error) {
		return nil, errors.New("invalid local token")
	})
	chain := Chain{Verifiers: []Verifier{localFail, oauth}}
	p, err := chain.Verify(context.Background(), "good-opaque")
	if err != nil || p.Subject != "alice" || p.Provider != "oauth2" {
		t.Fatalf("Chain.Verify(opaque) = %+v, %v", p, err)
	}
	if oauthHits.Load() != 1 {
		t.Fatalf("OAuth2 introspection hits = %d, want 1", oauthHits.Load())
	}

	// Inactive opaque token is a plain authentication failure.
	_, err = chain.Verify(context.Background(), "bad-opaque")
	if err == nil || IsUnavailable(err) {
		t.Fatalf("Chain.Verify(inactive opaque) = %v, unavailable=%v", err, IsUnavailable(err))
	}
	if oauthHits.Load() != 2 {
		t.Fatalf("OAuth2 introspection hits = %d, want 2", oauthHits.Load())
	}
}

func TestChainOAuth2UnavailableAndAggregation(t *testing.T) {
	failingIDP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failingIDP.Close()
	oauth, err := NewOAuth2Verifier(OAuth2Options{Endpoint: failingIDP.URL})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}
	localErr := errors.New("local invalid")
	localFail := verifierFunc(func(context.Context, string) (*Principal, error) {
		return nil, localErr
	})
	chain := Chain{Verifiers: []Verifier{localFail, oauth}}
	_, err = chain.Verify(context.Background(), "opaque-token")
	if err == nil || !IsUnavailable(err) || !errors.Is(err, localErr) {
		t.Fatalf("Chain.Verify(oauth2 outage) = %v, unavailable=%v", err, IsUnavailable(err))
	}
	if IsUnavailable(localErr) {
		t.Fatal("IsUnavailable(localErr) = true")
	}

	// Server maps OAuth2 outage to 503 without leaking cause in message.
	_, err = Server(MiddlewareOptions{Enabled: true, Verifier: chain})(
		func(context.Context, any) (any, error) { return "ok", nil },
	)(authTestContext(t, "opaque-token"), nil)
	if err == nil || errs.Normalize(err).Code() != http.StatusServiceUnavailable {
		t.Fatalf("Server(oauth2 outage) = %v, code=%d", err, errs.Normalize(err).Code())
	}
}

func TestChainTokenShapeOverrideAndSkipAll(t *testing.T) {
	var oauthHits atomic.Int64
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oauthHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "sub": "alice"})
	}))
	defer idp.Close()
	oauth, err := NewOAuth2Verifier(OAuth2Options{Endpoint: idp.URL})
	if err != nil {
		t.Fatalf("NewOAuth2Verifier() error = %v", err)
	}

	// Override: treat opaque token as JWT-shaped, so OAuth2 is skipped and no
	// applicable verifier remains.
	skipOpaque := Chain{
		Verifiers:  []Verifier{oauth},
		TokenShape: func(string) TokenShape { return TokenShapeJWT },
	}
	if _, err := skipOpaque.Verify(context.Background(), "opaque"); err == nil {
		t.Fatal("Chain.Verify(all skipped) error = nil")
	}
	if oauthHits.Load() != 0 {
		t.Fatalf("OAuth2 hits = %d, want 0 when skipped", oauthHits.Load())
	}

	// Override: treat a JWT-shaped token as opaque, routing it to OAuth2.
	routeJWT := Chain{
		Verifiers:  []Verifier{oauth},
		TokenShape: func(string) TokenShape { return TokenShapeOpaque },
	}
	jwtShaped := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ1In0.sig"
	if p, err := routeJWT.Verify(context.Background(), jwtShaped); err != nil || p.Subject != "alice" {
		t.Fatalf("Chain.Verify(override) = %+v, %v", p, err)
	}
	if oauthHits.Load() != 1 {
		t.Fatalf("OAuth2 hits = %d, want 1 with override", oauthHits.Load())
	}
}

func TestJWTClaimBaseline(t *testing.T) {
	now := time.Unix(1700000000, 0)
	manager, err := NewJWTManager(JWTOptions{
		Secret: []byte("secret"),
		Issuer: "issuer",
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewJWTManager() error = %v", err)
	}

	// Issuer mismatch is rejected.
	wrongIssuer, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "other-issuer",
			Subject:   "user",
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
	}).SignedString([]byte("secret"))
	if err != nil {
		t.Fatalf("sign wrong issuer: %v", err)
	}
	if _, err := manager.Verify(context.Background(), wrongIssuer); err == nil {
		t.Fatal("Verify(wrong issuer) error = nil")
	}

	// Wrong secret is rejected.
	wrongSecret, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "issuer",
			Subject:   "user",
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
	}).SignedString([]byte("other-secret"))
	if err != nil {
		t.Fatalf("sign wrong secret: %v", err)
	}
	if _, err := manager.Verify(context.Background(), wrongSecret); err == nil {
		t.Fatal("Verify(wrong secret) error = nil")
	}

	// Missing exp is rejected.
	noExp, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:  "issuer",
			Subject: "user",
		},
	}).SignedString([]byte("secret"))
	if err != nil {
		t.Fatalf("sign no exp: %v", err)
	}
	if _, err := manager.Verify(context.Background(), noExp); err == nil {
		t.Fatal("Verify(missing exp) error = nil")
	}

	// Disallowed algorithm (HS384 when manager allows HS256) is rejected.
	hs384Token, err := jwt.NewWithClaims(jwt.SigningMethodHS384, jwtClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "issuer",
			Subject:   "user",
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		},
	}).SignedString([]byte("secret"))
	if err != nil {
		t.Fatalf("sign HS384: %v", err)
	}
	if _, err := manager.Verify(context.Background(), hs384Token); err == nil {
		t.Fatal("Verify(disallowed alg) error = nil")
	}
	if _, err := manager.Verify(context.Background(), wrongIssuer); err == nil || IsUnavailable(err) {
		t.Fatalf("plain JWT error = %v, unavailable=%v", err, IsUnavailable(err))
	}
}
