package file

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"strings"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/storage"
)

type testEnvelope struct {
	Code   int             `json:"code"`
	Status bool            `json:"status"`
	Meta   map[string]any  `json:"meta"`
	Data   json.RawMessage `json:"data"`
}

func decodeEnvelope(t *testing.T, rec *httptest.ResponseRecorder) (testEnvelope, []byte) {
	t.Helper()
	var env testEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal envelope %q: %v", rec.Body.String(), err)
	}
	var data struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if len(env.Data) > 0 {
		_ = json.Unmarshal(env.Data, &data)
	}
	return env, []byte(data.Reason + "|" + data.Message)
}

func errorReason(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	env, _ := decodeEnvelope(t, rec)
	var data struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil {
		t.Fatalf("unmarshal error data %s: %v", env.Data, err)
	}
	return data.Reason
}

type multipartFile struct {
	field       string
	filename    string
	contentType string
	content     string
}

func newMultipartRequest(t *testing.T, method, target string, files ...multipartFile) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("note", "ignored")
	for _, f := range files {
		h := textproto.MIMEHeader{}
		if f.filename == "" {
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q`, f.field))
		} else {
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%q`, f.field, f.filename))
		}
		if f.contentType != "" {
			h.Set("Content-Type", f.contentType)
		}
		part, err := w.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(part, f.content)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

func newLocalFileService(t *testing.T, opts Options) *Service {
	t.Helper()
	store, err := storage.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(store, opts)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestNewHTTPHandler(t *testing.T) {
	svc := newLocalFileService(t, Options{})
	if _, err := NewHTTPHandler(nil, HTTPOptions{}); err == nil {
		t.Fatal("NewHTTPHandler(nil) error = nil")
	}
	for _, prefix := range []string{"/", "bad\x00path", "a//b"} {
		if _, err := NewHTTPHandler(svc, HTTPOptions{KeyPathPrefix: prefix}); err == nil {
			t.Fatalf("NewHTTPHandler(prefix %q) error = nil", prefix)
		}
	}
	h, err := NewHTTPHandler(svc, HTTPOptions{})
	if err != nil {
		t.Fatalf("NewHTTPHandler() error = %v", err)
	}
	if h.field != DefaultFileField || h.query != DefaultKeyQueryParam || h.prefix != "" || h.inline {
		t.Fatalf("default handler = %+v", h)
	}
	h, err = NewHTTPHandler(svc, HTTPOptions{
		FileField:     " upload ",
		KeyQueryParam: " path ",
		KeyPathPrefix: "files",
		Inline:        true,
	})
	if err != nil {
		t.Fatalf("NewHTTPHandler(custom) error = %v", err)
	}
	if h.field != "upload" || h.query != "path" || h.prefix != "/files/" || !h.inline {
		t.Fatalf("custom handler = %+v", h)
	}
}

func TestHTTPUpload(t *testing.T) {
	svc := newLocalFileService(t, Options{MaxSize: 100})
	h, err := NewHTTPHandler(svc, HTTPOptions{})
	if err != nil {
		t.Fatal(err)
	}

	// 方法、Content-Type 与 multipart 错误。
	rec := httptest.NewRecorder()
	h.Upload(rec, httptest.NewRequest(http.MethodGet, "/upload", nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("wrong method = %d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	if reason := errorReason(t, rec); reason != "METHOD_NOT_ALLOWED" {
		t.Fatalf("wrong method reason = %q", reason)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	h.Upload(rec, req)
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "INVALID_MULTIPART" {
		t.Fatalf("invalid content type = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("x"))
	req.Header.Set("Content-Type", "multipart/form-data")
	h.Upload(rec, req)
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "INVALID_MULTIPART" {
		t.Fatalf("missing boundary = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/upload", strings.NewReader("--xyz\r\nbadheader\r\n\r\n"))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=xyz")
	h.Upload(rec, req)
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "INVALID_MULTIPART" {
		t.Fatalf("malformed multipart = %d %s", rec.Code, rec.Body.String())
	}

	// 没有文件字段或 file 字段无 filename。
	rec = httptest.NewRecorder()
	h.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "other", filename: "a.txt", content: "x"}))
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "FILE_REQUIRED" {
		t.Fatalf("missing file = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "file", filename: "", content: "x"}))
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "FILE_REQUIRED" {
		t.Fatalf("non-file field = %d %s", rec.Code, rec.Body.String())
	}

	// 成功上传：跳过其他字段，返回统一信封，内容真实写入存储。
	rec = httptest.NewRecorder()
	h.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{
		field:       "file",
		filename:    "avatar.png",
		contentType: "image/png",
		content:     "hello",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status = %d body=%s", rec.Code, rec.Body.String())
	}
	env, _ := decodeEnvelope(t, rec)
	var result struct {
		Key         string `json:"key"`
		Filename    string `json:"filename"`
		Size        int64  `json:"size"`
		ContentType string `json:"content_type"`
	}
	if err := json.Unmarshal(env.Data, &result); err != nil {
		t.Fatalf("unmarshal upload data: %v", err)
	}
	if !env.Status || result.Filename != "avatar.png" || result.Size != 5 || result.ContentType != "image/png" || result.Key == "" {
		t.Fatalf("upload envelope = %+v data=%s", env, env.Data)
	}
	rc, info, err := svc.Download(context.Background(), result.Key)
	if err != nil {
		t.Fatalf("Download(uploaded) error = %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello" || info.ContentType != "image/png" {
		t.Fatalf("uploaded content = %q, %+v", data, info)
	}

	// 自定义字段名。
	customH, err := NewHTTPHandler(svc, HTTPOptions{FileField: "upload"})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	customH.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "upload", filename: "a.txt", content: "abc"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("custom field upload = %d %s", rec.Code, rec.Body.String())
	}

	// 业务错误映射。
	limited := newLocalFileService(t, Options{MaxSize: 3})
	limitedH, _ := NewHTTPHandler(limited, HTTPOptions{})
	rec = httptest.NewRecorder()
	limitedH.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "file", filename: "a.txt", content: "hello"}))
	if rec.Code != http.StatusRequestEntityTooLarge || errorReason(t, rec) != "FILE_TOO_LARGE" {
		t.Fatalf("oversize upload = %d %s", rec.Code, rec.Body.String())
	}

	typeLimited := newLocalFileService(t, Options{AllowedContentTypes: []string{"image/*"}})
	typeH, _ := NewHTTPHandler(typeLimited, HTTPOptions{})
	rec = httptest.NewRecorder()
	typeH.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "file", filename: "a.txt", contentType: "text/plain", content: "x"}))
	if rec.Code != http.StatusUnsupportedMediaType || errorReason(t, rec) != "UNSUPPORTED_MEDIA_TYPE" {
		t.Fatalf("content type denied = %d %s", rec.Code, rec.Body.String())
	}

	extLimited := newLocalFileService(t, Options{AllowedExtensions: []string{".png"}})
	extH, _ := NewHTTPHandler(extLimited, HTTPOptions{})
	rec = httptest.NewRecorder()
	extH.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "file", filename: "a.txt", contentType: "image/png", content: "x"}))
	if rec.Code != http.StatusUnsupportedMediaType || errorReason(t, rec) != "UNSUPPORTED_FILE_EXTENSION" {
		t.Fatalf("extension denied = %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	h.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "file", filename: "..", content: "x"}))
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "INVALID_FILENAME" {
		t.Fatalf("invalid filename upload = %d %s", rec.Code, rec.Body.String())
	}

	// 存储内部错误归一化为 500 且不泄露原始消息。
	boom := errors.New("secret backend detail")
	failingSvc, err := NewService(&fakeStore{putFn: func(context.Context, string, io.Reader, string) (storage.ObjectInfo, error) {
		return storage.ObjectInfo{}, boom
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	failingH, _ := NewHTTPHandler(failingSvc, HTTPOptions{})
	rec = httptest.NewRecorder()
	failingH.Upload(rec, newMultipartRequest(t, http.MethodPost, "/upload", multipartFile{field: "file", filename: "a.txt", content: "x"}))
	if rec.Code != http.StatusInternalServerError || errorReason(t, rec) != "INTERNAL_ERROR" || strings.Contains(rec.Body.String(), "secret backend detail") {
		t.Fatalf("backend error upload = %d %s", rec.Code, rec.Body.String())
	}
}

func TestHTTPDownload(t *testing.T) {
	svc := newLocalFileService(t, Options{})
	ctx := context.Background()
	if _, err := svc.Upload(ctx, UploadInput{
		Key:         "dir/a.txt",
		Filename:    "a.txt",
		ContentType: "text/plain",
		Reader:      strings.NewReader("hello"),
	}); err != nil {
		t.Fatal(err)
	}
	h, err := NewHTTPHandler(svc, HTTPOptions{KeyPathPrefix: "/files/"})
	if err != nil {
		t.Fatal(err)
	}

	// 方法校验。
	rec := httptest.NewRecorder()
	h.Download(rec, httptest.NewRequest(http.MethodPost, "/files/dir/a.txt", nil))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("download wrong method = %d allow=%q", rec.Code, rec.Header().Get("Allow"))
	}

	// 缺少 key。
	rec = httptest.NewRecorder()
	h.Download(rec, httptest.NewRequest(http.MethodGet, "/files/", nil))
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "FILE_KEY_REQUIRED" {
		t.Fatalf("missing key = %d %s", rec.Code, rec.Body.String())
	}

	// 路径前缀命中，LocalStore 文件支持 Seek，提供 Range。
	rec = httptest.NewRecorder()
	h.Download(rec, httptest.NewRequest(http.MethodGet, "/files/dir/a.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("download = %d %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "text/plain" ||
		rec.Header().Get("Content-Disposition") != "attachment; filename=\"a.txt\"; filename*=UTF-8''a.txt" ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("download headers = %v", rec.Header())
	}

	req := httptest.NewRequest(http.MethodGet, "/files/dir/a.txt", nil)
	req.Header.Set("Range", "bytes=1-3")
	rec = httptest.NewRecorder()
	h.Download(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "ell" || rec.Header().Get("Content-Range") != "bytes 1-3/5" {
		t.Fatalf("range download = %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Range"))
	}

	// 路径前缀未命中时回退 query；query 参数名可自定义。
	rec = httptest.NewRecorder()
	h.Download(rec, httptest.NewRequest(http.MethodGet, "/other?key="+url.QueryEscape("dir/a.txt"), nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("query fallback = %d %q", rec.Code, rec.Body.String())
	}
	custom, err := NewHTTPHandler(svc, HTTPOptions{KeyQueryParam: "path", Inline: true})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	custom.Download(rec, httptest.NewRequest(http.MethodGet, "/download?path=dir/a.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("custom query = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "inline; ") {
		t.Fatalf("inline disposition = %q", got)
	}

	// 不存在、非法 key 与内部错误。
	rec = httptest.NewRecorder()
	h.Download(rec, httptest.NewRequest(http.MethodGet, "/files/missing.txt", nil))
	if rec.Code != http.StatusNotFound || errorReason(t, rec) != "FILE_NOT_FOUND" {
		t.Fatalf("missing download = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.Download(rec, httptest.NewRequest(http.MethodGet, "/download?key="+url.QueryEscape("../bad"), nil))
	if rec.Code != http.StatusBadRequest || errorReason(t, rec) != "INVALID_FILE_KEY" {
		t.Fatalf("invalid key download = %d %s", rec.Code, rec.Body.String())
	}
	badSvc, err := NewService(&fakeStore{getFn: func(context.Context, string) (io.ReadCloser, storage.ObjectInfo, error) {
		return nil, storage.ObjectInfo{}, errors.New("secret download detail")
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	badH, _ := NewHTTPHandler(badSvc, HTTPOptions{})
	rec = httptest.NewRecorder()
	badH.Download(rec, httptest.NewRequest(http.MethodGet, "/download?key=a.txt", nil))
	if rec.Code != http.StatusInternalServerError || errorReason(t, rec) != "INTERNAL_ERROR" || strings.Contains(rec.Body.String(), "secret download detail") {
		t.Fatalf("backend download error = %d %s", rec.Code, rec.Body.String())
	}

	// 非 Seek 读取流：完整响应与 HEAD，无 ContentType 时回退 octet-stream。
	mod := time.Unix(1700000000, 0).UTC()
	plainSvc, err := NewService(&fakeStore{getFn: func(_ context.Context, key string) (io.ReadCloser, storage.ObjectInfo, error) {
		return io.NopCloser(strings.NewReader("hello")), storage.ObjectInfo{Key: key, Size: 5, ModTime: mod}, nil
	}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	plainH, _ := NewHTTPHandler(plainSvc, HTTPOptions{})
	rec = httptest.NewRecorder()
	plainH.Download(rec, httptest.NewRequest(http.MethodGet, "/download?key=dir/b.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" || rec.Header().Get("Content-Length") != "5" ||
		rec.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("non-seek download = %d %q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}
	rec = httptest.NewRecorder()
	plainH.Download(rec, httptest.NewRequest(http.MethodHead, "/download?key=dir/b.txt", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 || rec.Header().Get("Content-Length") != "5" {
		t.Fatalf("non-seek head = %d body=%q headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}

	// 非 Seek 流收到 Range 请求时返回 416 错误信封，而非 200 全量。
	req = httptest.NewRequest(http.MethodGet, "/download?key=dir/b.txt", nil)
	req.Header.Set("Range", "bytes=0-1")
	rec = httptest.NewRecorder()
	plainH.Download(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable || errorReason(t, rec) != "RANGE_NOT_SUPPORTED" ||
		rec.Body.String() == "hello" {
		t.Fatalf("non-seek range = %d %s", rec.Code, rec.Body.String())
	}
	req = httptest.NewRequest(http.MethodHead, "/download?key=dir/b.txt", nil)
	req.Header.Set("Range", "bytes=0-1")
	rec = httptest.NewRecorder()
	plainH.Download(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("non-seek head range = %d %s", rec.Code, rec.Body.String())
	}
}

func TestContentDispositionAndNormalizeError(t *testing.T) {
	if got := contentDisposition("a.txt", false); got != `attachment; filename="a.txt"; filename*=UTF-8''a.txt` {
		t.Fatalf("contentDisposition(ascii) = %q", got)
	}
	got := contentDisposition("报告 \"x\"\\\x01?.txt", true)
	if !strings.HasPrefix(got, `inline; filename="`) || !strings.Contains(got, "%E6%8A%A5%E5%91%8A") || strings.ContainsAny(got, "\r\n") {
		t.Fatalf("contentDisposition(escaped) = %q", got)
	}
	if strings.Contains(got, `filename="报告`) {
		t.Fatalf("contentDisposition ascii part not escaped: %q", got)
	}

	if normalizeHTTPError(nil) != nil {
		t.Fatal("normalizeHTTPError(nil) != nil")
	}
	cases := []struct {
		err     error
		code    int
		reason  string
		wrapped bool
	}{
		{storage.ErrNotFound, http.StatusNotFound, "FILE_NOT_FOUND", true},
		{ErrFileTooLarge, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", true},
		{ErrUnsupportedContentType, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", true},
		{ErrUnsupportedExtension, http.StatusUnsupportedMediaType, "UNSUPPORTED_FILE_EXTENSION", true},
		{ErrInvalidFilename, http.StatusBadRequest, "INVALID_FILENAME", true},
		{storage.ErrInvalidKey, http.StatusBadRequest, "INVALID_FILE_KEY", true},
		{ErrNilReader, http.StatusBadRequest, "INVALID_FILE_REQUEST", true},
		{ErrPresignUnsupported, http.StatusNotImplemented, "PRESIGN_UNSUPPORTED", true},
		{ErrRangeNotSupported, http.StatusRequestedRangeNotSatisfiable, "RANGE_NOT_SUPPORTED", true},
		{errors.New("boom"), http.StatusInternalServerError, errs.UnknownReason, false},
	}
	for _, tc := range cases {
		err := tc.err
		if tc.wrapped {
			err = fmt.Errorf("wrapped: %w", tc.err)
		}
		got := normalizeHTTPError(err)
		var appErr *errs.Error
		if !errors.As(got, &appErr) {
			t.Fatalf("normalizeHTTPError(%v) type = %T", tc.err, got)
		}
		if appErr.Code() != tc.code || appErr.Reason() != tc.reason {
			t.Fatalf("normalizeHTTPError(%v) = code=%d reason=%q; want %d %q", tc.err, appErr.Code(), appErr.Reason(), tc.code, tc.reason)
		}
	}
}
