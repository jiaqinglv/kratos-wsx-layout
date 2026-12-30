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

func TestLocalStoreRejectsSymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "filelink")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		key string
		op  func() error
	}{
		{"link/secret.txt", func() error {
			_, err := store.Put(ctx, "link/secret.txt", strings.NewReader("pwn"), "text/plain")
			return err
		}},
		{"link/secret.txt", func() error { _, _, err := store.Get(ctx, "link/secret.txt"); return err }},
		{"link/secret.txt", func() error { _, err := store.Exists(ctx, "link/secret.txt"); return err }},
		{"link/secret.txt", func() error { return store.Delete(ctx, "link/secret.txt") }},
		{"filelink", func() error {
			_, err := store.Put(ctx, "filelink", strings.NewReader("pwn"), "text/plain")
			return err
		}},
		{"filelink", func() error { _, _, err := store.Get(ctx, "filelink"); return err }},
		{"filelink", func() error { _, err := store.Exists(ctx, "filelink"); return err }},
		{"filelink", func() error { return store.Delete(ctx, "filelink") }},
	} {
		if err := tc.op(); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("operation on %s error = %v, want ErrInvalidKey", tc.key, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(outside, "secret.txt")); err != nil || string(data) != "secret" {
		t.Fatalf("outside file modified: %q, %v", data, err)
	}

	// ensureWithin rejects paths outside baseDir or equal to it.
	if err := store.ensureWithin(dir); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("ensureWithin(baseDir) = %v, want ErrInvalidKey", err)
	}
	if err := store.ensureWithin(outside); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("ensureWithin(outside) = %v, want ErrInvalidKey", err)
	}
}

func TestLocalStoreIgnoresSymlinkMeta(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := store.Put(ctx, "obj.txt", strings.NewReader("data"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	metaPath := filepath.Join(dir, "obj.txt.meta")
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}
	outsideMeta := filepath.Join(outside, "outside.meta")
	if err := os.WriteFile(outsideMeta, []byte(`{"content_type":"text/leak"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideMeta, metaPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	reader, info, err := store.Get(ctx, "obj.txt")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	_ = reader.Close()
	if info.ContentType != "" {
		t.Fatalf("ContentType = %q, want empty for symlink meta", info.ContentType)
	}
	if err := store.ensureWithin(metaPath); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("ensureWithin(symlink meta) = %v, want ErrInvalidKey", err)
	}
}

func TestLocalStoreAtomicMetaWriteErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("meta create temp fails", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		origCreate := createTempFile
		defer func() { createTempFile = origCreate }()
		createTempFile = func(dir, pattern string) (*os.File, error) {
			if pattern == ".meta-*" {
				return nil, errors.New("meta temp failed")
			}
			return origCreate(dir, pattern)
		}
		if _, err := store.Put(ctx, "a.txt", strings.NewReader("x"), "text/plain"); err == nil {
			t.Fatal("Put(meta create error) error = nil")
		}
		assertNoTempFiles(t, dir)
	})

	t.Run("meta write fails", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		origCreate := createTempFile
		defer func() { createTempFile = origCreate }()
		var closed *os.File
		createTempFile = func(dir, pattern string) (*os.File, error) {
			if pattern == ".meta-*" {
				f, err := origCreate(dir, pattern)
				if err != nil {
					return nil, err
				}
				if err := f.Close(); err != nil {
					return nil, err
				}
				closed = f
				return f, nil
			}
			return origCreate(dir, pattern)
		}
		if _, err := store.Put(ctx, "b.txt", strings.NewReader("x"), "text/plain"); err == nil {
			t.Fatal("Put(meta write error) error = nil")
		}
		_ = closed
		assertNoTempFiles(t, dir)
	})

	t.Run("meta close fails", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		origClose := closeTempFile
		defer func() { closeTempFile = origClose }()
		calls := 0
		closeTempFile = func(f *os.File) error {
			calls++
			if calls == 2 {
				_ = f.Close()
				return errors.New("meta close failed")
			}
			return origClose(f)
		}
		if _, err := store.Put(ctx, "c.txt", strings.NewReader("x"), "text/plain"); err == nil {
			t.Fatal("Put(meta close error) error = nil")
		}
		assertNoTempFiles(t, dir)
	})

	t.Run("meta rename fails", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "d.txt.meta"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(ctx, "d.txt", strings.NewReader("x"), "text/plain"); err == nil {
			t.Fatal("Put(meta rename error) error = nil")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".meta-") || strings.HasPrefix(e.Name(), ".upload-") {
				t.Fatalf("temp artifact left behind: %s", e.Name())
			}
		}
	})
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".meta-") || strings.HasPrefix(e.Name(), ".upload-") {
			t.Fatalf("temp artifact left behind: %s", e.Name())
		}
	}
}

func TestLocalStorePutMapsNotExistToNotFound(t *testing.T) {
	ctx := context.Background()

	t.Run("rename not exist", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		origRename := renameFile
		defer func() { renameFile = origRename }()
		renameFile = func(string, string) error { return os.ErrNotExist }
		_, err = store.Put(ctx, "k.txt", strings.NewReader("x"), "text/plain")
		if !errors.Is(err, ErrNotFound) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Put() error = %v, want ErrNotFound and os.ErrNotExist", err)
		}
		assertNoTempFiles(t, dir)
	})

	t.Run("stat not exist", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		origStat := statFile
		defer func() { statFile = origStat }()
		statFile = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
		_, err = store.Put(ctx, "s.txt", strings.NewReader("x"), "text/plain")
		if !errors.Is(err, ErrNotFound) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Put() error = %v, want ErrNotFound and os.ErrNotExist", err)
		}
	})
}

func TestLocalStoreGetLegacyNotExistMapsToNotFound(t *testing.T) {
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	origOpen := openFile
	defer func() { openFile = origOpen }()
	openFile = func(string) (*os.File, error) { return nil, os.ErrNotExist }
	_, _, err = store.Get(context.Background(), "a%b")
	if !errors.Is(err, ErrNotFound) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get() error = %v, want ErrNotFound and os.ErrNotExist", err)
	}
	if _, err := io.Copy(io.Discard, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
}
