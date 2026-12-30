package service

import (
	"context"
	"errors"
	"io"
	"math"
	"sort"
	"strings"
	"testing"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/biz"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/google/uuid"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

func newTestTodoService() *TodoService {
	uc := biz.NewTodoUsecase(newFakeTodoRepo())
	return NewTodoService(uc)
}

// fakeTodoRepo 是内存版 biz.TodoRepo，用于在隔离存储边界的情况下测试
// service 层。它真实执行领域过滤器、排序与分页，并保持与真实仓库一致的
// 校验、软删除隐藏与 id 兜底排序语义。
type fakeTodoRepo struct {
	order       []uuid.UUID
	todos       map[uuid.UUID]*biz.Todo
	lastOptions biz.ListOptions
	findCalls   int
}

func newFakeTodoRepo() biz.TodoRepo {
	return &fakeTodoRepo{todos: make(map[uuid.UUID]*biz.Todo)}
}

func (r *fakeTodoRepo) FindByID(_ context.Context, id uuid.UUID) (*biz.Todo, error) {
	r.findCalls++
	todo, ok := r.todos[id]
	if !ok || todo.Status != biz.TodoStatusActive {
		return nil, biz.ErrTodoNotFound
	}
	return cloneTodo(todo), nil
}

func (r *fakeTodoRepo) ListTodos(_ context.Context, opts ...biz.ListOption) ([]*biz.Todo, error) {
	options, err := biz.NormalizeListOptions(opts...)
	if err != nil {
		return nil, err
	}
	if err := validateServiceTodoFilter(options.Filter); err != nil {
		return nil, err
	}
	if err := validateServiceTodoOrders(options.OrderBy); err != nil {
		return nil, err
	}
	r.lastOptions = options

	todos := make([]*biz.Todo, 0, len(r.todos))
	for _, id := range r.order {
		if todo, ok := r.todos[id]; ok && todo.Status == biz.TodoStatusActive && options.Filter.Match(todo) {
			todos = append(todos, cloneTodo(todo))
		}
	}
	sort.SliceStable(todos, func(i, j int) bool {
		return compareTodoOrder(todos[i], todos[j], options.OrderBy) < 0
	})

	if options.Offset >= len(todos) {
		return []*biz.Todo{}, nil
	}
	end := min(options.Offset+options.Limit, len(todos))
	return todos[options.Offset:end], nil
}

func (r *fakeTodoRepo) CreateTodo(_ context.Context, todo *biz.Todo) (*biz.Todo, error) {
	if todo == nil {
		return nil, biz.ErrTodoInvalidArgument
	}
	now := time.Now()
	created := cloneTodo(todo)
	if created.ID == uuid.Nil {
		created.ID = uuid.Must(uuid.NewV7())
	}
	created.Status = biz.TodoStatusActive
	if created.CreatedAt.IsZero() {
		created.CreatedAt = now
	}
	if created.UpdatedAt.IsZero() {
		created.UpdatedAt = now
	}
	r.order = append(r.order, created.ID)
	r.todos[created.ID] = cloneTodo(created)
	return cloneTodo(created), nil
}

func (r *fakeTodoRepo) UpdateTodo(_ context.Context, id uuid.UUID, patch biz.TodoPatch) (*biz.Todo, error) {
	if id == uuid.Nil || patch.IsEmpty() {
		return nil, biz.ErrTodoInvalidArgument
	}
	current, ok := r.todos[id]
	if !ok || current.Status != biz.TodoStatusActive {
		return nil, biz.ErrTodoNotFound
	}
	updated := cloneTodo(current)
	if patch.Title != nil {
		updated.Title = *patch.Title
	}
	if patch.Content != nil {
		updated.Content = *patch.Content
	}
	if patch.Completed != nil {
		updated.Completed = *patch.Completed
	}
	// status 只能通过 DeleteTodo 变更，与真实仓库保持一致。
	updated.UpdatedAt = time.Now()
	r.todos[id] = cloneTodo(updated)
	return cloneTodo(updated), nil
}

func (r *fakeTodoRepo) DeleteTodo(_ context.Context, id uuid.UUID) error {
	current, ok := r.todos[id]
	if !ok || current.Status != biz.TodoStatusActive {
		return biz.ErrTodoNotFound
	}
	deleted := cloneTodo(current)
	deleted.Status = biz.TodoStatusDeleted
	deleted.UpdatedAt = time.Now()
	r.todos[id] = cloneTodo(deleted)
	return nil
}

func validateServiceTodoFilter(f biz.TodoFilter) error {
	if f.IsZero() {
		return nil
	}
	switch f.Kind {
	case biz.FilterAnd, biz.FilterOr:
		for _, child := range f.Children {
			if err := validateServiceTodoFilter(child); err != nil {
				return err
			}
		}
		return nil
	case biz.FilterNot:
		if f.Child == nil {
			return nil
		}
		return validateServiceTodoFilter(*f.Child)
	case biz.FilterCompare:
		return validateServiceTodoCompare(f.Field, f.Op, f.Value)
	default:
		return biz.ErrTodoInvalidArgument
	}
}

func validateServiceTodoCompare(field string, op biz.FilterOp, value any) error {
	validOp := func() bool {
		switch op {
		case biz.OpEqual, biz.OpNotEqual, biz.OpLessThan, biz.OpLessThanOrEqual,
			biz.OpGreaterThan, biz.OpGreaterThanOrEqual:
			return true
		default:
			return false
		}
	}
	switch field {
	case biz.TodoFieldID:
		text, ok := value.(string)
		if !ok {
			return biz.ErrTodoInvalidArgument
		}
		if _, err := uuid.Parse(text); err != nil {
			return biz.ErrTodoInvalidArgument
		}
		if op != biz.OpEqual && op != biz.OpNotEqual {
			return biz.ErrTodoInvalidArgument
		}
		return nil
	case biz.TodoFieldTitle, biz.TodoFieldContent:
		if _, ok := value.(string); !ok || !validOp() {
			return biz.ErrTodoInvalidArgument
		}
		return nil
	case biz.TodoFieldCompleted:
		if _, ok := value.(bool); !ok || (op != biz.OpEqual && op != biz.OpNotEqual) {
			return biz.ErrTodoInvalidArgument
		}
		return nil
	case biz.TodoFieldCreatedAt, biz.TodoFieldUpdatedAt:
		if _, ok := value.(time.Time); !ok || !validOp() {
			return biz.ErrTodoInvalidArgument
		}
		return nil
	default:
		return biz.ErrTodoInvalidArgument
	}
}

func validateServiceTodoOrders(orders []biz.TodoOrder) error {
	for _, order := range orders {
		if !biz.IsValidTodoOrderField(order.Field) {
			return biz.ErrTodoInvalidArgument
		}
	}
	return nil
}

func cloneTodo(todo *biz.Todo) *biz.Todo {
	if todo == nil {
		return nil
	}
	clone := *todo
	return &clone
}

func compareTodoOrder(left, right *biz.Todo, orders []biz.TodoOrder) int {
	hasID := false
	for _, order := range orders {
		if order.Field == biz.TodoFieldID {
			hasID = true
		}
		comparison := compareTodoField(left, right, order.Field)
		if order.Desc {
			comparison = -comparison
		}
		if comparison != 0 {
			return comparison
		}
	}
	if !hasID {
		return strings.Compare(left.ID.String(), right.ID.String())
	}
	return 0
}

func compareTodoField(left, right *biz.Todo, field string) int {
	switch field {
	case biz.TodoFieldID:
		return strings.Compare(left.ID.String(), right.ID.String())
	case biz.TodoFieldTitle:
		return strings.Compare(left.Title, right.Title)
	case biz.TodoFieldContent:
		return strings.Compare(left.Content, right.Content)
	case biz.TodoFieldCompleted:
		switch {
		case left.Completed == right.Completed:
			return 0
		case !left.Completed:
			return -1
		default:
			return 1
		}
	case biz.TodoFieldCreatedAt:
		return left.CreatedAt.Compare(right.CreatedAt)
	case biz.TodoFieldUpdatedAt:
		return left.UpdatedAt.Compare(right.UpdatedAt)
	default:
		return 0
	}
}

// createIDRecordingRepo 记录创建路径传入的 ID，用于断言 service 层忽略了
// 客户端提供的 id。
type createIDRecordingRepo struct {
	biz.TodoRepo
	createID uuid.UUID
}

func (r *createIDRecordingRepo) CreateTodo(ctx context.Context, todo *biz.Todo) (*biz.Todo, error) {
	r.createID = todo.ID
	return r.TodoRepo.CreateTodo(ctx, todo)
}

func TestTodoServiceCreateIgnoresClientID(t *testing.T) {
	ctx := context.Background()
	repo := &createIDRecordingRepo{TodoRepo: newFakeTodoRepo()}
	svc := NewTodoService(biz.NewTodoUsecase(repo))
	supplied := uuid.Must(uuid.NewV7())

	created, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{Id: supplied.String(), Title: "ignored id"},
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if repo.createID != uuid.Nil {
		t.Fatalf("CreateTodo() passed id %s to usecase, want nil", repo.createID)
	}
	if created.GetId() == supplied.String() {
		t.Fatalf("CreateTodo() reused client id %s", supplied)
	}
	if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("CreateTodo(nil todo) error = %v, want bad request", err)
	}
}

func TestTodoServiceCRUD(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()

	created, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{
			Title:     "write tests",
			Content:   "cover todo CRUD",
			Completed: false,
		},
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if _, err := uuid.Parse(created.GetId()); err != nil {
		t.Fatalf("CreateTodo() id = %q, want a UUID", created.GetId())
	}
	if created.GetCreatedAt() == nil || created.GetUpdatedAt() == nil {
		t.Fatal("CreateTodo() did not set timestamps")
	}
	if created.GetStatus() != v1.TodoStatus_TODO_STATUS_ACTIVE {
		t.Fatalf("CreateTodo() status = %v, want active", created.GetStatus())
	}

	got, err := svc.GetTodo(ctx, &v1.GetTodoRequest{Id: created.GetId()})
	if err != nil {
		t.Fatalf("GetTodo() error = %v", err)
	}
	if got.GetTitle() != "write tests" || got.GetContent() != "cover todo CRUD" {
		t.Fatalf("GetTodo() = %+v, want created todo", got)
	}

	updated, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo: &v1.Todo{
			Id:        created.GetId(),
			Title:     "write service tests",
			Completed: true,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title", "completed"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo() error = %v", err)
	}
	if updated.GetTitle() != "write service tests" || !updated.GetCompleted() {
		t.Fatalf("UpdateTodo() = %+v, want updated title and completed", updated)
	}
	if updated.GetContent() != "cover todo CRUD" {
		t.Fatalf("UpdateTodo() content = %q, want original content", updated.GetContent())
	}
	// status 是只读字段：更新不能修改它，只有 DeleteTodo 可以。
	if updated.GetStatus() != v1.TodoStatus_TODO_STATUS_ACTIVE {
		t.Fatalf("UpdateTodo() status = %v, want active", updated.GetStatus())
	}

	if _, err := svc.DeleteTodo(ctx, &v1.DeleteTodoRequest{Id: created.GetId()}); err != nil {
		t.Fatalf("DeleteTodo() error = %v", err)
	}
	if _, err := svc.GetTodo(ctx, &v1.GetTodoRequest{Id: created.GetId()}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("GetTodo() after delete error = %v, want not found", err)
	}
}

func TestTodoServiceUpdatePatchSemantics(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	created, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{Title: "orig", Content: "keep", Completed: true},
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}

	// 单字段 completed=false 必须清除 true，其余字段保持不变。
	updated, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: created.GetId(), Completed: false},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"completed"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo(completed=false) error = %v", err)
	}
	if updated.GetCompleted() || updated.GetTitle() != "orig" || updated.GetContent() != "keep" {
		t.Fatalf("UpdateTodo(completed=false) = %+v", updated)
	}

	// 显式空 content 必须覆盖原值。
	updated, err = svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: created.GetId(), Content: ""},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"content"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo(content='') error = %v", err)
	}
	if updated.GetTitle() != "orig" || updated.GetContent() != "" || updated.GetCompleted() {
		t.Fatalf("UpdateTodo(content='') = %+v", updated)
	}

	// 通配符替换全部可变字段，并保留显式零值。
	updated, err = svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo: &v1.Todo{
			Id:        created.GetId(),
			Title:     "replaced",
			Content:   "",
			Completed: false,
		},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"*"}},
	})
	if err != nil {
		t.Fatalf("UpdateTodo(*) error = %v", err)
	}
	if updated.GetTitle() != "replaced" || updated.GetContent() != "" || updated.GetCompleted() {
		t.Fatalf("UpdateTodo(*) = %+v", updated)
	}
}

func TestTodoServiceListTodosPagination(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()

	for _, title := range []string{"first", "second", "third"} {
		if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: title}}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", title, err)
		}
	}

	firstPage, err := svc.ListTodos(ctx, &v1.ListTodosRequest{PageSize: 2})
	if err != nil {
		t.Fatalf("ListTodos(first page) error = %v", err)
	}
	if len(firstPage.GetTodos()) != 2 {
		t.Fatalf("ListTodos(first page) len = %d, want 2", len(firstPage.GetTodos()))
	}
	if firstPage.GetNextPageToken() == "" {
		t.Fatal("ListTodos(first page) next_page_token is empty")
	}

	secondPage, err := svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize:  2,
		PageToken: firstPage.GetNextPageToken(),
	})
	if err != nil {
		t.Fatalf("ListTodos(second page) error = %v", err)
	}
	if len(secondPage.GetTodos()) != 1 {
		t.Fatalf("ListTodos(second page) len = %d, want 1", len(secondPage.GetTodos()))
	}
	if secondPage.GetNextPageToken() != "" {
		t.Fatalf("ListTodos(second page) next_page_token = %q, want empty", secondPage.GetNextPageToken())
	}
	if secondPage.GetTodos()[0].GetTitle() != "third" {
		t.Fatalf("ListTodos(second page) title = %q, want third", secondPage.GetTodos()[0].GetTitle())
	}
}

func TestTodoServiceListTodosExactLastPageHasNoNextToken(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	for _, title := range []string{"first", "second"} {
		if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: title}}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", title, err)
		}
	}

	page, err := svc.ListTodos(ctx, &v1.ListTodosRequest{PageSize: 2})
	if err != nil {
		t.Fatalf("ListTodos() error = %v", err)
	}
	if len(page.GetTodos()) != 2 {
		t.Fatalf("ListTodos() len = %d, want 2", len(page.GetTodos()))
	}
	if page.GetNextPageToken() != "" {
		t.Fatalf("ListTodos() next_page_token = %q, want empty", page.GetNextPageToken())
	}
}

func TestTodoServiceSyncTodosUpdateUsesRequestID(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	seeded, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{
		Todo: &v1.Todo{Title: "before", Content: "keep content"},
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	stream := &syncTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		requests: []*v1.SyncTodoRequest{{
			Action:     "update",
			Id:         seeded.GetId(),
			Todo:       &v1.Todo{Title: "after"},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
		}},
	}
	if err := svc.SyncTodos(stream); err != nil {
		t.Fatalf("SyncTodos(update by id) error = %v", err)
	}
	if len(stream.events) != 1 {
		t.Fatalf("SyncTodos() events len = %d, want 1", len(stream.events))
	}
	event := stream.events[0]
	if event.GetAction() != "updated" || event.GetTodo().GetId() != seeded.GetId() || event.GetTodo().GetTitle() != "after" {
		t.Fatalf("SyncTodos() update event = %+v", event)
	}
	if event.GetTodo().GetContent() != "keep content" {
		t.Fatalf("SyncTodos() update content = %q, want keep content", event.GetTodo().GetContent())
	}

	missingTodo := &syncTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		requests: []*v1.SyncTodoRequest{{
			Action:     "update",
			Id:         seeded.GetId(),
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
		}},
	}
	if err := svc.SyncTodos(missingTodo); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("SyncTodos(update without todo) = %v, want bad request", err)
	}
}

func TestTodoServiceListTodosFilterAndOrderBy(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()

	for _, todo := range []*v1.Todo{
		{Title: "write docs", Content: "public docs", Completed: true},
		{Title: "fix bug", Content: "private bug", Completed: false},
		{Title: "fix api", Content: "public api", Completed: true},
		{Title: "fix", Content: "exact", Completed: true},
	} {
		if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: todo}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", todo.GetTitle(), err)
		}
	}

	// filter 与 order_by 由 fake 仓库按领域过滤器真实执行。
	reply, err := svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize: 10,
		Filter:   `title:"fix" AND completed`,
	})
	if err != nil {
		t.Fatalf("ListTodos(filter) error = %v", err)
	}
	if len(reply.GetTodos()) != 1 || reply.GetTodos()[0].GetTitle() != "fix" {
		t.Fatalf("ListTodos(filter) = %+v, want only exact-title completed todo", reply.GetTodos())
	}

	reply, err = svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize: 10,
		OrderBy:  "title desc",
	})
	if err != nil {
		t.Fatalf("ListTodos(order_by) error = %v", err)
	}
	gotTitles := make([]string, 0, len(reply.GetTodos()))
	for _, todo := range reply.GetTodos() {
		gotTitles = append(gotTitles, todo.GetTitle())
	}
	wantTitles := []string{"write docs", "fix bug", "fix api", "fix"}
	if strings.Join(gotTitles, ",") != strings.Join(wantTitles, ",") {
		t.Fatalf("ListTodos(order_by) titles = %v, want %v", gotTitles, wantTitles)
	}

	reply, err = svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize: 10,
		Filter:   `content:"public api"`,
	})
	if err != nil {
		t.Fatalf("ListTodos(content filter) error = %v", err)
	}
	if len(reply.GetTodos()) != 1 || reply.GetTodos()[0].GetTitle() != "fix api" {
		t.Fatalf("ListTodos(content filter) = %+v", reply.GetTodos())
	}
}

func TestTodoServiceValidation(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	missingID := uuid.Must(uuid.NewV7()).String()

	if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: " "}}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("CreateTodo(empty title) error = %v, want bad request", err)
	}
	if _, err := svc.GetTodo(ctx, &v1.GetTodoRequest{Id: "not-a-uuid"}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("GetTodo(malformed id) error = %v, want bad request", err)
	}
	if _, err := svc.DeleteTodo(ctx, &v1.DeleteTodoRequest{Id: ""}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("DeleteTodo(empty id) error = %v, want bad request", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(nil todo) error = %v, want bad request", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: "not-a-uuid", Title: "bad id"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(malformed id) error = %v, want bad request", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: missingID, Title: "missing mask"},
		UpdateMask: &fieldmaskpb.FieldMask{},
	}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(empty mask) error = %v, want bad request", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: missingID, Title: "read-only field"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"status"}},
	}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(read-only path) error = %v, want bad request", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: missingID, Title: "unknown field"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"unknown"}},
	}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("UpdateTodo(unknown path) error = %v, want bad request", err)
	}
	if _, err := svc.UpdateTodo(ctx, &v1.UpdateTodoRequest{
		Todo:       &v1.Todo{Id: missingID, Title: "missing todo"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"title"}},
	}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("UpdateTodo(missing todo) error = %v, want not found", err)
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{PageToken: "bad-token"}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(bad token) error = %v, want bad request", err)
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{Filter: `unknown:"value"`}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(unsupported filter) error = %v, want bad request", err)
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{Filter: `id < "00000000-0000-0000-0000-000000000000"`}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(id ordering filter) error = %v, want bad request", err)
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{Filter: `id:"not-a-uuid"`}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(invalid id filter) error = %v, want bad request", err)
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{OrderBy: "content"}); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(unsupported order_by) error = %v, want bad request", err)
	}
	if _, err := svc.DeleteTodo(ctx, &v1.DeleteTodoRequest{Id: missingID}); !kratoserrors.IsNotFound(err) {
		t.Fatalf("DeleteTodo(missing id) error = %v, want not found", err)
	}
}

func TestTodoServiceListTodosNormalizesIDFilterAndEnforcesLimit(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTodoRepo().(*fakeTodoRepo)
	svc := NewTodoService(biz.NewTodoUsecase(repo))
	created, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "target"}})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "other"}}); err != nil {
		t.Fatalf("CreateTodo(other) error = %v", err)
	}

	// service 将 id 过滤值解析并规范化为标准 UUID，fake 与真实仓库语义一致。
	reply, err := svc.ListTodos(ctx, &v1.ListTodosRequest{
		PageSize: 10,
		Filter:   `id = "` + strings.ToUpper(created.GetId()) + `"`,
	})
	if err != nil {
		t.Fatalf("ListTodos(id filter) error = %v", err)
	}
	if len(reply.GetTodos()) != 1 || reply.GetTodos()[0].GetId() != created.GetId() {
		t.Fatalf("ListTodos(id filter) = %+v, want created todo", reply.GetTodos())
	}

	// 边界：page_size=1000 与 1001 都归一为 1000，仓库多取一条上限为 1001。
	for _, pageSize := range []int32{biz.MaxPageSize, biz.MaxPageSize + 1, math.MaxInt32} {
		if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{PageSize: pageSize}); err != nil {
			t.Fatalf("ListTodos(page_size=%d) error = %v", pageSize, err)
		}
		if repo.lastOptions.Limit != biz.MaxListLimit {
			t.Fatalf("ListTodos(page_size=%d) limit = %d, want %d", pageSize, repo.lastOptions.Limit, biz.MaxListLimit)
		}
	}
}

func TestTodoServiceListTodosDefaultsAndLimit(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	req := &v1.ListTodosRequest{}
	if _, err := svc.ListTodos(ctx, req); err != nil {
		t.Fatalf("ListTodos(default) error = %v", err)
	}
	if req.GetPageSize() != 0 {
		t.Fatalf("ListTodos() mutated request page_size to %d", req.GetPageSize())
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{PageSize: biz.MaxPageSize}); err != nil {
		t.Fatalf("ListTodos(max page size) error = %v", err)
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{PageSize: biz.MaxPageSize + 1}); err != nil {
		t.Fatalf("ListTodos(over max page size) error = %v", err)
	}
	if _, err := svc.ListTodos(ctx, &v1.ListTodosRequest{PageSize: math.MaxInt32}); err != nil {
		t.Fatalf("ListTodos(huge page size) error = %v", err)
	}
}

func TestTodoServiceWatchTodos(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()

	for _, todo := range []*v1.Todo{
		{Title: "open task", Completed: false},
		{Title: "done task", Completed: true},
	} {
		if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: todo}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", todo.GetTitle(), err)
		}
	}

	stream := &watchTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}}
	if err := svc.WatchTodos(&v1.WatchTodosRequest{
		PageSize: 10,
	}, stream); err != nil {
		t.Fatalf("WatchTodos() error = %v", err)
	}
	if len(stream.events) != 2 {
		t.Fatalf("WatchTodos() events len = %d, want 2", len(stream.events))
	}
	if stream.events[0].GetAction() != "snapshot" || stream.events[0].GetTodo().GetTitle() != "open task" {
		t.Fatalf("WatchTodos() event = %+v, want open snapshot", stream.events[0])
	}

	// Watch 复用统一的过滤、排序与分页解析。
	filtered := &watchTodosStream{fakeServerStream: fakeServerStream{ctx: ctx}}
	if err := svc.WatchTodos(&v1.WatchTodosRequest{
		PageSize: 10,
		Filter:   `completed`,
		OrderBy:  "title desc",
	}, filtered); err != nil {
		t.Fatalf("WatchTodos(filtered) error = %v", err)
	}
	if len(filtered.events) != 1 || filtered.events[0].GetTodo().GetTitle() != "done task" {
		t.Fatalf("WatchTodos(filtered) events = %+v", filtered.events)
	}
}

func TestFakeTodoRepoCreatePreservesExplicitFields(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTodoRepo()
	id := uuid.MustParse("0190f5f0-0000-7000-8000-000000000066")
	createdAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	updatedAt := createdAt.Add(2 * time.Hour)
	created, err := repo.CreateTodo(ctx, &biz.Todo{
		ID:        id,
		Title:     "explicit",
		Content:   "fields",
		Completed: true,
		Status:    biz.TodoStatusDeleted,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if created.ID != id || created.Status != biz.TodoStatusActive || !created.CreatedAt.Equal(createdAt) || !created.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("CreateTodo() = %+v, want explicit id/timestamps preserved and status active", created)
	}
	got, err := repo.FindByID(ctx, id)
	if err != nil {
		t.Fatalf("FindByID(explicit) error = %v", err)
	}
	if got.ID != id || !got.CreatedAt.Equal(createdAt) || !got.UpdatedAt.Equal(updatedAt) || got.Status != biz.TodoStatusActive {
		t.Fatalf("FindByID(explicit) = %+v", got)
	}
}

func TestTodoServiceSyncTodosDeleteNormalizesID(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	first, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "first"}})
	if err != nil {
		t.Fatalf("CreateTodo(first) error = %v", err)
	}
	second, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "second"}})
	if err != nil {
		t.Fatalf("CreateTodo(second) error = %v", err)
	}
	stream := &syncTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		requests: []*v1.SyncTodoRequest{
			{Action: "delete", Id: strings.ToUpper(first.GetId())},
			{Action: "delete", Todo: &v1.Todo{Id: "urn:uuid:" + strings.ToUpper(second.GetId())}},
		},
	}
	if err := svc.SyncTodos(stream); err != nil {
		t.Fatalf("SyncTodos() error = %v", err)
	}
	if len(stream.events) != 2 {
		t.Fatalf("SyncTodos() events len = %d, want 2", len(stream.events))
	}
	if got := stream.events[0].GetTodo().GetId(); got != first.GetId() {
		t.Fatalf("uppercase delete event id = %q, want %q", got, first.GetId())
	}
	if got := stream.events[1].GetTodo().GetId(); got != second.GetId() {
		t.Fatalf("urn delete event id = %q, want %q", got, second.GetId())
	}
}

func TestTodoServiceSyncTodos(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()

	// 预置一条记录，使更新和删除操作有实际目标。
	seeded, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "seeded todo"}})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}

	stream := &syncTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		requests: []*v1.SyncTodoRequest{
			{
				Action: "create",
				Todo:   &v1.Todo{Title: "streamed todo", Content: "from bidi stream"},
			},
			{
				Action: "update",
				Todo:   &v1.Todo{Id: seeded.GetId(), Completed: true},
				UpdateMask: &fieldmaskpb.FieldMask{
					Paths: []string{"completed"},
				},
			},
			{
				Action: "delete",
				Id:     seeded.GetId(),
			},
		},
	}

	if err := svc.SyncTodos(stream); err != nil {
		t.Fatalf("SyncTodos() error = %v", err)
	}
	if got := len(stream.events); got != 3 {
		t.Fatalf("SyncTodos() events len = %d, want 3", got)
	}
	if stream.events[0].GetAction() != "created" || stream.events[0].GetTodo().GetTitle() != "streamed todo" {
		t.Fatalf("SyncTodos() create event = %+v, want created todo", stream.events[0])
	}
	if stream.events[1].GetAction() != "updated" || !stream.events[1].GetTodo().GetCompleted() {
		t.Fatalf("SyncTodos() update event = %+v, want completed update", stream.events[1])
	}
	if stream.events[2].GetAction() != "deleted" || stream.events[2].GetTodo().GetId() != seeded.GetId() {
		t.Fatalf("SyncTodos() delete event = %+v, want deleted seeded id", stream.events[2])
	}

	// 事件直接携带 Handler 已构建的回复，因此保留服务端赋值的时间戳。
	// 若经过 DO 往返转换，这些时间戳会被清零。
	for _, i := range []int{0, 1} {
		todo := stream.events[i].GetTodo()
		if todo.GetCreatedAt() == nil || todo.GetCreatedAt().AsTime().IsZero() {
			t.Errorf("event %d created_at = %v, want the server timestamp", i, todo.GetCreatedAt())
		}
		if todo.GetUpdatedAt() == nil || todo.GetUpdatedAt().AsTime().IsZero() {
			t.Errorf("event %d updated_at = %v, want the server timestamp", i, todo.GetUpdatedAt())
		}
	}
	for i, event := range stream.events {
		if event.GetEventTime() == nil || event.GetEventTime().AsTime().IsZero() {
			t.Errorf("event %d event_time = %v, want a timestamp", i, event.GetEventTime())
		}
	}
}

func TestTodoServiceWatchTodosSendError(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	if _, err := svc.CreateTodo(ctx, &v1.CreateTodoRequest{Todo: &v1.Todo{Title: "stream me"}}); err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}

	sendErr := errors.New("send failed")
	stream := &watchTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		sendErr:          sendErr,
	}
	err := svc.WatchTodos(&v1.WatchTodosRequest{PageSize: 10}, stream)
	if !errors.Is(err, sendErr) {
		t.Fatalf("WatchTodos(send error) = %v, want %v", err, sendErr)
	}
	if len(stream.events) != 0 {
		t.Fatalf("WatchTodos() recorded %d events despite send failure", len(stream.events))
	}
}

func TestTodoServiceSyncTodosInvalidAction(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	stream := &syncTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		requests: []*v1.SyncTodoRequest{
			{Action: "unknown", Todo: &v1.Todo{Title: "bad"}},
		},
	}
	err := svc.SyncTodos(stream)
	if !kratoserrors.IsBadRequest(err) {
		t.Fatalf("SyncTodos(unknown action) = %v, want bad request", err)
	}
}

func TestTodoServiceSyncTodosSendError(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	sendErr := errors.New("send failed")
	stream := &syncTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		requests: []*v1.SyncTodoRequest{
			{Action: "create", Todo: &v1.Todo{Title: "streamed"}},
		},
		sendErr: sendErr,
	}
	err := svc.SyncTodos(stream)
	if !errors.Is(err, sendErr) {
		t.Fatalf("SyncTodos(send error) = %v, want %v", err, sendErr)
	}
	if len(stream.events) != 0 {
		t.Fatalf("SyncTodos() recorded %d events despite send failure", len(stream.events))
	}
}

type fakeServerStream struct {
	ctx context.Context
}

func (s fakeServerStream) SetHeader(metadata.MD) error  { return nil }
func (s fakeServerStream) SendHeader(metadata.MD) error { return nil }
func (s fakeServerStream) SetTrailer(metadata.MD)       {}
func (s fakeServerStream) Context() context.Context     { return s.ctx }
func (s fakeServerStream) SendMsg(any) error            { return nil }
func (s fakeServerStream) RecvMsg(any) error            { return nil }

type watchTodosStream struct {
	fakeServerStream
	events  []*v1.TodoEvent
	sendErr error
}

func (s *watchTodosStream) Send(event *v1.TodoEvent) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.events = append(s.events, event)
	return nil
}

type syncTodosStream struct {
	fakeServerStream
	requests []*v1.SyncTodoRequest
	events   []*v1.TodoEvent
	sendErr  error
}

func (s *syncTodosStream) Recv() (*v1.SyncTodoRequest, error) {
	if len(s.requests) == 0 {
		return nil, io.EOF
	}
	req := s.requests[0]
	s.requests = s.requests[1:]
	return req, nil
}

func (s *syncTodosStream) Send(event *v1.TodoEvent) error {
	if s.sendErr != nil {
		return s.sendErr
	}
	s.events = append(s.events, event)
	return nil
}

func TestTodoServiceSyncTodosValidation(t *testing.T) {
	ctx := context.Background()
	svc := newTestTodoService()
	stream := &syncTodosStream{
		fakeServerStream: fakeServerStream{ctx: ctx},
		requests: []*v1.SyncTodoRequest{{
			Action: "create",
			Todo:   &v1.Todo{Title: strings.Repeat("a", 201)},
		}},
	}
	if err := svc.SyncTodos(stream); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("SyncTodos(overlong title) = %v, want bad request", err)
	}
	if len(stream.events) != 0 {
		t.Fatalf("SyncTodos() recorded events for invalid message: %d", len(stream.events))
	}
}
