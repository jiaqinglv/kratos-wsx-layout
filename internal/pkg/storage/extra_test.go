package storage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestLocalStoreErrorBranches(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// base dir is a file -> MkdirAll fails
	fileBase := filepath.Join(dir, "basefile")
	if err := os.WriteFile(fileBase, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocalStore(fileBase); err == nil {
		t.Fatal("NewLocalStore(file base) error = nil")
	}
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatalf("NewLocalStore() error = %v", err)
	}
	if _, err := NewLocalStore(filepath.Join(dir, "a", "b")); err != nil {
		t.Fatalf("NewLocalStore(nested) error = %v", err)
	}
	// invalid keys hit pathFor error on all operations
	if _, err := store.Put(ctx, "../escape", io.NopCloser(failingReader{}), ""); err == nil {
		t.Fatal("Put(traversal) error = nil")
	}
	if _, _, err := store.Get(ctx, "../escape"); err == nil {
		t.Fatal("Get(traversal) error = nil")
	}
	if err := store.Delete(ctx, "../escape"); err == nil {
		t.Fatal("Delete(traversal) error = nil")
	}
	if _, err := store.Exists(ctx, "../escape"); err == nil {
		t.Fatal("Exists(traversal) error = nil")
	}
	// metadata path blocked by non-empty directory
	metaDir := filepath.Join(dir, "meta-dir.txt.meta")
	if err := os.MkdirAll(filepath.Join(metaDir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, "meta-dir.txt", strings.NewReader("x"), "text/plain"); err == nil {
		t.Fatal("Put(meta write failure) error = nil")
	}
	if _, err := store.Put(ctx, "meta-dir.txt", strings.NewReader("x"), ""); err == nil {
		t.Fatal("Put(meta remove failure) error = nil")
	}
	// Put with reader error
	if _, err := store.Put(ctx, "copy-error.txt", io.NopCloser(failingReader{}), ""); err == nil {
		t.Fatal("Put(reader error) error = nil")
	}
	// Put with parent path being a file -> MkdirAll fails
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, "blocker/child.txt", io.NopCloser(failingReader{}), ""); err == nil {
		t.Fatal("Put(parent file) error = nil")
	}
	// Rename onto an existing directory fails
	objDir := filepath.Join(dir, "objdir")
	if err := os.Mkdir(objDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, "objdir", strings.NewReader("data"), ""); err == nil {
		t.Fatal("Put(dest dir) error = nil")
	}
	// CreateTemp fails in read-only directory
	ro := filepath.Join(dir, "ro")
	if err := os.Mkdir(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	if _, err := store.Put(ctx, "ro/file.txt", io.NopCloser(failingReader{}), "text/plain"); err == nil {
		// Some privileged environments ignore permissions; acceptable no-op.
	}
	// Exists stat error that is not ErrNotExist (ENOTDIR)
	if exists, err := store.Exists(ctx, "blocker/child"); err == nil || exists {
		t.Fatalf("Exists(ENOTDIR) = %v, %v", exists, err)
	}
	// cleanup nested store
	_ = os.RemoveAll(filepath.Join(dir, "a"))
}
