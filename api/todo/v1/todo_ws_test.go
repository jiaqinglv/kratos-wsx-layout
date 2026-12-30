package v1

import (
	"context"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type fakeWsServer struct{}

func (s *fakeWsServer) CreateTodo(context.Context, *CreateTodoRequest) (*Todo, error) {
	return &Todo{Id: "id", Title: "created"}, nil
}
func (s *fakeWsServer) DeleteTodo(context.Context, *DeleteTodoRequest) (*emptypb.Empty, error) {
	return &emptypb.Empty{}, nil
}
func (s *fakeWsServer) GetTodo(context.Context, *GetTodoRequest) (*Todo, error) {
	return &Todo{Id: "id", Title: "got"}, nil
}
func (s *fakeWsServer) ListTodos(context.Context, *ListTodosRequest) (*TodoSet, error) {
	return &TodoSet{Todos: []*Todo{{Id: "id"}}}, nil
}
func (s *fakeWsServer) UpdateTodo(context.Context, *UpdateTodoRequest) (*Todo, error) {
	return &Todo{Id: "id", Title: "updated"}, nil
}
func (s *fakeWsServer) SyncTodos(stream TodoService_SyncTodosServer) error {
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	return stream.Send(&TodoEvent{Action: "synced", Todo: &Todo{Title: req.GetAction()}})
}
func (s *fakeWsServer) WatchTodos(_ *WatchTodosRequest, stream TodoService_WatchTodosServer) error {
	return stream.Send(&TodoEvent{Action: "snapshot", Todo: &Todo{Id: "id"}})
}

type fakeRegistrar struct{ handlers map[uint32]WsBinaryHandler }

func (r *fakeRegistrar) RegisterWsBinary(messageType uint32, handler WsBinaryHandler) {
	if r.handlers == nil {
		r.handlers = make(map[uint32]WsBinaryHandler)
	}
	r.handlers[messageType] = handler
}

type fakeCaller struct{ messageType uint32 }

func (c *fakeCaller) Invoke(_ context.Context, messageType uint32, _ proto.Message, resp proto.Message) error {
	c.messageType = messageType
	if todo, ok := resp.(*Todo); ok {
		todo.Id = "id"
	}
	return nil
}

func TestRegisterTodoServiceWsServer(t *testing.T) {
	registrar := &fakeRegistrar{}
	RegisterTodoServiceWsServer(registrar, &fakeWsServer{})
	if len(registrar.handlers) != 7 {
		t.Fatalf("registered handlers = %d, want 7", len(registrar.handlers))
	}

	createPayload, err := protojson.Marshal(&CreateTodoRequest{Todo: &Todo{Title: "x"}})
	if err != nil {
		t.Fatalf("protojson.Marshal error = %v", err)
	}
	replies, err := registrar.handlers[OperationTodoServiceCreateTodoMessageType](context.Background(), createPayload)
	if err != nil || len(replies) != 1 {
		t.Fatalf("create handler replies = %v, err = %v", replies, err)
	}
	if replies[0].Binary {
		t.Fatal("protojson request returned binary flag")
	}

	watchPayload, err := protojson.Marshal(&WatchTodosRequest{PageSize: 10})
	if err != nil {
		t.Fatalf("protojson.Marshal error = %v", err)
	}
	watchReplies, err := registrar.handlers[OperationTodoServiceWatchTodosMessageType](context.Background(), watchPayload)
	if err != nil || len(watchReplies) != 1 || watchReplies[0].Message.(*TodoEvent).GetAction() != "snapshot" {
		t.Fatalf("watch handler replies = %v, err = %v", watchReplies, err)
	}
	syncPayload, err := protojson.Marshal(&SyncTodoRequest{Action: "create", Todo: &Todo{Title: "x"}})
	if err != nil {
		t.Fatalf("protojson.Marshal error = %v", err)
	}
	syncReplies, err := registrar.handlers[OperationTodoServiceSyncTodosMessageType](context.Background(), syncPayload)
	if err != nil || len(syncReplies) != 1 || syncReplies[0].Message.(*TodoEvent).GetAction() != "synced" {
		t.Fatalf("sync handler replies = %v, err = %v", syncReplies, err)
	}
}

func TestTodoServiceWsClient(t *testing.T) {
	caller := &fakeCaller{}
	client := NewTodoServiceWsClient(caller)
	ctx := context.Background()
	if todo, err := client.CreateTodo(ctx, &CreateTodoRequest{}); err != nil || todo.GetId() != "id" || caller.messageType != OperationTodoServiceCreateTodoMessageType {
		t.Fatalf("CreateTodo() = %+v, type=%d, err=%v", todo, caller.messageType, err)
	}
	if _, err := client.DeleteTodo(ctx, &DeleteTodoRequest{}); err != nil || caller.messageType != OperationTodoServiceDeleteTodoMessageType {
		t.Fatalf("DeleteTodo() type=%d err=%v", caller.messageType, err)
	}
	if _, err := client.GetTodo(ctx, &GetTodoRequest{}); err != nil || caller.messageType != OperationTodoServiceGetTodoMessageType {
		t.Fatalf("GetTodo() type=%d err=%v", caller.messageType, err)
	}
	if _, err := client.ListTodos(ctx, &ListTodosRequest{}); err != nil || caller.messageType != OperationTodoServiceListTodosMessageType {
		t.Fatalf("ListTodos() type=%d err=%v", caller.messageType, err)
	}
	if _, err := client.UpdateTodo(ctx, &UpdateTodoRequest{}); err != nil || caller.messageType != OperationTodoServiceUpdateTodoMessageType {
		t.Fatalf("UpdateTodo() type=%d err=%v", caller.messageType, err)
	}
}
