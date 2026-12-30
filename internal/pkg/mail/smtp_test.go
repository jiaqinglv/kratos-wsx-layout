package mail

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeSMTPConfig struct {
	implicitTLS       bool
	offerSTARTTLS     bool
	startTLSBroken    bool
	serverTLS         *tls.Config
	advertiseAuth     bool
	authFail          bool
	mailFail          bool
	rcptFail          string
	dataFail          bool
	dataCloseFail     bool
	closeAfterData    bool
	quitFail          bool
	stall             bool
	greetingBanner    string
	ignoreDialContext bool
}

type fakeSMTP struct {
	cfg      fakeSMTPConfig
	listener net.Listener

	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	wg          sync.WaitGroup
	authHeader  string
	mailFrom    string
	recipients  []string
	data        string
	tlsActive   bool
	connections int
}

func startFakeSMTP(t *testing.T, cfg fakeSMTPConfig) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	if cfg.implicitTLS {
		ln = tls.NewListener(ln, cfg.serverTLS)
	}
	s := &fakeSMTP{cfg: cfg, listener: ln, conns: make(map[net.Conn]struct{}), tlsActive: cfg.implicitTLS}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *fakeSMTP) Addr() string { return s.listener.Addr().String() }

func (s *fakeSMTP) Port() int {
	return s.listener.Addr().(*net.TCPAddr).Port
}

func (s *fakeSMTP) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.connections++
		s.mu.Unlock()
		s.wg.Add(1)
		go s.handle(conn)
	}
}

func (s *fakeSMTP) removeConn(conn net.Conn) {
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
	_ = conn.Close()
}

func (s *fakeSMTP) Close() {
	_ = s.listener.Close()
	s.mu.Lock()
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func writeLine(conn net.Conn, line string) error {
	_, err := conn.Write([]byte(line + "\r\n"))
	return err
}

func (s *fakeSMTP) handle(conn net.Conn) {
	defer s.wg.Done()
	defer s.removeConn(conn)
	if s.cfg.stall {
		buf := make([]byte, 1)
		_, _ = conn.Read(buf)
		return
	}
	banner := s.cfg.greetingBanner
	if banner == "" {
		banner = "220 fake ESMTP"
	}
	if err := writeLine(conn, banner); err != nil {
		return
	}
	reader := bufio.NewReader(conn)
	tlsActive := s.cfg.implicitTLS
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(trimmed)
		switch {
		case strings.HasPrefix(upper, "EHLO"):
			lines := []string{"250-fake"}
			if s.cfg.offerSTARTTLS && !tlsActive {
				lines = append(lines, "250-STARTTLS")
			}
			if s.cfg.advertiseAuth && tlsActive {
				lines = append(lines, "250-AUTH PLAIN")
			}
			last := "250 OK"
			for _, l := range lines {
				if err := writeLine(conn, l); err != nil {
					return
				}
			}
			if err := writeLine(conn, last); err != nil {
				return
			}
		case upper == "STARTTLS":
			if err := writeLine(conn, "220 ready"); err != nil {
				return
			}
			if s.cfg.startTLSBroken {
				return
			}
			tlsConn := tls.Server(conn, s.cfg.serverTLS)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			s.mu.Lock()
			s.tlsActive = true
			s.mu.Unlock()
			conn = tlsConn
			reader = bufio.NewReader(conn)
			tlsActive = true
		case strings.HasPrefix(upper, "AUTH"):
			s.mu.Lock()
			s.authHeader = trimmed
			s.mu.Unlock()
			if s.cfg.authFail {
				if err := writeLine(conn, "535 auth failed"); err != nil {
					return
				}
			} else if err := writeLine(conn, "235 ok"); err != nil {
				return
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			s.mu.Lock()
			s.mailFrom = trimmed
			s.mu.Unlock()
			if s.cfg.mailFail {
				if err := writeLine(conn, "550 mail rejected"); err != nil {
					return
				}
			} else if err := writeLine(conn, "250 ok"); err != nil {
				return
			}
		case strings.HasPrefix(upper, "RCPT TO:"):
			s.mu.Lock()
			s.recipients = append(s.recipients, trimmed)
			s.mu.Unlock()
			if s.cfg.rcptFail != "" && strings.Contains(upper, strings.ToUpper(s.cfg.rcptFail)) {
				if err := writeLine(conn, "550 no such user"); err != nil {
					return
				}
			} else if err := writeLine(conn, "250 ok"); err != nil {
				return
			}
		case upper == "DATA":
			if s.cfg.dataFail {
				if err := writeLine(conn, "550 data rejected"); err != nil {
					return
				}
				continue
			}
			if err := writeLine(conn, "354 go ahead"); err != nil {
				return
			}
			if s.cfg.closeAfterData {
				return
			}
			var data strings.Builder
			for {
				dataLine, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if dataLine == ".\r\n" {
					break
				}
				data.WriteString(dataLine)
			}
			s.mu.Lock()
			s.data = data.String()
			s.mu.Unlock()
			if s.cfg.dataCloseFail {
				if err := writeLine(conn, "550 data invalid"); err != nil {
					return
				}
			} else if err := writeLine(conn, "250 queued"); err != nil {
				return
			}
		case upper == "QUIT":
			if s.cfg.quitFail {
				if err := writeLine(conn, "500 quit failed"); err != nil {
					return
				}
			} else if err := writeLine(conn, "221 bye"); err != nil {
				return
			}
			return
		default:
			if err := writeLine(conn, "500 unknown command"); err != nil {
				return
			}
		}
	}
}

func testCertificates(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	serverTLS := &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key, Leaf: cert}},
		MinVersion:   tls.VersionTLS12,
	}
	clientTLS := &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return serverTLS, clientTLS
}

func (s *fakeSMTP) snapshot() (auth string, from string, rcpts []string, data string, tlsActive bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.authHeader, s.mailFrom, append([]string(nil), s.recipients...), s.data, s.tlsActive
}

func newSenderFor(t *testing.T, server *fakeSMTP, port int, username, password string, opts SMTPOptions, dialViaFake bool) *SMTPSender {
	t.Helper()
	sender, err := NewSMTPSenderWithOptions("127.0.0.1", port, username, password, "from@example.com", opts)
	if err != nil {
		t.Fatalf("NewSMTPSenderWithOptions() error = %v", err)
	}
	if dialViaFake {
		addr := server.Addr()
		dialer := &net.Dialer{}
		sender.dialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		}
	}
	return sender
}

func TestSMTPSendPlainSuccess(t *testing.T) {
	server := startFakeSMTP(t, fakeSMTPConfig{})
	sender := newSenderFor(t, server, server.Port(), "", "", SMTPOptions{Timeout: 2 * time.Second}, false)
	msg := Message{
		To:      []string{"to@example.com"},
		Cc:      []string{"cc@example.com"},
		Bcc:     []string{"bcc@example.com"},
		Subject: "hello",
		Text:    "plain body",
		HTML:    "<p>html body</p>",
	}
	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	auth, from, rcpts, data, tlsActive := server.snapshot()
	if auth != "" || !strings.Contains(from, "from@example.com") {
		t.Fatalf("auth=%q from=%q", auth, from)
	}
	if len(rcpts) != 3 || tlsActive {
		t.Fatalf("rcpts=%v tlsActive=%v", rcpts, tlsActive)
	}
	if !strings.Contains(data, "Subject: hello") || !strings.Contains(data, "multipart/alternative") {
		t.Fatalf("data = %q", data)
	}
}

func TestSMTPSendDialAndContextErrors(t *testing.T) {
	server := startFakeSMTP(t, fakeSMTPConfig{})
	sender := newSenderFor(t, server, server.Port(), "", "", SMTPOptions{}, false)
	sender.dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("dial boom")
	}
	msg := Message{To: []string{"to@example.com"}, Subject: "s", Text: "t"}
	if err := sender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(dial error) = nil")
	}

	// 超时
	stall := startFakeSMTP(t, fakeSMTPConfig{stall: true})
	timeoutSender := newSenderFor(t, stall, stall.Port(), "", "", SMTPOptions{Timeout: 50 * time.Millisecond}, false)
	if err := timeoutSender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(timeout) = nil")
	}

	// 上下文取消
	cancelServer := startFakeSMTP(t, fakeSMTPConfig{stall: true})
	cancelSender := newSenderFor(t, cancelServer, cancelServer.Port(), "", "", SMTPOptions{Timeout: 5 * time.Second}, false)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := cancelSender.Send(ctx, msg); err == nil {
		t.Fatal("Send(ctx deadline) = nil")
	}

	// 显式取消
	cancelServer2 := startFakeSMTP(t, fakeSMTPConfig{stall: true})
	cancelSender2 := newSenderFor(t, cancelServer2, cancelServer2.Port(), "", "", SMTPOptions{Timeout: 5 * time.Second}, false)
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel2()
	}()
	if err := cancelSender2.Send(ctx2, msg); err == nil {
		t.Fatal("Send(ctx cancel) = nil")
	}
}

func TestSMTPSendImplicitTLS(t *testing.T) {
	serverTLS, clientTLS := testCertificates(t)
	server := startFakeSMTP(t, fakeSMTPConfig{implicitTLS: true, serverTLS: serverTLS})
	sender := newSenderFor(t, server, 465, "", "", SMTPOptions{
		Timeout:   2 * time.Second,
		TLSConfig: clientTLS,
	}, true)
	msg := Message{To: []string{"to@example.com"}, Subject: "s", Text: "t"}
	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send(implicit tls) error = %v", err)
	}
	_, _, _, _, tlsActive := server.snapshot()
	if !tlsActive {
		t.Fatal("implicit TLS was not used")
	}

	// 隐式 TLS 握手失败（对端不是 TLS）。
	plain := startFakeSMTP(t, fakeSMTPConfig{})
	badSender := newSenderFor(t, plain, 465, "", "", SMTPOptions{
		Timeout:   2 * time.Second,
		TLSConfig: clientTLS,
	}, true)
	if err := badSender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(bad implicit tls) = nil")
	}

	// TLSDisabled 时 465 端口按明文处理。
	plain2 := startFakeSMTP(t, fakeSMTPConfig{})
	disabled := newSenderFor(t, plain2, 465, "", "", SMTPOptions{
		Timeout: 2 * time.Second,
		TLSMode: TLSDisabled,
	}, true)
	if err := disabled.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send(465 tls disabled) error = %v", err)
	}
}

func TestSMTPSendSTARTTLSAndAuth(t *testing.T) {
	serverTLS, clientTLS := testCertificates(t)
	msg := Message{To: []string{"to@example.com"}, Subject: "s", Text: "t"}

	// 必需 STARTTLS + 认证成功
	server := startFakeSMTP(t, fakeSMTPConfig{
		offerSTARTTLS: true,
		serverTLS:     serverTLS,
		advertiseAuth: true,
	})
	sender := newSenderFor(t, server, 2525, "user", "pass", SMTPOptions{
		Timeout:   2 * time.Second,
		TLSMode:   TLSRequired,
		TLSConfig: clientTLS,
	}, true)
	if err := sender.Send(context.Background(), msg); err != nil {
		t.Fatalf("Send(starttls) error = %v", err)
	}
	auth, _, _, _, tlsActive := server.snapshot()
	if !tlsActive || !strings.HasPrefix(auth, "AUTH") {
		t.Fatalf("tlsActive=%v auth=%q", tlsActive, auth)
	}

	// 服务器不支持 STARTTLS，但配置了凭据 -> 拒绝
	noTLS := startFakeSMTP(t, fakeSMTPConfig{})
	credSender := newSenderFor(t, noTLS, noTLS.Port(), "user", "pass", SMTPOptions{Timeout: time.Second}, false)
	if err := credSender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(credentials without starttls) = nil")
	}

	// TLSRequired 无凭据，服务器不支持 STARTTLS -> 拒绝
	reqSender := newSenderFor(t, noTLS, noTLS.Port(), "", "", SMTPOptions{Timeout: time.Second, TLSMode: TLSRequired}, false)
	if err := reqSender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(required starttls missing) = nil")
	}

	// STARTTLS 握手失败
	broken := startFakeSMTP(t, fakeSMTPConfig{offerSTARTTLS: true, startTLSBroken: true})
	brokenSender := newSenderFor(t, broken, broken.Port(), "", "", SMTPOptions{
		Timeout:   time.Second,
		TLSConfig: clientTLS,
	}, false)
	if err := brokenSender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(starttls handshake failure) = nil")
	}

	// 认证失败
	authServer := startFakeSMTP(t, fakeSMTPConfig{
		offerSTARTTLS: true,
		serverTLS:     serverTLS,
		advertiseAuth: true,
		authFail:      true,
	})
	authSender := newSenderFor(t, authServer, 2525, "user", "pass", SMTPOptions{
		Timeout:   time.Second,
		TLSConfig: clientTLS,
	}, true)
	if err := authSender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(auth failure) = nil")
	}
}

func TestSMTPSendProtocolErrors(t *testing.T) {
	msg := Message{To: []string{"bad@example.com"}, Subject: "s", Text: "t"}
	cases := []struct {
		name string
		cfg  fakeSMTPConfig
	}{
		{name: "mail", cfg: fakeSMTPConfig{mailFail: true}},
		{name: "rcpt", cfg: fakeSMTPConfig{rcptFail: "BAD@EXAMPLE.COM"}},
		{name: "data", cfg: fakeSMTPConfig{dataFail: true}},
		{name: "data close", cfg: fakeSMTPConfig{dataCloseFail: true}},
		{name: "quit", cfg: fakeSMTPConfig{quitFail: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := startFakeSMTP(t, tc.cfg)
			sender := newSenderFor(t, server, server.Port(), "", "", SMTPOptions{Timeout: time.Second}, false)
			if err := sender.Send(context.Background(), msg); err == nil {
				t.Fatalf("Send(%s) error = nil", tc.name)
			}
		})
	}
}

func TestSMTPSenderOptionsAndTLSConfig(t *testing.T) {
	if _, err := NewSMTPSenderWithOptions("", 25, "", "", "", SMTPOptions{}); err == nil {
		t.Fatal("NewSMTPSenderWithOptions(empty host) = nil")
	}
	sender, err := NewSMTPSenderWithOptions("smtp.example.com", 587, "u", "p", "f", SMTPOptions{
		Timeout: 5 * time.Second,
		TLSMode: TLSRequired,
	})
	if err != nil {
		t.Fatal(err)
	}
	if sender.Timeout != 5*time.Second || sender.TLSMode != TLSRequired || sender.Port != 587 {
		t.Fatalf("sender = %+v", sender)
	}
	cfg := sender.tlsConfig()
	if cfg.ServerName != "smtp.example.com" || cfg.MinVersion != tls.VersionTLS12 {
		t.Fatalf("default tls config = %+v", cfg)
	}
	custom := &tls.Config{ServerName: "custom.name", MinVersion: tls.VersionTLS13}
	sender.TLSConfig = custom
	cfg = sender.tlsConfig()
	if cfg.ServerName != "custom.name" || cfg.MinVersion != tls.VersionTLS13 {
		t.Fatalf("custom tls config = %+v", cfg)
	}
	if cfg == custom {
		t.Fatal("tlsConfig() did not clone")
	}
}

func TestSMTPSendWriteDataError(t *testing.T) {
	server := startFakeSMTP(t, fakeSMTPConfig{closeAfterData: true})
	sender := newSenderFor(t, server, server.Port(), "", "", SMTPOptions{Timeout: 2 * time.Second}, false)
	msg := Message{
		To:      []string{"to@example.com"},
		Subject: "large",
		Text:    strings.Repeat("x", 128*1024),
	}
	if err := sender.Send(context.Background(), msg); err == nil {
		t.Fatal("Send(closed data connection) error = nil")
	}
}
