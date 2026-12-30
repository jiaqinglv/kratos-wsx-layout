package mail

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestMailExtraBranches(t *testing.T) {
	sender, err := NewSMTPSender("localhost", 25, "", "", "from@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sender.Send(ctx, Message{To: []string{"to@example.com"}, Subject: "s", Text: "t"}); err == nil {
		t.Fatal("Send(canceled ctx) error = nil")
	}
	if _, err := RenderHTML("bad", "{{.Missing}}", struct{}{}); err == nil {
		t.Fatal("RenderHTML(execute error) error = nil")
	}
	if _, err := NewHTTPSMSSender("://bad", nil, time.Second); err == nil {
		t.Fatal("NewHTTPSMSSender(invalid url) error = nil")
	}
	badSms := &HTTPSMSSender{endpoint: "://bad", client: &http.Client{}}
	if err := badSms.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err == nil {
		t.Fatal("SMS Send(invalid url) error = nil")
	}
	downSms, err := NewHTTPSMSSender("http://127.0.0.1:1", nil, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if err := downSms.Send(context.Background(), SMSMessage{To: "1", Content: "x"}); err == nil {
		t.Fatal("SMS Send(unreachable) error = nil")
	}
}
