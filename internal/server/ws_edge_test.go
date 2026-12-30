package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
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

func wsEdgeBootstrap(path string, defaultAccept bool) *conf.Bootstrap {
	return &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0", Timeout: durationpb.New(2 * time.Second)},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0"},
		},
		Ws: &conf.WS{
			Enabled:            true,
			Path:               path,
			Addr:               "127.0.0.1:0",
			ProtocolVersion:    "auto",
			MaxConnections:     10,
			MaxMessageSize:     4096,
			IdleTimeout:        -1,
			AuthTimeoutSeconds: 2,
			DefaultAcceptAuth:  defaultAccept,
		},
	}
}

func startWSForHTTPTest(t *testing.T, bc *conf.Bootstrap, logger *slog.Logger, verifier auth.Verifier) *WSServer {
	t.Helper()
	wsSrv, err := NewWSServer(bc, logger, verifier)
	if err != nil {
		t.Fatalf("NewWSServer() error = %v", err)
	}
	startCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := wsSrv.Start(startCtx); err != nil {
		t.Fatalf("WSServer.Start() error = %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer stopCancel()
		if err := wsSrv.Stop(stopCtx); err != nil {
			t.Errorf("WSServer.Stop() error = %v", err)
		}
	})
	return wsSrv
}

func startHTTPForWSTest(t *testing.T, bc *conf.Bootstrap, logger *slog.Logger, wsSrv *WSServer) string {
	t.Helper()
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
		select {
		case err := <-httpErr:
			if err != nil {
				t.Errorf("httpSrv.Start() error = %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("httpSrv did not stop")
		}
	})

	baseURL := endpoint.String()
	client := &http.Client{Timeout: time.Second}
	deadline := time.Now().Add(2 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				client.CloseIdleConnections()
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("HTTP server not ready at %s: %v", baseURL, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return baseURL
}

func wsURLForTest(baseURL, path string) string {
	return "ws://" + strings.TrimPrefix(baseURL, "http://") + path
}

func dialWSForTest(t *testing.T, ctx context.Context, baseURL, path, name string, headers http.Header, logger *slog.Logger) *wsconnect.ClientConnect {
	t.Helper()
	client, err := wsconnect.NewWebSocketClientWithContext(ctx, &wsconnect.ClientConfig{
		ID:              1001,
		Name:            name,
		ConnectUrl:      wsURLForTest(baseURL, path),
		HeartbeatTime:   time.Second,
		WriteTimeout:    time.Second,
		ConnectTimeout:  time.Second,
		Logger:          logger,
		HandshakeHeader: headers,
	}, nil)
	if err != nil {
		t.Fatalf("NewWebSocketClientWithContext() error = %v", err)
	}
	return client
}

func wsAuthPayloadForTest(t *testing.T, token string) *[]byte {
	t.Helper()
	payload, err := json.Marshal(ws.ClientAuthMessage{
		ClientType: ws.PC_WEB,
		ID:         1001,
		Timestamp:  time.Now().Unix(),
		Token:      token,
	})
	if err != nil {
		t.Fatalf("marshal auth error = %v", err)
	}
	return &payload
}

func getForWSTest(t *testing.T, rawURL string) (int, []byte) {
	t.Helper()
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s error = %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read GET %s body: %v", rawURL, err)
	}
	client.CloseIdleConnections()
	return resp.StatusCode, body
}

type wsTestErrorEnvelope struct {
	Code   int  `json:"code"`
	Status bool `json:"status"`
	Data   struct {
		Reason string `json:"reason"`
	} `json:"data"`
}

func TestWSServerAuthWithRealClient(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := wsEdgeBootstrap("/ws", false)
	verifier := wsVerifierFunc(func(_ context.Context, token string) (*auth.Principal, error) {
		if token != "good-token" {
			return nil, errors.New("invalid token")
		}
		return &auth.Principal{Subject: "ws-user"}, nil
	})
	wsSrv := startWSForHTTPTest(t, bc, logger, verifier)
	baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)

	t.Run("valid token accepts auth and echoes", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		client := dialWSForTest(t, ctx, baseURL, "/ws", "ws-auth-ok", nil, logger)
		defer func() { _ = client.Close() }()

		binaryCh := make(chan string, 1)
		client.SetOnBinaryMessage(func(_ uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
			if message != nil {
				binaryCh <- string(*message)
			}
			return nil
		})
		if err := client.Start(); err != nil {
			t.Fatalf("client.Start() error = %v", err)
		}
		if err := client.SendAuthData(wsAuthPayloadForTest(t, "good-token")); err != nil {
			t.Fatalf("SendAuthData() error = %v", err)
		}
		if err := client.SendData(ws.ClientMessageType(100), map[string]string{"hello": "auth"}); err != nil {
			t.Fatalf("SendData() error = %v", err)
		}
		select {
		case got := <-binaryCh:
			if !strings.Contains(got, "hello") {
				t.Fatalf("binary echo = %q, want payload containing hello", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("authenticated binary echo not received")
		}
		if err := client.Close(); err != nil {
			t.Fatalf("client.Close() error = %v", err)
		}
	})

	t.Run("invalid token closes connection", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		client := dialWSForTest(t, ctx, baseURL, "/ws", "ws-auth-bad", nil, logger)
		defer func() { _ = client.Close() }()

		closed := make(chan struct{}, 1)
		client.SetOnClose(func(int64, string) error {
			closed <- struct{}{}
			return nil
		})
		if err := client.Start(); err != nil {
			t.Fatalf("client.Start() error = %v", err)
		}
		if err := client.SendAuthData(wsAuthPayloadForTest(t, "bad-token")); err != nil {
			t.Fatalf("SendAuthData() error = %v", err)
		}
		select {
		case <-closed:
		case <-time.After(2 * time.Second):
			t.Fatal("connection was not closed after invalid auth token")
		}
		if client.GetStatus() != ws.CLOSED || client.IsConnected() {
			t.Fatalf("client status = %v connected=%v, want closed", client.GetStatus(), client.IsConnected())
		}
		if err := client.SendData(ws.ClientMessageType(100), map[string]string{"x": "y"}); err == nil {
			t.Fatal("SendData() after auth rejection error = nil, want closed error")
		}
	})
}

func TestWSServerDisabledAndNilSkipRoute(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("disabled config", func(t *testing.T) {
		bc := wsEdgeBootstrap("/ws", true)
		bc.Ws.Enabled = false
		wsSrv := startWSForHTTPTest(t, bc, logger, nil)
		if wsSrv.Enabled() {
			t.Fatal("disabled WSServer.Enabled() = true")
		}
		baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)
		status, body := getForWSTest(t, baseURL+"/ws")
		if status != http.StatusNotFound {
			t.Fatalf("GET /ws with disabled ws status = %d, body = %s", status, body)
		}
		var env wsTestErrorEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatalf("unmarshal error envelope %q: %v", body, err)
		}
		if env.Code != http.StatusNotFound || env.Status || env.Data.Reason != "NOT_FOUND" {
			t.Fatalf("error envelope = %+v, want 404 NOT_FOUND", env)
		}
	})

	t.Run("nil WSServer pointer", func(t *testing.T) {
		bc := wsEdgeBootstrap("/ws", true)
		baseURL := startHTTPForWSTest(t, bc, logger, nil)
		status, body := getForWSTest(t, baseURL+"/ws")
		if status != http.StatusNotFound {
			t.Fatalf("GET /ws with nil WSServer status = %d, body = %s", status, body)
		}
	})
}

func TestWSServerNonUpgradeGETRoute(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := wsEdgeBootstrap("/ws", true)
	wsSrv := startWSForHTTPTest(t, bc, logger, nil)
	baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)

	status, body := getForWSTest(t, baseURL+"/ws")
	if status != http.StatusBadRequest {
		t.Fatalf("non-upgrade GET /ws status = %d, body = %s, want 400", status, body)
	}
}

func TestWSServerCustomPath(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := wsEdgeBootstrap("/custom/ws", true)
	wsSrv := startWSForHTTPTest(t, bc, logger, nil)
	if wsSrv.Path() != "/custom/ws" {
		t.Fatalf("WSServer.Path() = %q, want /custom/ws", wsSrv.Path())
	}
	baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)

	if status, body := getForWSTest(t, baseURL+"/ws"); status != http.StatusNotFound {
		t.Fatalf("GET /ws on custom path status = %d, body = %s, want 404", status, body)
	}
	if status, body := getForWSTest(t, baseURL+"/custom/ws"); status != http.StatusBadRequest {
		t.Fatalf("non-upgrade GET /custom/ws status = %d, body = %s, want 400", status, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := dialWSForTest(t, ctx, baseURL, "/custom/ws", "ws-custom", nil, logger)
	defer func() { _ = client.Close() }()
	binaryCh := make(chan string, 1)
	client.SetOnBinaryMessage(func(_ uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		if message != nil {
			binaryCh <- string(*message)
		}
		return nil
	})
	if err := client.Start(); err != nil {
		t.Fatalf("client.Start() error = %v", err)
	}
	if err := client.SendAuthData(wsAuthPayloadForTest(t, "demo-token")); err != nil {
		t.Fatalf("SendAuthData() error = %v", err)
	}
	if err := client.SendData(ws.ClientMessageType(100), map[string]string{"hello": "custom"}); err != nil {
		t.Fatalf("SendData() error = %v", err)
	}
	select {
	case got := <-binaryCh:
		if !strings.Contains(got, "custom") {
			t.Fatalf("binary echo = %q, want payload containing custom", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("custom path binary echo not received")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() error = %v", err)
	}
}

func TestWSServerOriginPolicy(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("default same-origin policy", func(t *testing.T) {
		bc := wsEdgeBootstrap("/ws", true)
		wsSrv := startWSForHTTPTest(t, bc, logger, nil)
		baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		evil := http.Header{"Origin": {"http://evil.example"}}
		client, err := wsconnect.NewWebSocketClientWithContext(ctx, &wsconnect.ClientConfig{
			ID: 2001, Name: "ws-evil-origin", ConnectUrl: wsURLForTest(baseURL, "/ws"),
			HeartbeatTime: time.Second, WriteTimeout: time.Second, ConnectTimeout: time.Second,
			Logger: logger, HandshakeHeader: evil,
		}, nil)
		if err == nil {
			_ = client.Close()
			t.Fatal("cross-origin handshake succeeded with default origin policy")
		}

		same := http.Header{"Origin": {baseURL}}
		client, err = wsconnect.NewWebSocketClientWithContext(ctx, &wsconnect.ClientConfig{
			ID: 2002, Name: "ws-same-origin", ConnectUrl: wsURLForTest(baseURL, "/ws"),
			HeartbeatTime: time.Second, WriteTimeout: time.Second, ConnectTimeout: time.Second,
			Logger: logger, HandshakeHeader: same,
		}, nil)
		if err != nil {
			t.Fatalf("same-origin handshake failed: %v", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("close same-origin client: %v", err)
		}
	})

	t.Run("allow all origins accepts cross origin", func(t *testing.T) {
		bc := wsEdgeBootstrap("/ws", true)
		bc.Ws.AllowAllOrigins = true
		wsSrv := startWSForHTTPTest(t, bc, logger, nil)
		baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		client, err := wsconnect.NewWebSocketClientWithContext(ctx, &wsconnect.ClientConfig{
			ID: 2003, Name: "ws-any-origin", ConnectUrl: wsURLForTest(baseURL, "/ws"),
			HeartbeatTime: time.Second, WriteTimeout: time.Second, ConnectTimeout: time.Second,
			Logger: logger, HandshakeHeader: http.Header{"Origin": {"http://evil.example"}},
		}, nil)
		if err != nil {
			t.Fatalf("cross-origin handshake with AllowAllOrigins failed: %v", err)
		}
		if err := client.Close(); err != nil {
			t.Fatalf("close allow-all client: %v", err)
		}
	})
}

func TestWSServerShutdownStreams(t *testing.T) {
	resetDefaultStreamTracker(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := wsEdgeBootstrap("/ws", true)
	wsSrv := startWSForHTTPTest(t, bc, logger, nil)
	baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := dialWSForTest(t, ctx, baseURL, "/ws", "ws-shutdown", nil, logger)
	defer func() { _ = client.Close() }()
	binaryCh := make(chan string, 1)
	client.SetOnBinaryMessage(func(_ uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		if message != nil {
			binaryCh <- string(*message)
		}
		return nil
	})
	if err := client.Start(); err != nil {
		t.Fatalf("client.Start() error = %v", err)
	}
	if err := client.SendAuthData(wsAuthPayloadForTest(t, "demo-token")); err != nil {
		t.Fatalf("SendAuthData() error = %v", err)
	}
	if err := client.SendData(ws.ClientMessageType(100), map[string]string{"hello": "before-shutdown"}); err != nil {
		t.Fatalf("SendData() error = %v", err)
	}
	select {
	case got := <-binaryCh:
		if !strings.Contains(got, "before-shutdown") {
			t.Fatalf("binary echo = %q, want payload containing before-shutdown", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("binary echo before shutdown not received")
	}

	ShutdownStreams()

	status, body := getForWSTest(t, baseURL+"/ws")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("GET /ws after shutdown status = %d, body = %s, want 503", status, body)
	}
	var env wsTestErrorEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal shutdown envelope %q: %v", body, err)
	}
	if env.Code != http.StatusServiceUnavailable || env.Status || env.Data.Reason != "SHUTTING_DOWN" {
		t.Fatalf("shutdown envelope = %+v, want 503 SHUTTING_DOWN", env)
	}

	dialCtx, dialCancel := context.WithTimeout(context.Background(), time.Second)
	defer dialCancel()
	client2, err := wsconnect.NewWebSocketClientWithContext(dialCtx, &wsconnect.ClientConfig{
		ID: 1002, Name: "ws-after-shutdown", ConnectUrl: wsURLForTest(baseURL, "/ws"),
		HeartbeatTime: time.Second, WriteTimeout: time.Second, ConnectTimeout: time.Second,
		Logger: logger,
	}, nil)
	if err == nil {
		_ = client2.Close()
		t.Fatal("new WebSocket upgrade succeeded after ShutdownStreams")
	}
}

func TestWSServerStopClosesActiveClient(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := wsEdgeBootstrap("/ws", true)
	wsSrv := startWSForHTTPTest(t, bc, logger, nil)
	baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	client := dialWSForTest(t, ctx, baseURL, "/ws", "ws-stop", nil, logger)
	defer func() { _ = client.Close() }()
	closed := make(chan struct{}, 1)
	client.SetOnClose(func(int64, string) error {
		closed <- struct{}{}
		return nil
	})
	if err := client.Start(); err != nil {
		t.Fatalf("client.Start() error = %v", err)
	}
	if err := client.SendAuthData(wsAuthPayloadForTest(t, "demo-token")); err != nil {
		t.Fatalf("SendAuthData() error = %v", err)
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	if err := wsSrv.Stop(stopCtx); err != nil {
		t.Fatalf("WSServer.Stop() error = %v", err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("active WebSocket client was not closed by WSServer.Stop")
	}
	if client.GetStatus() != ws.CLOSED || client.IsConnected() {
		t.Fatalf("client status = %v connected=%v, want closed", client.GetStatus(), client.IsConnected())
	}
}

func TestWSServerLifecycleStopIdempotent(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wsSrv, err := NewWSServer(&conf.Bootstrap{Ws: &conf.WS{Enabled: true, IdleTimeout: -1}}, logger, nil)
	if err != nil {
		t.Fatalf("NewWSServer() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := wsSrv.Start(ctx); err != nil {
		t.Fatalf("first Start() error = %v", err)
	}
	if err := wsSrv.Start(ctx); !errors.Is(err, ws.ErrServerAlreadyStarted) {
		t.Fatalf("second Start() error = %v, want ErrServerAlreadyStarted", err)
	}
	if err := wsSrv.Stop(ctx); err != nil {
		t.Fatalf("first Stop() error = %v", err)
	}
	if err := wsSrv.Stop(ctx); err != nil {
		t.Fatalf("second Stop() error = %v", err)
	}
	if err := wsSrv.Start(ctx); !errors.Is(err, ws.ErrServerClosed) {
		t.Fatalf("Start() after Stop error = %v, want ErrServerClosed", err)
	}
}
