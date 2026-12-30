//go:build integration && containers

package integration

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/storage"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func startMinioContainer(t *testing.T) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req := testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "minio/minio:RELEASE.2024-12-18T13-15-44Z",
			ExposedPorts: []string{"9000/tcp"},
			Env: map[string]string{
				"MINIO_ROOT_USER":     "minioadmin",
				"MINIO_ROOT_PASSWORD": "minioadmin",
			},
			Cmd: []string{"server", "/data"},
			WaitingFor: wait.ForHTTP("/minio/health/live").
				WithPort("9000/tcp").
				WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	}
	container, err := testcontainers.GenericContainer(ctx, req)
	if err != nil {
		t.Skipf("skipping container test: docker/testcontainers unavailable: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := container.Terminate(cleanupCtx); err != nil {
			t.Errorf("terminate container minio: %v", err)
		}
	})
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("container host: %v", err)
	}
	mapped, err := container.MappedPort(ctx, "9000/tcp")
	if err != nil {
		t.Fatalf("container port: %v", err)
	}
	return host, int(mapped.Num())
}

func TestMinioS3StoreContract(t *testing.T) {
	host, port := startMinioContainer(t)
	store, err := storage.NewS3Store(storage.S3Options{
		Endpoint:  net.JoinHostPort(host, strconv.Itoa(port)),
		Region:    "us-east-1",
		Bucket:    "kratos-integration-test",
		AccessKey: "minioadmin",
		SecretKey: "minioadmin",
		Secure:    false,
		PathStyle: true,
	})
	if err != nil {
		t.Fatalf("storage.NewS3Store() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	exists, err := store.BucketExists(ctx)
	if err != nil {
		t.Fatalf("BucketExists() before EnsureBucket error = %v", err)
	}
	if exists {
		t.Fatal("BucketExists() before EnsureBucket = true")
	}
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket() error = %v", err)
	}
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket() second call error = %v", err)
	}
	if exists, err := store.BucketExists(ctx); err != nil || !exists {
		t.Fatalf("BucketExists() after EnsureBucket = %v, %v", exists, err)
	}

	const key = "contract/dir/hello.txt"
	payload := []byte("hello minio")
	info, err := store.Put(ctx, key, bytes.NewReader(payload), "text/plain")
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if info.Key != key || info.Size != int64(len(payload)) || info.ContentType != "text/plain" {
		t.Fatalf("Put() info = %+v", info)
	}

	rc, getInfo, err := store.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	data, readErr := io.ReadAll(rc)
	closeErr := rc.Close()
	if readErr != nil {
		t.Fatalf("read Get() body: %v", readErr)
	}
	if closeErr != nil {
		t.Fatalf("close Get() body: %v", closeErr)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("Get() body = %q, want %q", data, payload)
	}
	if getInfo.Key != key || getInfo.Size != int64(len(payload)) || getInfo.ContentType != "text/plain" {
		t.Fatalf("Get() info = %+v", getInfo)
	}

	stat, err := store.Stat(ctx, key)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if stat.Key != key || stat.Size != int64(len(payload)) || stat.ContentType != "text/plain" || stat.ModTime.IsZero() {
		t.Fatalf("Stat() info = %+v", stat)
	}

	exists, err = store.Exists(ctx, key)
	if err != nil || !exists {
		t.Fatalf("Exists(%q) = %v, %v", key, exists, err)
	}
	exists, err = store.Exists(ctx, "contract/missing.txt")
	if err != nil || exists {
		t.Fatalf("Exists(missing) = %v, %v", exists, err)
	}

	const otherKey = "other/ignored.txt"
	if _, err := store.Put(ctx, otherKey, bytes.NewReader([]byte("other")), "text/plain"); err != nil {
		t.Fatalf("Put(other) error = %v", err)
	}
	items, err := store.List(ctx, "contract/")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(items) != 1 || items[0].Key != key || items[0].Size != int64(len(payload)) {
		t.Fatalf("List(contract/) = %+v", items)
	}

	presignedURL, err := store.PresignGet(ctx, key, time.Minute)
	if err != nil {
		t.Fatalf("PresignGet() error = %v", err)
	}
	if presignedURL == "" {
		t.Fatal("PresignGet() returned empty URL")
	}
	client := &http.Client{Timeout: 10 * time.Second}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, presignedURL, nil)
	if err != nil {
		t.Fatalf("new presigned GET request: %v", err)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		t.Fatalf("presigned GET error = %v", err)
	}
	presignedBody, readErr := io.ReadAll(resp.Body)
	closeErr = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read presigned GET body: %v", readErr)
	}
	if closeErr != nil {
		t.Fatalf("close presigned GET body: %v", closeErr)
	}
	if resp.StatusCode != http.StatusOK || !bytes.Equal(presignedBody, payload) {
		t.Fatalf("presigned GET = %d %q", resp.StatusCode, presignedBody)
	}

	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	exists, err = store.Exists(ctx, key)
	if err != nil || exists {
		t.Fatalf("Exists() after Delete = %v, %v", exists, err)
	}
	if _, _, err := store.Get(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Get() after Delete error = %v, want ErrNotFound", err)
	}
	if _, err := store.Stat(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat() after Delete error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("Delete() missing object error = %v", err)
	}
	items, err = store.List(ctx, "contract/")
	if err != nil {
		t.Fatalf("List() after Delete error = %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("List() after Delete = %+v", items)
	}
}
