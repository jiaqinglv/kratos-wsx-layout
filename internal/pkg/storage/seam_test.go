package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalStoreSeamErrors(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := NewLocalStore(dir)
	if err != nil {
		t.Fatal(err)
	}

	// filepath.Abs failure
	origAbs := absPath
	absPath = func(string) (string, error) { return "", errors.New("abs failed") }
	if _, err := NewLocalStore("relative"); err == nil {
		t.Fatal("NewLocalStore(abs error) error = nil")
	}
	absPath = origAbs

	// path guard when baseDir is root
	rootStore := &LocalStore{baseDir: "/"}
	if _, err := rootStore.pathFor("foo"); err == nil {
		t.Fatal("pathFor(root escape) error = nil")
	}

	// temp close failure
	origClose := closeTempFile
	closeTempFile = func(f *os.File) error { _ = f.Close(); return errors.New("close failed") }
	if _, err := store.Put(ctx, "close.txt", strings.NewReader("data"), ""); err == nil {
		t.Fatal("Put(close error) error = nil")
	}
	closeTempFile = origClose

	// rename failure
	origRename := renameFile
	renameFile = func(string, string) error { return errors.New("rename failed") }
	if _, err := store.Put(ctx, "rename.txt", strings.NewReader("data"), ""); err == nil {
		t.Fatal("Put(rename error) error = nil")
	}
	renameFile = origRename

	// stat after rename failure
	origStat := statFile
	statFile = func(string) (os.FileInfo, error) { return nil, errors.New("stat failed") }
	if _, err := store.Put(ctx, "stat.txt", strings.NewReader("data"), ""); err == nil {
		t.Fatal("Put(stat error) error = nil")
	}
	statFile = origStat

	// file.Stat error after open: return a closed file
	closed, err := os.CreateTemp(t.TempDir(), "closed")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	origOpen := openFile
	openFile = func(string) (*os.File, error) { return closed, nil }
	if _, _, err := store.Get(ctx, "stat.txt"); err == nil {
		t.Fatal("Get(file.Stat error) error = nil")
	}
	openFile = origOpen
	_ = filepath.Join("x", "y")
}
