package mail

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingBody struct {
	reader io.Reader
	err    error
}

func (b *failingBody) Read(p []byte) (int, error) {
	if b.reader != nil {
		n, err := b.reader.Read(p)
		if n > 0 {
			return n, nil
		}
		if err == io.EOF {
			return 0, b.err
		}
		return n, err
	}
	return 0, b.err
}

func (b *failingBody) Close() error { return nil }

func TestHTTPSMSSenderHeaderValidationAndClone(t *testing.T) {
	invalid := []map[string]string{
		{"": "v"},
		{"Bad Key": "v"},
		{"X:Bad": "v"},
		{"X-Key": "bad\r\nInjected: 1"},
		{"X-Key": "bad\nline"},
		{"X-Key": "bad\x00value"},
		{"X-Key": "bad\x7fvalue"},
		{"X-Key": "bad\x01value"},
	}
	for _, headers := range invalid {
		if _, err := NewHTTPSMSSender("http://example.com", headers, time.Second); err == nil {
			t.Fatalf("NewHTTPSMSSender(%v) error = nil", headers)
		}
	}
	// 合法特殊 token 字符与 tab 值
	valid, err := NewHTTPSMSSender("http://example.com", map[string]string{"X_Custom-1!": "a\tb"}, time.Second)
	if err != nil {
		t.Fatalf("NewHTTPSMSSender(valid header) error = %v", err)
	}
	if valid == nil {
		t.Fatal("sender = nil")
	}

	headers := map[string]string{
		"X-Key":        "original",
		"Content-Type": "text/plain",
	}
	sender, err := NewHTTPSMSSender("http://example.com", headers, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	headers["X-Key"] = "mutated"
	headers["X-New"] = "new"
	var gotHeader http.Header
	sender.WithClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotHeader = r.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})})
	if err := sender.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if gotHeader.Get("X-Key") != "original" {
		t.Fatalf("X-Key = %q", gotHeader.Get("X-Key"))
	}
	if gotHeader.Get("X-New") != "" {
		t.Fatalf("X-New leaked: %q", gotHeader.Get("X-New"))
	}
	if gotHeader.Get("Content-Type") != "application/json" {
		t.Fatalf("Content-Type = %q", gotHeader.Get("Content-Type"))
	}
	if sender.WithClient(nil) != sender {
		t.Fatal("WithClient(nil) did not return sender")
	}
}

func TestHTTPSMSSenderConcurrentSend(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	sender, err := NewHTTPSMSSender("http://example.com", map[string]string{"X-Key": "k"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	sender.WithClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		seen = append(seen, r.Header.Get("X-Key"))
		mu.Unlock()
		return &http.Response{StatusCode: http.StatusNoContent, Status: "204 No Content", Body: io.NopCloser(strings.NewReader(""))}, nil
	})})
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := sender.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err != nil {
				t.Errorf("Send() error = %v", err)
			}
		}()
	}
	wg.Wait()
	if len(seen) != 16 {
		t.Fatalf("seen = %d", len(seen))
	}
}

func TestHTTPSMSSenderMarshalAndBodyErrors(t *testing.T) {
	sender, err := NewHTTPSMSSender("http://example.com", nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	origMarshal := jsonMarshal
	jsonMarshal = func(any) ([]byte, error) { return nil, errors.New("marshal boom") }
	err = sender.Send(context.Background(), SMSMessage{To: "1", Content: "x"})
	jsonMarshal = origMarshal
	if err == nil {
		t.Fatal("Send(marshal error) = nil")
	}

	sender.WithClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body:       &failingBody{err: errors.New("read boom")},
		}, nil
	})})
	if err := sender.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err == nil {
		t.Fatal("Send(body read error) = nil")
	}

	// 响应体超过上限时只读取上限大小，不继续无限读取。
	readLimit := 0
	sender.WithClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Body: &countingBody{
				onRead: func(n int) { readLimit += n },
				max:    maxSMSResponseBytes + 1024,
			},
		}, nil
	})})
	if err := sender.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err != nil {
		t.Fatalf("Send(large body) error = %v", err)
	}
	if readLimit > maxSMSResponseBytes {
		t.Fatalf("read %d bytes, limit %d", readLimit, maxSMSResponseBytes)
	}
}

type countingBody struct {
	remaining int
	max       int
	onRead    func(int)
}

func (b *countingBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		b.remaining = b.max
	}
	if b.remaining <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > b.remaining {
		n = b.remaining
	}
	for i := 0; i < n; i++ {
		p[i] = 'x'
	}
	b.remaining -= n
	b.onRead(n)
	return n, nil
}

func (b *countingBody) Close() error { return nil }

func TestHTTPSMSSenderMarshalBodyPayload(t *testing.T) {
	sender, err := NewHTTPSMSSender("http://example.com", nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var got SMSMessage
	sender.WithClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		return &http.Response{StatusCode: http.StatusCreated, Status: "201 Created", Body: io.NopCloser(strings.NewReader(""))}, nil
	})})
	if err := sender.Send(context.Background(), SMSMessage{To: "1", Content: "code"}); err != nil {
		t.Fatal(err)
	}
	if got.To != "1" || got.Content != "code" {
		t.Fatalf("got = %+v", got)
	}
}

func TestHTTPSMSSenderEndpointValidation(t *testing.T) {
	for _, endpoint := range []string{
		"://bad",
		"ftp://example.com/sms",
		"http:///missing-host",
	} {
		if _, err := NewHTTPSMSSender(endpoint, nil, time.Second); err == nil {
			t.Fatalf("NewHTTPSMSSender(%q) error = nil", endpoint)
		}
	}
	for _, endpoint := range []string{"http://example.com", "https://example.com/path"} {
		if _, err := NewHTTPSMSSender(endpoint, nil, time.Second); err != nil {
			t.Fatalf("NewHTTPSMSSender(%q) error = %v", endpoint, err)
		}
	}
}

func TestHTTPSMSSenderRejectsRedirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirect.Close()
	sender, err := NewHTTPSMSSender(redirect.URL, map[string]string{"Authorization": "secret"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := sender.Send(context.Background(), SMSMessage{To: "1", Content: "secret"}); err == nil {
		t.Fatal("Send(redirect) error = nil")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d requests", targetHits.Load())
	}
	// WithClient 也必须强制禁止重定向。
	customSender, err := NewHTTPSMSSender(redirect.URL, nil, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	customSender.WithClient(&http.Client{Timeout: time.Second})
	if err := customSender.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err == nil {
		t.Fatal("Send(custom redirect) error = nil")
	}
	if targetHits.Load() != 0 {
		t.Fatalf("custom client redirect target received %d requests", targetHits.Load())
	}
}

func TestHTTPSMSSenderWithClientConcurrentAccess(t *testing.T) {
	sender, err := NewHTTPSMSSender("http://example.com", map[string]string{"X-Key": "k"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	sender.WithClient(&http.Client{Transport: transport})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			sender.WithClient(&http.Client{Transport: transport})
		}()
		go func() {
			defer wg.Done()
			if err := sender.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err != nil {
				t.Errorf("Send() error = %v", err)
			}
		}()
	}
	wg.Wait()
}
