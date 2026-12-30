package logger

import (
	"bytes"
	"log/slog"
	"testing"
)

func TestNewRespectsLevelAndFormat(t *testing.T) {
	var buf bytes.Buffer
	log := New(Options{
		Level:  "warn",
		Format: "json",
		Writer: &buf,
	})
	log.With(slog.String("service.name", "todo")).Info("hidden")
	log.With(slog.String("service.name", "todo")).Warn("visible", slog.Int("count", 2))

	out := buf.String()
	if got := bytes.Count([]byte(out), []byte("\n")); got != 1 {
		t.Fatalf("wrote %d lines, want 1: %q", got, out)
	}
	if !bytes.Contains([]byte(out), []byte(`"msg":"visible"`)) ||
		!bytes.Contains([]byte(out), []byte(`"service.name":"todo"`)) ||
		!bytes.Contains([]byte(out), []byte(`"count":2`)) {
		t.Fatalf("unexpected log output: %q", out)
	}
}

func TestParseLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"INFO":    slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"fatal":   slog.LevelError + 4,
		"":        slog.LevelInfo,
		"unknown": slog.LevelInfo,
	}
	for in, want := range cases {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNewDefaultsAndTextFormat(t *testing.T) {
	// 覆盖默认 writer 和 format 分支，但不输出日志记录。
	_ = New(Options{})

	var buf bytes.Buffer
	log := New(Options{Format: "text", Writer: &buf})
	log.Info("text output", slog.String("key", "value"))
	if !bytes.Contains(buf.Bytes(), []byte("msg=\"text output\"")) ||
		!bytes.Contains(buf.Bytes(), []byte("key=value")) {
		t.Fatalf("unexpected text output: %q", buf.String())
	}
}
