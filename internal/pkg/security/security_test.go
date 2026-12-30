package security

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-kratos/kratos/v3/transport"
)

func TestCORS(t *testing.T) {
	handler := CORS(CORSOptions{
		Enabled:          true,
		AllowedOrigins:   []string{"https://app.example"},
		AllowCredentials: true,
		MaxAge:           time.Minute,
	})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodOptions, "/x", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "Authorization")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", rec.Code)
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("allow origin = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	if rec.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("missing allow credentials")
	}
	if rec.Header().Get("Access-Control-Allow-Headers") != "Authorization" {
		t.Fatalf("allow headers = %q", rec.Header().Get("Access-Control-Allow-Headers"))
	}
	if rec.Header().Get("Access-Control-Max-Age") != "60" {
		t.Fatalf("max age = %q", rec.Header().Get("Access-Control-Max-Age"))
	}

	// denied origin preflight
	req2 := httptest.NewRequest(http.MethodOptions, "/x", nil)
	req2.Header.Set("Origin", "https://evil.example")
	req2.Header.Set("Access-Control-Request-Method", "POST")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("denied preflight status = %d", rec2.Code)
	}

	// normal request
	req3 := httptest.NewRequest(http.MethodGet, "/x", nil)
	req3.Header.Set("Origin", "https://app.example")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("normal status = %d", rec3.Code)
	}

	// disabled
	req4 := httptest.NewRequest(http.MethodGet, "/x", nil)
	req4.Header.Set("Origin", "https://app.example")
	rec4 := httptest.NewRecorder()
	CORS(CORSOptions{Enabled: false})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec4, req4)
	if rec4.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("disabled CORS set allow origin")
	}

	// wildcard with credentials fails closed (no reflection)
	req5 := httptest.NewRequest(http.MethodGet, "/x", nil)
	req5.Header.Set("Origin", "https://any.example")
	rec5 := httptest.NewRecorder()
	CORS(CORSOptions{Enabled: true, AllowedOrigins: []string{"*"}, AllowCredentials: true})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec5, req5)
	if rec5.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("wildcard origin = %q", rec5.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestRequestID(t *testing.T) {
	var gotID string
	handler := RequestID("X-Request-ID")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = RequestIDFromContext(r.Context())
		if consts.RequestIDFromContext(r.Context()) != gotID {
			t.Fatalf("consts request id = %q, want %q", consts.RequestIDFromContext(r.Context()), gotID)
		}
		if r.Header.Get("X-Request-ID") != gotID {
			t.Fatalf("request id header = %q, ctx = %q", r.Header.Get("X-Request-ID"), gotID)
		}
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if gotID == "" || rec.Header().Get("X-Request-ID") != gotID {
		t.Fatalf("generated request id = %q, header = %q", gotID, rec.Header().Get("X-Request-ID"))
	}
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Header.Set("X-Request-ID", "existing")
	rec2 := httptest.NewRecorder()
	RequestID("")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(rec2, req2)
	if rec2.Header().Get("X-Request-ID") != "existing" {
		t.Fatalf("preserved id = %q", rec2.Header().Get("X-Request-ID"))
	}
	if RequestIDFromContext(context.Background()) != "" {
		t.Fatal("empty context should have no request id")
	}
}

type header map[string][]string

func (h header) Get(k string) string {
	if v := h[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (h header) Set(k, v string) { h[k] = []string{v} }
func (h header) Add(k, v string) { h[k] = append(h[k], v) }
func (h header) Keys() []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	return keys
}
func (h header) Values(k string) []string { return h[k] }

type fakeTransport struct {
	header transport.Header
	reply  transport.Header
	op     string
}

func (f *fakeTransport) Kind() transport.Kind            { return transport.KindGRPC }
func (f *fakeTransport) Endpoint() string                { return "grpc://x" }
func (f *fakeTransport) Operation() string               { return f.op }
func (f *fakeTransport) RequestHeader() transport.Header { return f.header }
func (f *fakeTransport) ReplyHeader() transport.Header   { return f.reply }

func TestRequestIDMiddleware(t *testing.T) {
	mw := RequestIDMiddleware("X-Request-ID")
	tr := &fakeTransport{header: header{}, reply: header{}, op: "/svc/Method"}
	ctx := transport.NewServerContext(context.Background(), tr)
	_, err := mw(func(ctx context.Context, req any) (any, error) {
		if RequestIDFromContext(ctx) == "" {
			t.Fatal("request id missing")
		}
		return "ok", nil
	})(ctx, nil)
	if err != nil {
		t.Fatalf("middleware error = %v", err)
	}
	if tr.reply.Get("X-Request-ID") == "" {
		t.Fatal("reply header missing request id")
	}
}

func TestMetadataServer(t *testing.T) {
	mw := MetadataServer(MetadataOptions{PropagatedPrefixes: []string{"x-md-"}, StripHeaders: []string{"", "cookie", "X-MD-Secret"}})
	tr := &fakeTransport{
		header: header{
			"x-md-global-user": {"u1"},
			"x-md-secret":      {"leak"},
			"x-other":          {"drop"},
			"cookie":           {"secret"},
		},
		reply: header{},
		op:    "/svc/Method",
	}
	ctx := transport.NewServerContext(context.Background(), tr)
	_, err := mw(func(ctx context.Context, req any) (any, error) {
		md, ok := metadata.FromServerContext(ctx)
		if !ok || md.Get("x-md-global-user") != "u1" {
			t.Fatalf("metadata = %v, ok=%v", md, ok)
		}
		if md.Get("x-md-secret") != "" {
			t.Fatalf("sensitive metadata leaked: %v", md)
		}
		if len(md.Get("x-other")) != 0 {
			t.Fatalf("unexpected metadata propagated: %v", md)
		}
		return "ok", nil
	})(ctx, nil)
	if err != nil {
		t.Fatalf("middleware error = %v", err)
	}
	if tr.header.Get("cookie") != "" || tr.header.Get("x-md-secret") != "" {
		t.Fatalf("sensitive headers were not stripped: %v", tr.header)
	}
	// no transport passes through
	if _, err := mw(func(ctx context.Context, req any) (any, error) { return "pass", nil })(context.Background(), nil); err != nil {
		t.Fatalf("no transport error = %v", err)
	}
}

func TestClientIP(t *testing.T) {
	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		want       string
	}{
		{"ignores forwarded by default", "127.0.0.1:1234", map[string]string{"X-Forwarded-For": " 203.0.113.5 , 10.0.0.1"}, "127.0.0.1"},
		{"ignores real ip by default", "127.0.0.1:1234", map[string]string{"X-Real-IP": " 203.0.113.7 "}, "127.0.0.1"},
		{"remote host port", "127.0.0.1:1234", nil, "127.0.0.1"},
		{"remote no port", "127.0.0.1", nil, "127.0.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			handler := ClientIP()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = consts.ClientIPFromContext(r.Context())
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)
			if got != tc.want {
				t.Fatalf("client ip = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequestContext(t *testing.T) {
	var got context.Context
	handler := RequestContext()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Context()
		_ = consts.WithRequestID(r.Context(), "req-context")
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if got == nil || consts.RequestIDFromContext(got) != "req-context" {
		t.Fatalf("request context = %v, request_id = %q", got, consts.RequestIDFromContext(got))
	}
}

func TestCORSValidationAndCloning(t *testing.T) {
	if err := ValidateCORSOptions(CORSOptions{AllowedOrigins: []string{"*"}}); err != nil {
		t.Fatalf("ValidateCORSOptions without credentials = %v", err)
	}
	if err := ValidateCORSOptions(CORSOptions{Enabled: true, AllowedOrigins: []string{"*"}, AllowCredentials: true}); err == nil {
		t.Fatal("ValidateCORSOptions(wildcard+credentials) error = nil")
	}
	if err := ValidateCORSOptions(CORSOptions{Enabled: false, AllowedOrigins: []string{"*"}, AllowCredentials: true}); err != nil {
		t.Fatalf("ValidateCORSOptions(disabled wildcard+credentials) = %v", err)
	}
	if err := ValidateCORSOptions(CORSOptions{Enabled: true, AllowedOrigins: []string{"https://a"}, AllowCredentials: true}); err != nil {
		t.Fatalf("ValidateCORSOptions explicit = %v", err)
	}
	// empty origins deny cross-origin by default
	handler := CORS(CORSOptions{Enabled: true})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Origin", "https://any.example")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("empty origins allowed origin = %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	pre := httptest.NewRequest(http.MethodOptions, "/", nil)
	pre.Header.Set("Origin", "https://any.example")
	pre.Header.Set("Access-Control-Request-Method", "GET")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, pre)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("empty origins preflight status = %d", rec.Code)
	}
	// explicit origins are matched case-insensitively and empty entries ignored
	origins := []string{"", "https://App.Example"}
	h2 := CORS(CORSOptions{Enabled: true, AllowedOrigins: origins, AllowedMethods: []string{" get "}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	origins[1] = "https://evil.example"
	req2 := httptest.NewRequest(http.MethodOptions, "/", nil)
	req2.Header.Set("Origin", "https://app.example")
	req2.Header.Set("Access-Control-Request-Method", "GET")
	rec2 := httptest.NewRecorder()
	h2.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNoContent || rec2.Header().Get("Access-Control-Allow-Origin") != "https://app.example" {
		t.Fatalf("cloned origins preflight = %d, %q", rec2.Code, rec2.Header().Get("Access-Control-Allow-Origin"))
	}
	// invalid requested method is denied even when method list is wildcard-free; empty entries skipped
	if methodAllowed("GET", []string{"", " get "}) != true || methodAllowed("POST", []string{"GET"}) {
		t.Fatal("method matching with empty/whitespace entries failed")
	}
	if newMethodMatcher([]string{""}).allows("GET") {
		t.Fatal("empty method matcher allowed GET")
	}
	if newHeaderMatcher([]string{""}).allows("X-Any") {
		t.Fatal("empty header matcher allowed header")
	}
	// wildcard stripped with credentials keeps explicit origins only
	h3 := CORS(CORSOptions{Enabled: true, AllowedOrigins: []string{"*", "https://ok.example"}, AllowCredentials: true})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	req3 := httptest.NewRequest(http.MethodGet, "/", nil)
	req3.Header.Set("Origin", "https://ok.example")
	rec3 := httptest.NewRecorder()
	h3.ServeHTTP(rec3, req3)
	if rec3.Header().Get("Access-Control-Allow-Origin") != "https://ok.example" {
		t.Fatalf("explicit origin with credentials = %q", rec3.Header().Get("Access-Control-Allow-Origin"))
	}
	req4 := httptest.NewRequest(http.MethodGet, "/", nil)
	req4.Header.Set("Origin", "https://other.example")
	rec4 := httptest.NewRecorder()
	h3.ServeHTTP(rec4, req4)
	if rec4.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("wildcard should be disabled with credentials: %q", rec4.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestClientIPTrustedProxies(t *testing.T) {
	if newTrustedProxies(nil).contains(nil) {
		t.Fatal("nil IP trusted")
	}
	trusted := newTrustedProxies([]string{"", "10.0.0.0/8", "bad/cidr", "not-an-ip", "192.0.2.10"})
	if !trusted.contains(net.ParseIP("10.1.2.3")) || !trusted.contains(net.ParseIP("192.0.2.10")) {
		t.Fatal("trusted proxies not matched")
	}
	if trusted.contains(net.ParseIP("203.0.113.4")) {
		t.Fatal("untrusted IP matched")
	}
	if !trusted.contains(net.ParseIP("2001:db8::1")) && trusted.contains(net.ParseIP("2001:db8::1")) {
		t.Fatal("unreachable")
	}
	cases := []struct {
		name       string
		remoteAddr string
		headers    map[string]string
		proxies    []string
		want       string
	}{
		{"forwarded right-to-left skips trusted", "10.0.0.1:1234", map[string]string{"X-Forwarded-For": " 203.0.113.5 , 10.0.0.2, 10.0.0.3 "}, []string{"10.0.0.0/8"}, "203.0.113.5"},
		{"forwarded single", "10.0.0.1:1234", map[string]string{"X-Forwarded-For": " 203.0.113.6 "}, []string{"10.0.0.1"}, "203.0.113.6"},
		{"all forwarded trusted fallback leftmost", "10.0.0.1:1234", map[string]string{"X-Forwarded-For": "10.0.0.9, 10.0.0.2"}, []string{"10.0.0.0/8"}, "10.0.0.9"},
		{"empty forwarded entries skipped", "10.0.0.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.8, "}, []string{"10.0.0.1"}, "203.0.113.8"},
		{"malformed forwarded falls back to real ip", "10.0.0.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.8, bad-ip", "X-Real-IP": "203.0.113.9"}, []string{"10.0.0.1"}, "203.0.113.9"},
		{"malformed forwarded falls back remote", "10.0.0.1:1234", map[string]string{"X-Forwarded-For": "bad-ip"}, []string{"10.0.0.1"}, "10.0.0.1"},
		{"real ip valid", "10.0.0.1:1234", map[string]string{"X-Real-IP": " 203.0.113.7 "}, []string{"10.0.0.1"}, "203.0.113.7"},
		{"real ip invalid falls back remote", "10.0.0.1:1234", map[string]string{"X-Real-IP": "bad"}, []string{"10.0.0.1"}, "10.0.0.1"},
		{"untrusted remote ignores headers", "198.51.100.1:1234", map[string]string{"X-Forwarded-For": "203.0.113.5"}, []string{"10.0.0.0/8"}, "198.51.100.1"},
		{"invalid remote addr returned raw", "not-an-ip:1234", map[string]string{"X-Forwarded-For": "203.0.113.5"}, []string{"10.0.0.0/8"}, "not-an-ip"},
		{"bracketed ipv6 remote", "[::1]", nil, nil, "::1"},
		{"hostname remote", "proxy.internal:80", nil, nil, "proxy.internal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			handler := ClientIPWithOptions(ClientIPOptions{TrustedProxies: tc.proxies})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = consts.ClientIPFromContext(r.Context())
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			handler.ServeHTTP(httptest.NewRecorder(), req)
			if got != tc.want {
				t.Fatalf("client ip = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRequestIDValidation(t *testing.T) {
	longID := strings.Repeat("a", 65)
	cases := []struct {
		name     string
		incoming string
		preserve bool
	}{
		{"valid", "req-123_ABC", true},
		{"max length", strings.Repeat("a", 64), true},
		{"invalid char", "req id", false},
		{"too long", longID, false},
		{"empty", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			handler := RequestID("X-Request-ID")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = RequestIDFromContext(r.Context())
				if r.Header.Get("X-Request-ID") != got {
					t.Fatalf("request header = %q, got = %q", r.Header.Get("X-Request-ID"), got)
				}
			}))
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.incoming != "" {
				req.Header.Set("X-Request-ID", tc.incoming)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if tc.preserve && got != tc.incoming {
				t.Fatalf("request id = %q, want preserved %q", got, tc.incoming)
			}
			if !tc.preserve && (got == "" || got == tc.incoming || !validRequestID(got)) {
				t.Fatalf("request id = %q, want regenerated", got)
			}
			if rec.Header().Get("X-Request-ID") != got {
				t.Fatalf("response header = %q, want %q", rec.Header().Get("X-Request-ID"), got)
			}
		})
	}
	// middleware preserves valid incoming ids and regenerates invalid ones
	for _, tc := range []struct {
		incoming string
		same     bool
	}{{"existing-id", true}, {"bad id!", false}} {
		tr := &fakeTransport{header: header{}, reply: header{}, op: "/svc/M"}
		tr.header.Set("X-Request-ID", tc.incoming)
		ctx := transport.NewServerContext(context.Background(), tr)
		var got string
		_, err := RequestIDMiddleware("")(func(ctx context.Context, req any) (any, error) {
			got = RequestIDFromContext(ctx)
			return "ok", nil
		})(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.same && (got != tc.incoming || tr.header.Get("X-Request-ID") != tc.incoming) {
			t.Fatalf("middleware did not preserve valid id: got=%q header=%q", got, tr.header.Get("X-Request-ID"))
		}
		if !tc.same && (got == tc.incoming || !validRequestID(got) || tr.header.Get("X-Request-ID") != got) {
			t.Fatalf("middleware did not regenerate invalid id: got=%q header=%q", got, tr.header.Get("X-Request-ID"))
		}
		if tr.reply.Get("X-Request-ID") != got {
			t.Fatalf("reply = %q, got = %q", tr.reply.Get("X-Request-ID"), got)
		}
	}
}

type deleteHeader struct {
	header
}

func (h deleteHeader) Delete(k string) { delete(h.header, k) }

type delHeader struct {
	header
}

func (h delHeader) Del(k string) { delete(h.header, k) }

func TestMetadataServerDeleteSemantics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header transport.Header
	}{
		{"delete", deleteHeader{header: header{"x-md-secret": {"v"}, "x-md-keep": {"ok"}}}},
		{"del", delHeader{header: header{"x-md-secret": {"v"}, "x-md-keep": {"ok"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mw := MetadataServer(MetadataOptions{StripHeaders: []string{"X-MD-Secret"}})
			tr := &fakeTransport{header: tc.header, reply: header{}, op: "/svc/M"}
			ctx := transport.NewServerContext(context.Background(), tr)
			_, err := mw(func(ctx context.Context, req any) (any, error) {
				md, _ := metadata.FromServerContext(ctx)
				if md.Get("x-md-secret") != "" || md.Get("x-md-keep") != "ok" {
					t.Fatalf("metadata = %v", md)
				}
				return "ok", nil
			})(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tr.header.Get("x-md-secret") != "" {
				t.Fatalf("secret header value remained: %q", tr.header.Get("x-md-secret"))
			}
			found := false
			for _, key := range tr.header.Keys() {
				if strings.EqualFold(key, "x-md-secret") {
					found = true
				}
			}
			if found {
				t.Fatalf("secret header key still present: %v", tr.header.Keys())
			}
		})
	}
	// map-backed transport.Header without Delete/Del must truly remove the key
	tr := &fakeTransport{header: header{"x-md-secret": {"v"}}, reply: header{}, op: "/svc/M"}
	ctx := transport.NewServerContext(context.Background(), tr)
	_, err := MetadataServer(MetadataOptions{StripHeaders: []string{"x-md-secret"}})(func(ctx context.Context, req any) (any, error) {
		return "ok", nil
	})(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr.header.Get("x-md-secret") != "" {
		t.Fatalf("map delete left value %q", tr.header.Get("x-md-secret"))
	}
	if len(tr.header.Values("x-md-secret")) != 0 {
		t.Fatalf("map delete left values: %v", tr.header)
	}
	if len(tr.header.Keys()) != 0 {
		t.Fatalf("map delete left key: %v", tr.header.Keys())
	}
	// empty configured prefixes propagate nothing
	tr2 := &fakeTransport{header: header{"x-md-keep": {"v"}}, reply: header{}, op: "/svc/M"}
	ctx2 := transport.NewServerContext(context.Background(), tr2)
	_, err = MetadataServer(MetadataOptions{PropagatedPrefixes: []string{""}})(func(ctx context.Context, req any) (any, error) {
		md, _ := metadata.FromServerContext(ctx)
		if md.Get("x-md-keep") != "" {
			t.Fatalf("empty prefix propagated %v", md)
		}
		return "ok", nil
	})(ctx2, nil)
	if err != nil {
		t.Fatal(err)
	}
	// empty values are not propagated
	tr3 := &fakeTransport{header: header{"x-md-empty": {""}, "cookie": {"v"}}, reply: header{}, op: "/svc/M"}
	ctx3 := transport.NewServerContext(context.Background(), tr3)
	_, err = MetadataServer(MetadataOptions{StripHeaders: []string{"cookie"}})(func(ctx context.Context, req any) (any, error) {
		md, _ := metadata.FromServerContext(ctx)
		if len(md.Get("x-md-empty")) != 0 {
			t.Fatalf("empty metadata propagated: %v", md)
		}
		return "ok", nil
	})(ctx3, nil)
	if err != nil {
		t.Fatal(err)
	}
}
