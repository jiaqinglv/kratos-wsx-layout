// Package mail 提供邮件与短信发送封装。
package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime/multipart"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// Message 是一封邮件。
type Message struct {
	From    string
	To      []string
	Cc      []string
	Bcc     []string
	Subject string
	Text    string
	HTML    string
}

// Validate 校验邮件字段。
func (m Message) Validate() error {
	if m.From == "" {
		return errors.New("mail: from is required")
	}
	if len(m.To) == 0 {
		return errors.New("mail: to is required")
	}
	if m.Subject == "" {
		return errors.New("mail: subject is required")
	}
	if m.Text == "" && m.HTML == "" {
		return errors.New("mail: text or html body is required")
	}
	if hasHeaderInjection(m.From, m.Subject) {
		return errors.New("mail: header contains CR or LF")
	}
	for _, addr := range append(append(append([]string(nil), m.To...), m.Cc...), m.Bcc...) {
		if hasHeaderInjection(addr) {
			return errors.New("mail: header contains CR or LF")
		}
	}
	return nil
}

func hasHeaderInjection(values ...string) bool {
	for _, value := range values {
		if strings.ContainsAny(value, "\r\n") {
			return true
		}
	}
	return false
}

func sanitizeHeader(value string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(value)
}

func recipients(msg Message) []string {
	all := make([]string, 0, len(msg.To)+len(msg.Cc)+len(msg.Bcc))
	all = append(all, msg.To...)
	all = append(all, msg.Cc...)
	all = append(all, msg.Bcc...)
	return all
}

// Sender 发送邮件。
type Sender interface {
	Send(ctx context.Context, msg Message) error
}

// TLSMode 控制 SMTP 连接的 TLS 策略。
type TLSMode int

const (
	// TLSAuto 对 465 端口使用隐式 TLS；其他端口在服务器支持时升级 STARTTLS，
	// 配置了用户名/密码时强制要求 TLS，避免凭据明文传输。
	TLSAuto TLSMode = iota
	// TLSRequired 要求 TLS：465 端口隐式 TLS，其他端口必须成功 STARTTLS。
	TLSRequired
	// TLSDisabled 显式禁用 TLS（仅用于受信任的本地测试或内网明文网关）。
	TLSDisabled
)

// SMTPOptions 是 SMTPSender 的可选配置。
type SMTPOptions struct {
	Timeout   time.Duration
	TLSMode   TLSMode
	TLSConfig *tls.Config
}

// SMTPSender 通过 SMTP 发送邮件。
type SMTPSender struct {
	Host      string
	Port      int
	Username  string
	Password  string
	From      string
	Timeout   time.Duration
	TLSMode   TLSMode
	TLSConfig *tls.Config

	// dialContext 可注入自定义拨号逻辑，便于测试。
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

const defaultSMTPTimeout = 30 * time.Second

// NewSMTPSender 创建 SMTP 发送器。
func NewSMTPSender(host string, port int, username, password, from string) (*SMTPSender, error) {
	return NewSMTPSenderWithOptions(host, port, username, password, from, SMTPOptions{})
}

// NewSMTPSenderWithOptions 创建带额外 TLS/超时配置的 SMTP 发送器。
func NewSMTPSenderWithOptions(host string, port int, username, password, from string, opts SMTPOptions) (*SMTPSender, error) {
	if strings.TrimSpace(host) == "" {
		return nil, errors.New("mail: smtp host is required")
	}
	if port <= 0 {
		port = 25
	}
	return &SMTPSender{
		Host:      host,
		Port:      port,
		Username:  username,
		Password:  password,
		From:      from,
		Timeout:   opts.Timeout,
		TLSMode:   opts.TLSMode,
		TLSConfig: opts.TLSConfig,
	}, nil
}

func (s *SMTPSender) tlsConfig() *tls.Config {
	var cfg *tls.Config
	if s.TLSConfig != nil {
		cfg = s.TLSConfig.Clone()
	} else {
		cfg = &tls.Config{}
	}
	if cfg.ServerName == "" {
		cfg.ServerName = s.Host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

// Send 实现 Sender。
func (s *SMTPSender) Send(ctx context.Context, msg Message) error {
	if msg.From == "" {
		msg.From = s.From
	}
	if err := msg.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = defaultSMTPTimeout
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	dial := s.dialContext
	if dial == nil {
		dialer := &net.Dialer{}
		dial = dialer.DialContext
	}
	conn, err := dial(opCtx, "tcp", addr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if deadline, ok := opCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(opCtx, func() {
		_ = conn.SetDeadline(time.Now())
	})
	defer stop()

	implicitTLS := s.Port == 465 && s.TLSMode != TLSDisabled
	var client *smtp.Client
	if implicitTLS {
		tlsConn := tls.Client(conn, s.tlsConfig())
		if err := tlsConn.HandshakeContext(opCtx); err != nil {
			return err
		}
		client, err = smtp.NewClient(tlsConn, s.Host)
	} else {
		client, err = smtp.NewClient(conn, s.Host)
	}
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	if !implicitTLS && s.TLSMode != TLSDisabled {
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(s.tlsConfig()); err != nil {
				return err
			}
		} else if s.TLSMode == TLSRequired || s.Username != "" {
			return errors.New("mail: smtp server does not support STARTTLS")
		}
	}
	if s.Username != "" {
		auth := smtp.PlainAuth("", s.Username, s.Password, s.Host)
		if err := client.Auth(auth); err != nil {
			return err
		}
	}
	if err := client.Mail(msg.From); err != nil {
		return err
	}
	for _, rcpt := range recipients(msg) {
		if err := client.Rcpt(rcpt); err != nil {
			return err
		}
	}
	writer, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := io.WriteString(writer, buildMIME(msg)); err != nil {
		return fmt.Errorf("mail: write message: %w", err)
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return client.Quit()
}

// generateMIMEBoundary 基于 mime/multipart.Writer 生成 RFC 2046 合规的随机
// boundary；作为变量以便测试 boundary 冲突路径。
var generateMIMEBoundary = func() string {
	return multipart.NewWriter(io.Discard).Boundary()
}

func mimeBoundary(text, html string) string {
	for {
		boundary := generateMIMEBoundary()
		if !strings.Contains(text, boundary) && !strings.Contains(html, boundary) {
			return boundary
		}
	}
}

func buildMIME(msg Message) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "From: %s\r\n", sanitizeHeader(msg.From))
	to := make([]string, 0, len(msg.To))
	for _, addr := range msg.To {
		to = append(to, sanitizeHeader(addr))
	}
	fmt.Fprintf(&builder, "To: %s\r\n", strings.Join(to, ", "))
	if len(msg.Cc) > 0 {
		cc := make([]string, 0, len(msg.Cc))
		for _, addr := range msg.Cc {
			cc = append(cc, sanitizeHeader(addr))
		}
		fmt.Fprintf(&builder, "Cc: %s\r\n", strings.Join(cc, ", "))
	}
	fmt.Fprintf(&builder, "Subject: %s\r\n", sanitizeHeader(msg.Subject))
	builder.WriteString("MIME-Version: 1.0\r\n")
	if msg.HTML != "" && msg.Text != "" {
		boundary := mimeBoundary(msg.Text, msg.HTML)
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		if err := writer.SetBoundary(boundary); err != nil {
			// 不会发生于 multipart.Writer 生成的合法 boundary；回退到其内部生成值。
			writer = multipart.NewWriter(&body)
			boundary = writer.Boundary()
		}
		fmt.Fprintf(&builder, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)
		textPart, _ := writer.CreatePart(textproto.MIMEHeader{
			"Content-Type": []string{"text/plain; charset=UTF-8"},
		})
		_, _ = io.WriteString(textPart, msg.Text)
		htmlPart, _ := writer.CreatePart(textproto.MIMEHeader{
			"Content-Type": []string{"text/html; charset=UTF-8"},
		})
		_, _ = io.WriteString(htmlPart, msg.HTML)
		_ = writer.Close()
		builder.Write(body.Bytes())
		return builder.String()
	}
	if msg.HTML != "" {
		builder.WriteString("Content-Type: text/html; charset=UTF-8\r\n\r\n")
		builder.WriteString(msg.HTML)
	} else {
		builder.WriteString("Content-Type: text/plain; charset=UTF-8\r\n\r\n")
		builder.WriteString(msg.Text)
	}
	return builder.String()
}

// RenderHTML 使用 html/template 渲染邮件模板。
func RenderHTML(name, tmpl string, data any) (string, error) {
	t, err := template.New(name).Parse(tmpl)
	if err != nil {
		return "", err
	}
	var builder strings.Builder
	if err := t.Execute(&builder, data); err != nil {
		return "", err
	}
	return builder.String(), nil
}
