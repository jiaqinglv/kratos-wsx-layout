//go:build integration

package integration

import (
	"context"
	"io"
	"testing"

	v1 "kratos-wsx-layout/api/todo/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	grpcmetadata "google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func newTodoClient(t *testing.T, env *testEnv) v1.TodoServiceClient {
	t.Helper()
	conn, err := grpc.NewClient(
		env.grpcAddr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.WaitForReady(true)),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient() error = %v", err)
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Errorf("grpc conn Close() error = %v", err)
		}
	})
	return v1.NewTodoServiceClient(conn)
}

func TestGRPCTodoLifecycle(t *testing.T) {
	env := newTestEnv(t)
	client := newTodoClient(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	created, err := client.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{Title: "integration", Content: "grpc"},
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if created.GetId() == "" || created.GetTitle() != "integration" {
		t.Fatalf("CreateTodo() = %+v", created)
	}

	got, err := client.GetTodo(ctx, &v1.GetTodoRequest{Id: created.GetId()})
	if err != nil {
		t.Fatalf("GetTodo() error = %v", err)
	}
	if got.GetId() != created.GetId() || got.GetContent() != "grpc" {
		t.Fatalf("GetTodo() = %+v", got)
	}

	updated, err := client.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: created.GetId(), Title: "updated", Content: "grpc"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo() error = %v", err)
	}
	if updated.GetTitle() != "updated" {
		t.Fatalf("UpdateTodo() title = %q, want updated", updated.GetTitle())
	}

	set, err := client.ListTodos(ctx, &v1.ListTodosRequest{PageSize: 10})
	if err != nil {
		t.Fatalf("ListTodos() error = %v", err)
	}
	if len(set.GetTodos()) != 1 || set.GetTodos()[0].GetTitle() != "updated" {
		t.Fatalf("ListTodos() = %+v", set.GetTodos())
	}

	if _, err := client.DeleteTodo(ctx, &v1.DeleteTodoRequest{Id: created.GetId()}); err != nil {
		t.Fatalf("DeleteTodo() error = %v", err)
	}
	_, err = client.GetTodo(ctx, &v1.GetTodoRequest{Id: created.GetId()})
	requireGRPCErrorReason(t, err, codes.NotFound, "TODO_NOT_FOUND")

	_, err = client.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: " "}})
	requireGRPCErrorReason(t, err, codes.InvalidArgument, "TODO_INVALID_ARGUMENT")
}

func requireGRPCErrorReason(t *testing.T, err error, wantCode codes.Code, wantReason string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected gRPC error %v/%s, got nil", wantCode, wantReason)
	}
	st, ok := status.FromError(err)
	if !ok {
		t.Fatalf("status.FromError(%v) not ok", err)
	}
	if st.Code() != wantCode {
		t.Fatalf("gRPC code = %v, want %v (err = %v)", st.Code(), wantCode, err)
	}
	for _, detail := range st.Details() {
		if info, ok := detail.(*errdetails.ErrorInfo); ok && info.GetReason() == wantReason {
			return
		}
	}
	t.Fatalf("gRPC error reasons = %v, want %q", st.Details(), wantReason)
}

func TestGRPCListFilterOrderPaginationAndZeroMaskUpdate(t *testing.T) {
	env := newTestEnv(t)
	client := newTodoClient(t, env)
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()

	for _, title := range []string{"alpha", "bravo", "charlie"} {
		if _, err := client.CreateTodo(ctx, &v1.CreateTodoRequest{
			Todo: &v1.Todo{Title: title, Content: "content " + title, Completed: true},
		}); err != nil {
			t.Fatalf("CreateTodo(%s) error = %v", title, err)
		}
	}

	first, err := client.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize: 1,
		Filter:   `title >= "bravo"`,
		OrderBy:  "title desc",
	})
	if err != nil {
		t.Fatalf("ListTodos(first) error = %v", err)
	}
	if len(first.GetTodos()) != 1 || first.GetTodos()[0].GetTitle() != "charlie" {
		t.Fatalf("first page todos = %+v", first.GetTodos())
	}
	if first.GetNextPageToken() == "" {
		t.Fatal("first page missing next_page_token")
	}
	second, err := client.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize:  1,
		Filter:    `title >= "bravo"`,
		OrderBy:   "title desc",
		PageToken: first.GetNextPageToken(),
	})
	if err != nil {
		t.Fatalf("ListTodos(second) error = %v", err)
	}
	if len(second.GetTodos()) != 1 || second.GetTodos()[0].GetTitle() != "bravo" || second.GetNextPageToken() != "" {
		t.Fatalf("second page = %+v", second)
	}
	capped, err := client.ListTodos(ctx, &v1.ListTodosRequest{PageSize: 5000})
	if err != nil || len(capped.GetTodos()) != 3 {
		t.Fatalf("capped ListTodos() len=%d err=%v", len(capped.GetTodos()), err)
	}

	target := first.GetTodos()[0]
	updated, err := client.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo: &v1.Todo{
			Id:        target.GetId(),
			Title:     "must-not-apply",
			Content:   "",
			Completed: false,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content", "completed"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo(zero mask) error = %v", err)
	}
	if updated.GetTitle() != "charlie" || updated.GetContent() != "" || updated.GetCompleted() {
		t.Fatalf("UpdateTodo(zero mask) = %+v, want title preserved and zero values applied", updated)
	}

	_, err = client.ListTodos(ctx, &v1.ListTodosRequest{Filter: "title =="})
	requireGRPCErrorReason(t, err, codes.InvalidArgument, "TODO_INVALID_ARGUMENT")
}

func TestGRPCLocalizedErrorMessage(t *testing.T) {
	env := newTestEnv(t)
	client := newTodoClient(t, env)
	ctx := grpcmetadata.NewOutgoingContext(testContext(t), grpcmetadata.Pairs("x-language", "zh-CN"))
	_, err := client.GetTodo(ctx, &v1.GetTodoRequest{Id: "00000000-0000-0000-0000-000000000001"})
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.NotFound {
		t.Fatalf("GetTodo() error = %v", err)
	}
	if st.Message() != "Todo 不存在" {
		t.Fatalf("localized message = %q", st.Message())
	}
	requireGRPCErrorReason(t, err, codes.NotFound, "TODO_NOT_FOUND")
}

func TestGRPCWatchAndSyncStreams(t *testing.T) {
	env := newTestEnv(t)
	client := newTodoClient(t, env)
	ctx := testContext(t)

	if _, err := client.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{Title: "alpha", Content: "a", Completed: false},
	}); err != nil {
		t.Fatalf("CreateTodo(alpha) error = %v", err)
	}
	if _, err := client.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{Title: "bravo", Content: "b", Completed: true},
	}); err != nil {
		t.Fatalf("CreateTodo(bravo) error = %v", err)
	}

	// WatchTodos 返回匹配过滤与排序的一页快照后结束流。
	watch, err := client.WatchTodos(ctx, &v1.WatchTodosRequest{
		PageSize: 1,
		Filter:   `title >= "alpha" AND completed`,
		OrderBy:  "title desc",
	})
	if err != nil {
		t.Fatalf("WatchTodos() error = %v", err)
	}
	var watchEvents []*v1.TodoEvent
	for {
		event, err := watch.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("WatchTodos Recv() error = %v", err)
		}
		watchEvents = append(watchEvents, event)
	}
	if len(watchEvents) != 1 || watchEvents[0].GetAction() != "snapshot" || watchEvents[0].GetTodo().GetTitle() != "bravo" {
		t.Fatalf("WatchTodos events = %+v, want single bravo snapshot", watchEvents)
	}

	// 非法过滤表达式在 WatchTodos 上同样映射为 INVALID_ARGUMENT。
	badWatch, err := client.WatchTodos(ctx, &v1.WatchTodosRequest{Filter: "title =="})
	if err == nil {
		_, err = badWatch.Recv()
	}
	requireGRPCErrorReason(t, err, codes.InvalidArgument, "TODO_INVALID_ARGUMENT")

	// SyncTodos 基础 create/update(零值 mask)/delete 与非法 action。
	stream, err := client.SyncTodos(ctx)
	if err != nil {
		t.Fatalf("SyncTodos() error = %v", err)
	}

	if err := stream.Send(&v1.SyncTodoRequest{
		Action: "create",
		Todo:   &v1.Todo{Title: "stream-create", Content: "old", Completed: true},
	}); err != nil {
		t.Fatalf("SyncTodos.Send(create) error = %v", err)
	}
	createdEvent, err := stream.Recv()
	if err != nil {
		t.Fatalf("SyncTodos.Recv(create) error = %v", err)
	}
	if createdEvent.GetAction() != "created" || createdEvent.GetTodo().GetTitle() != "stream-create" {
		t.Fatalf("SyncTodos create event = %+v", createdEvent)
	}
	createdID := createdEvent.GetTodo().GetId()

	if err := stream.Send(&v1.SyncTodoRequest{
		Action: "update",
		Todo: &v1.Todo{
			Id:        createdID,
			Title:     "must-not-apply",
			Content:   "",
			Completed: false,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content", "completed"}},
	}); err != nil {
		t.Fatalf("SyncTodos.Send(update) error = %v", err)
	}
	updatedEvent, err := stream.Recv()
	if err != nil {
		t.Fatalf("SyncTodos.Recv(update) error = %v", err)
	}
	if updatedEvent.GetAction() != "updated" ||
		updatedEvent.GetTodo().GetTitle() != "stream-create" ||
		updatedEvent.GetTodo().GetContent() != "" ||
		updatedEvent.GetTodo().GetCompleted() {
		t.Fatalf("SyncTodos update event = %+v, want zero values applied and title preserved", updatedEvent)
	}

	if err := stream.Send(&v1.SyncTodoRequest{Action: "delete", Id: createdID}); err != nil {
		t.Fatalf("SyncTodos.Send(delete) error = %v", err)
	}
	deletedEvent, err := stream.Recv()
	if err != nil {
		t.Fatalf("SyncTodos.Recv(delete) error = %v", err)
	}
	if deletedEvent.GetAction() != "deleted" ||
		deletedEvent.GetTodo().GetId() != createdID ||
		deletedEvent.GetTodo().GetStatus() != v1.TodoStatus_TODO_STATUS_DELETED {
		t.Fatalf("SyncTodos delete event = %+v", deletedEvent)
	}
	_, err = client.GetTodo(ctx, &v1.GetTodoRequest{Id: createdID})
	requireGRPCErrorReason(t, err, codes.NotFound, "TODO_NOT_FOUND")

	if err := stream.Send(&v1.SyncTodoRequest{Action: "invalid"}); err != nil {
		t.Fatalf("SyncTodos.Send(invalid) error = %v", err)
	}
	_, err = stream.Recv()
	requireGRPCErrorReason(t, err, codes.InvalidArgument, "TODO_INVALID_ARGUMENT")
	if err := stream.CloseSend(); err != nil {
		t.Errorf("SyncTodos.CloseSend() error = %v", err)
	}
}
