package service

import (
	"context"
	"errors"
	"io"
	"testing"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/biz"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/google/uuid"
	"go.einride.tech/aip/filtering"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

type failingRepo struct {
	find      *biz.Todo
	listErr   error
	findErr   error
	createErr error
	updateErr error
	deleteErr error
}

func (r *failingRepo) FindByID(context.Context, uuid.UUID) (*biz.Todo, error) {
	if r.findErr != nil {
		return nil, r.findErr
	}
	if r.find != nil {
		return r.find, nil
	}
	return nil, biz.ErrTodoNotFound
}
func (r *failingRepo) ListTodos(context.Context, ...biz.ListOption) ([]*biz.Todo, error) {
	return nil, r.listErr
}
func (r *failingRepo) CreateTodo(context.Context, *biz.Todo) (*biz.Todo, error) {
	return nil, r.createErr
}
func (r *failingRepo) UpdateTodo(context.Context, uuid.UUID, biz.TodoPatch) (*biz.Todo, error) {
	if r.updateErr != nil {
		return nil, r.updateErr
	}
	return nil, biz.ErrTodoNotFound
}
func (r *failingRepo) DeleteTodo(context.Context, uuid.UUID) error { return r.deleteErr }

func TestServiceRepositoryErrors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("repo boom")
	id := uuid.NewString()
	svc := NewTodoService(biz.NewTodoUsecase(&failingRepo{
		find:      &biz.Todo{ID: uuid.MustParse(id), Title: "x"},
		listErr:   boom,
		findErr:   boom,
		createErr: boom,
		updateErr: boom,
		deleteErr: boom,
	}))
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{}); !errors.Is(err, boom) {
		t.Fatalf("ListTodos(repo error) = %v", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: id, Title: "y"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !errors.Is(err, boom) {
		t.Fatalf("UpdateTodo(repo error) = %v", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: id, Title: "y"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"*", "title"}},
	}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(multi wildcard) = %v", err)
	}
	if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "x"}}); !errors.Is(err, boom) {
		t.Fatalf("CreateTodo(repo error) = %v", err)
	}
	// GetTodo not found path in UpdateTodo
	notFoundSvc := NewTodoService(biz.NewTodoUsecase(&failingRepo{}))
	if _, err := notFoundSvc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: id, Title: "y"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("UpdateTodo(not found) = %v", err)
	}
	// UpdateTodo repo error when current exists
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: id, Title: "z"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !errors.Is(err, boom) {
		t.Fatalf("UpdateTodo(repo update error) = %v", err)
	}
}

func TestListAndWatchValidationBranches(t *testing.T) {
	ctx := context.Background()
	failing := NewTodoService(biz.NewTodoUsecase(&failingRepo{listErr: errors.New("list fail")}))
	inputs := []*v1.ListTodosRequest{
		{OrderBy: "title sideways"},
		{Filter: `unknown:"x"`},
		{PageToken: "bad-token"},
	}
	for _, req := range inputs {
		if _, err := failing.ListTodos(ctx, req); !kratoserrors.IsBadRequest(err) {
			t.Fatalf("ListTodos(%+v) = %v, want bad request", req, err)
		}
	}
	if _, err := failing.ListTodos(ctx, &v1.ListTodosRequest{}); err == nil {
		t.Fatal("ListTodos(repo error) error = nil")
	}

	watchInputs := []*v1.WatchTodosRequest{
		{Filter: `unknown:"x"`},
		{PageToken: "bad-token"},
		{OrderBy: "title sideways"},
		{OrderBy: "content"},
	}
	for _, req := range watchInputs {
		stream := &watchTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}}
		if err := failing.WatchTodos(req, stream); !kratoserrors.IsBadRequest(err) {
			t.Fatalf("WatchTodos(%+v) = %v, want bad request", req, err)
		}
	}
	stream := &watchTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}}
	if err := failing.WatchTodos(&v1.WatchTodosRequest{}, stream); err == nil {
		t.Fatal("WatchTodos(repo error) error = nil")
	}
}

type recvErrSyncStream struct {
	fakeServerStream
	err error
}

func (s *recvErrSyncStream) Recv() (*v1.SyncTodoRequest, error) { return nil, s.err }
func (s *recvErrSyncStream) Send(*v1.TodoEvent) error           { return nil }

func TestSyncTodosErrorBranches(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()

	// Recv non-EOF error
	recvErr := errors.New("recv failed")
	if err := svc.SyncTodos(&recvErrSyncStream{fakeServerStream: fakeServerStream{ctx: ctx}, err: recvErr}); !errors.Is(err, recvErr) {
		t.Fatalf("SyncTodos(recv error) = %v", err)
	}
	// Recv EOF returns nil
	eofStream := &syncTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}, requests: nil}
	if err := svc.SyncTodos(eofStream); err != nil {
		t.Fatalf("SyncTodos(EOF) = %v", err)
	}

	// create error
	stream := &syncTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}, requests: []*v1.SyncTodoRequest{
		{Action: "create", Todo: &v1.Todo{}},
	}}
	if err := svc.SyncTodos(stream); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("SyncTodos(create error) = %v", err)
	}
	// update error
	stream = &syncTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}, requests: []*v1.SyncTodoRequest{
		{Action: "update", Todo: &v1.Todo{}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}}},
	}}
	if err := svc.SyncTodos(stream); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("SyncTodos(update error) = %v", err)
	}
	// delete error
	stream = &syncTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}, requests: []*v1.SyncTodoRequest{
		{Action: "delete", Id: ""},
	}}
	if err := svc.SyncTodos(stream); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("SyncTodos(delete error) = %v", err)
	}
	// delete missing valid id propagates not found
	stream = &syncTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}, requests: []*v1.SyncTodoRequest{
		{Action: "delete", Id: uuid.NewString()},
	}}
	if err := svc.SyncTodos(stream); !kratoserrors.IsNotFound(err) {
		t.Fatalf("SyncTodos(delete missing) = %v, want not found", err)
	}
	// delete using todo.id fallback
	seeded, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "seeded"}})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	stream = &syncTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}, requests: []*v1.SyncTodoRequest{
		{Action: "delete", Todo: &v1.Todo{Id: seeded.GetId()}},
	}}
	if err := svc.SyncTodos(stream); err != nil {
		t.Fatalf("SyncTodos(delete fallback) = %v", err)
	}
	if len(stream.events) != 1 || stream.events[0].GetAction() != "deleted" {
		t.Fatalf("delete fallback events = %+v", stream.events)
	}
}

func TestConvertHelpers(t *testing.T) {
	if got := convertTodo(nil); got != nil {
		t.Fatalf("convertTodo(nil) = %+v", got)
	}
	if got := convertTodo(&v1.Todo{Id: "bad-id", Title: "t"}); got.ID != uuid.Nil || got.Title != "t" {
		t.Fatalf("convertTodo(bad id) = %+v", got)
	}
	if got := convertTodo(&v1.Todo{Id: uuid.NewString(), Title: "t"}); got.ID != uuid.Nil {
		t.Fatalf("convertTodo(valid id) = %+v, want id ignored on create path", got)
	}
	if got := convertTodoReply(nil); got != nil {
		t.Fatalf("convertTodoReply(nil) = %+v", got)
	}
	if got := convertTodoStatus(biz.TodoStatusUnspecified); got != v1.TodoStatus_TODO_STATUS_UNSPECIFIED {
		t.Fatalf("convertTodoStatus(unspecified) = %v", got)
	}
	if got := convertTodoStatus(biz.TodoStatusDeleted); got != v1.TodoStatus_TODO_STATUS_DELETED {
		t.Fatalf("convertTodoStatus(deleted) = %v", got)
	}
	if got := convertTodoStatus(biz.TodoStatus(99)); got != v1.TodoStatus_TODO_STATUS_UNSPECIFIED {
		t.Fatalf("convertTodoStatus(default) = %v", got)
	}
	_ = io.EOF
}

func TestServiceDeclarationErrorAndUpdateRepoError(t *testing.T) {
	ctx := context.Background()
	orig := todoFilterDeclarations
	todoFilterDeclarations = func() (*filtering.Declarations, error) {
		return nil, errors.New("declarations failed")
	}
	svc := newTestTodoService()
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{}); err == nil {
		t.Fatal("ListTodos(declarations error) error = nil")
	}
	stream := &watchTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}}
	if err := svc.WatchTodos(&v1.WatchTodosRequest{}, stream); err == nil {
		t.Fatal("WatchTodos(declarations error) error = nil")
	}
	todoFilterDeclarations = orig

	id := uuid.NewString()
	boom := errors.New("update boom")
	repo := &failingRepo{
		find:      &biz.Todo{ID: uuid.MustParse(id), Title: "x"},
		updateErr: boom,
	}
	updateSvc := NewTodoService(biz.NewTodoUsecase(repo))
	if _, err := updateSvc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: id, Title: "y"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !errors.Is(err, boom) {
		t.Fatalf("UpdateTodo(repo error) = %v", err)
	}
}
