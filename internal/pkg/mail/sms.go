package mail

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SMSMessage 是一条短信。
type SMSMessage struct {
	To      string `json:"to"`
	Content string `json:"content"`
}

// SMSSender 发送短信。
type SMSSender interface {
	Send(ctx context.Context, msg SMSMessage) error
}

// HTTPSMSSender 通过通用 HTTP 接口发送短信，便于对接具体供应商网关。
type HTTPSMSSender struct {
	endpoint string
	headers  map[string]string

	mu     sync.RWMutex
	client *http.Client
}

const maxSMSResponseBytes = 1 << 20

// jsonMarshal 作为变量便于测试序列化错误分支。
var jsonMarshal = json.Marshal

// NewHTTPSMSSender 创建 HTTP 短信发送器。
func NewHTTPSMSSender(endpoint string, headers map[string]string, timeout time.Duration) (*HTTPSMSSender, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, errors.New("mail: sms endpoint is required")
	}
	if err := validateEndpoint(endpoint); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	cloned := make(map[string]string, len(headers))
	for k, v := range headers {
		if !validHeaderName(k) {
			return nil, fmt.Errorf("mail: invalid sms header name %q", k)
		}
		if !validHeaderValue(v) {
			return nil, fmt.Errorf("mail: invalid sms header value for %q", k)
		}
		cloned[k] = v
	}
	return &HTTPSMSSender{
		endpoint: endpoint,
		headers:  cloned,
		client: &http.Client{
			Timeout:       timeout,
			CheckRedirect: disallowRedirects,
		},
	}, nil
}

func validateEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("mail: invalid sms endpoint: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("mail: unsupported sms endpoint scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("mail: sms endpoint host is required")
	}
	return nil
}

// disallowRedirects 禁止跟随重定向，避免正文与自定义鉴权头被转发到新主机。
func disallowRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		}
		return false
	}
	return true
}

func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c == '\r' || c == '\n' || c == 0x7f || (c < 0x20 && c != '\t') {
			return false
		}
	}
	return true
}

// WithClient 使用提供的客户端配置的副本替换底层 HTTP 客户端并返回发送器
// 自身；重定向始终被禁止，副本构造后不再受调用方修改影响，可并发安全使用。
func (s *HTTPSMSSender) WithClient(client *http.Client) *HTTPSMSSender {
	if client != nil {
		clone := *client
		clone.CheckRedirect = disallowRedirects
		s.mu.Lock()
		s.client = &clone
		s.mu.Unlock()
	}
	return s
}

// Send 实现 SMSSender。
func (s *HTTPSMSSender) Send(ctx context.Context, msg SMSMessage) error {
	if msg.To == "" || msg.Content == "" {
		return errors.New("mail: sms to and content are required")
	}
	body, err := jsonMarshal(msg)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range s.headers {
		req.Header.Set(k, v)
	}
	// 始终在自定义头之后设置，避免调用方覆盖 Content-Type。
	req.Header.Set("Content-Type", "application/json")
	s.mu.RLock()
	client := s.client
	s.mu.RUnlock()
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, maxSMSResponseBytes)); err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return errors.New("mail: sms gateway returned status " + resp.Status)
	}
	return nil
}
