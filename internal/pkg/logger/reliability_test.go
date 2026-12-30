package logger

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type countingHandler struct {
	n atomic.Int64
}

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *countingHandler) Handle(context.Context, slog.Record) error {
	h.n.Add(1)
	return nil
}
func (h *countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countingHandler) WithGroup(string) slog.Handler      { return h }

func emitInfo(t *testing.T, h slog.Handler, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		record := slog.NewRecord(time.Now(), slog.LevelInfo, "msg", 0)
		if err := h.Handle(context.Background(), record); err != nil {
			t.Fatalf("Handle() error = %v", err)
		}
	}
}

func TestSamplingRatios(t *testing.T) {
	cases := []struct {
		name  string
		ratio float64
		total int
		want  int64
	}{
		{"0.3", 0.3, 10, 3},
		{"0.9", 0.9, 10, 9},
		{"small", 0.001, 1000, 1},
		{"tiny", 1e-9, 1000, 0},
		{"half", 0.5, 100, 50},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			counter := &countingHandler{}
			h := newSampleHandler(counter, tc.ratio)
			emitInfo(t, h, tc.total)
			if got := counter.n.Load(); got != tc.want {
				t.Fatalf("ratio=%v total=%d kept=%d, want %d", tc.ratio, tc.total, got, tc.want)
			}
		})
	}

	// warn 及以上级别不采样。
	counter := &countingHandler{}
	h := newSampleHandler(counter, 0.001)
	for i := 0; i < 5; i++ {
		record := slog.NewRecord(time.Now(), slog.LevelWarn, "warn", 0)
		if err := h.Handle(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	if counter.n.Load() != 5 {
		t.Fatalf("warn kept = %d, want 5", counter.n.Load())
	}
}

func TestSamplingSharedStateAcrossDerivedHandlers(t *testing.T) {
	counter := &countingHandler{}
	h := newSampleHandler(counter, 0.5)
	withAttrs := h.WithAttrs([]slog.Attr{slog.String("k", "v")})
	withGroup := h.WithGroup("g")
	for _, child := range []slog.Handler{withAttrs, withGroup} {
		record := slog.NewRecord(time.Now(), slog.LevelInfo, "msg", 0)
		if err := child.Handle(context.Background(), record); err != nil {
			t.Fatal(err)
		}
	}
	// 两条记录共享计数器，0.5 比例仅保留一条。
	if counter.n.Load() != 1 {
		t.Fatalf("kept = %d, want 1", counter.n.Load())
	}
}

func TestSamplingConcurrent(t *testing.T) {
	counter := &countingHandler{}
	h := newSampleHandler(counter, 0.5)
	const goroutines = 10
	const perGoroutine = 100
	done := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < perGoroutine; j++ {
				record := slog.NewRecord(time.Now(), slog.LevelInfo, "msg", 0)
				_ = h.Handle(context.Background(), record)
			}
		}()
	}
	for i := 0; i < goroutines; i++ {
		<-done
	}
	if got := counter.n.Load(); got != goroutines*perGoroutine/2 {
		t.Fatalf("concurrent kept = %d, want %d", got, goroutines*perGoroutine/2)
	}
}

func TestNewDoesNotLeakFileAndRemoteResources(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "ignored.log")
	var buf bytes.Buffer
	log := New(Options{
		Level:  "info",
		Writer: &buf,
		File:   &FileOptions{Path: path},
		Remote: &RemoteOptions{Endpoint: server.URL, Insecure: true, Timeout: time.Second},
	})
	log.Info("ignored sinks")
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("New created file sink unexpectedly: err=%v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("New sent remote logs: hits=%d", hits.Load())
	}
	if !strings.Contains(buf.String(), "ignored sinks") {
		t.Fatalf("writer output missing log: %q", buf.String())
	}
}

func TestNewWithCleanupIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cleanup.log")
	log, cleanup := NewWithCleanup(Options{
		Level:  "info",
		Writer: io.Discard,
		File:   &FileOptions{Path: path},
	})
	log.Info("cleanup test")
	cleanup()
	cleanup()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if !strings.Contains(string(data), "cleanup test") {
		t.Fatalf("file log missing content: %s", data)
	}
}
