//go:build integration

package integration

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
	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/data"
	"kratos-wsx-layout/internal/pkg/auth"
	"kratos-wsx-layout/internal/server"
	"kratos-wsx-layout/internal/service"
)

type wsIntegrationVerifier func(context.Context, string) (*auth.Principal, error)

func (f wsIntegrationVerifier) Verify(ctx context.Context, token string) (*auth.Principal, error) {
	return f(ctx, token)
}

func TestWebSocketIntegration(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := newSQLiteData(t)
	usecase := biz.NewTodoUsecase(data.NewTodoRepo(d))
	svc := service.NewTodoService(usecase)

	bc := &conf.Bootstrap{
		Server: &conf.Server{
			Http: &conf.Server_HTTP{Addr: "127.0.0.1:0", Timeout: durationpb.New(testTimeout)},
			Grpc: &conf.Server_GRPC{Addr: "127.0.0.1:0", Timeout: durationpb.New(testTimeout)},
		},
		Ws: &conf.WS{
			Enabled:            true,
			Path:               "/ws",
			Addr:               "127.0.0.1:0",
			ProtocolVersion:    "auto",
			MaxConnections:     10,
			MaxMessageSize:     4096,
			IdleTimeout:        -1,
			AuthTimeoutSeconds: 3,
			DefaultAcceptAuth:  false,
		},
	}
	verifier := wsIntegrationVerifier(func(_ context.Context, token string) (*auth.Principal, error) {
		if token != "integration-token" {
			return nil, errors.New("invalid token")
		}
		return &auth.Principal{Subject: "integration-user"}, nil
	})

	wsSrv, err := server.NewWSServer(bc, logger, verifier)
	if err != nil {
		t.Fatalf("server.NewWSServer() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := wsSrv.Start(ctx); err != nil {
		t.Fatalf("WSServer.Start() error = %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), testTimeout)
		defer stopCancel()
		if err := wsSrv.Stop(stopCtx); err != nil {
			t.Errorf("WSServer.Stop() error = %v", err)
		}
	})

	httpSrv := server.NewHTTPServerWithStore(
		bc, svc, logger, noop.NewTracerProvider(),
		nil, nil, nil, nil, wsSrv,
	)
	endpoint, err := httpSrv.Endpoint()
	if err != nil {
		t.Fatalf("httpSrv.Endpoint() error = %v", err)
	}
	httpErr := make(chan error, 1)
	go func() { httpErr <- httpSrv.Start(context.Background()) }()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), testTimeout)
		defer stopCancel()
		if err := httpSrv.Stop(stopCtx); err != nil {
			t.Errorf("httpSrv.Stop() error = %v", err)
		}
		select {
		case err := <-httpErr:
			if err != nil {
				t.Errorf("httpSrv.Start() error = %v", err)
			}
		case <-time.After(testTimeout):
			t.Error("httpSrv did not stop")
		}
	})

	env := &testEnv{
		httpBaseURL: endpoint.String(),
		client:      &http.Client{Timeout: testTimeout},
		data:        d,
	}
	env.waitReady(t)

	// 同一真实 HTTP 服务上的 SQLite Todo API 仍然可用。
	var created v1.Todo
	status, body := env.doJSON(t, http.MethodPost, "/v1/todos/create", map[string]any{
		"title":   "ws-e2e",
		"content": "sqlite",
	}, &created)
	if status != http.StatusOK {
		t.Fatalf("create status = %d, body = %s", status, body)
	}
	if created.GetId() == "" || created.GetTitle() != "ws-e2e" {
		t.Fatalf("created todo id=%q title=%q", created.GetId(), created.GetTitle())
	}

	// 非升级 GET 命中 wsx 路由时返回 400。
	resp, err := env.client.Get(env.httpBaseURL + "/ws")
	if err != nil {
		t.Fatalf("GET /ws error = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-upgrade GET /ws status = %d, want 400", resp.StatusCode)
	}

	wsURL := "ws://" + strings.TrimPrefix(env.httpBaseURL, "http://") + "/ws"
	connectCtx, connectCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer connectCancel()

	client, err := wsconnect.NewWebSocketClientWithContext(connectCtx, &wsconnect.ClientConfig{
		ID:              3001,
		Name:            "integration-ws",
		ConnectUrl:      wsURL,
		HeartbeatTime:   time.Second,
		WriteTimeout:    time.Second,
		ConnectTimeout:  2 * time.Second,
		Logger:          logger,
		ProtocolVersion: "auto",
	}, nil)
	if err != nil {
		t.Fatalf("NewWebSocketClientWithContext() error = %v", err)
	}
	binaryCh := make(chan string, 4)
	eventCh := make(chan string, 4)
	client.SetOnBinaryMessage(func(_ uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		if message != nil {
			binaryCh <- string(*message)
		}
		return nil
	})
	client.On("echo", func(payload *[]byte) error {
		if payload != nil {
			eventCh <- string(*payload)
		}
		return nil
	})
	if err := client.Start(); err != nil {
		t.Fatalf("client.Start() error = %v", err)
	}
	defer func() { _ = client.Close() }()

	authPayload, err := json.Marshal(ws.ClientAuthMessage{
		ClientType: ws.PC_WEB,
		ID:         client.GetID(),
		Timestamp:  time.Now().Unix(),
		Token:      "integration-token",
	})
	if err != nil {
		t.Fatalf("marshal auth error = %v", err)
	}
	if err := client.SendAuthData(&authPayload); err != nil {
		t.Fatalf("SendAuthData() error = %v", err)
	}
	if err := client.SendData(ws.ClientMessageType(100), map[string]string{"hello": "integration"}); err != nil {
		t.Fatalf("SendData() error = %v", err)
	}
	select {
	case got := <-binaryCh:
		if !strings.Contains(got, "integration") {
			t.Fatalf("binary echo = %q, want payload containing integration", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("binary echo not received")
	}

	textPayload, err := json.Marshal(ws.EventMessage{EventName: "echo", Data: []byte("integration-text")})
	if err != nil {
		t.Fatalf("marshal event error = %v", err)
	}
	if err := client.SendText(&textPayload); err != nil {
		t.Fatalf("SendText() error = %v", err)
	}
	select {
	case got := <-eventCh:
		if got != "integration-text" {
			t.Fatalf("text echo = %q, want integration-text", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("text echo not received")
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() error = %v", err)
	}

	// 无效 token 的 AUTH 帧应被服务端拒绝并关闭连接。
	badClient, err := wsconnect.NewWebSocketClientWithContext(connectCtx, &wsconnect.ClientConfig{
		ID:             3002,
		Name:           "integration-ws-bad",
		ConnectUrl:     wsURL,
		HeartbeatTime:  time.Second,
		WriteTimeout:   time.Second,
		ConnectTimeout: 2 * time.Second,
		Logger:         logger,
	}, nil)
	if err != nil {
		t.Fatalf("NewWebSocketClientWithContext(bad) error = %v", err)
	}
	defer func() { _ = badClient.Close() }()
	closed := make(chan struct{}, 1)
	badClient.SetOnClose(func(int64, string) error {
		closed <- struct{}{}
		return nil
	})
	if err := badClient.Start(); err != nil {
		t.Fatalf("badClient.Start() error = %v", err)
	}
	badAuth, err := json.Marshal(ws.ClientAuthMessage{
		ClientType: ws.PC_WEB,
		ID:         badClient.GetID(),
		Timestamp:  time.Now().Unix(),
		Token:      "bad-token",
	})
	if err != nil {
		t.Fatalf("marshal bad auth error = %v", err)
	}
	if err := badClient.SendAuthData(&badAuth); err != nil {
		t.Fatalf("badClient.SendAuthData() error = %v", err)
	}
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("bad-token WebSocket connection was not closed")
	}
	if badClient.GetStatus() != ws.CLOSED || badClient.IsConnected() {
		t.Fatalf("bad client status = %v connected=%v, want closed", badClient.GetStatus(), badClient.IsConnected())
	}
}
