package server

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/biz/mocks"
	"kratos-wsx-layout/internal/service"

	"github.com/google/uuid"
	ws "github.com/jiaqinglv/wsx"
	"go.uber.org/mock/gomock"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestRegisterWsBiaryWithoutService(t *testing.T) {
	handler := registerWsBiary(nil, "auto")
	if err := handler(100, &ws.Client{}, nil); err != nil {
		t.Fatalf("registerWsBiary(nil)(nil) error = %v", err)
	}
	payload := []byte("echo")
	if err := handler(100, &ws.Client{}, &payload); err == nil {
		t.Fatal("registerWsBiary(nil)(payload) error = nil")
	}
}

func TestRegisterWsBiaryTransport(t *testing.T) {
	client := &ws.Client{}
	handler := registerWsBiary(service.NewTodoService(biz.NewTodoUsecase(nil)), "auto")
	if err := handler(100, client, nil); err != nil {
		t.Fatalf("handler(nil) error = %v", err)
	}
	payload := []byte("echo")
	if err := handler(100, client, &payload); err == nil {
		t.Fatal("handler(unknown) error = nil")
	}
	bad := []byte("not-a-message")
	if err := handler(v1.OperationTodoServiceCreateTodoMessageType, client, &bad); err == nil {
		t.Fatal("handler(malformed) error = nil")
	}
}

func TestSendWSBinaryReplyErrors(t *testing.T) {
	client := &ws.Client{}
	invalid := &v1.Todo{Title: string([]byte{0xff})}
	reply := v1.WsBinaryReply{Message: invalid, Binary: false}
	if err := sendWSBinaryReply(client, 10, reply, "auto"); err == nil {
		t.Fatal("sendWSBinaryReply(protojson marshal error) = nil")
	}
	reply = v1.WsBinaryReply{Message: &v1.Todo{Title: "ok"}, Binary: false}
	if err := sendWSBinaryReply(client, 10, reply, "auto"); err == nil {
		t.Fatal("sendWSBinaryReply(json send error) = nil")
	}
	reply = v1.WsBinaryReply{Message: invalid, Binary: true}
	if err := sendWSBinaryReply(client, 10, reply, "auto"); err == nil {
		t.Fatal("sendWSBinaryReply(proto marshal error) = nil")
	}
	reply = v1.WsBinaryReply{Message: &v1.Todo{Title: "ok"}, Binary: true}
	if err := sendWSBinaryReply(client, 10, reply, "auto"); err == nil {
		t.Fatal("sendWSBinaryReply(binary send error) = nil")
	}
	if frame := encodeWSBinaryFrame("auto", 10, []byte("p")); len(frame) != 9 || frame[0] != 0x57 {
		t.Fatalf("v2 frame = %v", frame)
	}
	if frame := encodeWSBinaryFrame("v1", 10, []byte("p")); len(frame) != 5 {
		t.Fatalf("v1 frame = %v", frame)
	}
	if err := sendWSBinaryError(client, biz.ErrTodoInvalidArgument); err == nil {
		t.Fatal("sendWSBinaryError error = nil")
	}
}

func TestWSServerWithTodoBinaryMessage(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	id := uuid.MustParse("0190f5f0-0000-7000-8000-000000000044")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ctrl := gomock.NewController(t)
	repo := mocks.NewMockTodoRepo(ctrl)
	repo.EXPECT().CreateTodo(gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, in *biz.Todo) (*biz.Todo, error) {
			created := *in
			created.ID = id
			created.Status = biz.TodoStatusActive
			created.CreatedAt = now
			created.UpdatedAt = now
			return &created, nil
		},
	)
	svc := service.NewTodoService(biz.NewTodoUsecase(repo))
	space, err := service.NewLobbyWSSpace()
	if err != nil {
		t.Fatalf("NewLobbyWSSpace() error = %v", err)
	}
	bc := wsEdgeBootstrap("/ws", true)
	wsSrv, err := NewWSServerWithStore(bc, logger, nil, svc, space)
	if err != nil {
		t.Fatalf("NewWSServerWithStore() error = %v", err)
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
	baseURL := startHTTPForWSTest(t, bc, logger, wsSrv)
	ctx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelDial()
	client := dialWSForTest(t, ctx, baseURL, "/ws", "ws-binary-todo", nil, logger)
	defer func() { _ = client.Close() }()
	if err := client.Start(); err != nil {
		t.Fatalf("client.Start() error = %v", err)
	}
	if err := client.SendAuthData(wsAuthPayloadForTest(t, "demo-token")); err != nil {
		t.Fatalf("SendAuthData() error = %v", err)
	}
	apiClient := v1.NewTodoServiceWsClientWithConnect(client)
	callCtx, cancelCall := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelCall()
	reply, err := apiClient.CreateTodo(callCtx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "binary todo"}})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if reply.GetId() != id.String() || reply.GetTitle() != "binary todo" {
		t.Fatalf("binary todo reply = %+v", reply)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("client.Close() error = %v", err)
	}
}

func TestRegisterWsBiarySendError(t *testing.T) {
	ctrl := gomock.NewController(t)
	repo := mocks.NewMockTodoRepo(ctrl)
	repo.EXPECT().CreateTodo(gomock.Any(), gomock.Any()).Return(&biz.Todo{
		ID: uuid.New(), Title: "x", Status: biz.TodoStatusActive,
	}, nil)
	todoSvc := service.NewTodoService(biz.NewTodoUsecase(repo))
	handler := registerWsBiary(todoSvc, "auto")
	payload, err := protojson.Marshal(&v1.CreateTodoRequest{Todo: &v1.Todo{Title: "x"}})
	if err != nil {
		t.Fatalf("protojson.Marshal error = %v", err)
	}
	if err := handler(v1.OperationTodoServiceCreateTodoMessageType, &ws.Client{}, &payload); err == nil {
		t.Fatal("handler(send error) error = nil")
	}
}
