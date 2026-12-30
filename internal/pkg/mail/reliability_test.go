package mail

import (
	"io"
	"mime"
	"mime/multipart"
	"regexp"
	"strings"
	"testing"
)

func TestBuildMIMEChoosesNonConflictingBoundary(t *testing.T) {
	text := "contains boundary marker --kratos-layout-boundary inside"
	html := "<p>also --kratos-layout-boundary</p>"
	mimeBody := buildMIME(Message{From: "a@example.com", To: []string{"b@example.com"}, Subject: "s", Text: text, HTML: html})
	_, params, err := mime.ParseMediaType(headerValue(mimeBody, "Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType() error = %v", err)
	}
	boundary := params["boundary"]
	if boundary == "" {
		t.Fatalf("missing boundary in %q", mimeBody)
	}
	if len(boundary) > 70 {
		t.Fatalf("boundary too long: %d", len(boundary))
	}
	if strings.Contains(text, boundary) || strings.Contains(html, boundary) {
		t.Fatalf("boundary %q conflicts with body", boundary)
	}
	if !strings.Contains(mimeBody, "--"+boundary+"--") {
		t.Fatalf("mime missing closing boundary: %q", mimeBody)
	}
	body := mimeBody[strings.Index(mimeBody, "\r\n\r\n")+4:]
	reader := multipart.NewReader(strings.NewReader(body), boundary)
	part, err := reader.NextPart()
	if err != nil {
		t.Fatalf("NextPart() error = %v", err)
	}
	partBody, _ := io.ReadAll(part)
	if string(partBody) != text {
		t.Fatalf("text part = %q", partBody)
	}
	part, err = reader.NextPart()
	if err != nil {
		t.Fatalf("NextPart(html) error = %v", err)
	}
	partBody, _ = io.ReadAll(part)
	if string(partBody) != html {
		t.Fatalf("html part = %q", partBody)
	}
}

var headerLineRe = regexp.MustCompile(`(?m)^Content-Type: (.*)\r$`)

func headerValue(mimeBody, name string) string {
	match := headerLineRe.FindStringSubmatch(mimeBody)
	if len(match) == 2 {
		return match[1]
	}
	return ""
}

func TestBuildMIMEBoundaryCollisionAndFallback(t *testing.T) {
	orig := generateMIMEBoundary
	defer func() { generateMIMEBoundary = orig }()
	calls := 0
	generateMIMEBoundary = func() string {
		calls++
		if calls == 1 {
			return "collision-boundary"
		}
		return "fresh-boundary"
	}
	mimeBody := buildMIME(Message{From: "a@example.com", To: []string{"b@example.com"}, Subject: "s", Text: "has collision-boundary inside", HTML: "<p>ok</p>"})
	if !strings.Contains(mimeBody, `boundary="fresh-boundary"`) {
		t.Fatalf("did not regenerate boundary: %q", mimeBody)
	}
	if calls != 2 {
		t.Fatalf("generate calls = %d, want 2", calls)
	}

	// SetBoundary 失败时回退到 multipart.Writer 默认 boundary。
	generateMIMEBoundary = func() string { return "invalid boundary\n" }
	mimeBody = buildMIME(Message{From: "a@example.com", To: []string{"b@example.com"}, Subject: "s", Text: "t", HTML: "<p>h</p>"})
	if !strings.Contains(mimeBody, "content-type: multipart/alternative") && !strings.Contains(mimeBody, "Content-Type: multipart/alternative") {
		t.Fatalf("fallback mime = %q", mimeBody)
	}
}
