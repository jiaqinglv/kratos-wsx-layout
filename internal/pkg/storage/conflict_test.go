package storage

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPutRejectsOverwritingLegacyEscapedObject(t *testing.T) {
	ctx := context.Background()
	t.Run("legacy data file", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		legacyPath := filepath.Join(dir, "a%25b")
		legacyMeta := legacyPath + ".meta"
		if err := os.WriteFile(legacyPath, []byte("old-object"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(legacyMeta, []byte(`{"content_type":"text/legacy"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = store.Put(ctx, "a%b", strings.NewReader("new-object"), "text/plain")
		if !errors.Is(err, ErrKeyConflict) {
			t.Fatalf("Put(a%%b) error = %v, want ErrKeyConflict", err)
		}
		if data, err := os.ReadFile(legacyPath); err != nil || string(data) != "old-object" {
			t.Fatalf("legacy object modified: %q, %v", data, err)
		}
		if meta, err := os.ReadFile(legacyMeta); err != nil || string(meta) != `{"content_type":"text/legacy"}` {
			t.Fatalf("legacy metadata modified: %q, %v", meta, err)
		}
		assertNoTempFiles(t, dir)
	})

	t.Run("legacy metadata path of another key", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		legacyPath := filepath.Join(dir, "doc.meta")
		if err := os.WriteFile(legacyPath, []byte("legacy-meta-object"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = store.Put(ctx, "doc", strings.NewReader("new-doc"), "text/plain")
		if !errors.Is(err, ErrKeyConflict) {
			t.Fatalf("Put(doc) error = %v, want ErrKeyConflict", err)
		}
		if data, err := os.ReadFile(legacyPath); err != nil || string(data) != "legacy-meta-object" {
			t.Fatalf("legacy metadata object modified: %q, %v", data, err)
		}
		if ok, err := store.Exists(ctx, "doc"); err != nil || ok {
			t.Fatalf("doc created despite conflict: %v, %v", ok, err)
		}
		assertNoTempFiles(t, dir)
	})
}

func TestPutConflictStatErrors(t *testing.T) {
	ctx := context.Background()
	t.Run("data target stat error", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		statErr := errors.New("stat boom")
		origStat := statFile
		defer func() { statFile = origStat }()
		statFile = func(path string) (os.FileInfo, error) {
			if path == filepath.Join(dir, "a%25b") {
				return nil, statErr
			}
			return origStat(path)
		}
		if _, err := store.Put(ctx, "a%b", strings.NewReader("data"), "text/plain"); !errors.Is(err, statErr) {
			t.Fatalf("Put(data stat error) = %v, want %v", err, statErr)
		}
		assertNoTempFiles(t, dir)
	})

	t.Run("existing data stat error during meta check", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "doc.meta"), []byte("legacy"), 0o644); err != nil {
			t.Fatal(err)
		}
		statErr := errors.New("data stat boom")
		origStat := statFile
		defer func() { statFile = origStat }()
		statFile = func(path string) (os.FileInfo, error) {
			if path == filepath.Join(dir, "doc") {
				return nil, statErr
			}
			return origStat(path)
		}
		if _, err := store.Put(ctx, "doc", strings.NewReader("data"), ""); !errors.Is(err, statErr) {
			t.Fatalf("Put(dataExists stat error) = %v, want %v", err, statErr)
		}
		assertNoTempFiles(t, dir)
	})
}

func TestPutCommittedErrorSemantics(t *testing.T) {
	ctx := context.Background()

	t.Run("meta rename fails after data commit", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		metaDir := filepath.Join(dir, "m.txt.meta")
		if err := os.Mkdir(metaDir, 0o755); err != nil {
			t.Fatal(err)
		}
		info, err := store.Put(ctx, "m.txt", strings.NewReader("committed"), "text/plain")
		if !errors.Is(err, ErrCommitted) {
			t.Fatalf("Put(meta rename fail) error = %v, want ErrCommitted", err)
		}
		if info.Key != "m.txt" || info.Size != int64(len("committed")) || info.ContentType != "text/plain" {
			t.Fatalf("info = %+v", info)
		}
		data, err := os.ReadFile(filepath.Join(dir, "m.txt"))
		if err != nil || string(data) != "committed" {
			t.Fatalf("committed data = %q, %v", data, err)
		}
		assertNoTempFiles(t, dir)
	})

	t.Run("meta remove fails after data commit", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		metaDir := filepath.Join(dir, "r.txt.meta")
		if err := os.MkdirAll(filepath.Join(metaDir, "child"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Put(ctx, "r.txt", strings.NewReader("committed"), ""); !errors.Is(err, ErrCommitted) {
			t.Fatalf("Put(meta remove fail) error = %v, want ErrCommitted", err)
		}
		reader, _, err := store.Get(ctx, "r.txt")
		if err != nil {
			t.Fatalf("Get(committed) error = %v", err)
		}
		data, _ := io.ReadAll(reader)
		_ = reader.Close()
		if string(data) != "committed" {
			t.Fatalf("committed data = %q", data)
		}
		assertNoTempFiles(t, dir)
	})

	t.Run("stat fails after data commit", func(t *testing.T) {
		dir := t.TempDir()
		store, err := NewLocalStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		var committed atomic.Bool
		origRename := renameFile
		origStat := statFile
		defer func() {
			renameFile = origRename
			statFile = origStat
		}()
		statErr := errors.New("post-commit stat failed")
		renameFile = func(oldPath, newPath string) error {
			err := origRename(oldPath, newPath)
			if err == nil {
				committed.Store(true)
			}
			return err
		}
		statFile = func(path string) (os.FileInfo, error) {
			if committed.Load() {
				return nil, statErr
			}
			return origStat(path)
		}
		if _, err := store.Put(ctx, "s.txt", strings.NewReader("committed"), ""); !errors.Is(err, ErrCommitted) || !errors.Is(err, statErr) {
			t.Fatalf("Put(post-commit stat) error = %v, want ErrCommitted wrapping %v", err, statErr)
		}
		committed.Store(false)
		if ok, err := store.Exists(ctx, "s.txt"); err != nil || !ok {
			t.Fatalf("committed object missing: %v, %v", ok, err)
		}
		assertNoTempFiles(t, dir)
	})
}
