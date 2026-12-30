package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type fakeS3Backend struct {
	putFn          func(context.Context, string, string, io.Reader, int64, string) (int64, error)
	getFn          func(context.Context, string, string) (io.ReadCloser, s3ObjectMeta, error)
	statFn         func(context.Context, string, string) (s3ObjectMeta, error)
	removeFn       func(context.Context, string, string) error
	listFn         func(context.Context, string, string) ([]s3ListedObject, error)
	presignGetFn   func(context.Context, string, string, time.Duration) (string, error)
	presignPutFn   func(context.Context, string, string, time.Duration) (string, error)
	bucketExistsFn func(context.Context, string) (bool, error)
	makeBucketFn   func(context.Context, string) error
}

func (f *fakeS3Backend) putObject(ctx context.Context, bucket, key string, r io.Reader, size int64, contentType string) (int64, error) {
	if f.putFn == nil {
		return 0, nil
	}
	return f.putFn(ctx, bucket, key, r, size, contentType)
}

func (f *fakeS3Backend) getObject(ctx context.Context, bucket, key string) (io.ReadCloser, s3ObjectMeta, error) {
	if f.getFn == nil {
		return nil, s3ObjectMeta{}, nil
	}
	return f.getFn(ctx, bucket, key)
}

func (f *fakeS3Backend) statObject(ctx context.Context, bucket, key string) (s3ObjectMeta, error) {
	if f.statFn == nil {
		return s3ObjectMeta{}, nil
	}
	return f.statFn(ctx, bucket, key)
}

func (f *fakeS3Backend) removeObject(ctx context.Context, bucket, key string) error {
	if f.removeFn == nil {
		return nil
	}
	return f.removeFn(ctx, bucket, key)
}

func (f *fakeS3Backend) listObjects(ctx context.Context, bucket, prefix string) ([]s3ListedObject, error) {
	if f.listFn == nil {
		return nil, nil
	}
	return f.listFn(ctx, bucket, prefix)
}

func (f *fakeS3Backend) presignedGetObject(ctx context.Context, bucket, key string, expiry time.Duration) (string, error) {
	if f.presignGetFn == nil {
		return "", nil
	}
	return f.presignGetFn(ctx, bucket, key, expiry)
}

func (f *fakeS3Backend) presignedPutObject(ctx context.Context, bucket, key string, expiry time.Duration) (string, error) {
	if f.presignPutFn == nil {
		return "", nil
	}
	return f.presignPutFn(ctx, bucket, key, expiry)
}

func (f *fakeS3Backend) bucketExists(ctx context.Context, bucket string) (bool, error) {
	if f.bucketExistsFn == nil {
		return false, nil
	}
	return f.bucketExistsFn(ctx, bucket)
}

func (f *fakeS3Backend) makeBucket(ctx context.Context, bucket string) error {
	if f.makeBucketFn == nil {
		return nil
	}
	return f.makeBucketFn(ctx, bucket)
}

func canceledCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestNewS3StoreOptions(t *testing.T) {
	store, err := NewS3Store(S3Options{
		Endpoint:     " https://s3.example.com ",
		Region:       " us-east-1 ",
		Bucket:       " bkt ",
		AccessKey:    "ak",
		SecretKey:    "sk",
		SessionToken: "tok",
		Secure:       true,
		PathStyle:    true,
		PartSize:     1024,
		Concurrency:  2,
		MaxRetries:   1,
	})
	if err != nil {
		t.Fatalf("NewS3Store() error = %v", err)
	}
	if store.Bucket() != "bkt" {
		t.Fatalf("Bucket() = %q", store.Bucket())
	}
	if _, ok := store.backend.(*minioBackend); !ok {
		t.Fatalf("backend = %T", store.backend)
	}

	// 自定义凭证与默认 path-style 关闭。
	creds := credentials.NewStaticV4("ak2", "sk2", "")
	if _, err := NewS3Store(S3Options{
		Endpoint:    "http://127.0.0.1:9000",
		Bucket:      "bkt",
		Credentials: creds,
		Transport:   http.DefaultTransport,
	}); err != nil {
		t.Fatalf("NewS3Store(custom creds) error = %v", err)
	}

	cases := []struct {
		name string
		opts S3Options
	}{
		{"empty endpoint", S3Options{Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"}},
		{"blank endpoint", S3Options{Endpoint: "  ", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk"}},
		{"invalid bucket", S3Options{Endpoint: "127.0.0.1:9000", Bucket: "ab", AccessKey: "ak", SecretKey: "sk"}},
		{"empty bucket", S3Options{Endpoint: "127.0.0.1:9000", AccessKey: "ak", SecretKey: "sk"}},
		{"missing credentials", S3Options{Endpoint: "127.0.0.1:9000", Bucket: "bkt"}},
		{"partial credentials access", S3Options{Endpoint: "127.0.0.1:9000", Bucket: "bkt", AccessKey: "ak"}},
		{"partial credentials secret", S3Options{Endpoint: "127.0.0.1:9000", Bucket: "bkt", SecretKey: "sk"}},
		{"negative retries", S3Options{Endpoint: "127.0.0.1:9000", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk", MaxRetries: -1}},
		{"invalid endpoint", S3Options{Endpoint: "https://example.com", Bucket: "bkt", AccessKey: "ak", SecretKey: "sk", Secure: false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewS3Store(tc.opts); err == nil {
				t.Fatal("NewS3Store() error = nil, want error")
			}
		})
	}
}

type seekerStub struct {
	pos        int64
	end        int64
	currentErr error
	endErr     error
	restoreErr error
	read       io.Reader
}

func (s *seekerStub) Read(p []byte) (int, error) {
	if s.read == nil {
		return 0, io.EOF
	}
	return s.read.Read(p)
}

func (s *seekerStub) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		if s.currentErr != nil {
			return 0, s.currentErr
		}
		return s.pos, nil
	case io.SeekEnd:
		if s.endErr != nil {
			return 0, s.endErr
		}
		s.pos = s.end
		return s.end, nil
	case io.SeekStart:
		if s.restoreErr != nil {
			return 0, s.restoreErr
		}
		s.pos = offset
		return offset, nil
	default:
		return 0, errors.New("bad whence")
	}
}

type cancelingReader struct {
	cancel context.CancelFunc
	done   bool
}

func (r *cancelingReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	r.done = true
	r.cancel()
	return copy(p, "partial"), nil
}

type failReader struct {
	err error
}

func (r failReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestContextReadSeeker(t *testing.T) {
	rs := contextReadSeeker{ctx: context.Background(), rs: strings.NewReader("abc")}
	if _, err := rs.Seek(1, io.SeekStart); err != nil {
		t.Fatalf("Seek() error = %v", err)
	}
	buf := make([]byte, 2)
	if n, err := rs.Read(buf); err != nil || n != 2 || string(buf) != "bc" {
		t.Fatalf("Read() = %d, %q, %v", n, buf, err)
	}
	if _, err := rs.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("Read(EOF) error = %v", err)
	}
	canceled := contextReadSeeker{ctx: canceledCtx(), rs: strings.NewReader("abc")}
	if _, err := canceled.Read(buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("Read(canceled) error = %v", err)
	}
}

func TestS3StorePut(t *testing.T) {
	ctx := context.Background()
	mod := time.Unix(1700000000, 0).UTC()
	var gotSize int64
	var gotContentType string
	var gotData string
	storedMeta := s3ObjectMeta{}
	var statErr error
	backend := &fakeS3Backend{
		putFn: func(_ context.Context, bucket, key string, r io.Reader, size int64, contentType string) (int64, error) {
			if bucket != "bkt" || key != "dir/file.txt" {
				t.Fatalf("put args = %q, %q", bucket, key)
			}
			gotSize = size
			gotContentType = contentType
			data, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			gotData = string(data)
			storedMeta = s3ObjectMeta{size: int64(len(data)), contentType: contentType, modTime: mod}
			return int64(len(data)), nil
		},
		statFn: func(context.Context, string, string) (s3ObjectMeta, error) {
			return storedMeta, statErr
		},
	}
	store := &S3Store{bucket: "bkt", backend: backend}

	info, err := store.Put(ctx, "dir/file.txt", strings.NewReader("hello"), "text/plain")
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if info.Key != "dir/file.txt" || info.Size != 5 || info.ContentType != "text/plain" || !info.ModTime.Equal(mod) {
		t.Fatalf("Put() info = %+v", info)
	}
	if gotSize != 5 || gotContentType != "text/plain" || gotData != "hello" {
		t.Fatalf("backend args size=%d ct=%q data=%q", gotSize, gotContentType, gotData)
	}

	// 非 Seeker 流以未知大小（-1）上传；空 ContentType 归一化为默认值。
	gotSize = 0
	unknown := struct{ io.Reader }{strings.NewReader("stream")}
	info, err = store.Put(ctx, "dir/file.txt", unknown, "")
	if err != nil {
		t.Fatalf("Put(unknown size) error = %v", err)
	}
	if gotSize != -1 || gotData != "stream" {
		t.Fatalf("unknown size = %d, data=%q", gotSize, gotData)
	}
	if gotContentType != defaultS3ContentType || info.ContentType != defaultS3ContentType {
		t.Fatalf("empty contentType = backend %q info %q, want default", gotContentType, info.ContentType)
	}

	// Stat 失败不否定已提交的上传：回退到上传响应与归一化 ContentType。
	statErr = errors.New("stat failed")
	info, err = store.Put(ctx, "dir/file.txt", strings.NewReader("hello"), "")
	if err != nil {
		t.Fatalf("Put(stat failure) error = %v", err)
	}
	if info.Size != 5 || info.ContentType != defaultS3ContentType || !info.ModTime.IsZero() {
		t.Fatalf("Put(stat failure) info = %+v", info)
	}
	statErr = nil

	// Stat 返回空元数据时保留上传已知字段。
	backend.statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		return s3ObjectMeta{}, nil
	}
	info, err = store.Put(ctx, "dir/file.txt", strings.NewReader("hello"), "")
	if err != nil {
		t.Fatalf("Put(empty stat meta) error = %v", err)
	}
	if info.Size != 5 || info.ContentType != defaultS3ContentType || !info.ModTime.IsZero() {
		t.Fatalf("Put(empty stat meta) info = %+v", info)
	}
	backend.statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		return storedMeta, nil
	}

	// Seek 失败的 reader 回退为未知大小。
	for _, tc := range []struct {
		name string
		r    io.Reader
	}{
		{"seek current error", &seekerStub{currentErr: errors.New("bad current")}},
		{"seek end error", &seekerStub{endErr: errors.New("bad end")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotSize = 0
			if _, err := store.Put(ctx, "dir/file.txt", tc.r, ""); err != nil {
				t.Fatalf("Put() error = %v", err)
			}
			if gotSize != -1 {
				t.Fatalf("size = %d, want -1", gotSize)
			}
		})
	}
	// 恢复位置或大小非法时返回错误且不上传。
	for _, tc := range []struct {
		name string
		r    io.Reader
		want string
	}{
		{"restore error", &seekerStub{end: 3, restoreErr: errors.New("restore failed")}, "restore reader position"},
		{"invalid size", &seekerStub{pos: 5, end: 2}, "invalid reader size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := store.Put(ctx, "dir/file.txt", tc.r, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Put() error = %v, want %q", err, tc.want)
			}
		})
	}

	// 入口校验与错误映射。
	if _, err := store.Put(canceledCtx(), "dir/file.txt", strings.NewReader("x"), ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(canceled) error = %v", err)
	}
	if _, err := store.Put(ctx, "../bad", strings.NewReader("x"), ""); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Put(invalid key) error = %v", err)
	}
	if _, err := store.Put(ctx, "dir/file.txt", nil, ""); err == nil {
		t.Fatal("Put(nil reader) error = nil")
	}
	store.backend.(*fakeS3Backend).putFn = func(_ context.Context, _ string, _ string, r io.Reader, _ int64, _ string) (int64, error) {
		_, err := io.ReadAll(r)
		return 0, err
	}
	store.backend.(*fakeS3Backend).statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		t.Fatal("statObject should not be called after failed put")
		return s3ObjectMeta{}, nil
	}
	readErr := errors.New("read failed")
	if _, err := store.Put(ctx, "k", failReader{err: readErr}, ""); !errors.Is(err, readErr) {
		t.Fatalf("Put(reader error) error = %v", err)
	}
	uploadCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := store.Put(uploadCtx, "k", &cancelingReader{cancel: cancel}, "text/plain"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put(canceled during upload) error = %v", err)
	}
	store.backend.(*fakeS3Backend).putFn = func(context.Context, string, string, io.Reader, int64, string) (int64, error) {
		return 0, minio.ErrorResponse{Code: "NoSuchKey", StatusCode: 404}
	}
	store.backend.(*fakeS3Backend).statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		return storedMeta, nil
	}
	if _, err := store.Put(ctx, "missing", strings.NewReader("x"), ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Put(not found) error = %v", err)
	}
	store.backend.(*fakeS3Backend).putFn = func(context.Context, string, string, io.Reader, int64, string) (int64, error) {
		return 0, minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}
	}
	if _, err := store.Put(ctx, "k", strings.NewReader("x"), ""); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Put(no such bucket) error = %v, want preserved S3 error", err)
	}
	boom := errors.New("boom")
	store.backend.(*fakeS3Backend).putFn = func(context.Context, string, string, io.Reader, int64, string) (int64, error) {
		return 0, boom
	}
	if _, err := store.Put(ctx, "k", strings.NewReader("x"), ""); !errors.Is(err, boom) {
		t.Fatalf("Put(boom) error = %v", err)
	}
}
func TestS3StoreGetStatDeleteExists(t *testing.T) {
	ctx := context.Background()
	mod := time.Unix(1700000000, 0).UTC()
	backend := &fakeS3Backend{
		getFn: func(_ context.Context, bucket, key string) (io.ReadCloser, s3ObjectMeta, error) {
			if bucket != "bkt" || key != "k" {
				t.Fatalf("get args = %q, %q", bucket, key)
			}
			return io.NopCloser(strings.NewReader("data")), s3ObjectMeta{size: 4, contentType: "text/plain", modTime: mod}, nil
		},
		statFn: func(_ context.Context, bucket, key string) (s3ObjectMeta, error) {
			if key == "missing" {
				return s3ObjectMeta{}, minio.ErrorResponse{Code: "NoSuchKey", StatusCode: 404}
			}
			if key == "boom" {
				return s3ObjectMeta{}, errors.New("boom")
			}
			return s3ObjectMeta{size: 4, contentType: "text/plain", modTime: mod}, nil
		},
	}
	store := &S3Store{bucket: "bkt", backend: backend}

	reader, info, err := store.Get(ctx, "k")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "data" || info.Key != "k" || info.Size != 4 || info.ContentType != "text/plain" || !info.ModTime.Equal(mod) {
		t.Fatalf("Get() = %q, %+v", data, info)
	}
	if _, _, err := store.Get(canceledCtx(), "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get(canceled) error = %v", err)
	}
	if _, _, err := store.Get(ctx, "../bad"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Get(invalid key) error = %v", err)
	}
	backend.getFn = func(context.Context, string, string) (io.ReadCloser, s3ObjectMeta, error) {
		return nil, s3ObjectMeta{}, minio.ErrorResponse{Code: "NotFound", StatusCode: 404}
	}
	if _, _, err := store.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(not found) error = %v", err)
	}

	got, err := store.Stat(ctx, "k")
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if got.Size != 4 || got.ContentType != "text/plain" || !got.ModTime.Equal(mod) || got.Key != "k" {
		t.Fatalf("Stat() = %+v", got)
	}
	if _, err := store.Stat(canceledCtx(), "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat(canceled) error = %v", err)
	}
	if _, err := store.Stat(ctx, "../bad"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Stat(invalid key) error = %v", err)
	}
	if _, err := store.Stat(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat(missing) error = %v", err)
	}

	var removed bool
	backend.removeFn = func(_ context.Context, bucket, key string) error {
		if bucket != "bkt" || key != "k" {
			t.Fatalf("remove args = %q, %q", bucket, key)
		}
		removed = true
		return nil
	}
	if err := store.Delete(ctx, "k"); err != nil || !removed {
		t.Fatalf("Delete() = %v, removed=%v", err, removed)
	}
	if err := store.Delete(canceledCtx(), "k"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(canceled) error = %v", err)
	}
	if err := store.Delete(ctx, "../bad"); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Delete(invalid key) error = %v", err)
	}
	backend.removeFn = func(context.Context, string, string) error {
		return minio.ErrorResponse{Code: "NoSuchKey", StatusCode: 404}
	}
	if err := store.Delete(ctx, "missing"); err != nil {
		t.Fatalf("Delete(missing) error = %v", err)
	}
	backend.removeFn = func(context.Context, string, string) error { return errors.New("boom") }
	if err := store.Delete(ctx, "k"); err == nil {
		t.Fatal("Delete(boom) error = nil")
	}

	backend.statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		return s3ObjectMeta{size: 1}, nil
	}
	if ok, err := store.Exists(ctx, "k"); err != nil || !ok {
		t.Fatalf("Exists() = %v, %v", ok, err)
	}
	if ok, err := store.Exists(canceledCtx(), "k"); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("Exists(canceled) = %v, %v", ok, err)
	}
	if ok, err := store.Exists(ctx, "../bad"); !errors.Is(err, ErrInvalidKey) || ok {
		t.Fatalf("Exists(invalid key) = %v, %v", ok, err)
	}
	backend.statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		return s3ObjectMeta{}, minio.ErrorResponse{Code: "NoSuchObject", StatusCode: 404}
	}
	if ok, err := store.Exists(ctx, "missing"); err != nil || ok {
		t.Fatalf("Exists(missing) = %v, %v", ok, err)
	}
	backend.statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		return s3ObjectMeta{}, errors.New("boom")
	}
	if ok, err := store.Exists(ctx, "k"); err == nil || ok {
		t.Fatalf("Exists(boom) = %v, %v", ok, err)
	}

	// 桶级/权限错误不得被映射为对象不存在。
	backend.getFn = func(context.Context, string, string) (io.ReadCloser, s3ObjectMeta, error) {
		return nil, s3ObjectMeta{}, minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403}
	}
	if _, _, err := store.Get(ctx, "k"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(access denied) error = %v, want preserved S3 error", err)
	}
	backend.statFn = func(context.Context, string, string) (s3ObjectMeta, error) {
		return s3ObjectMeta{}, minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}
	}
	if _, err := store.Stat(ctx, "k"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat(no such bucket) error = %v, want preserved S3 error", err)
	}
	if ok, err := store.Exists(ctx, "k"); err == nil || ok || errors.Is(err, ErrNotFound) {
		t.Fatalf("Exists(no such bucket) = %v, %v, want preserved S3 error", ok, err)
	}
	backend.removeFn = func(context.Context, string, string) error {
		return minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}
	}
	if err := store.Delete(ctx, "k"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete(no such bucket) error = %v, want preserved S3 error", err)
	}
}

func TestS3StoreListPresignBucket(t *testing.T) {
	ctx := context.Background()
	mod := time.Unix(1700000000, 0).UTC()
	var gotPrefix string
	backend := &fakeS3Backend{
		listFn: func(_ context.Context, bucket, prefix string) ([]s3ListedObject, error) {
			if bucket != "bkt" {
				t.Fatalf("list bucket = %q", bucket)
			}
			gotPrefix = prefix
			switch prefix {
			case "fail/":
				return nil, errors.New("list boom")
			case "cancel/":
				return nil, fmt.Errorf("list: %w", context.Canceled)
			case "bucket/":
				return nil, minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}
			}
			return []s3ListedObject{
				{key: "dir/a", size: 1, contentType: "text/plain", modTime: mod},
				{key: "dir/b", size: 2, contentType: "application/octet-stream", modTime: mod},
			}, nil
		},
		presignGetFn: func(_ context.Context, bucket, key string, expiry time.Duration) (string, error) {
			if bucket != "bkt" || key != "k" || expiry != time.Minute {
				t.Fatalf("presign get args = %q, %q, %s", bucket, key, expiry)
			}
			return "https://s3.example.com/get", nil
		},
		presignPutFn: func(_ context.Context, bucket, key string, expiry time.Duration) (string, error) {
			if bucket != "bkt" || key != "k" || expiry != time.Minute {
				t.Fatalf("presign put args = %q, %q, %s", bucket, key, expiry)
			}
			return "https://s3.example.com/put", nil
		},
		bucketExistsFn: func(_ context.Context, bucket string) (bool, error) {
			if bucket == "bkt" {
				return true, nil
			}
			if bucket == "errbkt" {
				return false, errors.New("head boom")
			}
			return false, nil
		},
		makeBucketFn: func(_ context.Context, bucket string) error {
			if bucket == "mkfail" {
				return errors.New("make boom")
			}
			return nil
		},
	}
	store := &S3Store{bucket: "bkt", backend: backend}

	items, err := store.List(ctx, "dir/")
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if gotPrefix != "dir/" || len(items) != 2 || items[0].Key != "dir/a" || items[1].Size != 2 ||
		items[0].ContentType != "text/plain" || !items[0].ModTime.Equal(mod) {
		t.Fatalf("List() prefix=%q items=%+v", gotPrefix, items)
	}
	// 空前缀与无尾斜杠前缀。
	if _, err := store.List(ctx, ""); err != nil || gotPrefix != "" {
		t.Fatalf("List(empty) err=%v prefix=%q", err, gotPrefix)
	}
	if _, err := store.List(ctx, "dir"); err != nil || gotPrefix != "dir" {
		t.Fatalf("List(dir) err=%v prefix=%q", err, gotPrefix)
	}
	for _, prefix := range []string{"/", "../bad", `bad\key`, "a//b"} {
		if _, err := store.List(ctx, prefix); !errors.Is(err, ErrInvalidKey) {
			t.Fatalf("List(%q) error = %v, want ErrInvalidKey", prefix, err)
		}
	}
	if _, err := store.List(canceledCtx(), "dir/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("List(canceled) error = %v", err)
	}
	listErr := errors.New("list boom")
	backend.listFn = func(_ context.Context, _, prefix string) ([]s3ListedObject, error) {
		if prefix == "fail/" {
			return nil, listErr
		}
		if prefix == "cancel/" {
			return nil, fmt.Errorf("list: %w", context.Canceled)
		}
		return nil, minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}
	}
	if _, err := store.List(ctx, "fail/"); !errors.Is(err, listErr) {
		t.Fatalf("List(fail) error = %v, want %v", err, listErr)
	}
	if _, err := store.List(ctx, "cancel/"); !errors.Is(err, context.Canceled) {
		t.Fatalf("List(cancel) error = %v", err)
	}
	if _, err := store.List(ctx, "bucket/"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("List(no such bucket) error = %v, want preserved S3 error", err)
	}

	if got, err := store.PresignGet(ctx, "k", time.Minute); err != nil || got != "https://s3.example.com/get" {
		t.Fatalf("PresignGet() = %q, %v", got, err)
	}
	if got, err := store.PresignPut(ctx, "k", time.Minute); err != nil || got != "https://s3.example.com/put" {
		t.Fatalf("PresignPut() = %q, %v", got, err)
	}
	if _, err := store.PresignGet(canceledCtx(), "k", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("PresignGet(canceled) error = %v", err)
	}
	if _, err := store.PresignPut(ctx, "../bad", time.Minute); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("PresignPut(invalid key) error = %v", err)
	}
	for _, expiry := range []time.Duration{0, 500 * time.Millisecond, MaxPresignExpiry + time.Second} {
		if _, err := store.PresignGet(ctx, "k", expiry); err == nil {
			t.Fatalf("PresignGet(%s) error = nil", expiry)
		}
		if _, err := store.PresignPut(ctx, "k", expiry); err == nil {
			t.Fatalf("PresignPut(%s) error = nil", expiry)
		}
	}
	backend.presignGetFn = func(context.Context, string, string, time.Duration) (string, error) {
		return "", errors.New("sign boom")
	}
	if _, err := store.PresignGet(ctx, "k", time.Minute); err == nil {
		t.Fatal("PresignGet(boom) error = nil")
	}
	backend.presignPutFn = func(context.Context, string, string, time.Duration) (string, error) {
		return "", errors.New("sign boom")
	}
	if _, err := store.PresignPut(ctx, "k", time.Minute); err == nil {
		t.Fatal("PresignPut(boom) error = nil")
	}

	if ok, err := store.BucketExists(ctx); err != nil || !ok {
		t.Fatalf("BucketExists() = %v, %v", ok, err)
	}
	if _, err := store.BucketExists(canceledCtx()); !errors.Is(err, context.Canceled) {
		t.Fatalf("BucketExists(canceled) error = %v", err)
	}
	store.bucket = "errbkt"
	if _, err := store.BucketExists(ctx); err == nil {
		t.Fatal("BucketExists(err) error = nil")
	}
	if err := store.EnsureBucket(ctx); err == nil || !strings.Contains(err.Error(), "check bucket") {
		t.Fatalf("EnsureBucket(check err) = %v", err)
	}
	if err := store.EnsureBucket(canceledCtx()); !errors.Is(err, context.Canceled) {
		t.Fatalf("EnsureBucket(canceled) error = %v", err)
	}
	store.bucket = "bkt"
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket(exists) error = %v", err)
	}
	store.bucket = "mkfail"
	if err := store.EnsureBucket(ctx); err == nil || !strings.Contains(err.Error(), "create bucket") {
		t.Fatalf("EnsureBucket(make err) = %v", err)
	}
	// BucketExists 返回 false 时创建桶成功。
	called := false
	backend.bucketExistsFn = func(context.Context, string) (bool, error) { return false, nil }
	backend.makeBucketFn = func(_ context.Context, bucket string) error {
		if bucket != "mkfail" {
			t.Fatalf("make bucket = %q", bucket)
		}
		called = true
		return nil
	}
	if err := store.EnsureBucket(ctx); err != nil || !called {
		t.Fatalf("EnsureBucket(create) = %v, called=%v", err, called)
	}
}

func TestMapS3Error(t *testing.T) {
	if err := mapS3Error("k", nil); err != nil {
		t.Fatalf("mapS3Error(nil) = %v", err)
	}
	if err := mapS3Error("k", context.Canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("mapS3Error(canceled) = %v", err)
	}
	if err := mapS3Error("k", context.DeadlineExceeded); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("mapS3Error(deadline) = %v", err)
	}
	for _, tc := range []struct {
		name string
		code string
		stat int
	}{
		{"NoSuchKey", "NoSuchKey", 404},
		{"NoSuchObject", "NoSuchObject", 404},
		{"NotFound", "NotFound", 404},
		{"NoSuchKey without status", "NoSuchKey", 0},
	} {
		t.Run("notfound/"+tc.name, func(t *testing.T) {
			orig := minio.ErrorResponse{Code: tc.code, StatusCode: tc.stat}
			err := mapS3Error("k", orig)
			if !errors.Is(err, ErrNotFound) || !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("mapS3Error(%s) = %v, want ErrNotFound", tc.code, err)
			}
			var resp minio.ErrorResponse
			if !errors.As(err, &resp) || resp.Code != tc.code {
				t.Fatalf("errors.As() = %+v, err=%v", resp, err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		resp minio.ErrorResponse
	}{
		{"no such bucket 404", minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404}},
		{"access denied 403", minio.ErrorResponse{Code: "AccessDenied", StatusCode: 403}},
		{"slowdown 503", minio.ErrorResponse{Code: "SlowDown", StatusCode: 503}},
		{"precondition failed 412", minio.ErrorResponse{Code: "PreconditionFailed", StatusCode: 412}},
		{"other 404", minio.ErrorResponse{Code: "Other", StatusCode: 404}},
	} {
		t.Run("preserved/"+tc.name, func(t *testing.T) {
			err := mapS3Error("k", tc.resp)
			if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist) {
				t.Fatalf("mapS3Error(%s) = %v, want preserved S3 error", tc.resp.Code, err)
			}
			var resp minio.ErrorResponse
			if !errors.As(err, &resp) || resp.Code != tc.resp.Code || resp.StatusCode != tc.resp.StatusCode {
				t.Fatalf("errors.As() = %+v, err=%v", resp, err)
			}
		})
	}
	boom := errors.New("boom")
	if err := mapS3Error("k", boom); !errors.Is(err, boom) {
		t.Fatalf("mapS3Error(plain) = %v", err)
	}
	// wrapped minio 错误同样可识别并保留 cause。
	wrappedNotFound := fmt.Errorf("wrapped: %w", minio.ErrorResponse{Code: "NoSuchKey"})
	if err := mapS3Error("k", wrappedNotFound); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mapS3Error(wrapped not found) = %v", err)
	}
	wrappedBucket := fmt.Errorf("wrapped: %w", minio.ErrorResponse{Code: "NoSuchBucket", StatusCode: 404})
	err := mapS3Error("k", wrappedBucket)
	if err == nil || errors.Is(err, ErrNotFound) || !errors.Is(err, wrappedBucket) {
		t.Fatalf("mapS3Error(wrapped bucket) = %v", err)
	}
	var resp minio.ErrorResponse
	if !errors.As(err, &resp) || resp.Code != "NoSuchBucket" {
		t.Fatalf("errors.As(wrapped bucket) = %+v, err=%v", resp, err)
	}
}

func TestS3ListedContentType(t *testing.T) {
	if got := s3ListedContentType(minio.ObjectInfo{ContentType: "image/png"}); got != "image/png" {
		t.Fatalf("contentType = %q", got)
	}
	if got := s3ListedContentType(minio.ObjectInfo{UserMetadata: minio.StringMap{"Content-Type": "text/plain"}}); got != "text/plain" {
		t.Fatalf("metadata contentType = %q", got)
	}
	if got := s3ListedContentType(minio.ObjectInfo{UserMetadata: minio.StringMap{"x-amz-meta-other": "v"}}); got != "" {
		t.Fatalf("missing contentType = %q, want empty", got)
	}
}

type fakeObject struct {
	data        []byte
	contentType string
}

type fakeS3Handler struct {
	mu        sync.Mutex
	objects   map[string]fakeObject
	buckets   map[string]bool
	lastListQ string
}

func newFakeS3Handler() *fakeS3Handler {
	return &fakeS3Handler{objects: map[string]fakeObject{}, buckets: map[string]bool{"bkt": true}}
}

func writeFakeS3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>`+code+`</Code><Message>`+code+`</Message></Error>`)
}

func (h *fakeS3Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	parts := strings.SplitN(path, "/", 2)
	bucket := parts[0]
	key := ""
	if len(parts) == 2 {
		key = parts[1]
	}
	if key == "" {
		h.serveBucket(w, r, bucket)
		return
	}
	h.serveObject(w, r, bucket, key)
}

func (h *fakeS3Handler) serveBucket(w http.ResponseWriter, r *http.Request, bucket string) {
	switch r.Method {
	case http.MethodGet:
		prefix := r.URL.Query().Get("prefix")
		h.mu.Lock()
		h.lastListQ = r.URL.RawQuery
		exists := h.buckets[bucket]
		h.mu.Unlock()
		if !exists {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket")
			return
		}
		h.mu.Lock()
		if prefix == "fail/" {
			h.mu.Unlock()
			writeFakeS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		withMetadata := r.URL.Query().Get("metadata") == "true"
		var contents strings.Builder
		count := 0
		for key, obj := range h.objects {
			if strings.HasPrefix(key, prefix) {
				count++
				metaXML := ""
				if withMetadata {
					metaXML = fmt.Sprintf(`<UserMetadata><content-type>%s</content-type></UserMetadata>`, obj.contentType)
				}
				fmt.Fprintf(&contents, `<Contents><Key>%s</Key><LastModified>2026-01-02T03:04:05.000Z</LastModified><ETag>"etag"</ETag><Size>%d</Size>%s</Contents>`, key, len(obj.data), metaXML)
			}
		}
		h.mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>%s</Name><Prefix>%s</Prefix><KeyCount>%d</KeyCount><MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated>%s</ListBucketResult>`, bucket, prefix, count, contents.String())
	case http.MethodHead:
		if bucket == "errbkt" || bucket == "failbkt" {
			writeFakeS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		h.mu.Lock()
		exists := h.buckets[bucket]
		h.mu.Unlock()
		if !exists {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket")
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodPut:
		if bucket == "failbkt" || bucket == "mkfail" {
			writeFakeS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		h.mu.Lock()
		h.buckets[bucket] = true
		h.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *fakeS3Handler) serveObject(w http.ResponseWriter, r *http.Request, bucket, key string) {
	h.mu.Lock()
	bucketExists := h.buckets[bucket]
	h.mu.Unlock()
	if !bucketExists {
		writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	switch r.Method {
	case http.MethodPut:
		if key == "fail.txt" {
			writeFakeS3Error(w, http.StatusInternalServerError, "InternalError")
			return
		}
		data, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.objects[key] = fakeObject{data: data, contentType: r.Header.Get("Content-Type")}
		h.mu.Unlock()
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
	case http.MethodHead, http.MethodGet:
		h.mu.Lock()
		obj, ok := h.objects[key]
		h.mu.Unlock()
		if !ok {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(obj.data)))
		w.Header().Set("Content-Type", obj.contentType)
		w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
		w.Header().Set("ETag", `"etag"`)
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(obj.data)
		}
	case http.MethodDelete:
		h.mu.Lock()
		_, ok := h.objects[key]
		delete(h.objects, key)
		h.mu.Unlock()
		if !ok {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func TestS3StoreWithMinioClient(t *testing.T) {
	handler := newFakeS3Handler()
	srv := httptest.NewTLSServer(handler)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	transport := srv.Client().Transport

	store, err := NewS3Store(S3Options{
		Endpoint:   host,
		Region:     "us-east-1",
		Bucket:     "bkt",
		AccessKey:  "ak",
		SecretKey:  "sk",
		Secure:     true,
		PathStyle:  true,
		Transport:  transport,
		MaxRetries: 1,
	})
	if err != nil {
		t.Fatalf("NewS3Store() error = %v", err)
	}
	ctx := context.Background()

	info, err := store.Put(ctx, "dir/file.txt", strings.NewReader("hello"), "text/plain")
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if info.Key != "dir/file.txt" || info.Size != 5 || info.ContentType != "text/plain" || info.ModTime.IsZero() {
		t.Fatalf("Put() info = %+v", info)
	}

	reader, gotInfo, err := store.Get(ctx, "dir/file.txt")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	data, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(data) != "hello" || gotInfo.Key != "dir/file.txt" || gotInfo.Size != 5 || gotInfo.ContentType != "text/plain" || gotInfo.ModTime.IsZero() {
		t.Fatalf("Get() = %q, %+v", data, gotInfo)
	}

	stat, err := store.Stat(ctx, "dir/file.txt")
	if err != nil || stat.Size != 5 || stat.ContentType != "text/plain" {
		t.Fatalf("Stat() = %+v, %v", stat, err)
	}
	if ok, err := store.Exists(ctx, "dir/file.txt"); err != nil || !ok {
		t.Fatalf("Exists() = %v, %v", ok, err)
	}
	if ok, err := store.Exists(ctx, "dir/missing.txt"); err != nil || ok {
		t.Fatalf("Exists(missing) = %v, %v", ok, err)
	}

	// 多对象列表与前缀过滤；空 Content-Type 归一化并与 Get/Stat 一致。
	otherInfo, err := store.Put(ctx, "dir/other.txt", strings.NewReader("other"), "")
	if err != nil {
		t.Fatalf("Put(other) error = %v", err)
	}
	if otherInfo.ContentType != defaultS3ContentType || otherInfo.ModTime.IsZero() {
		t.Fatalf("Put(other) info = %+v", otherInfo)
	}
	otherStat, err := store.Stat(ctx, "dir/other.txt")
	if err != nil || otherStat.ContentType != defaultS3ContentType || !otherStat.ModTime.Equal(otherInfo.ModTime) {
		t.Fatalf("Stat(other) = %+v, %v, want %+v", otherStat, err, otherInfo)
	}
	items, err := store.List(ctx, "dir/")
	if err != nil || len(items) != 2 {
		t.Fatalf("List() = %+v, %v", items, err)
	}
	listed := make(map[string]ObjectInfo, len(items))
	for _, item := range items {
		listed[item.Key] = item
	}
	if listed["dir/file.txt"].ContentType != "text/plain" || listed["dir/other.txt"].ContentType != defaultS3ContentType {
		t.Fatalf("List() items = %+v", items)
	}
	if _, err := store.List(ctx, "fail/"); err == nil {
		t.Fatal("List(fail) error = nil")
	}

	if got, err := store.PresignGet(ctx, "dir/file.txt", time.Minute); err != nil || !strings.Contains(got, "/bkt/dir/file.txt?") {
		t.Fatalf("PresignGet() = %q, %v", got, err)
	}
	if got, err := store.PresignPut(ctx, "dir/file.txt", time.Minute); err != nil || !strings.Contains(got, "/bkt/dir/file.txt?") {
		t.Fatalf("PresignPut() = %q, %v", got, err)
	}

	if ok, err := store.BucketExists(ctx); err != nil || !ok {
		t.Fatalf("BucketExists() = %v, %v", ok, err)
	}
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket(existing) error = %v", err)
	}

	// 对象不存在错误映射。
	if _, _, err := store.Get(ctx, "dir/missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) error = %v", err)
	}
	if _, err := store.Stat(ctx, "dir/missing.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat(missing) error = %v", err)
	}
	if err := store.Delete(ctx, "dir/file.txt"); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if ok, err := store.Exists(ctx, "dir/file.txt"); err != nil || ok {
		t.Fatalf("Exists(deleted) = %v, %v", ok, err)
	}
	if err := store.Delete(ctx, "dir/file.txt"); err != nil {
		t.Fatalf("Delete(missing) error = %v", err)
	}
	if _, err := store.Put(ctx, "fail.txt", strings.NewReader("x"), ""); err == nil {
		t.Fatal("Put(fail) error = nil")
	}
	if ok, err := store.Exists(ctx, "fail.txt"); err != nil || ok {
		t.Fatalf("Exists(failed upload) = %v, %v, want false, nil", ok, err)
	}

	// 桶创建与桶级错误。
	created, err := NewS3Store(S3Options{
		Endpoint:   host,
		Region:     "us-east-1",
		Bucket:     "newbkt",
		AccessKey:  "ak",
		SecretKey:  "sk",
		Secure:     true,
		PathStyle:  true,
		Transport:  transport,
		MaxRetries: 1,
	})
	if err != nil {
		t.Fatalf("NewS3Store(newbkt) error = %v", err)
	}
	if ok, err := created.BucketExists(ctx); err != nil || ok {
		t.Fatalf("BucketExists(newbkt) = %v, %v", ok, err)
	}
	if err := created.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket(newbkt) error = %v", err)
	}
	if ok, err := created.BucketExists(ctx); err != nil || !ok {
		t.Fatalf("BucketExists(newbkt created) = %v, %v", ok, err)
	}

	failing, err := NewS3Store(S3Options{
		Endpoint:   host,
		Region:     "us-east-1",
		Bucket:     "failbkt",
		AccessKey:  "ak",
		SecretKey:  "sk",
		Secure:     true,
		PathStyle:  true,
		Transport:  transport,
		MaxRetries: 1,
	})
	if err != nil {
		t.Fatalf("NewS3Store(failbkt) error = %v", err)
	}
	if _, err := failing.BucketExists(ctx); err == nil {
		t.Fatal("BucketExists(failbkt) error = nil")
	}
	if err := failing.EnsureBucket(ctx); err == nil {
		t.Fatal("EnsureBucket(failbkt) error = nil")
	}

	makeFail, err := NewS3Store(S3Options{
		Endpoint:   host,
		Region:     "us-east-1",
		Bucket:     "mkfail",
		AccessKey:  "ak",
		SecretKey:  "sk",
		Secure:     true,
		PathStyle:  true,
		Transport:  transport,
		MaxRetries: 1,
	})
	if err != nil {
		t.Fatalf("NewS3Store(mkfail) error = %v", err)
	}
	if err := makeFail.EnsureBucket(ctx); err == nil {
		t.Fatal("EnsureBucket(mkfail) error = nil")
	}

	// 桶不存在时 404 保留为 S3 桶错误，不映射为对象不存在。
	ghost, err := NewS3Store(S3Options{
		Endpoint:   host,
		Region:     "us-east-1",
		Bucket:     "ghost",
		AccessKey:  "ak",
		SecretKey:  "sk",
		Secure:     true,
		PathStyle:  true,
		Transport:  transport,
		MaxRetries: 1,
	})
	if err != nil {
		t.Fatalf("NewS3Store(ghost) error = %v", err)
	}
	_, err = ghost.List(ctx, "dir/")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("List(no such bucket) error = %v, want preserved S3 error", err)
	}
	var bucketResp minio.ErrorResponse
	if !errors.As(err, &bucketResp) || bucketResp.Code != "NoSuchBucket" {
		t.Fatalf("List(no such bucket) errors.As = %+v, err=%v", bucketResp, err)
	}

	// 直接覆盖适配层错误分支。
	backend := store.backend.(*minioBackend)
	if _, _, err := backend.getObject(ctx, "bkt", ""); err == nil {
		t.Fatal("getObject(invalid key) error = nil")
	}
	if _, err := backend.presignedGetObject(ctx, "bkt", "k", 0); err == nil {
		t.Fatal("presignedGetObject(invalid expiry) error = nil")
	}
	if _, err := backend.presignedPutObject(ctx, "bkt", "k", 0); err == nil {
		t.Fatal("presignedPutObject(invalid expiry) error = nil")
	}
}
