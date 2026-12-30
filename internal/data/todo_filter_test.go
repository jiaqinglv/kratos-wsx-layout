package data

import (
	"context"
	"errors"
	"testing"
	"time"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/data/ent/todo"
	"github.com/google/uuid"
)

func TestBuildTodoCompareAllFieldsAndOps(t *testing.T) {
	id := uuid.New().String()
	now := time.Now()

	validOps := []biz.FilterOp{
		biz.OpEqual, biz.OpNotEqual,
		biz.OpLessThan, biz.OpLessThanOrEqual,
		biz.OpGreaterThan, biz.OpGreaterThanOrEqual,
	}
	for _, field := range []string{biz.TodoFieldTitle, biz.TodoFieldContent} {
		for _, op := range validOps {
			pred, err := buildTodoCompare(field, op, "v")
			if err != nil || pred == nil {
				t.Fatalf("buildTodoCompare(%s, %d) = %v, %v", field, op, pred, err)
			}
		}
		for _, value := range []any{1, true, time.Now()} {
			if _, err := buildTodoCompare(field, biz.OpEqual, value); !errors.Is(err, biz.ErrTodoInvalidArgument) {
				t.Fatalf("buildTodoCompare(%s, type %T) error = %v", field, value, err)
			}
		}
	}
	for _, field := range []string{biz.TodoFieldCreatedAt, biz.TodoFieldUpdatedAt} {
		for _, op := range validOps {
			pred, err := buildTodoCompare(field, op, now)
			if err != nil || pred == nil {
				t.Fatalf("buildTodoCompare(%s, %d) = %v, %v", field, op, pred, err)
			}
		}
		for _, value := range []any{"text", 1, true} {
			if _, err := buildTodoCompare(field, biz.OpEqual, value); !errors.Is(err, biz.ErrTodoInvalidArgument) {
				t.Fatalf("buildTodoCompare(%s, type %T) error = %v", field, value, err)
			}
		}
	}
	for _, op := range []biz.FilterOp{biz.OpEqual, biz.OpNotEqual} {
		pred, err := buildTodoCompare(biz.TodoFieldID, op, id)
		if err != nil || pred == nil {
			t.Fatalf("buildTodoCompare(id, %d) = %v, %v", op, pred, err)
		}
	}
	if _, err := buildTodoCompare(biz.TodoFieldID, biz.OpLessThan, id); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoCompare(id, lt) error = %v", err)
	}
	if _, err := buildTodoCompare(biz.TodoFieldID, biz.OpEqual, 123); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoCompare(id, non-string) error = %v", err)
	}
	if _, err := buildTodoCompare(biz.TodoFieldID, biz.OpEqual, "not-a-uuid"); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoCompare(id, invalid uuid) error = %v", err)
	}
	for _, op := range []biz.FilterOp{biz.OpEqual, biz.OpNotEqual} {
		pred, err := buildTodoCompare(biz.TodoFieldCompleted, op, true)
		if err != nil || pred == nil {
			t.Fatalf("buildTodoCompare(completed, %d) = %v, %v", op, pred, err)
		}
	}
	if _, err := buildTodoCompare(biz.TodoFieldCompleted, biz.OpLessThan, true); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoCompare(completed, lt) error = %v", err)
	}
	if _, err := buildTodoCompare(biz.TodoFieldCompleted, biz.OpEqual, "true"); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoCompare(completed, non-bool) error = %v", err)
	}
	if _, err := buildTodoCompare("unknown", biz.OpEqual, "x"); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoCompare(unknown field) error = %v", err)
	}

	// 通用比较器遇到非法运算符也必须报错。
	if _, err := comparePredicate(biz.FilterOp(99), "x",
		todo.TitleEQ, todo.TitleNEQ, todo.TitleLT, todo.TitleLTE, todo.TitleGT, todo.TitleGTE); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("comparePredicate(invalid op) error = %v", err)
	}
}

func TestBuildTodoFilterTreeBranches(t *testing.T) {
	validCompare := biz.TodoFilter{
		Kind:  biz.FilterCompare,
		Field: biz.TodoFieldTitle,
		Op:    biz.OpEqual,
		Value: "alpha",
	}
	invalidCompare := biz.TodoFilter{
		Kind:  biz.FilterCompare,
		Field: "unknown",
		Op:    biz.OpEqual,
		Value: "x",
	}

	pred, err := buildTodoFilter(biz.TodoFilter{})
	if err != nil || pred != nil {
		t.Fatalf("buildTodoFilter(zero) = %v, %v; want nil, nil", pred, err)
	}
	if _, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterKind(99)}); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoFilter(unknown kind) error = %v", err)
	}

	// And: 空、单个、多个、跳过零值子条件以及错误传播。
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterAnd}); err != nil || p != nil {
		t.Fatalf("buildTodoFilter(empty and) = %v, %v", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterAnd, Children: []biz.TodoFilter{validCompare}}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(one and) = %v, %v", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterAnd, Children: []biz.TodoFilter{{}, validCompare, validCompare}}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(multi and) = %v, %v", p, err)
	}
	if _, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterAnd, Children: []biz.TodoFilter{invalidCompare}}); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoFilter(invalid and child) error = %v", err)
	}

	// Or: 空、单个、多个、遇空真子条件以及错误传播。
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterOr}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(empty or) = %v, %v", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterOr, Children: []biz.TodoFilter{validCompare}}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(one or) = %v, %v", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterOr, Children: []biz.TodoFilter{validCompare, validCompare}}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(multi or) = %v, %v", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterOr, Children: []biz.TodoFilter{{}, validCompare}}); err != nil || p != nil {
		t.Fatalf("buildTodoFilter(or with zero child) = %v, %v; want nil, nil", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterOr, Children: []biz.TodoFilter{{}, validCompare, validCompare}}); err != nil || p != nil {
		t.Fatalf("buildTodoFilter(or with zero first child) = %v, %v; want nil, nil", p, err)
	}
	if _, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterOr, Children: []biz.TodoFilter{invalidCompare}}); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoFilter(invalid or child) error = %v", err)
	}
	// 零值子条件不能提前短路：后续非法子节点必须与 biz/service 假仓库一致地报错。
	for _, children := range [][]biz.TodoFilter{
		{{}, invalidCompare},
		{invalidCompare, {}},
		{{}, validCompare, invalidCompare},
	} {
		if _, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterOr, Children: children}); !errors.Is(err, biz.ErrTodoInvalidArgument) {
			t.Fatalf("buildTodoFilter(or with zero+invalid %+v) error = %v, want ErrTodoInvalidArgument", children, err)
		}
	}

	// Not: nil 子条件、零值子条件、合法子条件以及错误传播。
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterNot}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(nil not) = %v, %v", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterNot, Child: &biz.TodoFilter{}}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(zero not) = %v, %v", p, err)
	}
	if p, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterNot, Child: &validCompare}); err != nil || p == nil {
		t.Fatalf("buildTodoFilter(valid not) = %v, %v", p, err)
	}
	if _, err := buildTodoFilter(biz.TodoFilter{Kind: biz.FilterNot, Child: &invalidCompare}); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoFilter(invalid not child) error = %v", err)
	}
}

func TestBuildTodoOrders(t *testing.T) {
	fields := []string{
		biz.TodoFieldID,
		biz.TodoFieldTitle,
		biz.TodoFieldCreatedAt,
		biz.TodoFieldUpdatedAt,
	}
	for _, field := range fields {
		orders, err := buildTodoOrders([]biz.TodoOrder{{Field: field, Desc: true}})
		if err != nil {
			t.Fatalf("buildTodoOrders(%s) error = %v", field, err)
		}
		want := 2
		if field == biz.TodoFieldID {
			want = 1
		}
		if len(orders) != want {
			t.Fatalf("buildTodoOrders(%s) len = %d, want %d", field, len(orders), want)
		}
	}
	orders, err := buildTodoOrders(nil)
	if err != nil || len(orders) != 1 {
		t.Fatalf("buildTodoOrders(nil) len=%d err=%v, want single id fallback", len(orders), err)
	}
	orders, err = buildTodoOrders([]biz.TodoOrder{{Field: biz.TodoFieldTitle}, {Field: biz.TodoFieldCreatedAt, Desc: true}})
	if err != nil || len(orders) != 3 {
		t.Fatalf("buildTodoOrders(multi) len=%d err=%v, want 3", len(orders), err)
	}
	if _, err := buildTodoOrders([]biz.TodoOrder{{Field: biz.TodoFieldCompleted}}); !errors.Is(err, biz.ErrTodoInvalidArgument) {
		t.Fatalf("buildTodoOrders(invalid) error = %v", err)
	}
}

func TestTodoRepoCreateForcesActiveStatus(t *testing.T) {
	repo, _ := newTestRepo(t)
	ctx := context.Background()
	created, err := repo.CreateTodo(ctx, &biz.Todo{Title: "forced", Status: biz.TodoStatusDeleted})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if created.Status != biz.TodoStatusActive {
		t.Fatalf("CreateTodo() status = %v, want active", created.Status)
	}
}
