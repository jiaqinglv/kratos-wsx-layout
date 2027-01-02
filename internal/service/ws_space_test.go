package service

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ws "github.com/jiaqinglv/wsx"
	wsconnect "github.com/jiaqinglv/wsx/connect"
)

type testWSSpaceAuth bool

func (a testWSSpaceAuth) Auth(*ws.Client) bool {
	return bool(a)
}

func TestWSSpaceUnit(t *testing.T) {
	if _, err := NewWSSpace("", AuthenticatedWSSpaceAuth{}); err == nil {
		t.Fatal("NewWSSpace(empty) error = nil")
	}
	if _, err := NewWSSpace(WSSpaceLobbyName, nil); err == nil {
		t.Fatal("NewWSSpace(nil auth) error = nil")
	}
	if (AuthenticatedWSSpaceAuth{}).Auth(&ws.Client{}) {
		t.Fatal("AuthenticatedWSSpaceAuth unauthenticated client = true")
	}
	other, err := NewWSSpace("other", testWSSpaceAuth(true))
	if err != nil {
		t.Fatalf("NewWSSpace(custom auth) error = %v", err)
	}
	if other.Name() != "other" {
		t.Fatalf("other Name() = %q, want other", other.Name())
	}
	space, err := NewLobbyWSSpace()
	if err != nil {
		t.Fatalf("NewLobbyWSSpace() error = %v", err)
	}
	if space.Name() != WSSpaceLobbyName {
		t.Fatalf("Name() = %q, want %q", space.Name(), WSSpaceLobbyName)
	}
	if space.MemberCount() != 0 {
		t.Fatalf("MemberCount() = %d, want 0", space.MemberCount())
	}
	if err := space.Register(nil); err == nil {
		t.Fatal("Register(nil server) error = nil")
	}
	if err := space.Join(&ws.Client{}); err == nil {
		t.Fatal("Join(closed client) error = nil")
	}
	if err := space.Broadcast(nil, WSSpaceBroadcastMessageType, []byte("x")); err == nil {
		t.Fatal("Broadcast(nil client) error = nil")
	}
	if err := space.Broadcast(&ws.Client{}, WSSpaceBroadcastMessageType, []byte("x")); err == nil {
		t.Fatal("Broadcast(non-member) error = nil")
	}

	called := false
	next := func(uint32, *ws.Client, *[]byte) error {
		called = true
		return nil
	}
	handler := space.WrapBinary(next)
	if err := handler(100, &ws.Client{}, nil); err != nil {
		t.Fatalf("handler(nil message) error = %v", err)
	}
	payload := []byte("x")
	if err := handler(100, &ws.Client{}, &payload); err != nil {
		t.Fatalf("handler(next) error = %v", err)
	}
	if !called {
		t.Fatal("next handler not called")
	}
	if err := handler(WSSpaceBroadcastMessageType, &ws.Client{}, &payload); err == nil {
		t.Fatal("handler(space broadcast non-member) error = nil")
	}
}

func TestWSSpaceJoinAndBroadcast(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	space, err := NewLobbyWSSpace()
	if err != nil {
		t.Fatalf("NewLobbyWSSpace() error = %v", err)
	}
	srv, err := ws.NewServer(context.Background(), &ws.WSConfig{
		Addr:               "127.0.0.1:0",
		ProtocolVersion:    "auto",
		MaxConnections:     10,
		MaxMessageSize:     4096,
		IdleTimeout:        -1,
		AuthTimeoutSeconds: 2,
	}, logger, func(s *ws.Server) {
		s.OnAuth = func(c *ws.Client, _ *[]byte) error {
			c.SetAuth(true)
			return space.Join(c)
		}
		s.SetOnBinaryMessage(space.WrapBinary(func(uint32, *ws.Client, *[]byte) error {
			return nil
		}))
	}, nil)
	if err != nil {
		t.Fatalf("ws.NewServer() error = %v", err)
	}
	if err := space.Register(srv); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	if err := srv.StartHandlerOnly(context.Background()); err != nil {
		t.Fatalf("StartHandlerOnly() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Stop(ctx); err != nil {
			t.Errorf("Stop() error = %v", err)
		}
	})

	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)
	wsURL := "ws" + strings.TrimPrefix(httpSrv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	dial := func(name string) *wsconnect.ClientConnect {
		t.Helper()
		client, err := wsconnect.NewWebSocketClientWithContext(ctx, &wsconnect.ClientConfig{
			ID:             1001,
			Name:           name,
			ConnectUrl:     wsURL,
			HeartbeatTime:  time.Second,
			WriteTimeout:   time.Second,
			ConnectTimeout: time.Second,
			Logger:         logger,
		}, nil)
		if err != nil {
			t.Fatalf("NewWebSocketClientWithContext() error = %v", err)
		}
		return client
	}
	clientA := dial("ws-space-a")
	defer func() { _ = clientA.Close() }()
	clientB := dial("ws-space-b")
	defer func() { _ = clientB.Close() }()

	received := make(chan string, 1)
	clientB.SetOnBinaryMessage(func(messageType uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		if messageType == WSSpaceBroadcastMessageType && message != nil {
			received <- string(*message)
		}
		return nil
	})
	authPayload, err := json.Marshal(ws.ClientAuthMessage{
		ClientType: ws.PC_WEB,
		ID:         1001,
		Timestamp:  time.Now().Unix(),
		Token:      "demo-token",
	})
	if err != nil {
		t.Fatalf("marshal auth error = %v", err)
	}
	for _, client := range []*wsconnect.ClientConnect{clientA, clientB} {
		if err := client.Start(); err != nil {
			t.Fatalf("client.Start() error = %v", err)
		}
		if err := client.SendAuthData(&authPayload); err != nil {
			t.Fatalf("SendAuthData() error = %v", err)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for space.MemberCount() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("space members = %d, want 2", space.MemberCount())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := clientA.SendData(ws.ClientMessageType(WSSpaceBroadcastMessageType), map[string]string{"hello": "space"}); err != nil {
		t.Fatalf("SendData(space broadcast) error = %v", err)
	}
	select {
	case got := <-received:
		if !strings.Contains(got, "hello") || !strings.Contains(got, "space") {
			t.Fatalf("space broadcast payload = %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("space broadcast not received by peer")
	}
}
