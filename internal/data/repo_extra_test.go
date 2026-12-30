package data

import (
	"context"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/conf"

	kratoserrors "github.com/go-kratos/kratos/v3/errors"
)

func TestTodoRepoListRejectsInvalidPagination(t *testing.T) {
	repo, _ := newTestRepo(t)
	ctx := context.Background()

	if _, err := repo.ListTodos(ctx, biz.ListOffset(-1), biz.ListLimit(10)); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(negative offset) error = %v, want bad request", err)
	}
}

func TestTodoRepoListFilter(t *testing.T) {
	repo, _ := newTestRepo(t)
	ctx := context.Background()

	for _, title := range []string{"alpha task", "beta task"} {
		if _, err := repo.CreateTodo(ctx, &biz.Todo{Title: title, Content: "content " + title}); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", title, err)
		}
	}

	todos, err := repo.ListTodos(ctx,
		biz.ListFilter(biz.TodoFilter{
			Kind:  biz.FilterCompare,
			Field: biz.TodoFieldTitle,
			Op:    biz.OpEqual,
			Value: "alpha task",
		}),
		biz.ListLimit(10),
	)
	if err != nil {
		t.Fatalf("ListTodos(filter) error = %v", err)
	}
	if len(todos) != 1 || todos[0].Title != "alpha task" {
		t.Fatalf("ListTodos(filter) = %+v, want only alpha task", todos)
	}
}

func TestTodoRepoListFilterTreeAndOrdering(t *testing.T) {
	repo, _ := newTestRepo(t)
	ctx := context.Background()

	first, err := repo.CreateTodo(ctx, &biz.Todo{Title: "alpha", Content: "a", Completed: true})
	if err != nil {
		t.Fatalf("CreateTodo(alpha) error = %v", err)
	}
	if _, err := repo.CreateTodo(ctx, &biz.Todo{Title: "beta", Content: "b"}); err != nil {
		t.Fatalf("CreateTodo(beta) error = %v", err)
	}
	cutoff := time.Now().Add(-time.Hour)

	// And + Or + Not 组合映射到 Ent predicate 后可正确求值。
	complexFilter := biz.TodoFilter{
		Kind: biz.FilterAnd,
		Children: []biz.TodoFilter{
			{
				Kind: biz.FilterOr,
				Children: []biz.TodoFilter{
					{Kind: biz.FilterCompare, Field: biz.TodoFieldTitle, Op: biz.OpEqual, Value: "alpha"},
					{Kind: biz.FilterCompare, Field: biz.TodoFieldContent, Op: biz.OpEqual, Value: "b"},
				},
			},
			{
				Kind: biz.FilterNot,
				Child: &biz.TodoFilter{
					Kind:  biz.FilterCompare,
					Field: biz.TodoFieldCompleted,
					Op:    biz.OpEqual,
					Value: true,
				},
			},
		},
	}
	todos, err := repo.ListTodos(ctx, biz.ListFilter(complexFilter), biz.ListLimit(10))
	if err != nil {
		t.Fatalf("ListTodos(complex) error = %v", err)
	}
	if len(todos) != 1 || todos[0].Title != "beta" {
		t.Fatalf("ListTodos(complex) = %+v, want beta", todos)
	}

	// id 相等过滤与时间比较过滤。
	byID, err := repo.ListTodos(ctx, biz.ListFilter(biz.TodoFilter{
		Kind:  biz.FilterCompare,
		Field: biz.TodoFieldID,
		Op:    biz.OpEqual,
		Value: first.ID.String(),
	}), biz.ListLimit(10))
	if err != nil || len(byID) != 1 || byID[0].ID != first.ID {
		t.Fatalf("ListTodos(id eq) = %+v, %v", byID, err)
	}
	byTime, err := repo.ListTodos(ctx, biz.ListFilter(biz.TodoFilter{
		Kind:  biz.FilterCompare,
		Field: biz.TodoFieldCreatedAt,
		Op:    biz.OpGreaterThanOrEqual,
		Value: cutoff,
	}), biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldUpdatedAt, Desc: true}), biz.ListLimit(10))
	if err != nil || len(byTime) != 2 {
		t.Fatalf("ListTodos(created_at gte) len=%d err=%v, want 2", len(byTime), err)
	}

	// 空 And 视为不过滤；空 Or 与 nil Not 子条件匹配为空集。
	all, err := repo.ListTodos(ctx, biz.ListFilter(biz.TodoFilter{Kind: biz.FilterAnd}), biz.ListLimit(10))
	if err != nil || len(all) != 2 {
		t.Fatalf("ListTodos(empty and) len=%d err=%v, want 2", len(all), err)
	}
	noneOr, err := repo.ListTodos(ctx, biz.ListFilter(biz.TodoFilter{Kind: biz.FilterOr}), biz.ListLimit(10))
	if err != nil || len(noneOr) != 0 {
		t.Fatalf("ListTodos(empty or) len=%d err=%v, want 0", len(noneOr), err)
	}
	noneNot, err := repo.ListTodos(ctx, biz.ListFilter(biz.TodoFilter{Kind: biz.FilterNot}), biz.ListLimit(10))
	if err != nil || len(noneNot) != 0 {
		t.Fatalf("ListTodos(nil not) len=%d err=%v, want 0", len(noneNot), err)
	}

	// 非法过滤/排序必须映射为 BadRequest。
	if _, err := repo.ListTodos(ctx, biz.ListFilter(biz.TodoFilter{Kind: biz.FilterCompare, Field: "unknown"})); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(invalid filter) error = %v, want bad request", err)
	}
	if _, err := repo.ListTodos(ctx, biz.ListOrderBy(biz.TodoOrder{Field: biz.TodoFieldCompleted})); !kratoserrors.IsBadRequest(err) {
		t.Fatalf("ListTodos(invalid order) error = %v, want bad request", err)
	}
}

func TestToBizNil(t *testing.T) {
	if got := toBiz(nil); got != nil {
		t.Fatalf("toBiz(nil) = %+v, want nil", got)
	}
}

func TestNewDataUnsupportedDriver(t *testing.T) {
	d, cleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{Driver: "unknown"},
	}, slog.Default())
	if err == nil {
		t.Fatal("NewData(unknown driver) error = nil, want error")
	}
	if d != nil || cleanup != nil {
		t.Fatalf("NewData(unknown driver) = (%+v, cleanup non-nil), want (nil, nil)", d)
	}
}

func TestNewDataSQLite(t *testing.T) {
	d, cleanup, err := NewData(&conf.Data{
		Database: &conf.Data_Database{
			Driver: "sqlite3",
			Source: fmt.Sprintf("file:%s?mode=memory&cache=shared&_pragma=foreign_keys(1)", t.Name()),
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewData(sqlite) error = %v", err)
	}
	if d == nil || cleanup == nil {
		t.Fatal("NewData(sqlite) returned nil data or cleanup")
	}
	cleanup()
}
