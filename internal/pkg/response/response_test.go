package response

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kratos-wsx-layout/internal/pkg/consts"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	"google.golang.org/genproto/googleapis/api/httpbody"
)

type redirectError struct{}

func (redirectError) Error() string           { return "redirect" }
func (redirectError) Redirect() (string, int) { return "/target", http.StatusFound }

type errWriter struct{ header http.Header }

func (w errWriter) Header() http.Header { return w.header }
func (w errWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}
func (w errWriter) WriteHeader(int) {}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (errReader) Close() error             { return nil }

func TestEncodeResponse(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	if err := EncodeResponse(rec, req, map[string]any{"id": "1"}); err != nil {
		t.Fatalf("EncodeResponse() error = %v", err)
	}
	var body Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != 200 || !body.Status || body.Meta == nil {
		t.Fatalf("body = %+v", body)
	}
	if rec.Header().Get("Content-Type") != "application/json; charset=utf-8" {
		t.Fatalf("content type = %q", rec.Header().Get("Content-Type"))
	}
	// nil data
	rec = httptest.NewRecorder()
	if err := EncodeResponse(rec, req, nil); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Data != nil {
		t.Fatalf("nil data body = %+v, %v", body, err)
	}
	// httpbody delegates to Kratos encoder
	rec = httptest.NewRecorder()
	raw := &httpbody.HttpBody{ContentType: "text/plain", Data: []byte("raw")}
	if err := EncodeResponse(rec, req, raw); err != nil {
		t.Fatalf("EncodeResponse(httpbody) = %v", err)
	}
	if rec.Body.String() != "raw" || rec.Header().Get("Content-Type") != "text/plain" {
		t.Fatalf("httpbody response = %q, %q", rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	// double pointer httpbody also delegates
	rec = httptest.NewRecorder()
	double := &raw
	if err := EncodeResponse(rec, req, double); err != nil {
		t.Fatalf("EncodeResponse(**httpbody) = %v", err)
	}
	if rec.Body.String() != "raw" {
		t.Fatalf("double httpbody response = %q", rec.Body.String())
	}
	// redirector delegates
	rec = httptest.NewRecorder()
	if err := EncodeResponse(rec, req, redirectError{}); err != nil {
		t.Fatalf("EncodeResponse(redirect) = %v", err)
	}
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/target" {
		t.Fatalf("redirect response = %d, %q", rec.Code, rec.Header().Get("Location"))
	}
	// marshal error
	if err := EncodeResponse(httptest.NewRecorder(), req, make(chan int)); err == nil {
		t.Fatal("EncodeResponse(unmarshalable) error = nil")
	}
	// write error
	writer := errWriter{header: http.Header{}}
	if err := EncodeResponse(writer, req, map[string]string{"a": "b"}); err == nil {
		t.Fatal("EncodeResponse(write error) error = nil")
	}
}

func TestEncodeError(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	// nil error is a no-op
	rec := httptest.NewRecorder()
	EncodeError(rec, req, nil)
	if rec.Body.Len() != 0 {
		t.Fatal("EncodeError(nil) wrote body")
	}
	// typed error with metadata
	rec = httptest.NewRecorder()
	errWithMeta := kerrors.NotFound("TODO_NOT_FOUND", "todo not found").WithMetadata(map[string]string{
		"retry_after": "30",
		"reason":      "should-not-override",
	})
	EncodeError(rec, req, errWithMeta)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("error status = %d", rec.Code)
	}
	var body Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != http.StatusNotFound || body.Status {
		t.Fatalf("error body = %+v", body)
	}
	if len(body.Meta) != 0 {
		t.Fatalf("error meta should not contain error fields: %+v", body.Meta)
	}
	errorData, ok := body.Data.(map[string]any)
	if !ok {
		t.Fatalf("error data = %T", body.Data)
	}
	if errorData["reason"] != "TODO_NOT_FOUND" || errorData["message"] != "todo not found" {
		t.Fatalf("error data = %+v", errorData)
	}
	metadata, _ := errorData["metadata"].(map[string]any)
	if metadata["retry_after"] != "30" {
		t.Fatalf("error metadata = %+v", metadata)
	}
	// unknown error becomes 500 from Kratos FromError
	rec = httptest.NewRecorder()
	EncodeError(rec, req, errors.New("boom"))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("unknown error status = %d", rec.Code)
	}
	// direct and wrapped redirect errors delegate
	rec = httptest.NewRecorder()
	EncodeError(rec, req, redirectError{})
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/target" {
		t.Fatalf("redirect error = %d, %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	EncodeError(rec, req, fmt.Errorf("wrapped: %w", redirectError{}))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/target" {
		t.Fatalf("wrapped redirect error = %d, %q", rec.Code, rec.Header().Get("Location"))
	}
}

func TestDecodeResponse(t *testing.T) {
	ctx := context.Background()
	newResponse := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
	}
	// normal success envelope
	var out struct {
		Name string `json:"name"`
	}
	res := newResponse(http.StatusOK, `{"code":200,"status":true,"meta":{},"data":{"name":"ok"}}`)
	if err := DecodeResponse(ctx, res, &out); err != nil {
		t.Fatalf("DecodeResponse() error = %v", err)
	}
	if out.Name != "ok" {
		t.Fatalf("out.Name = %q", out.Name)
	}
	// nil out and null data
	if err := DecodeResponse(ctx, newResponse(http.StatusOK, `{"code":200,"status":true,"meta":{},"data":null}`), nil); err != nil {
		t.Fatalf("DecodeResponse(nil out) error = %v", err)
	}
	if err := DecodeResponse(ctx, newResponse(http.StatusOK, `{"code":200,"status":true,"meta":{},"data":null}`), &out); err != nil {
		t.Fatalf("DecodeResponse(null data) error = %v", err)
	}
	// httpbody target delegates to Kratos decoder
	raw := &httpbody.HttpBody{}
	res = newResponse(http.StatusOK, "raw")
	res.Header = http.Header{"Content-Type": []string{"text/plain"}}
	if err := DecodeResponse(ctx, res, raw); err != nil {
		t.Fatalf("DecodeResponse(httpbody) error = %v", err)
	}
	if string(raw.Data) != "raw" || raw.ContentType != "text/plain" {
		t.Fatalf("httpbody = %q, %q", raw.Data, raw.ContentType)
	}
	// read error, invalid JSON, invalid envelope, data decode error
	if err := DecodeResponse(ctx, &http.Response{StatusCode: http.StatusOK, Body: errReader{}}, &out); err == nil {
		t.Fatal("DecodeResponse(read error) error = nil")
	}
	if err := DecodeResponse(ctx, &http.Response{StatusCode: http.StatusOK}, &out); err != nil {
		t.Fatalf("DecodeResponse(200 nil body) = %v", err)
	}
	if err := DecodeResponse(ctx, nil, &out); err == nil {
		t.Fatal("DecodeResponse(nil response) error = nil")
	}
	if err := DecodeResponse(ctx, newResponse(http.StatusOK, "not-json"), &out); err == nil {
		t.Fatal("DecodeResponse(invalid json) error = nil")
	}
	if err := DecodeResponse(ctx, newResponse(http.StatusOK, `{"status":true}`), &out); err == nil {
		t.Fatal("DecodeResponse(missing code) error = nil")
	}
	if err := DecodeResponse(ctx, newResponse(http.StatusOK, `{"code":200,"status":true,"meta":{},"data":{"name":123}}`), &out); err == nil {
		t.Fatal("DecodeResponse(bad data) error = nil")
	}
}

func TestDecodeError(t *testing.T) {
	ctx := context.Background()
	newResponse := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
	}
	// 2xx is not an error
	if err := DecodeError(ctx, &http.Response{StatusCode: http.StatusOK}); err != nil {
		t.Fatalf("DecodeError(200) = %v", err)
	}
	if err := DecodeError(ctx, nil); err == nil {
		t.Fatal("DecodeError(nil response) error = nil")
	}
	// typed error with reason/message/metadata; non-string metadata ignored
	res := newResponse(http.StatusNotFound, `{"code":404,"status":false,"meta":{"reason":"TODO_NOT_FOUND","message":"missing","retry_after":"30","extra":123},"data":null}`)
	err := DecodeError(ctx, res)
	if kerrors.Code(err) != http.StatusNotFound || kerrors.Reason(err) != "TODO_NOT_FOUND" {
		t.Fatalf("DecodeError() = %v", err)
	}
	se := kerrors.FromError(err)
	if se.Message != "missing" || se.Metadata["retry_after"] != "30" {
		t.Fatalf("DecodeError() metadata = %+v", se)
	}
	if _, ok := se.Metadata["extra"]; ok {
		t.Fatalf("non-string metadata was kept: %+v", se.Metadata)
	}
	// empty meta falls back to unknown reason and skips metadata
	err = DecodeError(ctx, newResponse(http.StatusBadRequest, `{"code":400,"status":false,"meta":{},"data":null}`))
	if kerrors.Code(err) != http.StatusBadRequest || kerrors.Reason(err) != kerrors.UnknownReason {
		t.Fatalf("DecodeError(empty meta) = %v", err)
	}
	// read error, invalid JSON, invalid envelope fall back to status error
	readErr := DecodeError(ctx, &http.Response{StatusCode: http.StatusServiceUnavailable, Body: errReader{}})
	if kerrors.Code(readErr) != http.StatusServiceUnavailable || kerrors.Reason(readErr) != kerrors.UnknownReason {
		t.Fatalf("DecodeError(read error) = %v", readErr)
	}
	if err := DecodeError(ctx, newResponse(http.StatusBadGateway, "not-json")); kerrors.Code(err) != http.StatusBadGateway {
		t.Fatalf("DecodeError(invalid json) = %v", err)
	}
	if err := DecodeError(ctx, newResponse(http.StatusInternalServerError, `{"status":false}`)); kerrors.Code(err) != http.StatusInternalServerError {
		t.Fatalf("DecodeError(invalid envelope) = %v", err)
	}
	if err := DecodeError(ctx, &http.Response{StatusCode: http.StatusInternalServerError}); kerrors.Code(err) != http.StatusInternalServerError {
		t.Fatalf("DecodeError(nil body) = %v", err)
	}
}

func TestResponseMeta(t *testing.T) {
	if meta := responseMeta(nil); len(meta) != 0 {
		t.Fatalf("nil request meta = %v", meta)
	}
	ctx := consts.WithContext(context.Background())
	ctx = consts.WithRequestID(ctx, "req-1")
	ctx = consts.WithTraceID(ctx, "trace-1")
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	meta := responseMeta(req)
	if meta["request_id"] != "req-1" || meta["trace_id"] != "trace-1" {
		t.Fatalf("response meta = %v", meta)
	}
}

func TestEncodeErrorHardening(t *testing.T) {
	ctx := consts.WithContext(context.Background())
	ctx = consts.WithRequestID(ctx, "req-ctx")
	ctx = consts.WithTraceID(ctx, "trace-ctx")
	req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	errWithMeta := kerrors.New(0, "ZERO", "zero code").WithMetadata(map[string]string{
		"request_id": "evil-request",
		"trace_id":   "evil-trace",
		"extra":      "value",
	})
	EncodeError(rec, req, errWithMeta)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	var body Body
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != http.StatusInternalServerError {
		t.Fatalf("body code = %d", body.Code)
	}
	if body.Meta["request_id"] != "req-ctx" || body.Meta["trace_id"] != "trace-ctx" {
		t.Fatalf("request metadata overwritten: %v", body.Meta)
	}
	errorData, _ := body.Data.(map[string]any)
	if errorData["reason"] != "ZERO" {
		t.Fatalf("error data reason = %v", errorData)
	}
	metadata, _ := errorData["metadata"].(map[string]any)
	if metadata["extra"] != "value" || metadata["request_id"] != nil || metadata["trace_id"] != nil {
		t.Fatalf("error metadata unexpected: %v", metadata)
	}
	// metadata fills request_id/trace_id when context has none
	rec = httptest.NewRecorder()
	plainReq := httptest.NewRequest(http.MethodGet, "/", nil)
	errWithIDs := kerrors.New(500, "R", "m").WithMetadata(map[string]string{
		"request_id": "md-req",
		"trace_id":   "md-trace",
	})
	EncodeError(rec, plainReq, errWithIDs)
	body = Body{}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Meta) != 0 {
		t.Fatalf("error metadata IDs should not enter meta: %v", body.Meta)
	}
}

func TestDecodeValidationAndLimit(t *testing.T) {
	ctx := context.Background()
	newResponse := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
	}
	var out map[string]any
	// status=false on HTTP 200 must map to error with envelope metadata
	res := newResponse(http.StatusOK, `{"code":500,"status":false,"meta":{"request_id":"r1"},"data":{"reason":"INTERNAL","message":"boom"}}`)
	err := DecodeResponse(ctx, res, &out)
	if err == nil {
		t.Fatal("DecodeResponse(status=false) error = nil")
	}
	se := kerrors.FromError(err)
	if se.Code != 500 || se.Reason != "INTERNAL" || se.Message != "boom" || se.Metadata["request_id"] != "" {
		t.Fatalf("envelope error = %+v", se)
	}
	// code mismatch on HTTP 200
	err = DecodeResponse(ctx, newResponse(http.StatusOK, `{"code":201,"status":true,"meta":{},"data":{"a":1}}`), &out)
	if err == nil || kerrors.FromError(err).Code != 201 {
		t.Fatalf("DecodeResponse(code mismatch) = %v", err)
	}
	// status=false with matching code
	err = DecodeResponse(ctx, newResponse(http.StatusOK, `{"code":200,"status":false,"meta":{},"data":null}`), &out)
	if err == nil || kerrors.FromError(err).Code != 200 {
		t.Fatalf("DecodeResponse(status=false matching) = %v", err)
	}
	// HTTP error status with envelope is also an error
	err = DecodeResponse(ctx, newResponse(http.StatusNotFound, `{"code":404,"status":false,"meta":{"reason":"NF","message":"missing"},"data":null}`), &out)
	if err == nil || kerrors.FromError(err).Code != 404 || kerrors.FromError(err).Reason != "NF" {
		t.Fatalf("DecodeResponse(404) = %v", err)
	}
	// envelope code <= 0 is invalid
	if err := DecodeResponse(ctx, newResponse(http.StatusOK, `{"code":0,"status":true,"meta":{},"data":null}`), &out); err == nil {
		t.Fatal("DecodeResponse(code=0) error = nil")
	}
	// response body over limit is rejected
	oversized := strings.Repeat(" ", MaxResponseBodySize+1)
	if err := DecodeResponse(ctx, newResponse(http.StatusOK, oversized), &out); err == nil {
		t.Fatal("DecodeResponse(oversized) error = nil")
	}
	// response with status code 0 falls back to 500 in envelopeError
	zeroStatus := newResponse(0, `{"code":200,"status":false,"meta":{},"data":null}`)
	err = DecodeResponse(ctx, zeroStatus, &out)
	if err == nil || kerrors.FromError(err).Code != http.StatusInternalServerError {
		t.Fatalf("DecodeResponse(status 0) = %v", err)
	}
}

func TestDecodeErrorSuccessEnvelopeInspection(t *testing.T) {
	ctx := context.Background()
	newResponse := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
	}
	// matching success envelope returns nil
	if err := DecodeError(ctx, newResponse(http.StatusOK, `{"code":200,"status":true,"meta":{},"data":{}}`)); err != nil {
		t.Fatalf("DecodeError(valid 200) = %v", err)
	}
	// NoBody returns nil
	if err := DecodeError(ctx, &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}); err != nil {
		t.Fatalf("DecodeError(204 NoBody) = %v", err)
	}
	// HTTP 200 with status=false returns mapped error
	err := DecodeError(ctx, newResponse(http.StatusOK, `{"code":500,"status":false,"meta":{"reason":"R","message":"m","retry":"1"},"data":null}`))
	if err == nil {
		t.Fatal("DecodeError(200 status=false) = nil")
	}
	se := kerrors.FromError(err)
	if se.Code != 500 || se.Reason != "R" || se.Message != "m" || se.Metadata["retry"] != "1" {
		t.Fatalf("DecodeError(200 status=false) = %+v", se)
	}
	// HTTP 200 with code mismatch returns mapped error
	err = DecodeError(ctx, newResponse(http.StatusOK, `{"code":201,"status":true,"meta":{},"data":null}`))
	if err == nil || kerrors.FromError(err).Code != 201 {
		t.Fatalf("DecodeError(200 mismatch) = %v", err)
	}
	// HTTP 200 with unreadable body returns status error
	err = DecodeError(ctx, &http.Response{StatusCode: http.StatusOK, Body: errReader{}})
	if err == nil || kerrors.Code(err) != http.StatusOK {
		t.Fatalf("DecodeError(200 read error) = %v", err)
	}
	// HTTP 200 with non-envelope body (e.g. streaming) is not an error and body remains readable
	res := newResponse(http.StatusOK, "not-json")
	err = DecodeError(ctx, res)
	if err != nil {
		t.Fatalf("DecodeError(200 invalid json) = %v", err)
	}
	body, readErr := io.ReadAll(res.Body)
	if readErr != nil || string(body) != "not-json" {
		t.Fatalf("body after DecodeError = %q, %v", body, readErr)
	}
	// HTTP 200 empty body is not an error
	if err := DecodeError(ctx, newResponse(http.StatusOK, "")); err != nil {
		t.Fatalf("DecodeError(200 empty) = %v", err)
	}
	// non-JSON 2xx content type is left untouched (streaming safety)
	streamRes := newResponse(http.StatusOK, "event: data")
	streamRes.Header = http.Header{"Content-Type": []string{"text/event-stream"}}
	if err := DecodeError(ctx, streamRes); err != nil {
		t.Fatalf("DecodeError(200 event-stream) = %v", err)
	}
	streamBody, err := io.ReadAll(streamRes.Body)
	if err != nil || string(streamBody) != "event: data" {
		t.Fatalf("stream body = %q, %v", streamBody, err)
	}
}

func TestErrorPayloadBranches(t *testing.T) {
	t.Run("nil envelope", func(t *testing.T) {
		if reason, message, metadata := errorPayload(nil); reason != "" || message != "" || metadata != nil {
			t.Fatalf("errorPayload(nil) = %q, %q, %v", reason, message, metadata)
		}
	})
	t.Run("nil meta and null data", func(t *testing.T) {
		env := &envelope{Data: []byte("null")}
		if reason, message, metadata := errorPayload(env); reason != "" || message != "" || metadata != nil {
			t.Fatalf("errorPayload(null data) = %q, %q, %v", reason, message, metadata)
		}
	})
	t.Run("invalid data falls back to legacy meta", func(t *testing.T) {
		env := &envelope{
			Data: []byte(`{"reason":`),
			Meta: map[string]any{"reason": "LEGACY", "message": "legacy message", "retry": "1"},
		}
		reason, message, metadata := errorPayload(env)
		if reason != "LEGACY" || message != "legacy message" || metadata["retry"] != "1" {
			t.Fatalf("errorPayload(legacy) = %q, %q, %v", reason, message, metadata)
		}
	})
	t.Run("new data takes precedence", func(t *testing.T) {
		env := &envelope{
			Data: []byte(`{"reason":"NEW","message":"new message","metadata":{"field":"title"}}`),
			Meta: map[string]any{"reason": "LEGACY", "message": "legacy"},
		}
		reason, message, metadata := errorPayload(env)
		if reason != "NEW" || message != "new message" || metadata["field"] != "title" {
			t.Fatalf("errorPayload(new) = %q, %q, %v", reason, message, metadata)
		}
	})
}

type customRedirect struct {
	location string
	code     int
}

func (customRedirect) Error() string             { return "redirect" }
func (r customRedirect) Redirect() (string, int) { return r.location, r.code }

type nilSafeRedirect struct{}

func (*nilSafeRedirect) Error() string           { return "redirect" }
func (*nilSafeRedirect) Redirect() (string, int) { return "/target", http.StatusFound }

func TestRedirectValidation(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"empty location", customRedirect{location: "", code: http.StatusFound}},
		{"blank location", customRedirect{location: "   ", code: http.StatusFound}},
		{"control location", customRedirect{location: "/target\r\nX: y", code: http.StatusFound}},
		{"invalid status 200", customRedirect{location: "/target", code: http.StatusOK}},
		{"invalid status 500", customRedirect{location: "/target", code: http.StatusInternalServerError}},
		{"typed nil", (*nilSafeRedirect)(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			EncodeError(rec, req, tc.err)
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("EncodeError() status = %d, want 500", rec.Code)
			}
			if loc := rec.Header().Get("Location"); loc != "" {
				t.Fatalf("EncodeError() Location = %q", loc)
			}
			var body Body
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("EncodeError() body = %v", err)
			}
			if body.Code != http.StatusInternalServerError || body.Status {
				t.Fatalf("EncodeError() body = %+v", body)
			}
		})
	}

	// EncodeResponse must not emit an invalid redirect response either.
	for _, v := range []any{
		customRedirect{location: "", code: http.StatusFound},
		customRedirect{location: "/target\r\nX: y", code: http.StatusFound},
		customRedirect{location: "/target", code: http.StatusOK},
		(*nilSafeRedirect)(nil),
	} {
		rec := httptest.NewRecorder()
		if err := EncodeResponse(rec, req, v); err != nil {
			t.Fatalf("EncodeResponse(%T) error = %v", v, err)
		}
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("EncodeResponse(%T) status = %d, want 500", v, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Fatalf("EncodeResponse(%T) Location = %q", v, loc)
		}
		var body Body
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("EncodeResponse(%T) body = %v", v, err)
		}
		if body.Code != http.StatusInternalServerError || body.Status {
			t.Fatalf("EncodeResponse(%T) body = %+v", v, body)
		}
	}

	// Valid custom redirector still emits the original redirect semantics.
	rec := httptest.NewRecorder()
	if err := EncodeResponse(rec, req, customRedirect{location: "https://example.com/v2", code: http.StatusPermanentRedirect}); err != nil {
		t.Fatalf("EncodeResponse(valid custom) error = %v", err)
	}
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != "https://example.com/v2" {
		t.Fatalf("valid custom redirect = %d, %q", rec.Code, rec.Header().Get("Location"))
	}
}
