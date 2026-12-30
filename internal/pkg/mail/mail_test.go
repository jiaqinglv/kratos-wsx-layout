package mail

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMessageValidateAndRender(t *testing.T) {
	valid := Message{From: "a@example.com", To: []string{"b@example.com"}, Subject: "hi", Text: "body"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	cases := []Message{
		{To: []string{"x"}, Subject: "s", Text: "t"},
		{From: "a", Subject: "s", Text: "t"},
		{From: "a", To: []string{"x"}, Text: "t"},
		{From: "a", To: []string{"x"}, Subject: "s"},
	}
	for _, msg := range cases {
		if err := msg.Validate(); err == nil {
			t.Fatalf("Validate(%+v) error = nil", msg)
		}
	}
	html, err := RenderHTML("tmpl", "<p>{{.Name}}</p>", map[string]string{"Name": "世界"})
	if err != nil || html != "<p>世界</p>" {
		t.Fatalf("RenderHTML() = %q, %v", html, err)
	}
	if _, err := RenderHTML("bad", "{{", nil); err == nil {
		t.Fatal("RenderHTML(bad) error = nil")
	}
	if _, err := NewSMTPSender("", 25, "", "", ""); err == nil {
		t.Fatal("NewSMTPSender(empty host) error = nil")
	}
	sender, err := NewSMTPSender("localhost", 0, "u", "p", "from@example.com")
	if err != nil {
		t.Fatalf("NewSMTPSender() error = %v", err)
	}
	if sender.Port != 25 {
		t.Fatalf("default port = %d", sender.Port)
	}
	// Send with invalid message fails before dialing
	if err := sender.Send(context.Background(), Message{}); err == nil {
		t.Fatal("Send(invalid) error = nil")
	}
	if err := sender.Send(context.Background(), Message{From: "a", To: []string{"b"}, Subject: "s", Text: "t", HTML: "<b>x</b>"}); err == nil {
		t.Fatal("Send to closed port should fail")
	}
	// buildMIME branches
	if mime := buildMIME(Message{From: "a", To: []string{"b"}, Cc: []string{"c"}, Subject: "s", Text: "t"}); !strings.Contains(mime, "Cc: c") {
		t.Fatalf("buildMIME text = %q", mime)
	}
	if mime := buildMIME(Message{From: "a", To: []string{"b"}, Subject: "s", HTML: "<b>x</b>"}); !strings.Contains(mime, "text/html") {
		t.Fatalf("buildMIME html = %q", mime)
	}
	if mime := buildMIME(Message{From: "a", To: []string{"b"}, Subject: "s", Text: "t", HTML: "<b>x</b>"}); !strings.Contains(mime, "multipart/alternative") {
		t.Fatalf("buildMIME multipart = %q", mime)
	}
	// header injection rejected by Validate and stripped by buildMIME
	for _, msg := range []Message{
		{From: "a\r\nBcc: evil@example.com", To: []string{"b"}, Subject: "s", Text: "t"},
		{From: "a", To: []string{"b\r\nCc: evil@example.com"}, Subject: "s", Text: "t"},
		{From: "a", To: []string{"b"}, Subject: "s\nBcc: evil@example.com", Text: "t"},
	} {
		if err := msg.Validate(); err == nil {
			t.Fatalf("Validate(injection %+v) error = nil", msg)
		}
	}
	mime := buildMIME(Message{From: "a\r", To: []string{"b\n"}, Cc: []string{"c\r\n"}, Subject: "s\r\nBcc: x", Text: "t"})
	if strings.Contains(mime, "\r\nBcc:") || !strings.Contains(mime, "\r\nSubject: sBcc: x\r\n") {
		t.Fatalf("buildMIME did not strip CRLF: %q", mime)
	}
	// recipients include To, Cc and Bcc
	rcpt := recipients(Message{To: []string{"a"}, Cc: []string{"b"}, Bcc: []string{"c"}})
	if len(rcpt) != 3 || rcpt[0] != "a" || rcpt[1] != "b" || rcpt[2] != "c" {
		t.Fatalf("recipients() = %v", rcpt)
	}
}

func TestHTTPSMSSender(t *testing.T) {
	var got SMSMessage
	var gotHeader string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Key")
		_ = json.NewDecoder(r.Body).Decode(&got)
		if got.To == "bad" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	if _, err := NewHTTPSMSSender("", nil, time.Second); err == nil {
		t.Fatal("NewHTTPSMSSender(empty) error = nil")
	}
	sender, err := NewHTTPSMSSender(server.URL, map[string]string{"X-Key": "k"}, 0)
	if err != nil {
		t.Fatalf("NewHTTPSMSSender() error = %v", err)
	}
	if err := sender.Send(context.Background(), SMSMessage{To: "123", Content: "code"}); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if got.To != "123" || gotHeader != "k" {
		t.Fatalf("got = %+v header=%q", got, gotHeader)
	}
	if err := sender.Send(context.Background(), SMSMessage{To: "bad", Content: "x"}); err == nil {
		t.Fatal("Send(500) error = nil")
	}
	if err := sender.Send(context.Background(), SMSMessage{}); err == nil {
		t.Fatal("Send(empty) error = nil")
	}
}
