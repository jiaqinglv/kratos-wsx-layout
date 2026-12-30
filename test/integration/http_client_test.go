//go:build integration

package integration

import (
	"io"
	"testing"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/pkg/response"
	kerrors "github.com/go-kratos/kratos/v3/errors"
	kratoshttp "github.com/go-kratos/kratos/v3/transport/http"
	"github.com/google/uuid"
)

func TestGeneratedHTTPClientWithEnvelope(t *testing.T) {
	env := newTestEnv(t)
	ctx := testContext(t)
	client, err := kratoshttp.NewClient(ctx,
		kratoshttp.WithEndpoint(env.httpBaseURL),
		kratoshttp.WithResponseDecoder(response.DecodeResponse),
		kratoshttp.WithErrorDecoder(response.DecodeError),
	)
	if err != nil {
		t.Fatalf("kratoshttp.NewClient() error = %v", err)
	}
	todoClient := v1.NewTodoServiceHTTPClient(client)

	created, err := todoClient.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{Title: "generated-client"},
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if created.GetId() == "" || created.GetTitle() != "generated-client" {
		t.Fatalf("created = %+v", created)
	}
	got, err := todoClient.GetTodo(ctx, &v1.GetTodoRequest{Id: created.GetId()})
	if err != nil || got.GetId() != created.GetId() {
		t.Fatalf("GetTodo() = %+v, %v", got, err)
	}
	set, err := todoClient.ListTodos(ctx, &v1.ListTodosRequest{})
	if err != nil || len(set.GetTodos()) != 1 {
		t.Fatalf("ListTodos() = %+v, %v", set, err)
	}
	if _, err := todoClient.DeleteTodo(ctx, &v1.DeleteTodoRequest{Id: created.GetId()}); err != nil {
		t.Fatalf("DeleteTodo() error = %v", err)
	}
	_, err = todoClient.GetTodo(ctx, &v1.GetTodoRequest{Id: uuid.NewString()})
	if !kerrors.IsNotFound(err) || kerrors.Reason(err) != "TODO_NOT_FOUND" {
		t.Fatalf("GetTodo(missing) error = %v", err)
	}
}

func TestGeneratedHTTPStreamingClients(t *testing.T) {
	env := newTestEnv(t)
	ctx := testContext(t)
	client, err := kratoshttp.NewClient(ctx,
		kratoshttp.WithEndpoint(env.httpBaseURL),
		kratoshttp.WithResponseDecoder(response.DecodeResponse),
		kratoshttp.WithErrorDecoder(response.DecodeError),
	)
	if err != nil {
		t.Fatalf("kratoshttp.NewClient() error = %v", err)
	}
	todoClient := v1.NewTodoServiceHTTPClient(client)

	if _, err := todoClient.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "stream-source"}}); err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}

	// SSE WatchTodos returns a snapshot page and then closes the stream; it must
	// be reachable (not shadowed by GET /v1/todos/{id}).
	watch, err := todoClient.WatchTodos(ctx, &v1.WatchTodosRequest{PageSize: 10})
	if err != nil {
		t.Fatalf("WatchTodos() error = %v", err)
	}
	var watchEvents []*v1.TodoEvent
	for {
		event, err := watch.Recv()
		if err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("WatchTodos Recv() error = %v", err)
		}
		watchEvents = append(watchEvents, event)
	}
	if len(watchEvents) == 0 {
		t.Fatal("WatchTodos() returned no snapshot events")
	}
	for _, event := range watchEvents {
		if event.GetAction() != "snapshot" {
			t.Fatalf("WatchTodos event action = %q, want snapshot", event.GetAction())
		}
	}
	if watchEvents[0].GetTodo().GetTitle() != "stream-source" {
		t.Fatalf("WatchTodos first snapshot = %+v", watchEvents[0])
	}

	// WebSocket SyncTodos is exposed as a GET upgrade route and must be
	// reachable with the generated WebSocket client.
	stream, err := todoClient.SyncTodos(ctx)
	if err != nil {
		t.Fatalf("SyncTodos() error = %v", err)
	}
	if err := stream.Send(&v1.SyncTodoRequest{
		Action: "create",
		Todo:   &v1.Todo{Title: "stream-created"},
	}); err != nil {
		t.Fatalf("SyncTodos.Send() error = %v", err)
	}
	event, err := stream.Recv()
	if err != nil {
		t.Fatalf("SyncTodos.Recv() error = %v", err)
	}
	if event.GetAction() != "created" || event.GetTodo().GetTitle() != "stream-created" {
		t.Fatalf("SyncTodos event = %+v", event)
	}
	if err := stream.CloseSend(); err != nil {
		t.Errorf("SyncTodos.CloseSend() error = %v", err)
	}
}
