package logger

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/redirect"
	"github.com/go-kratos/kratos/v3/transport"
)

func TestRedaction(t *testing.T) {
	var buf bytes.Buffer
	logger := New(Options{
		Level:      "debug",
		Format:     "text",
		Writer:     &buf,
		Redact:     true,
		RedactKeys: []string{"custom_secret"},
	})
	logger.Info("login password=hunter2 token: abc123", slog.String("password", "p"), slog.String("custom_secret", "x"), slog.String("safe", "value=1"))
	out := buf.String()
	if strings.Contains(out, "hunter2") || strings.Contains(out, "abc123") || strings.Contains(out, `password=p`) || strings.Contains(out, `custom_secret=x`) {
		t.Fatalf("log not redacted: %s", out)
	}
	if !strings.Contains(out, "[REDACTED]") || !strings.Contains(out, "value=1") {
		t.Fatalf("unexpected redacted output: %s", out)
	}
	if got := RedactString("Authorization: Bearer abc"); strings.Contains(got, "Bearer") || strings.Contains(got, "abc") {
		t.Fatalf("RedactString() = %q", got)
	}
	if got := RedactString("Cookie: session=abc; csrf=def"); strings.Contains(got, "abc") || strings.Contains(got, "def") {
		t.Fatalf("RedactString(cookie) = %q", got)
	}
	if got := RedactString(`{"password":"secret","name":"x"}`); strings.Contains(got, "secret") || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("RedactString(json) = %q", got)
	}
	if got := RedactString(`{"access_token":"secret-token","name":"x"}`); strings.Contains(got, "secret-token") {
		t.Fatalf("RedactString(access_token) = %q", got)
	}
	if got := RedactString("api_key: secret with spaces, next=1"); strings.Contains(got, "with spaces") {
		t.Fatalf("RedactString(spaces) = %q", got)
	}
	if got := RedactString(`{"token_count":5,"name":"x"}`); strings.Contains(got, "[REDACTED]") || !strings.Contains(got, `"token_count":5`) {
		t.Fatalf("RedactString(token_count) = %q", got)
	}
	if got := RedactString(`{"accessToken":"secret-camel"}`); strings.Contains(got, "secret-camel") {
		t.Fatalf("RedactString(camel) = %q", got)
	}
	buf.Reset()
	logger.Info("key matching", slog.Int("token_count", 5), slog.String("access_token", "tok"), slog.String("accessToken", "tok2"), slog.String("x-api-key", "key"))
	out = buf.String()
	if strings.Contains(out, "token_count=[REDACTED]") || !strings.Contains(out, "token_count=5") {
		t.Fatalf("token_count wrongly redacted: %s", out)
	}
	for _, secret := range []string{"=tok ", "=tok2", "=key"} {
		if strings.Contains(out, secret) {
			t.Fatalf("sensitive keys not redacted (%s): %s", secret, out)
		}
	}
	buf.Reset()
	logger.Info("any attrs", slog.Any("error", errors.New("password=anysecret")), slog.Any("payload", map[string]int{"x": 1}))
	out = buf.String()
	if strings.Contains(out, "anysecret") || !strings.Contains(out, "payload") {
		t.Fatalf("KindAny redaction failed: %s", out)
	}
}

func TestSamplingHandler(t *testing.T) {
	var buf bytes.Buffer
	logger := New(Options{Level: "debug", Format: "text", Writer: &buf, SampleRatio: 0.5})
	for i := 0; i < 4; i++ {
		logger.Info("info message")
	}
	logger.Warn("warn message")
	out := buf.String()
	if strings.Count(out, "info message") != 2 {
		t.Fatalf("info lines = %d, want 2:\n%s", strings.Count(out, "info message"), out)
	}
	if strings.Count(out, "warn message") != 1 {
		t.Fatalf("warn lines = %d, want 1", strings.Count(out, "warn message"))
	}
	// WithAttrs / WithGroup preserve sampling handler.
	h := newSampleHandler(slog.NewTextHandler(io.Discard, nil), 0.5)
	if h.WithAttrs([]slog.Attr{slog.String("k", "v")}) == nil {
		t.Fatal("WithAttrs() = nil")
	}
	if h.WithGroup("g") == nil {
		t.Fatal("WithGroup() = nil")
	}
}

func TestDynamicLevel(t *testing.T) {
	var buf bytes.Buffer
	logger, levelVar, cleanup := Build(Options{Level: "error", Format: "text", Writer: &buf})
	defer cleanup()
	logger.Info("hidden")
	if strings.Contains(buf.String(), "hidden") {
		t.Fatalf("info logged at error level: %s", buf.String())
	}
	SetLevel(levelVar, "debug")
	logger.Debug("visible")
	if !strings.Contains(buf.String(), "visible") {
		t.Fatalf("debug not logged after SetLevel: %s", buf.String())
	}
	SetLevel(nil, "info")
}

func TestFileAndRemoteSinks(t *testing.T) {
	var (
		mu       sync.Mutex
		bodies   []string
		authSeen string
	)
	received := make(chan struct{}, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(body))
		authSeen = r.Header.Get("X-Token")
		mu.Unlock()
		received <- struct{}{}
	}))
	defer server.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	var console bytes.Buffer
	logger, _, cleanup := Build(Options{
		Level:  "info",
		Format: "json",
		Writer: &console,
		File:   &FileOptions{Path: path, MaxSizeMB: 1, MaxBackups: 1, MaxAgeDays: 1, Compress: false},
		Remote: &RemoteOptions{Endpoint: server.URL, Insecure: true, Headers: map[string]string{"X-Token": "t"}, Timeout: time.Second},
	})
	logger.Info("sink test", slog.String("k", "v"))
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("remote log not received")
	}
	cleanup()
	mu.Lock()
	if len(bodies) == 0 || !strings.Contains(bodies[0], "sink test") || authSeen != "t" {
		t.Fatalf("remote bodies=%v auth=%q", bodies, authSeen)
	}
	mu.Unlock()
	if !strings.Contains(console.String(), "sink test") {
		t.Fatal("console writer missing log")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !strings.Contains(string(data), "sink test") {
		t.Fatalf("file log missing content: %s", data)
	}
	// file only mode (no Writer)
	path2 := filepath.Join(dir, "only.log")
	logger2, _, cleanup2 := Build(Options{Level: "info", Writer: nil, File: &FileOptions{Path: path2}})
	logger2.Info("file only")
	cleanup2()
	data2, err := os.ReadFile(path2)
	if err != nil || !strings.Contains(string(data2), "file only") {
		t.Fatalf("file only log = %q, err=%v", data2, err)
	}
}

type testHeader map[string][]string

func (h testHeader) Get(k string) string {
	if v := h[k]; len(v) > 0 {
		return v[0]
	}
	return ""
}
func (h testHeader) Set(k, v string) { h[k] = []string{v} }
func (h testHeader) Add(k, v string) { h[k] = append(h[k], v) }
func (h testHeader) Keys() []string {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	return keys
}
func (h testHeader) Values(k string) []string { return h[k] }

type testTransport struct{}

func (testTransport) Kind() transport.Kind            { return transport.KindHTTP }
func (testTransport) Endpoint() string                { return "http://x" }
func (testTransport) Operation() string               { return "/svc/Method" }
func (testTransport) RequestHeader() transport.Header { return testHeader{} }
func (testTransport) ReplyHeader() transport.Header   { return testHeader{} }

type redacted struct{}

func (redacted) Redact() string { return "password=secret" }

type stringer struct{}

func (stringer) String() string { return "token=abc" }

func TestSlowThresholdMiddleware(t *testing.T) {
	var buf bytes.Buffer
	logger := New(Options{Level: "debug", Format: "text", Writer: &buf})
	ctx := transport.NewServerContext(context.Background(), testTransport{})
	mw := SlowThreshold(logger, time.Nanosecond)
	if _, err := mw(func(ctx context.Context, req any) (any, error) {
		time.Sleep(time.Millisecond)
		return "ok", nil
	})(ctx, redacted{}); err != nil {
		t.Fatalf("slow middleware error = %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "slow=true") || !strings.Contains(out, "level=WARN") {
		t.Fatalf("slow log missing warn/slow: %s", out)
	}
	if strings.Contains(out, "password=secret") || !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("args not redacted: %s", out)
	}
	buf.Reset()
	_, _ = mw(func(ctx context.Context, req any) (any, error) {
		return nil, context.Canceled
	})(ctx, stringer{})
	if !strings.Contains(buf.String(), "level=ERROR") || !strings.Contains(buf.String(), "[REDACTED]") {
		t.Fatalf("error log unexpected: %s", buf.String())
	}
	buf.Reset()
	idCtx := consts.WithRequestID(ctx, "req-1")
	idCtx = consts.WithUserID(idCtx, "user-1")
	_, _ = mw(func(ctx context.Context, req any) (any, error) {
		return "ok", nil
	})(idCtx, stringer{})
	out = buf.String()
	if !strings.Contains(out, "request_id=req-1") || !strings.Contains(out, "user_id=user-1") {
		t.Fatalf("request/user id missing in log: %s", out)
	}
	// 内层中间件写入 context carrier 的值也可被外层慢日志读取
	buf.Reset()
	carrierCtx := consts.WithContext(context.Background())
	_, _ = mw(func(ctx context.Context, req any) (any, error) {
		_ = consts.WithRequestID(ctx, "req-carrier")
		_ = consts.WithUserID(ctx, "user-carrier")
		return "ok", nil
	})(carrierCtx, stringer{})
	out = buf.String()
	if !strings.Contains(out, "request_id=req-carrier") || !strings.Contains(out, "user_id=user-carrier") {
		t.Fatalf("carrier request/user id missing in log: %s", out)
	}
}

func TestSlowThresholdRedirect(t *testing.T) {
	cases := []struct {
		name      string
		threshold time.Duration
		slow      bool
		wantLevel string
	}{
		{name: "info", threshold: 0, wantLevel: "level=INFO"},
		{name: "slow", threshold: time.Nanosecond, slow: true, wantLevel: "level=WARN"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			logger := New(Options{Level: "debug", Format: "text", Writer: &buf})
			ctx := transport.NewServerContext(context.Background(), testTransport{})
			mw := SlowThreshold(logger, tc.threshold)
			redirectErr := redirect.Found("https://example.com/next?token=secret")
			reply, err := mw(func(ctx context.Context, req any) (any, error) {
				if tc.slow {
					time.Sleep(time.Millisecond)
				}
				return nil, redirectErr
			})(ctx, stringer{})
			if reply != nil {
				t.Fatalf("reply = %v, want nil", reply)
			}
			if err != redirectErr {
				t.Fatalf("err = %v, want original redirect error", err)
			}
			out := buf.String()
			if !strings.Contains(out, "code=302") || !strings.Contains(out, "reason=REDIRECT") {
				t.Fatalf("redirect code/reason missing: %s", out)
			}
			if !strings.Contains(out, tc.wantLevel) {
				t.Fatalf("redirect level = %s, want %s", out, tc.wantLevel)
			}
			if tc.slow != strings.Contains(out, "slow=true") {
				t.Fatalf("slow attr mismatch: %s", out)
			}
			for _, secret := range []string{"example.com", "token=secret", "error=", "redirect 302"} {
				if strings.Contains(out, secret) {
					t.Fatalf("redirect log leaked %q: %s", secret, out)
				}
			}
		})
	}
}
