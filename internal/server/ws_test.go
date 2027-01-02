package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ws "github.com/jiaqinglv/wsx"
	wsconnect "github.com/jiaqinglv/wsx/connect"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/durationpb"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/service"
)

type wsVerifierFunc func(context.Context, string) (*auth.Principal, error)

func (f wsVerifierFunc) Verify(ctx context.Context, token string) (*auth.Principal, error) {
	return f(ctx, token)
}

func TestWSServerDisabled(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wsSrv, err := NewWSServer(&conf.Bootstrap{}, logger, nil)
	if err != nil {
		t.Fatalf("NewWSServer(disabled) error = %v", err)
	}
	if wsSrv.Enabled() || wsSrv.Path() != "" || wsSrv.Addr() != "" {
		t.Fatalf("disabled WSServer = %+v", wsSrv)
	}
	if err := wsSrv.Start(context.Background()); err != nil {
		t.Fatalf("disabled Start() error = %v", err)
	}
	if err := wsSrv.Stop(context.Background()); err != nil {
		t.Fatalf("disabled Stop() error = %v", err)
	}
	wsSrv.register(nil)

	var nilWS *WSServer
	if nilWS.Enabled() || nilWS.Path() != "" || nilWS.Addr() != "" {
		t.Fatal("nil WSServer should be disabled")
	}
	if err := nilWS.Start(context.Background()); err != nil {
		t.Fatalf("nil Start() error = %v", err)
	}
	if err := nilWS.Stop(context.Background()); err != nil {
		t.Fatalf("nil Stop() error = %v", err)
	}
	nilWS.register(nil)
}

func TestNewWSServerInvalidConfig(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := NewWSServer(&conf.Bootstrap{Ws: &conf.WS{Enabled: true, MaxConnections: -1}}, logger, nil); err == nil {
		t.Fatal("NewWSServer(invalid) error = nil, want error")
	}
}

func TestWSServerDefaults(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wsSrv, err := NewWSServer(&conf.Bootstrap{Ws: &conf.WS{Enabled: true}}, logger, nil)
	if err != nil {
		t.Fatalf("NewWSServer(defaults) error = %v", err)
	}
	if wsSrv.Path() != "/ws" {
		t.Fatalf("default Path() = %q, want /ws", wsSrv.Path())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := wsSrv.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if wsSrv.Addr() != "" {
		t.Fatalf("Addr() = %q after Start(), want empty in handler-only mode", wsSrv.Addr())
	}
	if err := wsSrv.Stop(ctx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func TestWSAuthHandler(t *testing.T) {
	client := &ws.Client{}
	if err := newWSAuthHandler(true, nil)(client, nil); err != nil {
		t.Fatalf("default accept error = %v", err)
	}

	handler := newWSAuthHandler(false, nil)
	if err := handler(client, nil); err == nil {
		t.Fatal("missing auth data error = nil")
	}
	empty := []byte{}
	if err := handler(client, &empty); err == nil {
		t.Fatal("empty auth data error = nil")
	}
	invalid := []byte("not-json")
	if err := handler(client, &invalid); err == nil {
		t.Fatal("invalid auth json error = nil")
	}
	blankToken, _ := json.Marshal(ws.ClientAuthMessage{Token: " "})
	if err := handler(client, &blankToken); err == nil {
		t.Fatal("blank token error = nil")
	}
	validToken, _ := json.Marshal(ws.ClientAuthMessage{Token: "good"})
	if err := handler(client, &validToken); err == nil {
		t.Fatal("nil verifier error = nil")
	}

	rejecting := wsVerifierFunc(func(context.Context, string) (*auth.Principal, error) {
		return nil, errors.New("denied")
	})
	if err := newWSAuthHandler(false, rejecting)(client, &validToken); err == nil {
		t.Fatal("verifier error = nil")
	}
	accepting := wsVerifierFunc(func(_ context.Context, token string) (*auth.Principal, error) {
		if token != "good" {
			return nil, errors.New("unexpected token")
		}
		return &auth.Principal{Subject: "user-1"}, nil
	})
	if err := newWSAuthHandler(false, accepting)(client, &validToken); err != nil {
		t.Fatalf("valid token error = %v", err)
	}
}

func TestWSEchoNilMessage(t *testing.T) {
	client := &ws.Client{}
	if err := echoWSBinary(100, client, nil); err != nil {
		t.Fatalf("echoWSBinary(nil) error = %v", err)
	}
	if err := echoWSText(client, "echo", nil); err != nil {
		t.Fatalf("echoWSText(nil) error = %v", err)
	}
}

func TestWSServerRouteAndEcho(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0", Timeout: durationpb.New(2 * time.Second)},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
		Ws: &conf.WS{
			Enabled:           true,
			Path:              "/ws",
			Addr:              "127.0.0.1:0",
			ProtocolVersion:   "auto",
			MaxConnections:    10,
			MaxMessageSize:    4096,
			IdleTimeout:       -1,
			DefaultAcceptAuth: true,
		},
	}
	wsSrv, err := NewWSServer(bc, logger, nil)
	if err != nil {
		t.Fatalf("NewWSServer() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := wsSrv.Start(ctx); err != nil {
		t.Fatalf("WSServer.Start() error = %v", err)
	}
	if wsSrv.Addr() != "" {
		t.Fatalf("WSServer.Addr() = %q after Start(), want empty in handler-only mode", wsSrv.Addr())
	}

	httpSrv := NewHTTPServerWithStore(
		bc, service.NewTodoService(nil), logger, noop.NewTracerProvider(),
		nil, nil, nil, nil, wsSrv,
	)
	endpoint, err := httpSrv.Endpoint()
	if err != nil {
		t.Fatalf("httpSrv.Endpoint() error = %v", err)
	}
	httpErr := make(chan error, 1)
	go func() { httpErr <- httpSrv.Start(context.Background()) }()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		if err := httpSrv.Stop(stopCtx); err != nil {
			t.Errorf("httpSrv.Stop() error = %v", err)
		}
		if err := wsSrv.Stop(stopCtx); err != nil {
			t.Errorf("wsSrv.Stop() error = %v", err)
		}
		select {
		case err := <-httpErr:
			if err != nil {
				t.Errorf("httpSrv.Start() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("httpSrv did not stop")
		}
	})

	readyDeadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := http.Get(endpoint.String() + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(readyDeadline) {
			t.Fatalf("HTTP server not ready at %s: %v", endpoint.String(), err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	wsURL := "ws://" + strings.TrimPrefix(endpoint.String(), "http://") + "/ws"
	client, err := wsconnect.NewWebSocketClientWithContext(ctx, &wsconnect.ClientConfig{
		ID:            1001,
		Name:          "ws-test",
		ConnectUrl:    wsURL,
		HeartbeatTime: time.Second,
		WriteTimeout:  time.Second,
		Logger:        logger,
	}, nil)
	if err != nil {
		t.Fatalf("NewWebSocketClientWithContext() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	binaryCh := make(chan string, 4)
	eventCh := make(chan string, 4)
	client.SetOnBinaryMessage(func(_ uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		if message != nil {
			binaryCh <- string(*message)
		}
		return nil
	})
	client.On("echo", func(data *[]byte) error {
		if data != nil {
			eventCh <- string(*data)
		}
		return nil
	})
	if err := client.Start(); err != nil {
		t.Fatalf("client.Start() error = %v", err)
	}

	authPayload, err := json.Marshal(ws.ClientAuthMessage{
		ClientType: ws.PC_WEB,
		ID:         client.GetID(),
		Timestamp:  time.Now().Unix(),
		Token:      "demo-token",
	})
	if err != nil {
		t.Fatalf("marshal auth error = %v", err)
	}
	if err := client.SendAuthData(&authPayload); err != nil {
		t.Fatalf("SendAuthData() error = %v", err)
	}

	if err := client.SendData(ws.ClientMessageType(100), map[string]string{"hello": "wsx"}); err != nil {
		t.Fatalf("SendData() error = %v", err)
	}
	select {
	case got := <-binaryCh:
		if !strings.Contains(got, "hello") {
			t.Fatalf("binary echo = %q, want payload containing hello", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("binary echo not received")
	}

	textPayload, err := json.Marshal(ws.EventMessage{EventName: "echo", Data: []byte("hello-text")})
	if err != nil {
		t.Fatalf("marshal event error = %v", err)
	}
	if err := client.SendText(&textPayload); err != nil {
		t.Fatalf("SendText() error = %v", err)
	}
	select {
	case got := <-eventCh:
		if got != "hello-text" {
			t.Fatalf("text echo = %q, want hello-text", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("text echo not received")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() error = %v", err)
	}
}

func TestWSServerNilLoggerAndAuthGuard(t *testing.T) {
	wsSrv, err := NewWSServer(&conf.Bootstrap{Ws: &conf.WS{Enabled: true}}, nil, nil)
	if err != nil {
		t.Fatalf("NewWSServer(nil logger) error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := wsSrv.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := wsSrv.Stop(ctx); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := &conf.Bootstrap{
		Auth: &conf.Auth{Enabled: true},
		Ws:   &conf.WS{Enabled: true, DefaultAcceptAuth: true},
	}
	rejecting := wsVerifierFunc(func(context.Context, string) (*auth.Principal, error) {
		return nil, errors.New("denied")
	})
	srv, err := NewWSServer(bc, logger, rejecting)
	if err != nil {
		t.Fatalf("NewWSServer(auth enabled) error = %v", err)
	}
	payload := []byte(`{"token":"bad"}`)
	if err := srv.server.OnAuth(&ws.Client{}, &payload); err == nil {
		t.Fatal("auth.enabled=true with default_accept_auth=true bypassed verifier")
	}
}

func TestStreamLifecycleFilterExtraPaths(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{path: "/v1/todos/sync", want: true},
		{path: "/ws", want: true},
		{path: "/healthz", want: false},
	} {
		if got := isStreamingHTTPPath(tc.path, []string{"", "/ws"}); got != tc.want {
			t.Fatalf("isStreamingHTTPPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
	resetDefaultStreamTracker(t)
	called := false
	handler := streamLifecycleFilter("/ws")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called = true
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ws", nil))
	if !called {
		t.Fatal("extra streaming path handler not called")
	}
}
