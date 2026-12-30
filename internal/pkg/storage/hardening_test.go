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

func TestLocalStoreLegacyPathCrossKeySafety(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// key "a%b" 的新布局路径是 "a%25b"，恰好是 key "a%25b" 的旧裸路径。
	if _, err := store.Put(ctx, "a%b", strings.NewReader("canonical"), "text/plain"); err != nil {
		t.Fatalf("Put(a%%b) error = %v", err)
	}
	if ok, err := store.Exists(ctx, "a%25b"); err != nil || ok {
		t.Fatalf("Exists(a%%25b) = %v, %v; want false, nil", ok, err)
	}
	if _, _, err := store.Get(ctx, "a%25b"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(a%%25b) error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "a%25b"); err != nil {
		t.Fatalf("Delete(a%%25b) error = %v", err)
	}
	if ok, err := store.Exists(ctx, "a%b"); err != nil || !ok {
		t.Fatalf("a%%b removed by conflicting legacy delete: %v, %v", ok, err)
	}

	// 元数据路径同样不能被冲突 key 读写/删除。
	if ok, err := store.Exists(ctx, "a%25b.meta"); err != nil || ok {
		t.Fatalf("Exists(a%%25b.meta) = %v, %v; want false, nil", ok, err)
	}
	if _, _, err := store.Get(ctx, "a%25b.meta"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(a%%25b.meta) error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "a%25b.meta"); err != nil {
		t.Fatalf("Delete(a%%25b.meta) error = %v", err)
	}
	reader, info, err := store.Get(ctx, "a%b")
	if err != nil {
		t.Fatalf("Get(a%%b) error = %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "canonical" || info.ContentType != "text/plain" {
		t.Fatalf("Get(a%%b) = %q, %+v", data, info)
	}

	// "%2Emeta" 编码分支：key "a.meta" 的主路径等于 key "a%2Emeta" 的旧路径。
	if _, err := store.Put(ctx, "a.meta", strings.NewReader("meta-key"), "application/octet-stream"); err != nil {
		t.Fatalf("Put(a.meta) error = %v", err)
	}
	if ok, err := store.Exists(ctx, "a%2Emeta"); err != nil || ok {
		t.Fatalf("Exists(a%%2Emeta) = %v, %v; want false, nil", ok, err)
	}
	if err := store.Delete(ctx, "a%2Emeta"); err != nil {
		t.Fatalf("Delete(a%%2Emeta) error = %v", err)
	}
	if ok, err := store.Exists(ctx, "a.meta"); err != nil || !ok {
		t.Fatalf("a.meta removed by conflicting legacy delete: %v, %v", ok, err)
	}
}

func TestLocalStoreEnsureWithinPropagatesLstatErrors(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	origLstat := lstatFile
	defer func() { lstatFile = origLstat }()
	lstatFile = func(string) (os.FileInfo, error) { return nil, errors.New("lstat boom") }
	if err := store.ensureWithin(filepath.Join(dir, "obj")); err == nil {
		t.Fatal("ensureWithin(lstat error) = nil")
	}
	if _, err := store.Exists(context.Background(), "obj"); err == nil {
		t.Fatal("Exists(lstat error) = nil")
	}
}

func TestLocalStoreRootRejectsHiddenSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	visit, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	origLstat := lstatFile
	defer func() { lstatFile = origLstat }()
	// 模拟检查与操作之间被替换为符号链接：lstat 永远看不到 symlink。
	lstatFile = func(string) (os.FileInfo, error) { return visit, nil }
	ctx := context.Background()
	if _, _, err := store.Get(ctx, "link/secret.txt"); err == nil {
		t.Fatal("Get escaped root via symlink")
	}
	if _, err := store.Exists(ctx, "link/secret.txt"); err == nil {
		t.Fatal("Exists escaped root via symlink")
	}
	if err := store.Delete(ctx, "link/secret.txt"); err == nil {
		t.Fatal("Delete escaped root via symlink")
	}
	if data, err := os.ReadFile(filepath.Join(outside, "secret.txt")); err != nil || string(data) != "secret" {
		t.Fatalf("outside file modified: %q, %v", data, err)
	}
}

func TestLocalStoreOpenRootErrors(t *testing.T) {
	dir := t.TempDir()
	missing := &LocalStore{baseDir: filepath.Join(dir, "missing")}
	ctx := context.Background()
	if _, err := missing.Put(ctx, "k", strings.NewReader("x"), ""); err == nil {
		t.Fatal("Put(missing root) error = nil")
	}
	if _, _, err := missing.Get(ctx, "k"); err == nil {
		t.Fatal("Get(missing root) error = nil")
	}
	if err := missing.Delete(ctx, "k"); err == nil {
		t.Fatal("Delete(missing root) error = nil")
	}
	if _, err := missing.Exists(ctx, "k"); err == nil {
		t.Fatal("Exists(missing root) error = nil")
	}
}

func TestLocalStoreMkdirAllError(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := store.openRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	if err := store.mkdirAll(root, filepath.Join(blocker, "child")); err == nil {
		t.Fatal("mkdirAll(under file) error = nil")
	}
	origLstat := lstatFile
	defer func() { lstatFile = origLstat }()
	lstatFile = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	if _, err := store.Put(context.Background(), "blocker/child.txt", strings.NewReader("x"), ""); err == nil {
		t.Fatal("Put(under file) error = nil")
	}
}

func TestLocalStorePutPreparesMetaBeforeCommit(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	origCreate := createTempFile
	defer func() { createTempFile = origCreate }()
	createTempFile = func(dir, pattern string) (*os.File, error) {
		if pattern == ".meta-*" {
			return nil, errors.New("meta temp failed")
		}
		return origCreate(dir, pattern)
	}
	if _, err := store.Put(ctx, "atomic.txt", strings.NewReader("data"), "text/plain"); err == nil {
		t.Fatal("Put(meta temp error) error = nil")
	}
	if ok, err := store.Exists(ctx, "atomic.txt"); err != nil || ok {
		t.Fatalf("object visible after meta preparation failure: %v, %v", ok, err)
	}
	assertNoTempFiles(t, dir)
}

func TestLocalStoreDeleteErrorSemantics(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 对象删除失败时不能先删除其元数据。
	objDir := filepath.Join(dir, "keepdir")
	if err := os.MkdirAll(filepath.Join(objDir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(dir, "keepdir.meta")
	if err := os.WriteFile(metaPath, []byte(`{"content_type":"text/plain"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "keepdir"); err == nil {
		t.Fatal("Delete(non-empty dir) error = nil")
	}
	if _, err := os.Stat(metaPath); err != nil {
		t.Fatalf("metadata removed even though object delete failed: %v", err)
	}

	// 元数据删除失败必须传播错误。
	if _, err := store.Put(ctx, "meta-fail", strings.NewReader("data"), ""); err != nil {
		t.Fatalf("Put(meta-fail) error = %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "meta-fail.meta", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "meta-fail"); err == nil {
		t.Fatal("Delete(meta remove failure) error = nil")
	}
	if _, err := os.Stat(filepath.Join(dir, "meta-fail")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("object still exists: %v", err)
	}
}
