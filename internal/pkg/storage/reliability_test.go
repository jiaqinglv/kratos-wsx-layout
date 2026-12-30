package storage

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type cancelOnRead struct {
	cancel context.CancelFunc
	read   bool
}

func (r *cancelOnRead) Read(p []byte) (int, error) {
	if !r.read {
		r.read = true
		r.cancel()
		return copy(p, "partial"), nil
	}
	return 0, io.EOF
}

func TestLocalStoreRejectsEmptyKeyAndIsolatesMetaSuffix(t *testing.T) {
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStore() error = %v", err)
	}
	ctx := context.Background()

	for _, key := range []string{"", "/", "."} {
		if _, err := store.Put(ctx, key, strings.NewReader("x"), ""); err == nil {
			t.Fatalf("Put(%q) error = nil", key)
		}
		if _, _, err := store.Get(ctx, key); err == nil {
			t.Fatalf("Get(%q) error = nil", key)
		}
		if err := store.Delete(ctx, key); err == nil {
			t.Fatalf("Delete(%q) error = nil", key)
		}
		if ok, err := store.Exists(ctx, key); err == nil || ok {
			t.Fatalf("Exists(%q) = %v, %v; want error", key, ok, err)
		}
	}

	// 存储名为 doc 与 doc.meta 的两个对象时，元数据与数据互不覆盖。
	if _, err := store.Put(ctx, "doc", strings.NewReader("hello"), "text/plain"); err != nil {
		t.Fatalf("Put(doc) error = %v", err)
	}
	if _, err := store.Put(ctx, "doc.meta", strings.NewReader("meta-object"), "application/octet-stream"); err != nil {
		t.Fatalf("Put(doc.meta) error = %v", err)
	}
	doc, docInfo, err := store.Get(ctx, "doc")
	if err != nil {
		t.Fatalf("Get(doc) error = %v", err)
	}
	data, _ := io.ReadAll(doc)
	_ = doc.Close()
	if string(data) != "hello" || docInfo.ContentType != "text/plain" {
		t.Fatalf("Get(doc) = %q, %+v", data, docInfo)
	}
	meta, metaInfo, err := store.Get(ctx, "doc.meta")
	if err != nil {
		t.Fatalf("Get(doc.meta) error = %v", err)
	}
	data, _ = io.ReadAll(meta)
	_ = meta.Close()
	if string(data) != "meta-object" || metaInfo.ContentType != "application/octet-stream" {
		t.Fatalf("Get(doc.meta) = %q, %+v", data, metaInfo)
	}
	if err := store.Delete(ctx, "doc"); err != nil {
		t.Fatalf("Delete(doc) error = %v", err)
	}
	if ok, err := store.Exists(ctx, "doc.meta"); err != nil || !ok {
		t.Fatalf("Exists(doc.meta) after deleting doc = %v, %v", ok, err)
	}
}

type cancelAtEOF struct {
	cancel context.CancelFunc
	once   bool
}

func (r *cancelAtEOF) Read([]byte) (int, error) {
	if !r.once {
		r.once = true
		r.cancel()
	}
	return 0, io.EOF
}

func TestLocalStorePutChecksContextAfterCopy(t *testing.T) {
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := store.Put(ctx, "post-copy.txt", &cancelAtEOF{cancel: cancel}, ""); err == nil {
		t.Fatal("Put(canceled after copy) error = nil")
	}
	if ok, err := store.Exists(context.Background(), "post-copy.txt"); err != nil || ok {
		t.Fatalf("object exists after canceled upload = %v, %v", ok, err)
	}
}

func TestLocalStorePutHonorsContextDuringCopy(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatalf("NewLocalStore() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := store.Put(ctx, "cancel.txt", &cancelOnRead{cancel: cancel}, "text/plain"); err == nil {
		t.Fatal("Put(canceled during copy) error = nil")
	}
	if ok, err := store.Exists(context.Background(), "cancel.txt"); err != nil || ok {
		t.Fatalf("object exists after failed upload = %v, %v", ok, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("upload artifacts left behind: %v", entries)
	}
}

func TestLocalStorePutCanceledAfterCopyLeavesNoArtifacts(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := store.Put(ctx, "nested/post-copy.txt", &cancelAtEOF{cancel: cancel}, "text/plain"); err == nil {
		t.Fatal("Put(canceled after copy) error = nil")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "nested"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("upload artifacts or metadata left behind: %v", entries)
	}
}

func TestLocalStorePutCanceledDuringRenameCompletesCommit(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	origRename := renameFile
	defer func() { renameFile = origRename }()
	renameFile = func(oldPath, newPath string) error {
		cancel()
		return os.Rename(oldPath, newPath)
	}
	info, err := store.Put(ctx, "commit.txt", strings.NewReader("data"), "text/plain")
	if err != nil {
		t.Fatalf("Put(canceled during rename) error = %v", err)
	}
	if info.Size != 4 || info.ContentType != "text/plain" {
		t.Fatalf("info = %+v", info)
	}
	reader, got, err := store.Get(context.Background(), "commit.txt")
	if err != nil {
		t.Fatalf("Get(committed) error = %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "data" || got.ContentType != "text/plain" {
		t.Fatalf("Get(committed) = %q, %+v", data, got)
	}
}
