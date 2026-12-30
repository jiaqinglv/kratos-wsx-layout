package security

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"kratos-wsx-layout/internal/pkg/consts"
	"github.com/go-kratos/kratos/v3/metadata"
	"github.com/go-kratos/kratos/v3/transport"
	grpcmetadata "google.golang.org/grpc/metadata"
)

type kindTransport struct {
	kind   transport.Kind
	header transport.Header
	reply  transport.Header
	op     string
}

func (t *kindTransport) Kind() transport.Kind            { return t.kind }
func (t *kindTransport) Endpoint() string                { return "x" }
func (t *kindTransport) Operation() string               { return t.op }
func (t *kindTransport) RequestHeader() transport.Header { return t.header }
func (t *kindTransport) ReplyHeader() transport.Header   { return t.reply }

type httpReqTransport struct {
	kindTransport
	req *http.Request
}

func (t *httpReqTransport) Request() *http.Request { return t.req }

type structHeader struct {
	values map[string][]string
}

func (h *structHeader) Get(key string) string {
	if vals := h.values[key]; len(vals) > 0 {
		return vals[0]
	}
	return ""
}

func (h *structHeader) Set(key, value string) {
	if h.values == nil {
		h.values = map[string][]string{}
	}
	h.values[key] = []string{value}
}

func (h *structHeader) Add(key, value string) {
	if h.values == nil {
		h.values = map[string][]string{}
	}
	h.values[key] = append(h.values[key], value)
}

func (h *structHeader) Keys() []string {
	keys := make([]string, 0, len(h.values))
	for key := range h.values {
		keys = append(keys, key)
	}
	return keys
}

func (h *structHeader) Values(key string) []string { return h.values[key] }

type sharedMD grpcmetadata.MD

func (m sharedMD) Get(key string) string {
	vals := grpcmetadata.MD(m).Get(key)
	if len(vals) > 0 {
		return vals[0]
	}
	return ""
}

func (m sharedMD) Set(key, value string) { grpcmetadata.MD(m).Set(key, value) }

func (m sharedMD) Add(key, value string) { grpcmetadata.MD(m).Append(key, value) }

func (m sharedMD) Keys() []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func (m sharedMD) Values(key string) []string { return grpcmetadata.MD(m).Get(key) }

func httpHeaderKeys(h http.Header) []string {
	keys := make([]string, 0, len(h))
	for key := range h {
		keys = append(keys, key)
	}
	return keys
}

func hasHeaderKey(keys []string, target string) bool {
	for _, key := range keys {
		if strings.EqualFold(key, target) {
			return true
		}
	}
	return false
}

func TestMetadataServerRealHTTPCarrier(t *testing.T) {
	// Real Kratos HTTP carrier is a named map sharing the underlying request Header.
	req := httptest.NewRequest(http.MethodGet, "/svc/M", nil)
	req.Header = http.Header{
		"X-MD-Secret": {"leak"},
		"x-md-lower":  {"leak2"},
		"X-MD-Keep":   {"ok"},
		"Cookie":      {"secret"},
	}
	tr := &httpReqTransport{
		kindTransport: kindTransport{
			kind:   transport.KindHTTP,
			header: header(req.Header),
			reply:  header(http.Header{}),
			op:     "/svc/M",
		},
		req: req,
	}
	ctx := transport.NewServerContext(context.Background(), tr)
	_, err := MetadataServer(MetadataOptions{
		PropagatedPrefixes: []string{"x-md-"},
		StripHeaders:       []string{"X-MD-Secret", "x-md-lower", "cookie"},
	})(func(ctx context.Context, req any) (any, error) {
		md, ok := metadata.FromServerContext(ctx)
		if !ok || md.Get("x-md-keep") != "ok" {
			t.Fatalf("metadata = %v, ok=%v", md, ok)
		}
		if len(md.Get("x-md-secret")) != 0 || len(md.Get("x-md-lower")) != 0 {
			t.Fatalf("sensitive metadata propagated: %v", md)
		}
		return "ok", nil
	})(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"X-MD-Secret", "x-md-lower", "Cookie"} {
		if hasHeaderKey(httpHeaderKeys(req.Header), key) || hasHeaderKey(tr.header.Keys(), key) {
			t.Fatalf("sensitive header %q still present: req=%v carrier=%v", key, req.Header, tr.header.Keys())
		}
	}
	if _, exists := req.Header["X-MD-Secret"]; exists {
		t.Fatal("sensitive header left empty key in request header map")
	}
	if values := req.Header["X-MD-Keep"]; len(values) != 1 || values[0] != "ok" {
		t.Fatalf("safe header changed: %v", req.Header)
	}

	// When request and carrier do not share a map, both are cleaned.
	req2 := httptest.NewRequest(http.MethodGet, "/svc/M", nil)
	carrier2 := header{"X-MD-Secret": {"leak"}, "X-MD-Keep": {"ok"}}
	tr2 := &httpReqTransport{
		kindTransport: kindTransport{kind: transport.KindHTTP, header: carrier2, reply: header{}, op: "/svc/M"},
		req:           req2,
	}
	if _, err := MetadataServer(MetadataOptions{StripHeaders: []string{"X-MD-Secret"}})(
		func(context.Context, any) (any, error) { return "ok", nil },
	)(transport.NewServerContext(context.Background(), tr2), nil); err != nil {
		t.Fatal(err)
	}
	if hasHeaderKey(carrier2.Keys(), "X-MD-Secret") {
		t.Fatalf("carrier key remained: %v", carrier2.Keys())
	}

	// HTTP carriers without Request() and transports whose Request() is nil fall
	// back to true deletion on map-backed headers.
	for _, tc := range []struct {
		name string
		tr   transport.Transporter
	}{
		{"no request method", &kindTransport{kind: transport.KindHTTP, header: header{"X-MD-Secret": {"v"}}, reply: header{}, op: "/svc/M"}},
		{"nil request", &httpReqTransport{kindTransport: kindTransport{kind: transport.KindHTTP, header: header{"X-MD-Secret": {"v"}}, reply: header{}, op: "/svc/M"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := transport.NewServerContext(context.Background(), tc.tr)
			if _, err := MetadataServer(MetadataOptions{StripHeaders: []string{"X-MD-Secret"}})(
				func(context.Context, any) (any, error) { return "ok", nil },
			)(ctx, nil); err != nil {
				t.Fatal(err)
			}
			if hasHeaderKey(tc.tr.RequestHeader().Keys(), "X-MD-Secret") {
				t.Fatalf("header key remained: %v", tc.tr.RequestHeader().Keys())
			}
		})
	}
}

func TestMetadataServerRealGRPCCarrier(t *testing.T) {
	// Kratos gRPC headerCarrier shares the map returned from incoming metadata.
	md := grpcmetadata.MD{
		"x-md-secret": {"leak"},
		"x-md-keep":   {"ok"},
		"cookie":      {"secret"},
	}
	ctx := grpcmetadata.NewIncomingContext(context.Background(), md)
	tr := &kindTransport{
		kind:   transport.KindGRPC,
		header: sharedMD(md),
		reply:  header{},
		op:     "/svc/M",
	}
	ctx = transport.NewServerContext(ctx, tr)
	_, err := MetadataServer(MetadataOptions{
		PropagatedPrefixes: []string{"x-md-"},
		StripHeaders:       []string{"X-MD-Secret", "cookie"},
	})(func(ctx context.Context, req any) (any, error) {
		kratosMD, ok := metadata.FromServerContext(ctx)
		if !ok || kratosMD.Get("x-md-keep") != "ok" || len(kratosMD.Get("x-md-secret")) != 0 {
			t.Fatalf("kratos metadata = %v, ok=%v", kratosMD, ok)
		}
		incoming, ok := grpcmetadata.FromIncomingContext(ctx)
		if !ok || len(incoming.Get("x-md-secret")) != 0 || len(incoming.Get("cookie")) != 0 {
			t.Fatalf("grpc incoming metadata leaked: %v, ok=%v", incoming, ok)
		}
		if len(incoming.Get("x-md-keep")) == 0 {
			t.Fatalf("grpc incoming metadata lost safe key: %v", incoming)
		}
		return "ok", nil
	})(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.header.Keys()) != 1 || tr.header.Keys()[0] != "x-md-keep" {
		t.Fatalf("grpc carrier keys = %v, want only x-md-keep", tr.header.Keys())
	}
	if _, exists := md["x-md-secret"]; exists {
		t.Fatal("grpc carrier map still contains sensitive key")
	}
}

func TestStripMetadataHelpers(t *testing.T) {
	// HTTP helper guards and case-insensitive true deletion.
	StripHTTPHeaders(nil, "X-Secret")
	StripHTTPHeaders(&http.Request{}, "X-Secret")
	deleteHTTPHeaderKey(nil, "X-Secret")
	deleteHTTPHeaderKey(http.Header{}, "")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header["x-mixed-Case"] = []string{"v"}
	req.Header.Set("X-Keep", "ok")
	StripHTTPHeaders(req, " X-MIXED-CASE ", "")
	if hasHeaderKey(httpHeaderKeys(req.Header), "x-mixed-case") {
		t.Fatalf("mixed case header remained: %v", req.Header)
	}
	if req.Header.Get("X-Keep") != "ok" {
		t.Fatalf("safe header removed: %v", req.Header)
	}

	// gRPC helper returns a cleaned context copy without touching unrelated metadata.
	if ctx := StripGRPCMetadata(nil, "x-secret"); ctx == nil {
		t.Fatal("StripGRPCMetadata(nil) = nil")
	}
	plain := context.Background()
	if ctx := StripGRPCMetadata(plain, "x-secret"); ctx == nil {
		t.Fatal("StripGRPCMetadata(no metadata) returned nil")
	}
	md := grpcmetadata.MD{"x-secret": {"v"}, "x-keep": {"ok"}}
	ctx := grpcmetadata.NewIncomingContext(context.Background(), md)
	cleaned := StripGRPCMetadata(ctx, "X-Secret", "")
	incoming, ok := grpcmetadata.FromIncomingContext(cleaned)
	if !ok || len(incoming.Get("x-secret")) != 0 || incoming.Get("x-keep")[0] != "ok" {
		t.Fatalf("cleaned metadata = %v, ok=%v", incoming, ok)
	}
	if len(md["x-secret"]) == 0 {
		t.Fatal("StripGRPCMetadata mutated original map unexpectedly")
	}
	deleteMetadataKey(nil, "x")
	deleteMetadataKey(grpcmetadata.MD{}, "")

	// Non-map custom carrier falls back to clearing value; nil header handled.
	sh := &structHeader{values: map[string][]string{"X-MD-Secret": {"v"}}}
	_, err := MetadataServer(MetadataOptions{StripHeaders: []string{"X-MD-Secret"}})(
		func(context.Context, any) (any, error) { return "ok", nil },
	)(transport.NewServerContext(context.Background(), &kindTransport{
		kind: transport.KindGRPC, header: sh, reply: header{}, op: "/svc/M",
	}), nil)
	if err != nil {
		t.Fatal(err)
	}
	if sh.Get("X-MD-Secret") != "" || len(sh.Values("X-MD-Secret")) != 1 {
		t.Fatalf("fallback carrier = %v, want cleared value", sh.values)
	}
	if headerContainsKey(nil, "x") || deleteMapHeaderKey(nil, "x") {
		t.Fatal("nil header helpers returned true")
	}
	if headerContainsKey(header{"X-Keep": {"v"}}, "x-keep") != true {
		t.Fatal("headerContainsKey case-insensitive lookup failed")
	}

	// Nil request header carrier does not panic.
	_, _ = MetadataServer(MetadataOptions{StripHeaders: []string{"X-MD-Secret"}})(func(ctx context.Context, req any) (any, error) {
		md, _ := metadata.FromServerContext(ctx)
		if len(md) != 0 {
			t.Fatalf("nil header metadata = %v", md)
		}
		return "ok", nil
	})(transport.NewServerContext(context.Background(), &kindTransport{
		kind: transport.KindGRPC, reply: header{}, op: "/svc/M",
	}), nil)
}

func TestClientIPMultipleForwardedHeaders(t *testing.T) {
	var got string
	handler := ClientIPWithOptions(ClientIPOptions{TrustedProxies: []string{"10.0.0.0/8"}})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = consts.ClientIPFromContext(r.Context())
	}))
	// A trusted proxy appends a second X-Forwarded-For header; the spoofed
	// left-most header must not win over the trusted right-most entries.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "10.0.0.1:1234"
	req.Header.Add("X-Forwarded-For", "198.51.100.9, 203.0.113.5")
	req.Header.Add("X-Forwarded-For", "10.0.0.2")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != "203.0.113.5" {
		t.Fatalf("multi-header XFF client ip = %q, want 203.0.113.5", got)
	}

	// All header values can be trusted; fallback returns the left-most trusted IP.
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "10.0.0.1:1234"
	req2.Header.Add("X-Forwarded-For", "10.0.0.8")
	req2.Header.Add("X-Forwarded-For", "10.0.0.9, 10.0.0.2")
	handler.ServeHTTP(httptest.NewRecorder(), req2)
	if got != "10.0.0.8" {
		t.Fatalf("all-trusted multi-header client ip = %q, want 10.0.0.8", got)
	}

	// Malformed right-most entry in a separate header falls back to X-Real-IP.
	req3 := httptest.NewRequest(http.MethodGet, "/", nil)
	req3.RemoteAddr = "10.0.0.1:1234"
	req3.Header.Add("X-Forwarded-For", "203.0.113.5")
	req3.Header.Add("X-Forwarded-For", "bad-ip")
	req3.Header.Set("X-Real-IP", "203.0.113.7")
	handler.ServeHTTP(httptest.NewRecorder(), req3)
	if got != "203.0.113.7" {
		t.Fatalf("malformed multi-header client ip = %q, want 203.0.113.7", got)
	}
}

type panicDeleteHeader struct {
	deleted bool
}

func (h *panicDeleteHeader) Get(string) string      { panic("Get called on nil header") }
func (h *panicDeleteHeader) Set(string, string)     { panic("Set called on nil header") }
func (h *panicDeleteHeader) Add(string, string)     { panic("Add called on nil header") }
func (h *panicDeleteHeader) Keys() []string         { panic("Keys called on nil header") }
func (h *panicDeleteHeader) Values(string) []string { panic("Values called on nil header") }
func (h *panicDeleteHeader) Delete(string)          { panic("Delete called on nil header") }
func (h *panicDeleteHeader) Del(string)             { panic("Del called on nil header") }

func TestMetadataServerNilAndConcurrentHeaders(t *testing.T) {
	var nilPointer *panicDeleteHeader
	for _, tc := range []struct {
		name   string
		header transport.Header
	}{
		{"typed nil pointer", nilPointer},
		{"typed nil map", header(nil)},
		{"nil interface", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &kindTransport{kind: transport.KindHTTP, header: tc.header, reply: header{}, op: "/svc/M"}
			ctx := transport.NewServerContext(context.Background(), tr)
			if _, err := MetadataServer(MetadataOptions{
				PropagatedPrefixes: []string{"x-md-"},
				StripHeaders:       []string{"X-MD-Secret"},
			})(func(ctx context.Context, req any) (any, error) {
				if md, ok := metadata.FromServerContext(ctx); !ok || len(md) != 0 {
					t.Fatalf("metadata = %v, ok=%v", md, ok)
				}
				return "ok", nil
			})(ctx, nil); err != nil {
				t.Fatalf("MetadataServer(%s) = %v", tc.name, err)
			}
			deleteHeaderKey(tr, tc.header, "X-MD-Secret")
		})
	}
	if isNilHeader(&panicDeleteHeader{}) {
		t.Fatal("non-nil custom header reported nil")
	}
	// Struct-based custom header falls through to the non-map Set fallback.
	custom := customStructHeader{value: map[string][]string{"X-MD-Secret": {"v"}}}
	deleteHeaderKey(&kindTransport{kind: transport.KindGRPC, reply: header{}}, custom, "X-MD-Secret")
	if got := custom.Get("X-MD-Secret"); got != "" {
		t.Fatalf("custom header fallback = %q, want cleared value", got)
	}

	// Concurrent requests each operate on their own carrier map, matching
	// per-request goroutine ownership.
	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < 32; j++ {
				carrier := header{"X-MD-Secret": {"leak"}, "x-md-keep": {"ok"}}
				tr := &kindTransport{kind: transport.KindGRPC, header: carrier, reply: header{}, op: "/svc/M"}
				ctx := transport.NewServerContext(context.Background(), tr)
				_, _ = MetadataServer(MetadataOptions{
					PropagatedPrefixes: []string{"x-md-"},
					StripHeaders:       []string{"X-MD-Secret"},
				})(func(ctx context.Context, req any) (any, error) {
					md, _ := metadata.FromServerContext(ctx)
					if len(md.Get("x-md-secret")) != 0 || md.Get("x-md-keep") != "ok" {
						t.Errorf("concurrent metadata = %v", md)
					}
					return "ok", nil
				})(ctx, nil)
				if hasHeaderKey(carrier.Keys(), "X-MD-Secret") {
					t.Errorf("concurrent carrier retained secret key: %v", carrier.Keys())
				}
			}
		}()
	}
	wg.Wait()
}

type customStructHeader struct {
	value map[string][]string
	getFn func(string) string
}

func (h customStructHeader) Get(key string) string {
	if h.getFn != nil {
		return h.getFn(key)
	}
	if v := h.value[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (h customStructHeader) Set(key, value string) { h.value[key] = []string{value} }
func (h customStructHeader) Add(key, value string) { h.value[key] = append(h.value[key], value) }
func (h customStructHeader) Keys() []string {
	keys := make([]string, 0, len(h.value))
	for key := range h.value {
		keys = append(keys, key)
	}
	return keys
}
func (h customStructHeader) Values(key string) []string { return h.value[key] }
