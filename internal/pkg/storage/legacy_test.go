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

func TestLocalStoreNormalKeyLayoutUnchanged(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := store.Put(ctx, "plain/file.txt", strings.NewReader("data"), "text/plain"); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "plain", "file.txt")); err != nil {
		t.Fatalf("normal key layout changed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "plain", "file.txt.meta")); err != nil {
		t.Fatalf("normal metadata layout changed: %v", err)
	}
}

func TestLocalStoreLegacyPercentPathFallback(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := "dir/100%done.txt"
	legacyData := filepath.Join(dir, "dir", "100%done.txt")
	if err := os.MkdirAll(filepath.Dir(legacyData), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyData, []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyData+".meta", []byte(`{"content_type":"text/legacy"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	ok, err := store.Exists(ctx, key)
	if err != nil || !ok {
		t.Fatalf("Exists(legacy percent) = %v, %v", ok, err)
	}
	reader, info, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get(legacy percent) error = %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "legacy" || info.ContentType != "text/legacy" || info.Key != key {
		t.Fatalf("Get(legacy percent) = %q, %+v", data, info)
	}
	if ok, err := store.Exists(ctx, "missing%key"); err != nil || ok {
		t.Fatalf("Exists(missing percent) = %v, %v", ok, err)
	}

	// 写入仍使用新的转义路径，不破坏旧文件；读取优先新路径。
	if _, err := store.Put(ctx, key, strings.NewReader("new"), "text/new"); err != nil {
		t.Fatalf("Put(percent) error = %v", err)
	}
	encoded := filepath.Join(dir, "dir", "100%25done.txt")
	if _, err := os.Stat(encoded); err != nil {
		t.Fatalf("encoded path missing: %v", err)
	}
	reader, info, err = store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get(new percent) error = %v", err)
	}
	data, _ = io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "new" || info.ContentType != "text/new" {
		t.Fatalf("Get(new percent) = %q, %+v", data, info)
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete(percent) error = %v", err)
	}
	for _, path := range []string{encoded, encoded + ".meta", legacyData, legacyData + ".meta"} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("path %s still exists after Delete: %v", path, err)
		}
	}
	if ok, err := store.Exists(ctx, key); err != nil || ok {
		t.Fatalf("Exists(after delete) = %v, %v", ok, err)
	}

	// 只有旧路径的对象也可被 Delete 清理。
	legacyOnly := "legacy%only.bin"
	legacyOnlyPath := filepath.Join(dir, legacyOnly)
	if err := os.WriteFile(legacyOnlyPath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, legacyOnly); err != nil {
		t.Fatalf("Delete(legacy only) error = %v", err)
	}
	if _, err := os.Stat(legacyOnlyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy-only object still exists: %v", err)
	}
}

func TestLocalStoreLegacyMetaFallbackAndConflict(t *testing.T) {
	ctx := context.Background()

	// 没有同名前缀对象时，旧布局的 doc.meta 对象可回退读取与删除。
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rawMetaObject := filepath.Join(dir, "doc.meta")
	if err := os.WriteFile(rawMetaObject, []byte("legacy-meta-object"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rawMetaObject+".meta", []byte(`{"content_type":"text/legacy-meta"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.Exists(ctx, "doc.meta"); err != nil || !ok {
		t.Fatalf("Exists(legacy doc.meta) = %v, %v", ok, err)
	}
	reader, info, err := store.Get(ctx, "doc.meta")
	if err != nil {
		t.Fatalf("Get(legacy doc.meta) error = %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "legacy-meta-object" || info.ContentType != "text/legacy-meta" {
		t.Fatalf("Get(legacy doc.meta) = %q, %+v", data, info)
	}
	if err := store.Delete(ctx, "doc.meta"); err != nil {
		t.Fatalf("Delete(legacy doc.meta) error = %v", err)
	}
	for _, path := range []string{rawMetaObject, rawMetaObject + ".meta"} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("legacy meta path %s still exists: %v", path, err)
		}
	}

	// doc 存在时，旧裸路径 doc.meta 是 doc 的元数据文件，不能再作为
	// 名为 doc.meta 的对象读取或删除，避免元数据泄露/误删。
	if _, err := store.Put(ctx, "doc", strings.NewReader("hello"), "text/plain"); err != nil {
		t.Fatalf("Put(doc) error = %v", err)
	}
	if ok, err := store.Exists(ctx, "doc.meta"); err != nil || ok {
		t.Fatalf("Exists(doc.meta conflict) = %v, %v; want false", ok, err)
	}
	if _, _, err := store.Get(ctx, "doc.meta"); err == nil {
		t.Fatal("Get(doc.meta conflict) error = nil")
	}
	if err := store.Delete(ctx, "doc.meta"); err != nil {
		t.Fatalf("Delete(doc.meta conflict) error = %v", err)
	}
	reader, info, err = store.Get(ctx, "doc")
	if err != nil {
		t.Fatalf("Get(doc) error = %v", err)
	}
	_ = reader.Close()
	if info.ContentType != "text/plain" {
		t.Fatalf("doc metadata was removed: %+v", info)
	}
	if _, err := store.Put(ctx, "doc.meta", strings.NewReader("meta-object"), "application/octet-stream"); err != nil {
		t.Fatalf("Put(doc.meta) error = %v", err)
	}
	if err := store.Delete(ctx, "doc"); err != nil {
		t.Fatalf("Delete(doc) error = %v", err)
	}
	if ok, err := store.Exists(ctx, "doc.meta"); err != nil || !ok {
		t.Fatalf("Exists(doc.meta new layout) = %v, %v", ok, err)
	}

	// 前缀对象仅存在于旧布局时同样视为冲突，避免把其元数据当成对象。
	dir2 := t.TempDir()
	store2, err := NewLocalStore(dir2)
	if err != nil {
		t.Fatal(err)
	}
	ownerLegacy := filepath.Join(dir2, "a%b")
	ambiguous := filepath.Join(dir2, "a%b.meta")
	if err := os.WriteFile(ownerLegacy, []byte("owner"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ambiguous, []byte("ambiguous"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, err := store2.Exists(ctx, "a%b.meta"); err != nil || ok {
		t.Fatalf("Exists(legacy owner conflict) = %v, %v; want false", ok, err)
	}
	if _, _, err := store2.Get(ctx, "a%b.meta"); err == nil {
		t.Fatal("Get(legacy owner conflict) error = nil")
	}
	if err := store2.Delete(ctx, "a%b.meta"); err != nil {
		t.Fatalf("Delete(legacy owner conflict) error = %v", err)
	}
	if _, err := os.Stat(ambiguous); err != nil {
		t.Fatalf("ambiguous legacy file was deleted: %v", err)
	}

	// 无前缀对象且无旧文件：不存在冲突，fallback 检查后返回不存在。
	if ok, err := store2.Exists(ctx, "missing.meta"); err != nil || ok {
		t.Fatalf("Exists(missing.meta) = %v, %v", ok, err)
	}
	// 非法前缀 key（"."）不会误判冲突。
	if ok, err := store2.Exists(ctx, "..meta"); err != nil || ok {
		t.Fatalf("Exists(..meta) = %v, %v", ok, err)
	}
}

func TestLocalStoreLegacyFallbackErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Get(ctx, "blocker/child"); err == nil {
		t.Fatal("Get(parent file) error = nil")
	}

	origOpen := openFile
	defer func() { openFile = origOpen }()
	primaryPercent := filepath.Join(dir, "a%25b")
	openFile = func(path string) (*os.File, error) {
		if path == primaryPercent {
			return nil, os.ErrNotExist
		}
		return nil, errors.New("legacy open failed")
	}
	if _, _, err := store.Get(ctx, "a%b"); err == nil {
		t.Fatal("Get(legacy open error) error = nil")
	}
	openFile = origOpen

	origStat := statFile
	defer func() { statFile = origStat }()
	statFile = func(path string) (os.FileInfo, error) {
		if path == primaryPercent {
			return nil, os.ErrNotExist
		}
		return nil, errors.New("legacy stat failed")
	}
	if ok, err := store.Exists(ctx, "a%b"); err == nil || ok {
		t.Fatalf("Exists(legacy stat error) = %v, %v", ok, err)
	}
	statFile = origStat

	// 新路径删除失败（目标是非空目录）。
	objDir := filepath.Join(dir, "objdir")
	if err := os.MkdirAll(filepath.Join(objDir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "objdir"); err == nil {
		t.Fatal("Delete(non-empty dir) error = nil")
	}
	// 旧路径删除失败（旧布局目标是非空目录）。
	legacyDir := filepath.Join(dir, "old%dir")
	if err := os.MkdirAll(filepath.Join(legacyDir, "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, "old%dir"); err == nil {
		t.Fatal("Delete(legacy non-empty dir) error = nil")
	}
}
