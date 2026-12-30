package security

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-kratos/kratos/v3/transport"
)

func TestSecurityExtraBranches(t *testing.T) {
	// wildcard origin without credentials
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://any.example")
	CORS(CORSOptions{Enabled: true, AllowedOrigins: []string{"*"}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("wildcard origin = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	// preflight without Access-Control-Request-Headers uses default header list
	pre := httptest.NewRequest(http.MethodOptions, "/x", nil)
	pre.Header.Set("Origin", "https://any.example")
	pre.Header.Set("Access-Control-Request-Method", "GET")
	rec2 := httptest.NewRecorder()
	CORS(CORSOptions{Enabled: true, AllowedOrigins: []string{"*"}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec2, pre)
	if rec2.Code != http.StatusNoContent || rec2.Header().Get("Access-Control-Allow-Headers") == "" {
		t.Fatalf("preflight default headers status=%d headers=%q", rec2.Code, rec2.Header().Get("Access-Control-Allow-Headers"))
	}
	// disallowed method and header are rejected; prefix header and wildcard are accepted
	badMethod := httptest.NewRequest(http.MethodOptions, "/x", nil)
	badMethod.Header.Set("Origin", "https://any.example")
	badMethod.Header.Set("Access-Control-Request-Method", "TRACE")
	rec3 := httptest.NewRecorder()
	CORS(CORSOptions{Enabled: true, AllowedOrigins: []string{"*"}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec3, badMethod)
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("disallowed method status = %d", rec3.Code)
	}
	badHeader := httptest.NewRequest(http.MethodOptions, "/x", nil)
	badHeader.Header.Set("Origin", "https://any.example")
	badHeader.Header.Set("Access-Control-Request-Method", "GET")
	badHeader.Header.Set("Access-Control-Request-Headers", "Content-Type, X-Not-Allowed")
	rec4 := httptest.NewRecorder()
	CORS(CORSOptions{Enabled: true, AllowedOrigins: []string{"*"}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec4, badHeader)
	if rec4.Code != http.StatusForbidden {
		t.Fatalf("disallowed header status = %d", rec4.Code)
	}
	prefixPre := httptest.NewRequest(http.MethodOptions, "/x", nil)
	prefixPre.Header.Set("Origin", "https://any.example")
	prefixPre.Header.Set("Access-Control-Request-Method", "GET")
	prefixPre.Header.Set("Access-Control-Request-Headers", "x-md-global-user, , ")
	rec5 := httptest.NewRecorder()
	CORS(CORSOptions{
		Enabled:        true,
		AllowedOrigins: []string{"*"},
		AllowedHeaders: []string{"", "x-md-global-", "*"},
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec5, prefixPre)
	if rec5.Code != http.StatusNoContent || rec5.Header().Get("Access-Control-Allow-Headers") != "x-md-global-user" {
		t.Fatalf("prefix header preflight status=%d headers=%q", rec5.Code, rec5.Header().Get("Access-Control-Allow-Headers"))
	}
	if !methodAllowed("GET", []string{"*"}) || methodAllowed("POST", []string{"GET"}) {
		t.Fatal("methodAllowed() wrong")
	}
	if !headerAllowed("X-Any", []string{"*"}) || headerAllowed("X-Bad", []string{"Content-Type"}) {
		t.Fatal("headerAllowed() wrong")
	}
	if !headerAllowed("X-MD-Global-User", []string{"x-md-global-"}) || headerAllowed("X-Other", []string{"x-md-global-"}) {
		t.Fatal("headerAllowed() prefix matching wrong")
	}

	// RequestIDMiddleware default header and no transport passthrough
	mw := RequestIDMiddleware("")
	if _, err := mw(func(ctx context.Context, req any) (any, error) { return "pass", nil })(context.Background(), nil); err != nil {
		t.Fatalf("RequestIDMiddleware(no transport) = %v", err)
	}
	tr := &fakeTransport{header: header{}, reply: header{}, op: "/svc/M"}
	ctx := transport.NewServerContext(context.Background(), tr)
	if _, err := mw(func(ctx context.Context, req any) (any, error) {
		if RequestIDFromContext(ctx) == "" {
			t.Fatal("missing generated request id")
		}
		return "ok", nil
	})(ctx, nil); err != nil {
		t.Fatalf("RequestIDMiddleware(default) = %v", err)
	}
	if tr.reply.Get("X-Request-ID") == "" {
		t.Fatal("default request id header not set")
	}
	// MetadataServer with empty prefixes defaults to x-md-
	mdMw := MetadataServer(MetadataOptions{})
	tr2 := &fakeTransport{header: header{"x-md-global-u": {"v"}}, reply: header{}, op: "/svc/M"}
	if _, err := mdMw(func(ctx context.Context, req any) (any, error) { return "ok", nil })(transport.NewServerContext(context.Background(), tr2), nil); err != nil {
		t.Fatalf("MetadataServer(default prefixes) = %v", err)
	}
	// headerValue nil and present
	if headerValue(nil, "X-Request-ID") != "" {
		t.Fatal("headerValue(nil) != empty")
	}
	if got := headerValue(header{"X-Request-ID": {"abc"}}, "x-request-id"); got != "abc" {
		t.Fatalf("headerValue() = %q", got)
	}
}
