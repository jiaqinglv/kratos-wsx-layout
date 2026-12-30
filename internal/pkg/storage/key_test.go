package storage

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestLocalStoreRejectsNonCanonicalKeys(t *testing.T) {
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	invalidKeys := []string{
		"",
		"/a",
		"a/",
		"a//b",
		"a/./b",
		"./a",
		"a/.",
		"../a",
		"a/../b",
		".",
		"..",
		"a\\b",
		"a/b.",
		"a/b ",
		"a/b\x00c",
		"a/\x7fb",
		"a/\nb",
	}
	for _, key := range invalidKeys {
		if _, err := store.Put(ctx, key, strings.NewReader("x"), ""); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Put(%q) error = %v, want ErrInvalidKey", key, err)
		}
		if _, _, err := store.Get(ctx, key); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Get(%q) error = %v, want ErrInvalidKey", key, err)
		}
		if err := store.Delete(ctx, key); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Delete(%q) error = %v, want ErrInvalidKey", key, err)
		}
		if _, err := store.Exists(ctx, key); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Exists(%q) error = %v, want ErrInvalidKey", key, err)
		}
	}

	validKeys := []string{
		"a",
		"x/y",
		"dir/file.txt",
		"doc.meta",
		".hidden",
		"a.b",
		"a%b",
		"a%25b",
		"..meta",
		"a b",
		"中文/文件.txt",
	}
	for _, key := range validKeys {
		if _, err := store.Put(ctx, key, strings.NewReader("data"), "text/plain"); err != nil {
			t.Fatalf("Put(%q) error = %v", key, err)
		}
		reader, info, err := store.Get(ctx, key)
		if err != nil {
			t.Fatalf("Get(%q) error = %v", key, err)
		}
		data, _ := io.ReadAll(reader)
		_ = reader.Close()
		if string(data) != "data" || info.Key != key || info.ContentType != "text/plain" {
			t.Fatalf("Get(%q) = %q, %+v", key, data, info)
		}
	}
}

func TestLocalStoreRejectsAliasOverwrite(t *testing.T) {
	store, err := NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := store.Put(ctx, "a", strings.NewReader("original"), "text/plain"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Put(ctx, "dir/b", strings.NewReader("nested"), ""); err != nil {
		t.Fatal(err)
	}
	aliases := []string{"/a", "./a", "a/", "a/.", "a\\", "dir//b", "dir/./b", "dir/b/"}
	for _, alias := range aliases {
		if _, err := store.Put(ctx, alias, strings.NewReader("overwrite"), ""); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("Put(%q) error = %v, want ErrInvalidKey", alias, err)
		}
		if ok, err := store.Exists(ctx, alias); !errors.Is(err, ErrInvalidKey) || ok {
			t.Fatalf("Exists(%q) = %v, %v, want false, ErrInvalidKey", alias, ok, err)
		}
	}
	for key, want := range map[string]string{"a": "original", "dir/b": "nested"} {
		reader, _, err := store.Get(ctx, key)
		if err != nil {
			t.Fatalf("Get(%q) error = %v", key, err)
		}
		data, _ := io.ReadAll(reader)
		_ = reader.Close()
		if string(data) != want {
			t.Fatalf("Get(%q) = %q, want %q", key, data, want)
		}
	}
}

func TestValidateKeyExported(t *testing.T) {
	if err := ValidateKey("a/b.txt"); err != nil {
		t.Fatalf("ValidateKey(valid) error = %v", err)
	}
	if err := ValidateKey("../escape"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("ValidateKey(invalid) error = %v", err)
	}
}
