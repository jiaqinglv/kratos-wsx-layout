package configx

import (
	"os"
	"path/filepath"
	"testing"

	kratosconfig "github.com/go-kratos/kratos/v3/config"
)

type memorySource struct {
	kvs []*kratosconfig.KeyValue
}

func (m memorySource) Load() ([]*kratosconfig.KeyValue, error) { return m.kvs, nil }
func (m memorySource) Watch() (kratosconfig.Watcher, error)    { return nil, nil }

func TestNormalizeEnvWithOptions(t *testing.T) {
	if env, err := NormalizeEnvWith("", Options{DefaultEnv: "staging", SupportedEnvs: []string{"staging"}}); err != nil || env != "staging" {
		t.Fatalf("NormalizeEnvWith(empty) = %q, %v", env, err)
	}
	if env, err := NormalizeEnvWith("staging", Options{SupportedEnvs: []string{"staging"}}); err != nil || env != "staging" {
		t.Fatalf("NormalizeEnvWith(staging) = %q, %v", env, err)
	}
	if _, err := NormalizeEnvWith("prod", Options{SupportedEnvs: []string{"staging"}}); err == nil {
		t.Fatal("NormalizeEnvWith(unsupported) error = nil")
	}
	if env, err := NormalizeEnvWith("", Options{DefaultEnv: " STAGING ", SupportedEnvs: []string{"staging"}}); err != nil || env != "staging" {
		t.Fatalf("NormalizeEnvWith(trimmed default) = %q, %v", env, err)
	}
	if _, err := NormalizeEnvWith("", Options{DefaultEnv: "staging", SupportedEnvs: []string{"prod"}}); err == nil {
		t.Fatal("NormalizeEnvWith(unsupported default) error = nil")
	}
}

func TestSourcesWithOptionsExtra(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir, "config.yaml", "log:\n  level: info\n")
	writeConfig(t, dir, "config.staging.yaml", "log:\n  level: debug\n")
	extra := memorySource{kvs: []*kratosconfig.KeyValue{{
		Key:    "remote.yaml",
		Format: "yaml",
		Value:  []byte("log:\n  level: warn\n"),
	}}}
	sources, err := SourcesWithOptions(dir, "staging", Options{
		DefaultEnv:    "staging",
		SupportedEnvs: []string{"staging"},
	}, extra)
	if err != nil {
		t.Fatalf("SourcesWithOptions() error = %v", err)
	}
	if len(sources) != 3 {
		t.Fatalf("sources = %d, want 3", len(sources))
	}
	// single file path uses file only
	filePath := filepath.Join(dir, "config.yaml")
	single, err := SourcesWithOptions(filePath, "dev", Options{})
	if err != nil || len(single) != 1 {
		t.Fatalf("SourcesWithOptions(file) = %d, %v", len(single), err)
	}
	if _, err := SourcesWithOptions(filepath.Join(dir, "missing.yaml"), "dev", Options{}); err == nil {
		t.Fatal("SourcesWithOptions(missing) error = nil")
	}
	if _, err := SourcesWithOptions(dir, "nope", Options{}); err == nil {
		t.Fatal("SourcesWithOptions(bad env) error = nil")
	}
	// missing overlay
	emptyDir := t.TempDir()
	writeConfig(t, emptyDir, "config.yaml", "log:\n  level: info\n")
	if _, err := Sources(emptyDir, "dev"); err == nil {
		t.Fatal("Sources(missing overlay) error = nil")
	}
	// missing base
	noBase := t.TempDir()
	if _, err := Sources(noBase, "dev"); err == nil {
		t.Fatal("Sources(missing base) error = nil")
	}
	_ = os.Remove(filePath)
}
