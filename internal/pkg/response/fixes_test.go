package response

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	kerrors "github.com/go-kratos/kratos/v3/errors"
)

type panicReader struct {
	read bool
}

func (r *panicReader) Read([]byte) (int, error) {
	r.read = true
	return 0, io.ErrUnexpectedEOF
}

func (r *panicReader) Close() error { return nil }

func TestDecodeResponseStreamingSafety(t *testing.T) {
	ctx := context.Background()
	var out map[string]any
	// SSE response must not touch the body at all.
	for _, contentType := range []string{
		"text/event-stream",
		"text/event-stream; charset=utf-8",
		"multipart/x-mixed-replace; boundary=x",
		"application/grpc",
		"application/grpc+proto",
		"application/x-ndjson",
		"application/ndjson",
		"application/stream+json",
		"text/plain",
		"application/octet-stream",
		"not a valid media type; x=y",
	} {
		reader := &panicReader{}
		res := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       reader,
		}
		if err := DecodeResponse(ctx, res, &out); err != nil {
			t.Fatalf("DecodeResponse(%q) error = %v", contentType, err)
		}
		if reader.read {
			t.Fatalf("DecodeResponse(%q) read streaming body", contentType)
		}
	}

	// Non-success streaming response returns status error without reading.
	for _, tc := range []struct {
		name   string
		body   io.ReadCloser
		status int
		want   int
	}{
		{"body", &panicReader{}, http.StatusBadGateway, http.StatusBadGateway},
		{"no body", nil, http.StatusBadGateway, http.StatusBadGateway},
		{"no body sentinel", http.NoBody, http.StatusBadGateway, http.StatusBadGateway},
		{"zero status", http.NoBody, 0, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := &http.Response{
				StatusCode: tc.status,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       tc.body,
			}
			err := DecodeResponse(ctx, res, &out)
			if err == nil || kerrors.Code(err) != tc.want {
				t.Fatalf("DecodeResponse(streaming error) = %v, code=%d want %d", err, kerrors.Code(err), tc.want)
			}
		})
	}

	// DecodeError non-success streaming response also skips reading.
	for _, body := range []io.ReadCloser{&panicReader{}, nil, http.NoBody} {
		res := &http.Response{
			StatusCode: http.StatusServiceUnavailable,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       body,
		}
		err := DecodeError(ctx, res)
		if err == nil || kerrors.Code(err) != http.StatusServiceUnavailable {
			t.Fatalf("DecodeError(streaming error) = %v", err)
		}
	}

	if got := responseMediaType(nil); got != "" {
		t.Fatalf("responseMediaType(nil) = %q", got)
	}
	if got := responseMediaType(&http.Response{}); got != "" {
		t.Fatalf("responseMediaType(empty) = %q", got)
	}
	if isNonJSONContentType("") {
		t.Fatal("isNonJSONContentType(empty) = true")
	}
	if got := normalizeErrorCode(0); got != http.StatusInternalServerError {
		t.Fatalf("normalizeErrorCode(0) = %d", got)
	}
	if got := normalizeErrorCode(http.StatusBadRequest); got != http.StatusBadRequest {
		t.Fatalf("normalizeErrorCode(400) = %d", got)
	}
}

func TestDecodeSuccessErrorBounds(t *testing.T) {
	ctx := context.Background()
	// Declared Content-Length beyond the limit fails without reading the body.
	reader := &panicReader{}
	res := &http.Response{
		StatusCode:    http.StatusOK,
		Header:        http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
		Body:          reader,
		ContentLength: MaxResponseBodySize + 1,
	}
	if err := DecodeError(ctx, res); err == nil || kerrors.Code(err) != http.StatusOK {
		t.Fatalf("DecodeError(declared oversized) = %v", err)
	}
	if reader.read {
		t.Fatal("DecodeError read declared oversized body")
	}

	// Actual body exceeding limit (unknown ContentLength) must be detected as truncation.
	res = &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(strings.Repeat(" ", MaxResponseBodySize+1))),
	}
	if err := DecodeError(ctx, res); err == nil || kerrors.Code(err) != http.StatusOK {
		t.Fatalf("DecodeError(oversized body) = %v", err)
	}

	// Oversized body with JSON content type is also rejected.
	res = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", MaxResponseBodySize+1))),
	}
	if err := DecodeError(ctx, res); err == nil {
		t.Fatal("DecodeError(json oversized) = nil")
	}

	// Streaming / non-JSON 2xx responses are skipped by error decoder too.
	for _, contentType := range []string{"text/event-stream", "application/grpc+proto", "text/plain"} {
		reader := &panicReader{}
		res = &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{contentType}},
			Body:       reader,
		}
		if err := DecodeError(ctx, res); err != nil {
			t.Fatalf("DecodeError(%q) = %v", contentType, err)
		}
		if reader.read {
			t.Fatalf("DecodeError(%q) read streaming body", contentType)
		}
	}

	// Valid JSON envelope with charset still succeeds.
	res = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json; charset=utf-8"}},
		Body:       io.NopCloser(strings.NewReader(`{"code":200,"status":true,"meta":{},"data":{}}`)),
	}
	if err := DecodeError(ctx, res); err != nil {
		t.Fatalf("DecodeError(json envelope) = %v", err)
	}
}

type trackBody struct {
	data   string
	offset int
	read   bool
	closed bool
}

func (b *trackBody) Read(p []byte) (int, error) {
	b.read = true
	if b.offset >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.offset:])
	b.offset += n
	return n, nil
}

func (b *trackBody) Close() error {
	b.closed = true
	return nil
}

func TestDecodeResponseNoContentAndEmptyBody(t *testing.T) {
	ctx := context.Background()
	// 204/205 and nil/NoBody 2xx succeed without a Content-Type.
	for _, tc := range []struct {
		name   string
		status int
		body   io.ReadCloser
	}{
		{"204 nil", http.StatusNoContent, nil},
		{"204 NoBody", http.StatusNoContent, http.NoBody},
		{"205 nil", http.StatusResetContent, nil},
		{"205 NoBody", http.StatusResetContent, http.NoBody},
		{"200 nil", http.StatusOK, nil},
		{"200 NoBody", http.StatusOK, http.NoBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := map[string]any{"keep": "value"}
			res := &http.Response{StatusCode: tc.status, Body: tc.body}
			if err := DecodeResponse(ctx, res, &out); err != nil {
				t.Fatalf("DecodeResponse(%s) = %v", tc.name, err)
			}
			if out["keep"] != "value" {
				t.Fatalf("DecodeResponse(%s) mutated out: %v", tc.name, out)
			}
		})
	}

	// 204 with an unexpected body closes it without reading.
	for _, status := range []int{http.StatusNoContent, http.StatusResetContent} {
		body := &trackBody{data: "unexpected"}
		if err := DecodeResponse(ctx, &http.Response{StatusCode: status, Body: body}, nil); err != nil {
			t.Fatalf("DecodeResponse(%d body) = %v", status, err)
		}
		if body.read || !body.closed {
			t.Fatalf("DecodeResponse(%d body) read=%v closed=%v", status, body.read, body.closed)
		}
	}

	// 2xx with a zero-length or whitespace-only body succeeds and closes body.
	for _, data := range []string{"", "  \n\t "} {
		body := &trackBody{data: data}
		res := &http.Response{StatusCode: http.StatusOK, Body: body}
		if err := DecodeResponse(ctx, res, nil); err != nil {
			t.Fatalf("DecodeResponse(empty %q) = %v", data, err)
		}
		if !body.closed {
			t.Fatalf("DecodeResponse(empty %q) did not close body", data)
		}
	}

	// Non-2xx empty body maps to the HTTP status rather than a raw JSON error.
	for _, tc := range []struct {
		status int
		body   io.ReadCloser
	}{
		{http.StatusNotFound, nil},
		{http.StatusInternalServerError, &trackBody{}},
	} {
		err := DecodeResponse(ctx, &http.Response{StatusCode: tc.status, Body: tc.body}, nil)
		if err == nil || kerrors.Code(err) != tc.status || kerrors.Reason(err) != kerrors.UnknownReason {
			t.Fatalf("DecodeResponse(%d empty) = %v", tc.status, err)
		}
		if tb, ok := tc.body.(*trackBody); ok && !tb.closed {
			t.Fatalf("DecodeResponse(%d empty) did not close body", tc.status)
		}
	}

	// DecodeError 204/205 closes an unexpected body without reading.
	body := &trackBody{data: "unexpected"}
	if err := DecodeError(ctx, &http.Response{StatusCode: http.StatusNoContent, Body: body}); err != nil {
		t.Fatalf("DecodeError(204 body) = %v", err)
	}
	if body.read || !body.closed {
		t.Fatalf("DecodeError(204 body) read=%v closed=%v", body.read, body.closed)
	}
}

func TestDecodeResponsePreservesStreamingBody(t *testing.T) {
	ctx := context.Background()
	// Success SSE: skip without reading or closing so callers can stream.
	body := &trackBody{data: "event: data\n\n"}
	res := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	// Mock Kratos client ordering: error decoder first, then response decoder.
	if err := DecodeError(ctx, res); err != nil {
		t.Fatalf("DecodeError(SSE) = %v", err)
	}
	if err := DecodeResponse(ctx, res, nil); err != nil {
		t.Fatalf("DecodeResponse(SSE) = %v", err)
	}
	if body.read || body.closed {
		t.Fatalf("SSE body touched: read=%v closed=%v", body.read, body.closed)
	}
	got, err := io.ReadAll(res.Body)
	if err != nil || string(got) != "event: data\n\n" {
		t.Fatalf("SSE body = %q, %v", got, err)
	}

	// Non-success skipped responses are closed without being read.
	errorBody := &trackBody{data: "event: error"}
	errorRes := &http.Response{
		StatusCode: http.StatusBadGateway,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       errorBody,
	}
	if err := DecodeResponse(ctx, errorRes, nil); err == nil || kerrors.Code(err) != http.StatusBadGateway {
		t.Fatalf("DecodeResponse(502 SSE) = %v", err)
	}
	if errorBody.read || !errorBody.closed {
		t.Fatalf("error SSE body touched: read=%v closed=%v", errorBody.read, errorBody.closed)
	}
}
