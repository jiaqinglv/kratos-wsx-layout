package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	ws "github.com/jiaqinglv/wsx"
	wsconnect "github.com/jiaqinglv/wsx/connect"
	"kratos-wsx-layout/internal/conf"
	"kratos-wsx-layout/internal/service"
)

func TestNewWSServerWithSpaceErrors(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := wsEdgeBootstrap("/ws", true)
	if _, err := newWSServerWithOptions(bc, logger, nil, nil, nil, wsServerOptions{
		newSpace: func() (*service.WSSpace, error) {
			return nil, errors.New("space failed")
		},
	}); err == nil {
		t.Fatal("newWSServerWithOptions(create space error) = nil")
	}
	if _, err := newWSServerWithOptions(bc, logger, nil, nil, nil, wsServerOptions{
		newSpace: func() (*service.WSSpace, error) {
			return &service.WSSpace{}, nil
		},
	}); err == nil {
		t.Fatal("newWSServerWithOptions(register space error) = nil")
	}
}

func TestWSServerSpaceJoinError(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	wsSrv, err := NewWSServer(&conf.Bootstrap{Ws: &conf.WS{Enabled: true, DefaultAcceptAuth: true, IdleTimeout: -1}}, logger, nil)
	if err != nil {
		t.Fatalf("NewWSServer() error = %v", err)
	}
	if err := wsSrv.server.OnAuth(&ws.Client{}, nil); err == nil {
		t.Fatal("OnAuth(closed client) error = nil, want join error")
	}
}

func TestWSServerSpaceBroadcast(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	bc := wsEdgeBootstrap("/ws", true)
	wsSrv := startWSForHTTPTest(t, bc, logger, nil)
	baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	clientA := dialWSForTest(t, ctx, baseURL, "/ws", "ws-space-a", nil, logger)
	defer func() { _ = clientA.Close() }()
	clientB := dialWSForTest(t, ctx, baseURL, "/ws", "ws-space-b", nil, logger)
	defer func() { _ = clientB.Close() }()

	received := make(chan string, 1)
	clientB.SetOnBinaryMessage(func(messageType uint32, _ *wsconnect.ClientConnect, message *[]byte) error {
		if messageType == service.WSSpaceBroadcastMessageType && message != nil {
			received <- string(*message)
		}
		return nil
	})
	for _, client := range []*wsconnect.ClientConnect{clientA, clientB} {
		if err := client.Start(); err != nil {
			t.Fatalf("client.Start() error = %v", err)
		}
		if err := client.SendAuthData(wsAuthPayloadForTest(t, "demo-token")); err != nil {
			t.Fatalf("SendAuthData() error = %v", err)
		}
	}

	deadline := time.Now().Add(2 * time.Second)
	for wsSrv.space.MemberCount() != 2 {
		if time.Now().After(deadline) {
			t.Fatalf("space members = %d, want 2", wsSrv.space.MemberCount())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if err := clientA.SendData(ws.ClientMessageType(service.WSSpaceBroadcastMessageType), map[string]string{"hello": "space"}); err != nil {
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
