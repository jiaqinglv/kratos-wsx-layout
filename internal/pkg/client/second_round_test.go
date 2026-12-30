package client

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/response"
	kerrors "github.com/go-kratos/kratos/v3/errors"
)

type trackingBody struct {
	reader io.Reader
	closed atomic.Int32
}

func (b *trackingBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *trackingBody) Close() error               { b.closed.Add(1); return nil }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDoJSONEnvelopeClosesBody(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		status  int
		wantErr bool
	}{
		{name: "success", body: `{"code":200,"status":true,"meta":{},"data":{"name":"ok"}}`, status: http.StatusOK, wantErr: false},
		{name: "biz error", body: `{"code":503,"status":false,"meta":{},"data":{"reason":"DOWN","message":"down"}}`, status: http.StatusOK, wantErr: true},
		{name: "decode error", body: `not-json`, status: http.StatusOK, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackingBody{reader: strings.NewReader(tc.body)}
			c := NewHTTP(Options{
				ResponseEnvelope: true,
				Logger:           discardLogger(),
				BaseTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: tc.status,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       body,
					}, nil
				}),
			})
			var out struct {
				Name string `json:"name"`
			}
			err := c.DoJSON(context.Background(), http.MethodGet, "http://example.test/x", nil, &out)
			if (err != nil) != tc.wantErr {
				t.Fatalf("DoJSON() error = %v, wantErr %v", err, tc.wantErr)
			}
			if body.closed.Load() != 1 {
				t.Fatalf("body close count = %d, want 1", body.closed.Load())
			}
		})
	}
}

func TestEnvelopeBusinessErrorRetryAndBreaker(t *testing.T) {
	for _, code := range []int{429, 503} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				n := calls.Add(1)
				if r.URL.Path == "/retry" && n == 1 {
					_, _ = w.Write([]byte(`{"code":` + strconv.Itoa(code) + `,"status":false,"meta":{},"data":{"reason":"BUSY","message":"busy"}}`))
					return
				}
				_, _ = w.Write([]byte(`{"code":200,"status":true,"meta":{},"data":{"name":"ok"}}`))
			}))
			defer server.Close()

			retryClient := NewHTTP(Options{
				ResponseEnvelope: true,
				MaxRetries:       1,
				RetryBackoff:     time.Millisecond,
				Logger:           discardLogger(),
			})
			var out struct {
				Name string `json:"name"`
			}
			if err := retryClient.DoJSON(context.Background(), http.MethodGet, server.URL+"/retry", nil, &out); err != nil {
				t.Fatalf("DoJSON(retry) error = %v", err)
			}
			if out.Name != "ok" || calls.Load() != 2 {
				t.Fatalf("out=%+v calls=%d, want ok/2", out, calls.Load())
			}

			breakerClient := NewHTTP(Options{
				ResponseEnvelope: true,
				BreakerEnabled:   true,
				BreakerThreshold: 1,
				BreakerTimeout:   time.Minute,
				Logger:           discardLogger(),
				BaseTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"code":` + strconv.Itoa(code) + `,"status":false,"meta":{},"data":{"reason":"BUSY","message":"busy"}}`)),
					}, nil
				}),
			})
			err := breakerClient.DoJSON(context.Background(), http.MethodGet, "http://example.test/x", nil, &out)
			var appErr *errs.Error
			if !errors.As(err, &appErr) || appErr.Code() != code {
				t.Fatalf("first error = %v, want %d", err, code)
			}
			err = breakerClient.DoJSON(context.Background(), http.MethodGet, "http://example.test/x", nil, &out)
			if !errors.As(err, &appErr) || appErr.Reason() != "CIRCUIT_OPEN" {
				t.Fatalf("second error = %v, want CIRCUIT_OPEN", err)
			}
		})
	}
}

func TestInspectEnvelopeReadAndSizeErrors(t *testing.T) {
	readBody := &trackingBody{reader: failingReader{}}
	c := NewHTTP(Options{
		ResponseEnvelope: true,
		Logger:           discardLogger(),
		BaseTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       readBody,
			}, nil
		}),
	})
	if err := c.DoJSON(context.Background(), http.MethodGet, "http://example.test/read", nil, nil); err == nil {
		t.Fatal("read error = nil")
	}
	if readBody.closed.Load() != 1 {
		t.Fatalf("read body close count = %d, want 1", readBody.closed.Load())
	}

	bigBody := &trackingBody{reader: bytes.NewReader(make([]byte, response.MaxResponseBodySize+1))}
	c2 := NewHTTP(Options{
		ResponseEnvelope: true,
		Logger:           discardLogger(),
		BaseTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       bigBody,
			}, nil
		}),
	})
	err := c2.DoJSON(context.Background(), http.MethodGet, "http://example.test/big", nil, nil)
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Reason() != "HTTP_DECODE_RESPONSE" {
		t.Fatalf("big body error = %v", err)
	}
	if bigBody.closed.Load() != 1 {
		t.Fatalf("big body close count = %d, want 1", bigBody.closed.Load())
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestEnvelopeResponseSkipped(t *testing.T) {
	cases := map[string]bool{
		"":                                    false,
		"application/json":                    false,
		"application/json; charset=utf-8":     false,
		"application/json; invalid":           false,
		"text/plain":                          true,
		"text/event-stream":                   true,
		"application/x-ndjson":                true,
		"application/ndjson":                  true,
		"application/stream+json":             true,
		"application/grpc":                    true,
		"application/grpc+proto":              true,
		"multipart/form-data":                 true,
		"  application/problem+json  ":        false,
		"application/vnd.api+json; profile=x": false,
	}
	for ct, want := range cases {
		resp := &http.Response{Header: http.Header{}}
		if ct != "" {
			resp.Header.Set("Content-Type", ct)
		}
		if got := envelopeResponseSkipped(resp); got != want {
			t.Fatalf("envelopeResponseSkipped(%q) = %v, want %v", ct, got, want)
		}
	}
}

func TestDoJSONEnvelopeSkipsStreamingResponse(t *testing.T) {
	body := &trackingBody{reader: strings.NewReader("data: ok\n\n")}
	c := NewHTTP(Options{
		ResponseEnvelope: true,
		Logger:           discardLogger(),
		BaseTransport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"text/event-stream"}},
				Body:       body,
			}, nil
		}),
	})
	if err := c.DoJSON(context.Background(), http.MethodGet, "http://example.test/stream", nil, nil); err != nil {
		t.Fatalf("DoJSON(stream) error = %v", err)
	}
	if body.closed.Load() != 1 {
		t.Fatalf("stream body close count = %d, want 1", body.closed.Load())
	}
}

func TestRetryableErrorClassification(t *testing.T) {
	if retryableError(nil) || retryableError(context.Canceled) || retryableError(context.DeadlineExceeded) {
		t.Fatal("nil/context errors should not be retryable")
	}
	if !retryableError(errs.ServiceUnavailable("X", "y")) || !retryableError(errs.TooManyRequests("X", "y")) {
		t.Fatal("retryable app errors should retry")
	}
	if retryableError(errs.NotFound("X", "y")) || retryableError(errs.New(500, "CIRCUIT_OPEN", "open")) {
		t.Fatal("non-retryable app errors")
	}
	if !retryableError(kerrors.New(503, "X", "y")) || retryableError(kerrors.New(400, "X", "y")) || retryableError(kerrors.New(500, "CIRCUIT_OPEN", "open")) {
		t.Fatal("kratos error classification wrong")
	}
	if retryableError(errors.New("plain")) {
		t.Fatal("plain error should not retry")
	}
	if retryableError(&url.Error{Op: "Get", URL: "://bad", Err: errors.New("parse")}) {
		t.Fatal("url error should not retry")
	}
	if retryableError(&url.Error{Op: "Get", URL: "https://x", Err: x509.UnknownAuthorityError{}}) {
		t.Fatal("certificate error should not retry")
	}
	if !retryableError(&net.OpError{Op: "dial", Err: errors.New("refused")}) {
		t.Fatal("net.OpError should retry")
	}
	if !retryableError(timeoutNetErr{timeout: true}) || !retryableError(timeoutNetErr{temp: true}) {
		t.Fatal("timeout/temporary net error should retry")
	}
	if retryableError(timeoutNetErr{}) {
		t.Fatal("non-timeout net error should not retry")
	}
}

type timeoutNetErr struct {
	timeout bool
	temp    bool
}

func (e timeoutNetErr) Error() string   { return "net error" }
func (e timeoutNetErr) Timeout() bool   { return e.timeout }
func (e timeoutNetErr) Temporary() bool { return e.temp }
