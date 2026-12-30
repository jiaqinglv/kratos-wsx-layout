package storage

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"
)

func TestLocalStore(t *testing.T) {
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalStore() error = %v", err)
	}
	if _, err := NewLocalStore(""); err == nil {
		t.Fatal("NewLocalStore(empty) error = nil")
	}
	ctx := context.Background()
	info, err := store.Put(ctx, "dir/file.txt", strings.NewReader("hello"), "text/plain")
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if info.Size != 5 || info.ContentType != "text/plain" {
		t.Fatalf("info = %+v", info)
	}
	reader, gotInfo, err := store.Get(ctx, "dir/file.txt")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if !bytes.Equal(data, []byte("hello")) || gotInfo.ContentType != "text/plain" || gotInfo.Key != "dir/file.txt" {
		t.Fatalf("Get() = %q, %+v", data, gotInfo)
	}
	ok, err := store.Exists(ctx, "dir/file.txt")
	if err != nil || !ok {
		t.Fatalf("Exists() = %v, %v", ok, err)
	}
	if err := store.Delete(ctx, "dir/file.txt"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	ok, _ = store.Exists(ctx, "dir/file.txt")
	if ok {
		t.Fatal("Exists after delete = true")
	}
	if err := store.Delete(ctx, "missing"); err != nil {
		t.Fatalf("Delete(missing) error = %v", err)
	}
	if _, _, err := store.Get(ctx, "missing"); err == nil {
		t.Fatal("Get(missing) error = nil")
	}
	if _, err := store.Put(ctx, "../escape", strings.NewReader("x"), ""); err == nil {
		t.Fatal("Put(traversal) error = nil")
	}
	// overwriting with empty content type clears stale metadata
	if _, err := store.Put(ctx, "meta.txt", strings.NewReader("v1"), "text/plain"); err != nil {
		t.Fatalf("Put(meta) error = %v", err)
	}
	if _, err := store.Put(ctx, "meta.txt", strings.NewReader("v2"), ""); err != nil {
		t.Fatalf("Put(meta clear) error = %v", err)
	}
	clearReader, clearInfo, err := store.Get(ctx, "meta.txt")
	if err != nil {
		t.Fatalf("Get(meta clear) error = %v", err)
	}
	_ = clearReader.Close()
	if clearInfo.ContentType != "" {
		t.Fatalf("ContentType after clear = %q", clearInfo.ContentType)
	}
	// context canceled
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := store.Put(canceled, "k", strings.NewReader("x"), ""); err == nil {
		t.Fatal("Put(canceled) error = nil")
	}
	if _, _, err := store.Get(canceled, "k"); err == nil {
		t.Fatal("Get(canceled) error = nil")
	}
	if err := store.Delete(canceled, "k"); err == nil {
		t.Fatal("Delete(canceled) error = nil")
	}
	if _, err := store.Exists(canceled, "k"); err == nil {
		t.Fatal("Exists(canceled) error = nil")
	}
}
