package configx

import (
	"os"
	"path/filepath"
	"testing"

	kratosconfig "github.com/go-kratos/kratos/v3/config"
)

type testConfig struct {
	Log struct {
		Level     string `json:"level"`
		AddSource bool   `json:"add_source"`
	} `json:"log"`
	Server struct {
		HTTP struct {
			Addr string `json:"addr"`
		} `json:"http"`
	} `json:"server"`
}

func writeConfig(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile(%s) error = %v", name, err)
	}
}

func scanConfig(t *testing.T, sources []kratosconfig.Source) testConfig {
	t.Helper()
	c := kratosconfig.New(kratosconfig.WithSource(sources...))
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Errorf("config Close() error = %v", err)
		}
	})
	if err := c.Load(); err != nil {
		t.Fatalf("config Load() error = %v", err)
	}
	var got testConfig
	if err := c.Scan(&got); err != nil {
		t.Fatalf("config Scan() error = %v", err)
	}
	return got
}

func TestSourcesOverlay(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir, "config.yaml", "log:\n  level: info\nserver:\n  http:\n    addr: 0.0.0.0:8000\n")
	writeConfig(t, dir, "config.dev.yaml", "log:\n  level: debug\n  add_source: true\nserver:\n  http:\n    addr: 127.0.0.1:8000\n")
	writeConfig(t, dir, "config.test.yaml", "log:\n  level: warn\n")
	writeConfig(t, dir, "config.prod.yaml", "log:\n  level: error\n")

	tests := []struct {
		env       string
		wantLevel string
		wantAddr  string
		wantSrc   bool
	}{
		{"", "debug", "127.0.0.1:8000", true},
		{"dev", "debug", "127.0.0.1:8000", true},
		{"test", "warn", "0.0.0.0:8000", false},
		{"prod", "error", "0.0.0.0:8000", false},
	}
	for _, tt := range tests {
		t.Run(tt.env, func(t *testing.T) {
			sources, err := Sources(dir, tt.env)
			if err != nil {
				t.Fatalf("Sources() error = %v", err)
			}
			got := scanConfig(t, sources)
			if got.Log.Level != tt.wantLevel {
				t.Fatalf("log.level = %q, want %q", got.Log.Level, tt.wantLevel)
			}
			if got.Log.AddSource != tt.wantSrc {
				t.Fatalf("log.add_source = %v, want %v", got.Log.AddSource, tt.wantSrc)
			}
			if got.Server.HTTP.Addr != tt.wantAddr {
				t.Fatalf("server.http.addr = %q, want %q", got.Server.HTTP.Addr, tt.wantAddr)
			}
		})
	}
}

func TestSourcesSingleFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "custom.yaml")
	writeConfig(t, dir, "custom.yaml", "log:\n  level: debug\n")

	sources, err := Sources(path, "prod")
	if err != nil {
		t.Fatalf("Sources(file) error = %v", err)
	}
	if got := scanConfig(t, sources); got.Log.Level != "debug" {
		t.Fatalf("log.level = %q, want debug", got.Log.Level)
	}
}

func TestSourcesErrors(t *testing.T) {
	tests := []struct {
		name string
		path string
		env  string
	}{
		{"unknown env", t.TempDir(), "staging"},
		{"missing path", filepath.Join(t.TempDir(), "missing"), "dev"},
		{"missing base", t.TempDir(), "dev"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Sources(tt.path, tt.env); err == nil {
				t.Fatalf("Sources(%q, %q) error = nil, want error", tt.path, tt.env)
			}
		})
	}

	dir := t.TempDir()
	writeConfig(t, dir, "config.yaml", "log:\n  level: info\n")
	if _, err := Sources(dir, "prod"); err == nil {
		t.Fatal("Sources(missing overlay) error = nil, want error")
	}
}

func TestNormalizeEnv(t *testing.T) {
	tests := map[string]string{
		"":      DefaultEnv,
		" DEV ": "dev",
		"test":  "test",
		"prod":  "prod",
	}
	for in, want := range tests {
		got, err := NormalizeEnv(in)
		if err != nil {
			t.Fatalf("NormalizeEnv(%q) error = %v", in, err)
		}
		if got != want {
			t.Fatalf("NormalizeEnv(%q) = %q, want %q", in, got, want)
		}
	}
	if _, err := NormalizeEnv("staging"); err == nil {
		t.Fatal("NormalizeEnv(staging) error = nil, want error")
	}
}
