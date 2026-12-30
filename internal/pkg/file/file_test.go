package file

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/storage"
)

type fakeStore struct {
	putFn    func(context.Context, string, io.Reader, string) (storage.ObjectInfo, error)
	getFn    func(context.Context, string) (io.ReadCloser, storage.ObjectInfo, error)
	deleteFn func(context.Context, string) error
	existsFn func(context.Context, string) (bool, error)
}

func (f *fakeStore) Put(ctx context.Context, key string, r io.Reader, contentType string) (storage.ObjectInfo, error) {
	if f.putFn != nil {
		return f.putFn(ctx, key, r, contentType)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return storage.ObjectInfo{}, err
	}
	return storage.ObjectInfo{Key: key, Size: int64(len(data)), ContentType: contentType}, nil
}

func (f *fakeStore) Get(ctx context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
	if f.getFn != nil {
		return f.getFn(ctx, key)
	}
	return io.NopCloser(strings.NewReader("")), storage.ObjectInfo{Key: key}, nil
}

func (f *fakeStore) Delete(ctx context.Context, key string) error {
	if f.deleteFn != nil {
		return f.deleteFn(ctx, key)
	}
	return nil
}

func (f *fakeStore) Exists(ctx context.Context, key string) (bool, error) {
	if f.existsFn != nil {
		return f.existsFn(ctx, key)
	}
	return false, nil
}

type fakePresignStore struct {
	*fakeStore
	getFn    func(context.Context, string, time.Duration) (string, error)
	putFn    func(context.Context, string, time.Duration) (string, error)
	getCalls int
	putCalls int
}

func (f *fakePresignStore) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error) {
	f.getCalls++
	if f.getFn != nil {
		return f.getFn(ctx, key, expiry)
	}
	return "", nil
}

func (f *fakePresignStore) PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error) {
	f.putCalls++
	if f.putFn != nil {
		return f.putFn(ctx, key, expiry)
	}
	return "", nil
}

type fakeStatterStore struct {
	*fakeStore
	statFn   func(context.Context, string) (storage.ObjectInfo, error)
	statCall int
}

func (f *fakeStatterStore) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	f.statCall++
	if f.statFn != nil {
		return f.statFn(ctx, key)
	}
	return storage.ObjectInfo{Key: key}, nil
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestNewServiceValidatesOptions(t *testing.T) {
	if _, err := NewService(nil, Options{}); err == nil {
		t.Fatal("NewService(nil store) error = nil")
	}
	if _, err := NewService(&fakeStore{}, Options{MaxSize: -1}); err == nil {
		t.Fatal("NewService(negative max size) error = nil")
	}
	for _, prefix := range []string{"../bad", "a//b"} {
		if _, err := NewService(&fakeStore{}, Options{KeyPrefix: prefix}); err == nil {
			t.Fatalf("NewService(prefix %q) error = nil", prefix)
		}
	}
	for _, rule := range []string{"bad type", "*/png", "image/*.png", "/*"} {
		if _, err := NewService(&fakeStore{}, Options{AllowedContentTypes: []string{rule}}); err == nil {
			t.Fatalf("NewService(content type %q) error = nil", rule)
		}
	}
	for _, ext := range []string{".", "a/b", "a b"} {
		if _, err := NewService(&fakeStore{}, Options{AllowedExtensions: []string{ext}}); err == nil {
			t.Fatalf("NewService(extension %q) error = nil", ext)
		}
	}

	svc, err := NewService(&fakeStore{}, Options{
		MaxSize:             100,
		KeyPrefix:           " /uploads/ ",
		AllowedContentTypes: []string{"", "*", "IMAGE/PNG; q=1", "image/*"},
		AllowedExtensions:   []string{"", "PNG", ".jpg"},
	})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	if svc.prefix != "uploads" || svc.maxSize != 100 || len(svc.allowedTypes) != 3 || len(svc.allowedExts) != 2 {
		t.Fatalf("normalized service = %+v", svc)
	}
	if svc.allowedTypes[0] != "*/*" || svc.allowedTypes[1] != "image/png" || svc.allowedTypes[2] != "image/*" {
		t.Fatalf("allowedTypes = %v", svc.allowedTypes)
	}
	if svc.allowedExts[0] != ".png" || svc.allowedExts[1] != ".jpg" {
		t.Fatalf("allowedExts = %v", svc.allowedExts)
	}
	if svc.presigner != nil {
		t.Fatal("plain store unexpectedly supports presign")
	}

	ps := &fakePresignStore{fakeStore: &fakeStore{}}
	svc, err = NewService(ps, Options{KeyPrefix: "/"})
	if err != nil {
		t.Fatalf("NewService(presign store) error = %v", err)
	}
	if svc.presigner == nil || svc.prefix != "" {
		t.Fatalf("presign service = %+v", svc)
	}
}

func TestSanitizeFilenameAndContentType(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"dir/file.txt", "file.txt", true},
		{`a\b.txt`, "b.txt", true},
		{"  name.  ", "name", true},
		{"", "", false},
		{".", "", false},
		{"..", "", false},
		{"a/..", "", false},
		{"/", "", false},
		{"...", "", false},
		{"bad\x00name", "", false},
		{"bad\x7fname", "", false},
		{strings.Repeat("a", 256), "", false},
	}
	for _, tc := range cases {
		got, err := sanitizeFilename(tc.in)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Fatalf("sanitizeFilename(%q) = %q, %v; want %q", tc.in, got, err, tc.want)
			}
		} else if err == nil {
			t.Fatalf("sanitizeFilename(%q) error = nil, got %q", tc.in, got)
		}
	}

	ct, err := resolveContentType(" Text/Plain; charset=utf-8 ", "x.bin")
	if err != nil || ct != "text/plain" {
		t.Fatalf("resolveContentType(explicit) = %q, %v", ct, err)
	}
	if _, err := resolveContentType(";;bad", "x.bin"); err == nil {
		t.Fatal("resolveContentType(invalid) error = nil")
	}
	if ct, err := resolveContentType("", "photo.png"); err != nil || ct != "image/png" {
		t.Fatalf("resolveContentType(ext png) = %q, %v", ct, err)
	}
	if ct, err := resolveContentType("", "data.unknownext"); err != nil || ct != "application/octet-stream" {
		t.Fatalf("resolveContentType(unknown ext) = %q, %v", ct, err)
	}
	if ct, err := resolveContentType("", "noext"); err != nil || ct != "application/octet-stream" {
		t.Fatalf("resolveContentType(no ext) = %q, %v", ct, err)
	}
}

func TestUpload(t *testing.T) {
	ctx := context.Background()
	var recordedKey, recordedType, recordedData string
	mod := time.Unix(1700000000, 0).UTC()
	store := &fakeStore{
		putFn: func(_ context.Context, key string, r io.Reader, contentType string) (storage.ObjectInfo, error) {
			recordedKey = key
			recordedType = contentType
			data, err := io.ReadAll(r)
			if err != nil {
				return storage.ObjectInfo{}, err
			}
			recordedData = string(data)
			return storage.ObjectInfo{Key: key, Size: int64(len(data)), ContentType: contentType, ModTime: mod}, nil
		},
	}
	svc, err := NewService(store, Options{KeyPrefix: " uploads/ ", MaxSize: 10})
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	info, err := svc.Upload(ctx, UploadInput{
		Filename: "dir/Photo.JPG",
		Reader:   strings.NewReader("hello"),
	})
	if err != nil {
		t.Fatalf("Upload() error = %v", err)
	}
	if info.Key != recordedKey || !strings.HasPrefix(info.Key, "uploads/") || !strings.HasSuffix(info.Key, ".jpg") {
		t.Fatalf("Upload key = %q (recorded %q)", info.Key, recordedKey)
	}
	if info.Filename != "Photo.JPG" || info.Size != 5 || info.ContentType != "image/jpeg" || !info.ModTime.Equal(mod) {
		t.Fatalf("Upload info = %+v", info)
	}
	if recordedType != "image/jpeg" || recordedData != "hello" {
		t.Fatalf("store args type=%q data=%q", recordedType, recordedData)
	}
	if err := storage.ValidateKey(info.Key); err != nil {
		t.Fatalf("generated key invalid: %v", err)
	}

	// 显式 key 且不传 Filename 时使用 key 最后一段。
	info, err = svc.Upload(ctx, UploadInput{
		Key:         "docs/readme.txt",
		ContentType: "text/plain",
		Reader:      strings.NewReader("data"),
	})
	if err != nil {
		t.Fatalf("Upload(explicit key) error = %v", err)
	}
	if info.Key != "docs/readme.txt" || info.Filename != "readme.txt" {
		t.Fatalf("Upload(explicit key) info = %+v", info)
	}

	// 已知大小快速超限校验不读取内容。
	called := false
	store.putFn = func(context.Context, string, io.Reader, string) (storage.ObjectInfo, error) {
		called = true
		return storage.ObjectInfo{}, nil
	}
	if _, err := svc.Upload(ctx, UploadInput{
		Filename: "a.txt",
		Reader:   strings.NewReader("ignored"),
		Size:     11,
	}); !errors.Is(err, ErrFileTooLarge) || called {
		t.Fatalf("Upload(known oversize) = %v, called=%v", err, called)
	}

	// 流式超限（未知大小）返回 ErrFileTooLarge。
	store.putFn = (&fakeStore{}).Put
	if _, err := svc.Upload(ctx, UploadInput{
		Filename: "a.txt",
		Reader:   strings.NewReader("12345678901"),
		Size:     -1,
	}); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("Upload(stream oversize) error = %v", err)
	}
	// 恰好等于上限允许。
	if _, err := svc.Upload(ctx, UploadInput{
		Filename: "a.txt",
		Reader:   strings.NewReader("1234567890"),
	}); err != nil {
		t.Fatalf("Upload(exact limit) error = %v", err)
	}
	// 超过上限且上传内存错误时也保留 ErrFileTooLarge。
	store.putFn = func(_ context.Context, _ string, r io.Reader, _ string) (storage.ObjectInfo, error) {
		_, err := io.ReadAll(r)
		return storage.ObjectInfo{}, err
	}
	if _, err := svc.Upload(ctx, UploadInput{
		Filename: "a.txt",
		Reader:   strings.NewReader("12345678901"),
	}); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("Upload(wrapped oversize) error = %v", err)
	}

	// 入口校验与自定义 KeyFunc。
	svcNoLimit, err := NewService(&fakeStore{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcNoLimit.Upload(canceled(), UploadInput{Filename: "a.txt", Reader: strings.NewReader("x")}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Upload(canceled) error = %v", err)
	}
	if _, err := svcNoLimit.Upload(ctx, UploadInput{Filename: "a.txt"}); !errors.Is(err, ErrNilReader) {
		t.Fatalf("Upload(nil reader) error = %v", err)
	}
	if _, err := svcNoLimit.Upload(ctx, UploadInput{Reader: strings.NewReader("x")}); !errors.Is(err, ErrInvalidFilename) {
		t.Fatalf("Upload(no filename/key) error = %v", err)
	}
	if _, err := svcNoLimit.Upload(ctx, UploadInput{Key: "../bad", Filename: "a.txt", Reader: strings.NewReader("x")}); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("Upload(invalid key) error = %v", err)
	}
	if _, err := svcNoLimit.Upload(ctx, UploadInput{Filename: "a.txt", ContentType: ";;bad", Reader: strings.NewReader("x")}); err == nil {
		t.Fatal("Upload(invalid content type) error = nil")
	}
	if _, err := svcNoLimit.Upload(ctx, UploadInput{Filename: "..", Reader: strings.NewReader("x")}); !errors.Is(err, ErrInvalidFilename) {
		t.Fatalf("Upload(invalid filename) error = %v", err)
	}
	if _, err := svcNoLimit.Upload(ctx, UploadInput{Filename: "a.txt", Reader: nil}); !errors.Is(err, ErrNilReader) {
		t.Fatalf("Upload(nil reader) error = %v", err)
	}
	boom := errors.New("put boom")
	svcNoLimit.store = &fakeStore{putFn: func(context.Context, string, io.Reader, string) (storage.ObjectInfo, error) {
		return storage.ObjectInfo{}, boom
	}}
	if _, err := svcNoLimit.Upload(ctx, UploadInput{Filename: "a.txt", Reader: strings.NewReader("x")}); !errors.Is(err, boom) {
		t.Fatalf("Upload(store boom) error = %v", err)
	}
}

func TestUploadPolicyChecks(t *testing.T) {
	ctx := context.Background()
	var seenFilename, seenType string
	svc, err := NewService(&fakeStore{}, Options{
		AllowedContentTypes: []string{"image/*"},
		AllowedExtensions:   []string{"png"},
		KeyFunc: func(_ context.Context, filename, contentType string) (string, error) {
			seenFilename, seenType = filename, contentType
			return "custom/" + filename, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Upload(ctx, UploadInput{
		Filename:    "pic.PNG",
		ContentType: "image/png",
		Reader:      strings.NewReader("x"),
	}); err != nil {
		t.Fatalf("Upload(allowed) error = %v", err)
	}
	if seenFilename != "pic.PNG" || seenType != "image/png" {
		t.Fatalf("KeyFunc args = %q, %q", seenFilename, seenType)
	}
	if _, err := svc.Upload(ctx, UploadInput{
		Filename:    "doc.txt",
		ContentType: "text/plain",
		Reader:      strings.NewReader("x"),
	}); !errors.Is(err, ErrUnsupportedContentType) {
		t.Fatalf("Upload(type denied) error = %v", err)
	}
	if _, err := svc.Upload(ctx, UploadInput{
		Filename:    "doc.txt",
		ContentType: "image/png",
		Reader:      strings.NewReader("x"),
	}); !errors.Is(err, ErrUnsupportedExtension) {
		t.Fatalf("Upload(ext denied) error = %v", err)
	}
	if _, err := svc.Upload(ctx, UploadInput{
		Filename:    "pic",
		ContentType: "image/png",
		Reader:      strings.NewReader("x"),
	}); !errors.Is(err, ErrUnsupportedExtension) {
		t.Fatalf("Upload(no ext denied) error = %v", err)
	}

	// 通配规则与自定义 KeyFunc 错误/非法 key/熵源失败。
	svcAll, err := NewService(&fakeStore{}, Options{AllowedContentTypes: []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svcAll.Upload(ctx, UploadInput{Filename: "a.bin", ContentType: "application/x-custom", Reader: strings.NewReader("x")}); err != nil {
		t.Fatalf("Upload(wildcard) error = %v", err)
	}
	keyErr := errors.New("key boom")
	svcAll.keyFunc = func(context.Context, string, string) (string, error) { return "", keyErr }
	if _, err := svcAll.Upload(ctx, UploadInput{Filename: "a.txt", Reader: strings.NewReader("x")}); !errors.Is(err, keyErr) {
		t.Fatalf("Upload(keyFunc error) error = %v", err)
	}
	svcAll.keyFunc = func(context.Context, string, string) (string, error) { return "../bad", nil }
	if _, err := svcAll.Upload(ctx, UploadInput{Filename: "a.txt", Reader: strings.NewReader("x")}); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("Upload(keyFunc invalid) error = %v", err)
	}
	svcAll.keyFunc = nil
	svcAll.newUUID = func() (string, error) { return "", errors.New("entropy boom") }
	if _, err := svcAll.Upload(ctx, UploadInput{Filename: "a.txt", Reader: strings.NewReader("x")}); err == nil {
		t.Fatal("Upload(entropy error) error = nil")
	}
}

func TestLimitReader(t *testing.T) {
	lr := &limitReader{r: strings.NewReader("abc"), remaining: 2}
	buf := make([]byte, 10)
	n, err := lr.Read(buf)
	if err != nil || n != 2 || string(buf[:n]) != "ab" {
		t.Fatalf("Read() = %d, %q, %v", n, buf[:n], err)
	}
	if _, err := lr.Read(buf); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("Read(over) error = %v", err)
	}
	if n, err := lr.Read(nil); err != nil || n != 0 {
		t.Fatalf("Read(empty) = %d, %v", n, err)
	}

	// 恰好耗尽后底层 EOF。
	exact := &limitReader{r: strings.NewReader("ab"), remaining: 2}
	if _, err := io.ReadAll(exact); err != nil {
		t.Fatalf("ReadAll(exact) error = %v", err)
	}
	if _, err := exact.Read(buf); !errors.Is(err, io.EOF) {
		t.Fatalf("Read(exact eof) error = %v", err)
	}

	// 底层错误传播与空读后继续。
	readErr := errors.New("read boom")
	failing := &limitReader{r: errReader{err: readErr}, remaining: 5}
	if _, err := failing.Read(buf); !errors.Is(err, readErr) {
		t.Fatalf("Read(error) error = %v", err)
	}
	zero := &limitReader{r: &zeroThenReader{data: "x"}, remaining: 0}
	if _, err := zero.Read(buf); !errors.Is(err, ErrFileTooLarge) {
		t.Fatalf("Read(zero then data) error = %v", err)
	}
}

type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

type zeroThenReader struct {
	data string
	done bool
}

func (r *zeroThenReader) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		return 0, nil
	}
	copy(p, r.data)
	return len(r.data), nil
}

type closeErrReader struct {
	io.Reader
	err error
}

func (r closeErrReader) Close() error { return r.err }

func TestDownloadStatDeleteExists(t *testing.T) {
	ctx := context.Background()
	mod := time.Unix(1700000000, 0).UTC()
	closed := false
	store := &fakeStore{
		getFn: func(_ context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
			if key == "missing" {
				return nil, storage.ObjectInfo{}, storage.ErrNotFound
			}
			return &trackingCloser{Reader: strings.NewReader("data"), onClose: func() { closed = true }},
				storage.ObjectInfo{Key: key, Size: 4, ContentType: "text/plain", ModTime: mod}, nil
		},
	}
	svc, err := NewService(store, Options{})
	if err != nil {
		t.Fatal(err)
	}
	rc, info, err := svc.Download(ctx, "dir/a.txt")
	if err != nil {
		t.Fatalf("Download() error = %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "data" || info.Key != "dir/a.txt" || info.Filename != "a.txt" || info.Size != 4 || info.ContentType != "text/plain" || !info.ModTime.Equal(mod) {
		t.Fatalf("Download() = %q, %+v", data, info)
	}
	if _, _, err := svc.Download(canceled(), "dir/a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Download(canceled) error = %v", err)
	}
	if _, _, err := svc.Download(ctx, "../bad"); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("Download(invalid key) error = %v", err)
	}
	if _, _, err := svc.Download(ctx, "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Download(missing) error = %v", err)
	}

	closed = false
	info, err = svc.Stat(ctx, "dir/a.txt")
	if err != nil || info.Filename != "a.txt" || !closed {
		t.Fatalf("Stat() = %+v, %v, closed=%v", info, err, closed)
	}
	if _, err := svc.Stat(ctx, "../bad"); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("Stat(invalid key) error = %v", err)
	}
	if _, err := svc.Stat(ctx, "missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat(missing) error = %v", err)
	}
	closeErr := errors.New("close boom")
	store.getFn = func(_ context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
		return closeErrReader{Reader: strings.NewReader(""), err: closeErr}, storage.ObjectInfo{Key: key}, nil
	}
	if _, err := svc.Stat(ctx, "a.txt"); !errors.Is(err, closeErr) {
		t.Fatalf("Stat(close error) error = %v", err)
	}

	var deletedKey string
	store.deleteFn = func(_ context.Context, key string) error {
		deletedKey = key
		return nil
	}
	if err := svc.Delete(ctx, "a.txt"); err != nil || deletedKey != "a.txt" {
		t.Fatalf("Delete() = %v, key=%q", err, deletedKey)
	}
	if err := svc.Delete(canceled(), "a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Delete(canceled) error = %v", err)
	}
	if err := svc.Delete(ctx, "../bad"); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("Delete(invalid key) error = %v", err)
	}
	store.deleteFn = func(context.Context, string) error { return errors.New("delete boom") }
	if err := svc.Delete(ctx, "a.txt"); err == nil {
		t.Fatal("Delete(boom) error = nil")
	}

	store.existsFn = func(context.Context, string) (bool, error) { return true, nil }
	if ok, err := svc.Exists(ctx, "a.txt"); err != nil || !ok {
		t.Fatalf("Exists() = %v, %v", ok, err)
	}
	if ok, err := svc.Exists(canceled(), "a.txt"); !errors.Is(err, context.Canceled) || ok {
		t.Fatalf("Exists(canceled) = %v, %v", ok, err)
	}
	if ok, err := svc.Exists(ctx, "../bad"); !errors.Is(err, storage.ErrInvalidKey) || ok {
		t.Fatalf("Exists(invalid key) = %v, %v", ok, err)
	}
	store.existsFn = func(context.Context, string) (bool, error) { return false, errors.New("exists boom") }
	if ok, err := svc.Exists(ctx, "a.txt"); err == nil || ok {
		t.Fatalf("Exists(boom) = %v, %v", ok, err)
	}
}

type trackingCloser struct {
	io.Reader
	onClose func()
}

func (r *trackingCloser) Close() error {
	if r.onClose != nil {
		r.onClose()
	}
	return nil
}

func TestPresign(t *testing.T) {
	ctx := context.Background()
	ps := &fakePresignStore{fakeStore: &fakeStore{}}
	svc, err := NewService(ps, Options{})
	if err != nil {
		t.Fatal(err)
	}
	var gotKey string
	var gotExpiry time.Duration
	ps.getFn = func(_ context.Context, key string, expiry time.Duration) (string, error) {
		gotKey, gotExpiry = key, expiry
		return "https://example.com/get", nil
	}
	if got, err := svc.PresignGet(ctx, "a/b.txt", time.Minute); err != nil || got != "https://example.com/get" || gotKey != "a/b.txt" || gotExpiry != time.Minute {
		t.Fatalf("PresignGet() = %q, %v, key=%q expiry=%s", got, err, gotKey, gotExpiry)
	}
	ps.putFn = func(_ context.Context, key string, expiry time.Duration) (string, error) {
		gotKey, gotExpiry = key, expiry
		return "https://example.com/put", nil
	}
	if got, err := svc.PresignPut(ctx, "a/b.txt", time.Minute); err != nil || got != "https://example.com/put" || gotKey != "a/b.txt" || gotExpiry != time.Minute {
		t.Fatalf("PresignPut() = %q, %v, key=%q expiry=%s", got, err, gotKey, gotExpiry)
	}
	for _, expiry := range []time.Duration{0, storage.MinPresignExpiry - time.Nanosecond, storage.MaxPresignExpiry + time.Second} {
		if _, err := svc.PresignGet(ctx, "a.txt", expiry); !errors.Is(err, ErrInvalidExpiry) {
			t.Fatalf("PresignGet(%s) error = %v", expiry, err)
		}
		if _, err := svc.PresignPut(ctx, "a.txt", expiry); !errors.Is(err, ErrInvalidExpiry) {
			t.Fatalf("PresignPut(%s) error = %v", expiry, err)
		}
	}
	if _, err := svc.PresignGet(canceled(), "a.txt", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("PresignGet(canceled) error = %v", err)
	}
	if _, err := svc.PresignGet(ctx, "../bad", time.Minute); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("PresignGet(invalid key) error = %v", err)
	}
	ps.getFn = func(context.Context, string, time.Duration) (string, error) { return "", errors.New("sign boom") }
	if _, err := svc.PresignGet(ctx, "a.txt", time.Minute); err == nil {
		t.Fatal("PresignGet(boom) error = nil")
	}
	ps.putFn = func(context.Context, string, time.Duration) (string, error) { return "", errors.New("sign boom") }
	if _, err := svc.PresignPut(ctx, "a.txt", time.Minute); err == nil {
		t.Fatal("PresignPut(boom) error = nil")
	}

	plain, err := NewService(&fakeStore{}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plain.PresignGet(ctx, "a.txt", time.Minute); !errors.Is(err, ErrPresignUnsupported) {
		t.Fatalf("PresignGet(unsupported) error = %v", err)
	}
	if _, err := plain.PresignPut(ctx, "a.txt", time.Minute); !errors.Is(err, ErrPresignUnsupported) {
		t.Fatalf("PresignPut(unsupported) error = %v", err)
	}
	// 不支持预签名时也先校验输入，避免能力错误掩盖非法 key/有效期/ctx。
	if _, err := plain.PresignGet(canceled(), "a.txt", time.Minute); !errors.Is(err, context.Canceled) {
		t.Fatalf("PresignGet(unsupported, canceled) error = %v", err)
	}
	if _, err := plain.PresignGet(ctx, "../bad", time.Minute); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("PresignGet(unsupported, invalid key) error = %v", err)
	}
	if _, err := plain.PresignPut(ctx, "a.txt", 0); !errors.Is(err, ErrInvalidExpiry) {
		t.Fatalf("PresignPut(unsupported, invalid expiry) error = %v", err)
	}
}

func TestStatStatter(t *testing.T) {
	ctx := context.Background()
	mod := time.Unix(1700000000, 0).UTC()
	getCalled := false
	st := &fakeStatterStore{
		fakeStore: &fakeStore{
			getFn: func(context.Context, string) (io.ReadCloser, storage.ObjectInfo, error) {
				getCalled = true
				return io.NopCloser(strings.NewReader("")), storage.ObjectInfo{}, nil
			},
		},
		statFn: func(_ context.Context, key string) (storage.ObjectInfo, error) {
			return storage.ObjectInfo{Key: key, Size: 7, ContentType: "text/plain", ModTime: mod}, nil
		},
	}
	svc, err := NewService(st, Options{})
	if err != nil {
		t.Fatal(err)
	}
	info, err := svc.Stat(ctx, "dir/a.txt")
	if err != nil || info.Key != "dir/a.txt" || info.Filename != "a.txt" || info.Size != 7 ||
		info.ContentType != "text/plain" || !info.ModTime.Equal(mod) {
		t.Fatalf("Stat(statter) = %+v, %v", info, err)
	}
	if getCalled || st.statCall != 1 {
		t.Fatalf("Stat(statter) getCalled=%v statCall=%d", getCalled, st.statCall)
	}

	statErr := errors.New("stat boom")
	st.statFn = func(context.Context, string) (storage.ObjectInfo, error) {
		return storage.ObjectInfo{}, statErr
	}
	if _, err := svc.Stat(ctx, "dir/a.txt"); !errors.Is(err, statErr) {
		t.Fatalf("Stat(statter error) error = %v", err)
	}

	st.statCall = 0
	if _, err := svc.Stat(canceled(), "dir/a.txt"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Stat(statter canceled) error = %v", err)
	}
	if _, err := svc.Stat(ctx, "../bad"); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("Stat(statter invalid key) error = %v", err)
	}
	if st.statCall != 0 {
		t.Fatalf("Stat(statter) validation still called store: statCall=%d", st.statCall)
	}
}
