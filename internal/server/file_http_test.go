package server

import (
	"bytes"
	"encoding/json"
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

	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/file"
	"kratos-wsx-layout/internal/pkg/storage"
	"kratos-wsx-layout/internal/service"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/durationpb"
)

type fileHTTPEnvelope struct {
	Code   int             `json:"code"`
	Status bool            `json:"status"`
	Meta   map[string]any  `json:"meta"`
	Data   json.RawMessage `json:"data"`
}

type fileHTTPUploadResult struct {
	Key         string `json:"key"`
	Filename    string `json:"filename"`
	Size        int64  `json:"size"`
	ContentType string `json:"content_type"`
}

type fileHTTPErrorData struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func decodeFileHTTPEnvelope(t *testing.T, rec *httptest.ResponseRecorder) fileHTTPEnvelope {
	t.Helper()
	var env fileHTTPEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode response envelope: %v, body=%s", err, rec.Body.String())
	}
	return env
}

func newMultipartFileRequest(t *testing.T, target, filename, contentType, content string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	if contentType != "" {
		header.Set("Content-Type", contentType)
	}
	part, err := writer.CreatePart(header)
	if err != nil {
		t.Fatalf("create multipart part: %v", err)
	}
	if _, err := io.WriteString(part, content); err != nil {
		t.Fatalf("write multipart part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, target, &buf)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

// TestFileHTTPHandlerThroughServer 验证 file.HTTPHandler 挂载到真实 Kratos
// HTTP 服务后的上传、下载、Range/HEAD、错误信封与服务器 Filter 行为。
func TestFileHTTPHandlerThroughServer(t *testing.T) {
	store, err := storage.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewLocalStore() error = %v", err)
	}
	svc, err := file.NewService(store, file.Options{MaxSize: 1024})
	if err != nil {
		t.Fatalf("file.NewService() error = %v", err)
	}
	handler, err := file.NewHTTPHandler(svc, file.HTTPOptions{})
	if err != nil {
		t.Fatalf("file.NewHTTPHandler() error = %v", err)
	}

	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0", Timeout: durationpb.New(time.Second)},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
		Security: &conf.Security{
			Cors: &conf.Security_Cors{
				Enabled:        true,
				AllowedOrigins: []string{"https://app.example"},
			},
			RequestId: &conf.Security_RequestId{Enabled: true, Header: "X-Request-ID"},
		},
	}
	srv := NewHTTPServer(bc, service.NewTodoService(nil), newTestLogger(), noop.NewTracerProvider(), nil, nil, nil)
	srv.HandleFunc("/files/upload", handler.Upload)
	srv.HandleFunc("/files/download", handler.Download)

	const (
		origin = "https://app.example"
		body   = "hello range world"
	)
	setFilterHeaders := func(req *http.Request, requestID string) {
		req.Header.Set("Origin", origin)
		req.Header.Set("X-Request-ID", requestID)
	}
	assertFilterHeaders := func(t *testing.T, rec *httptest.ResponseRecorder, requestID string) {
		t.Helper()
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
			t.Fatalf("Access-Control-Allow-Origin = %q, want %q", got, origin)
		}
		if got := rec.Header().Get("X-Request-ID"); got != requestID {
			t.Fatalf("X-Request-ID = %q, want %q", got, requestID)
		}
	}

	// multipart 上传成功返回统一信封与筛选器头。
	uploadReq := newMultipartFileRequest(t, "/files/upload", "hello.txt", "text/plain", body)
	setFilterHeaders(uploadReq, "req-file-upload")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, uploadReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status = %d, body=%s", rec.Code, rec.Body.String())
	}
	assertFilterHeaders(t, rec, "req-file-upload")
	uploadEnv := decodeFileHTTPEnvelope(t, rec)
	if uploadEnv.Code != http.StatusOK || !uploadEnv.Status {
		t.Fatalf("upload envelope = %+v", uploadEnv)
	}
	if uploadEnv.Meta["request_id"] != "req-file-upload" {
		t.Fatalf("upload meta request_id = %v", uploadEnv.Meta["request_id"])
	}
	var uploaded fileHTTPUploadResult
	if err := json.Unmarshal(uploadEnv.Data, &uploaded); err != nil {
		t.Fatalf("decode upload data: %v", err)
	}
	if uploaded.Key == "" || uploaded.Filename != "hello.txt" || uploaded.Size != int64(len(body)) || uploaded.ContentType != "text/plain" {
		t.Fatalf("upload data = %+v", uploaded)
	}

	downloadPath := "/files/download?key=" + url.QueryEscape(uploaded.Key)

	// GET 下载内容与上传一致，headers 包含筛选器写入的值。
	downloadReq := httptest.NewRequest(http.MethodGet, downloadPath, nil)
	setFilterHeaders(downloadReq, "req-file-download")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, downloadReq)
	if rec.Code != http.StatusOK || rec.Body.String() != body {
		t.Fatalf("download = %d %q, want %q", rec.Code, rec.Body.String(), body)
	}
	assertFilterHeaders(t, rec, "req-file-download")
	if got := rec.Header().Get("Content-Type"); got != "text/plain" {
		t.Fatalf("download Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(got, `attachment; filename="`) || !strings.Contains(got, ".txt") {
		t.Fatalf("download Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("download X-Content-Type-Options = %q", got)
	}

	// LocalStore 文件支持 Seek，Range 请求返回 206。
	rangeReq := httptest.NewRequest(http.MethodGet, downloadPath, nil)
	rangeReq.Header.Set("Range", "bytes=6-10")
	setFilterHeaders(rangeReq, "req-file-range")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, rangeReq)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "range" {
		t.Fatalf("range download = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Range"); got != fmt.Sprintf("bytes 6-10/%d", len(body)) {
		t.Fatalf("Content-Range = %q", got)
	}
	assertFilterHeaders(t, rec, "req-file-range")

	// HEAD 下载返回响应头且无响应体。
	headReq := httptest.NewRequest(http.MethodHead, downloadPath, nil)
	setFilterHeaders(headReq, "req-file-head")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, headReq)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD download = %d body=%q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Length"); got != fmt.Sprintf("%d", len(body)) {
		t.Fatalf("HEAD Content-Length = %q", got)
	}
	assertFilterHeaders(t, rec, "req-file-head")

	// 文件不存在通过统一错误信封返回 404。
	missingReq := httptest.NewRequest(http.MethodGet, "/files/download?key=missing.txt", nil)
	setFilterHeaders(missingReq, "req-file-missing")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, missingReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing file status = %d, body=%s", rec.Code, rec.Body.String())
	}
	assertFilterHeaders(t, rec, "req-file-missing")
	missingEnv := decodeFileHTTPEnvelope(t, rec)
	var missingData fileHTTPErrorData
	if err := json.Unmarshal(missingEnv.Data, &missingData); err != nil {
		t.Fatalf("decode missing file error: %v", err)
	}
	if missingEnv.Code != http.StatusNotFound || missingEnv.Status || missingData.Reason != "FILE_NOT_FOUND" || missingData.Message == "" {
		t.Fatalf("missing file envelope = %+v data=%+v", missingEnv, missingData)
	}

	// 未注册路由仍由服务 NotFoundHandler 返回统一错误信封与筛选器头。
	routeReq := httptest.NewRequest(http.MethodGet, "/files/not-registered", nil)
	setFilterHeaders(routeReq, "req-file-route")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, routeReq)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route status = %d, body=%s", rec.Code, rec.Body.String())
	}
	assertFilterHeaders(t, rec, "req-file-route")
	routeEnv := decodeFileHTTPEnvelope(t, rec)
	var routeData fileHTTPErrorData
	if err := json.Unmarshal(routeEnv.Data, &routeData); err != nil {
		t.Fatalf("decode route error: %v", err)
	}
	if routeEnv.Code != http.StatusNotFound || routeEnv.Status || routeData.Reason != "NOT_FOUND" {
		t.Fatalf("unknown route envelope = %+v data=%+v", routeEnv, routeData)
	}

	// 超过 MaxSize 的上传映射为 413 与 FILE_TOO_LARGE。
	oversizeReq := newMultipartFileRequest(t, "/files/upload", "big.txt", "text/plain", strings.Repeat("x", 1025))
	setFilterHeaders(oversizeReq, "req-file-too-large")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, oversizeReq)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize upload status = %d, body=%s", rec.Code, rec.Body.String())
	}
	assertFilterHeaders(t, rec, "req-file-too-large")
	oversizeEnv := decodeFileHTTPEnvelope(t, rec)
	var oversizeData fileHTTPErrorData
	if err := json.Unmarshal(oversizeEnv.Data, &oversizeData); err != nil {
		t.Fatalf("decode oversize error: %v", err)
	}
	if oversizeEnv.Code != http.StatusRequestEntityTooLarge || oversizeEnv.Status || oversizeData.Reason != "FILE_TOO_LARGE" {
		t.Fatalf("oversize envelope = %+v data=%+v", oversizeEnv, oversizeData)
	}

	// 预检请求由服务器 CORS 筛选器直接处理。
	preflight := httptest.NewRequest(http.MethodOptions, "/files/upload", nil)
	preflight.Header.Set("Origin", origin)
	preflight.Header.Set("Access-Control-Request-Method", http.MethodPost)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, preflight)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("preflight status = %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != origin {
		t.Fatalf("preflight Access-Control-Allow-Origin = %q", got)
	}
}
