package biz

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// fakeTodoRepo 是用于用例测试的内存 TodoRepo。它真实执行过滤、排序与分页，
// 并记录传入 ListTodos 的选项，便于断言用例透传的选项组合。
type fakeTodoRepo struct {
	todos       map[uuid.UUID]*Todo
	order       []uuid.UUID
	lastOptions ListOptions
	findCalls   int
	listCalls   int
	createCalls int
	updateCalls int
	deleteCalls int
	err         error
}

func newFakeTodoRepo() *fakeTodoRepo {
	return &fakeTodoRepo{todos: make(map[uuid.UUID]*Todo)}
}

func (r *fakeTodoRepo) FindByID(_ context.Context, id uuid.UUID) (*Todo, error) {
	r.findCalls++
	if r.err != nil {
		return nil, r.err
	}
	todo, ok := r.todos[id]
	if !ok || todo.Status != TodoStatusActive {
		return nil, ErrTodoNotFound
	}
	return cloneTodo(todo), nil
}

func (r *fakeTodoRepo) ListTodos(_ context.Context, opts ...ListOption) ([]*Todo, error) {
	r.listCalls++
	if r.err != nil {
		return nil, r.err
	}
	options, err := NormalizeListOptions(opts...)
	if err != nil {
		return nil, err
	}
	if err := validateTestTodoFilter(options.Filter); err != nil {
		return nil, err
	}
	if err := validateTestTodoOrders(options.OrderBy); err != nil {
		return nil, err
	}
	r.lastOptions = options

	todos := make([]*Todo, 0, len(r.todos))
	for _, id := range r.order {
		if todo, ok := r.todos[id]; ok && todo.Status == TodoStatusActive && options.Filter.Match(todo) {
			todos = append(todos, cloneTodo(todo))
		}
	}
	sort.SliceStable(todos, func(i, j int) bool {
		return compareTodoOrder(todos[i], todos[j], options.OrderBy) < 0
	})
	if options.Offset >= len(todos) {
		return []*Todo{}, nil
	}
	end := min(options.Offset+options.Limit, len(todos))
	return todos[options.Offset:end], nil
}

func (r *fakeTodoRepo) CreateTodo(_ context.Context, todo *Todo) (*Todo, error) {
	r.createCalls++
	if r.err != nil {
		return nil, r.err
	}
	if todo == nil {
		return nil, ErrTodoInvalidArgument
	}
	now := time.Now()
	created := cloneTodo(todo)
	if created.ID == uuid.Nil {
		created.ID = uuid.Must(uuid.NewV7())
	}
	created.Status = TodoStatusActive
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

func (r *fakeTodoRepo) UpdateTodo(_ context.Context, id uuid.UUID, patch TodoPatch) (*Todo, error) {
	r.updateCalls++
	if r.err != nil {
		return nil, r.err
	}
	if id == uuid.Nil || patch.IsEmpty() {
		return nil, ErrTodoInvalidArgument
	}
	current, ok := r.todos[id]
	if !ok || current.Status != TodoStatusActive {
		return nil, ErrTodoNotFound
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
	updated.UpdatedAt = time.Now()
	r.todos[id] = cloneTodo(updated)
	return cloneTodo(updated), nil
}

func (r *fakeTodoRepo) DeleteTodo(_ context.Context, id uuid.UUID) error {
	r.deleteCalls++
	if r.err != nil {
		return r.err
	}
	current, ok := r.todos[id]
	if !ok || current.Status != TodoStatusActive {
		return ErrTodoNotFound
	}
	deleted := cloneTodo(current)
	deleted.Status = TodoStatusDeleted
	deleted.UpdatedAt = time.Now()
	r.todos[id] = cloneTodo(deleted)
	return nil
}

func validateTestTodoFilter(f TodoFilter) error {
	if f.IsZero() {
		return nil
	}
	switch f.Kind {
	case FilterAnd, FilterOr:
		for _, child := range f.Children {
			if err := validateTestTodoFilter(child); err != nil {
				return err
			}
		}
		return nil
	case FilterNot:
		if f.Child == nil {
			return nil
		}
		return validateTestTodoFilter(*f.Child)
	case FilterCompare:
		return validateTestTodoCompare(f.Field, f.Op, f.Value)
	default:
		return ErrTodoInvalidArgument
	}
}

func validateTestTodoCompare(field string, op FilterOp, value any) error {
	validOp := func() bool {
		switch op {
		case OpEqual, OpNotEqual, OpLessThan, OpLessThanOrEqual, OpGreaterThan, OpGreaterThanOrEqual:
			return true
		default:
			return false
		}
	}
	switch field {
	case TodoFieldID:
		text, ok := value.(string)
		if !ok {
			return ErrTodoInvalidArgument
		}
		if _, err := uuid.Parse(text); err != nil {
			return ErrTodoInvalidArgument
		}
		if op != OpEqual && op != OpNotEqual {
			return ErrTodoInvalidArgument
		}
		return nil
	case TodoFieldTitle, TodoFieldContent:
		if _, ok := value.(string); !ok || !validOp() {
			return ErrTodoInvalidArgument
		}
		return nil
	case TodoFieldCompleted:
		if _, ok := value.(bool); !ok || (op != OpEqual && op != OpNotEqual) {
			return ErrTodoInvalidArgument
		}
		return nil
	case TodoFieldCreatedAt, TodoFieldUpdatedAt:
		if _, ok := value.(time.Time); !ok || !validOp() {
			return ErrTodoInvalidArgument
		}
		return nil
	default:
		return ErrTodoInvalidArgument
	}
}

func validateTestTodoOrders(orders []TodoOrder) error {
	for _, order := range orders {
		if !IsValidTodoOrderField(order.Field) {
			return ErrTodoInvalidArgument
		}
	}
	return nil
}

func cloneTodo(todo *Todo) *Todo {
	if todo == nil {
		return nil
	}
	clone := *todo
	return &clone
}

func compareTodoOrder(left, right *Todo, orders []TodoOrder) int {
	hasID := false
	for _, order := range orders {
		if order.Field == TodoFieldID {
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

func compareTodoField(left, right *Todo, field string) int {
	switch field {
	case TodoFieldID:
		return strings.Compare(left.ID.String(), right.ID.String())
	case TodoFieldTitle:
		return strings.Compare(left.Title, right.Title)
	case TodoFieldContent:
		return strings.Compare(left.Content, right.Content)
	case TodoFieldCompleted:
		switch {
		case left.Completed == right.Completed:
			return 0
		case !left.Completed:
			return -1
		default:
			return 1
		}
	case TodoFieldCreatedAt:
		return left.CreatedAt.Compare(right.CreatedAt)
	case TodoFieldUpdatedAt:
		return left.UpdatedAt.Compare(right.UpdatedAt)
	default:
		return 0
	}
}

func TestTodoFilterMatchZeroAndNil(t *testing.T) {
	var zero TodoFilter
	if !zero.IsZero() {
		t.Fatal("zero filter IsZero() = false")
	}
	if !zero.Match(nil) {
		t.Fatal("zero filter should match nil todo")
	}
	if !zero.Match(&Todo{Title: "anything"}) {
		t.Fatal("zero filter should match non-nil todo")
	}

	todo := &Todo{ID: uuid.MustParse("0190f5f0-0000-7000-8000-000000000001"), Title: "beta"}
	compare := TodoFilter{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: "beta"}
	if compare.IsZero() {
		t.Fatal("compare filter IsZero() = true")
	}
	if compare.Match(nil) {
		t.Fatal("non-zero filter should not match nil todo")
	}
	if !compare.Match(todo) {
		t.Fatal("compare filter should match title")
	}

	// 未知节点类型返回 false。
	if (TodoFilter{Kind: FilterKind(99)}).Match(todo) {
		t.Fatal("unknown filter kind matched")
	}

	// NOT 缺少 child 时返回 false。
	if (TodoFilter{Kind: FilterNot}).Match(todo) {
		t.Fatal("NOT without child matched")
	}
	if !(TodoFilter{Kind: FilterNot, Child: &TodoFilter{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: "other"}}).Match(todo) {
		t.Fatal("NOT should negate child")
	}
}

func TestTodoFilterMatchAndOr(t *testing.T) {
	todo := &Todo{Title: "beta", Completed: true}

	// 空 AND 匹配。
	if !(TodoFilter{Kind: FilterAnd}).Match(todo) {
		t.Fatal("empty AND should match")
	}
	// 空 OR 不匹配。
	if (TodoFilter{Kind: FilterOr}).Match(todo) {
		t.Fatal("empty OR should not match")
	}

	trueChild := TodoFilter{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: "beta"}
	falseChild := TodoFilter{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: "other"}

	if !(TodoFilter{Kind: FilterAnd, Children: []TodoFilter{trueChild, trueChild}}).Match(todo) {
		t.Fatal("AND of true children should match")
	}
	if (TodoFilter{Kind: FilterAnd, Children: []TodoFilter{trueChild, falseChild}}).Match(todo) {
		t.Fatal("AND with false child should not match")
	}
	if !(TodoFilter{Kind: FilterOr, Children: []TodoFilter{falseChild, trueChild}}).Match(todo) {
		t.Fatal("OR with true child should match")
	}
	if (TodoFilter{Kind: FilterOr, Children: []TodoFilter{falseChild, falseChild}}).Match(todo) {
		t.Fatal("OR with all false children should not match")
	}
}

func TestTodoFilterMatchStringFields(t *testing.T) {
	id := uuid.MustParse("0190f5f0-0000-7000-8000-000000000002")
	todo := &Todo{ID: id, Title: "beta", Content: "gamma"}

	tests := []struct {
		name  string
		field string
		got   string
		base  string
	}{
		{"id", TodoFieldID, id.String(), id.String()},
		{"title", TodoFieldTitle, "beta", "beta"},
		{"content", TodoFieldContent, "gamma", "gamma"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			equal := TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpEqual, Value: tt.base}
			if !equal.Match(todo) {
				t.Fatalf("%s eq should match", tt.name)
			}
			other := "other"
			if tt.field == TodoFieldID {
				other = "0190f5f0-0000-7000-8000-0000000000ff"
			}
			notEqual := TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpNotEqual, Value: other}
			if !notEqual.Match(todo) {
				t.Fatalf("%s ne should match", tt.name)
			}
			notEqualSame := TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpNotEqual, Value: tt.base}
			if notEqualSame.Match(todo) {
				t.Fatalf("%s ne same should not match", tt.name)
			}
			// 非非法类型值返回 false。
			if (TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpEqual, Value: 42}).Match(todo) {
				t.Fatalf("%s wrong value type matched", tt.name)
			}
		})
	}

	// title/content 支持全部排序比较运算符。
	titleOps := []struct {
		op    FilterOp
		value string
		want  bool
	}{
		{OpLessThan, "gamma", true},
		{OpLessThan, "beta", false},
		{OpLessThanOrEqual, "beta", true},
		{OpLessThanOrEqual, "alpha", false},
		{OpGreaterThan, "alpha", true},
		{OpGreaterThan, "beta", false},
		{OpGreaterThanOrEqual, "beta", true},
		{OpGreaterThanOrEqual, "gamma", false},
	}
	for _, tt := range titleOps {
		filter := TodoFilter{Kind: FilterCompare, Field: TodoFieldTitle, Op: tt.op, Value: tt.value}
		if got := filter.Match(todo); got != tt.want {
			t.Fatalf("title op=%d value=%q Match() = %v, want %v", tt.op, tt.value, got, tt.want)
		}
	}

	// 非法比较运算符返回 false。
	for _, field := range []string{TodoFieldID, TodoFieldTitle, TodoFieldContent} {
		if (TodoFilter{Kind: FilterCompare, Field: field, Op: FilterOp(99), Value: todo.Title}).Match(todo) {
			t.Fatalf("%s invalid op matched", field)
		}
	}
	// id 过滤值必须是合法 UUID；非法值与大小写变体按规范化 UUID 语义处理。
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpEqual, Value: "not-a-uuid"}).Match(todo) {
		t.Fatal("id invalid uuid matched")
	}
	if !(TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpEqual, Value: strings.ToUpper(id.String())}).Match(todo) {
		t.Fatal("id uppercase uuid should match normalized id")
	}
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpNotEqual, Value: strings.ToUpper(id.String())}).Match(todo) {
		t.Fatal("id uppercase uuid ne should not match same id")
	}

	// id 仅支持 eq/ne，排序比较返回 false。
	lessID := uuid.MustParse("0190f5f0-0000-7000-8000-000000000001")
	greaterID := uuid.MustParse("0190f5f0-0000-7000-8000-000000000003")
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpGreaterThan, Value: lessID.String()}).Match(todo) {
		t.Fatal("id > matched")
	}
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpLessThan, Value: greaterID.String()}).Match(todo) {
		t.Fatal("id < matched")
	}
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpLessThanOrEqual, Value: id.String()}).Match(todo) {
		t.Fatal("id <= matched")
	}
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpGreaterThanOrEqual, Value: id.String()}).Match(todo) {
		t.Fatal("id >= matched")
	}
}

func TestTodoFilterMatchCompleted(t *testing.T) {
	todo := &Todo{Completed: true}
	if !(TodoFilter{Kind: FilterCompare, Field: TodoFieldCompleted, Op: OpEqual, Value: true}).Match(todo) {
		t.Fatal("completed = true should match")
	}
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldCompleted, Op: OpEqual, Value: false}).Match(todo) {
		t.Fatal("completed = false should not match")
	}
	if !(TodoFilter{Kind: FilterCompare, Field: TodoFieldCompleted, Op: OpNotEqual, Value: false}).Match(todo) {
		t.Fatal("completed != false should match")
	}
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldCompleted, Op: OpNotEqual, Value: true}).Match(todo) {
		t.Fatal("completed != true should not match")
	}
	// 布尔字段不支持排序比较或非法 op。
	for _, op := range []FilterOp{OpLessThan, OpLessThanOrEqual, OpGreaterThan, OpGreaterThanOrEqual, FilterOp(99)} {
		if (TodoFilter{Kind: FilterCompare, Field: TodoFieldCompleted, Op: op, Value: true}).Match(todo) {
			t.Fatalf("completed op=%d matched", op)
		}
	}
	// 类型不匹配返回 false。
	if (TodoFilter{Kind: FilterCompare, Field: TodoFieldCompleted, Op: OpEqual, Value: "true"}).Match(todo) {
		t.Fatal("completed wrong value type matched")
	}
}

func TestTodoFilterMatchTimeFields(t *testing.T) {
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	updated := created.Add(time.Hour)
	todo := &Todo{CreatedAt: created, UpdatedAt: updated}

	for _, tt := range []struct {
		name  string
		field string
		base  time.Time
	}{
		{"created_at", TodoFieldCreatedAt, created},
		{"updated_at", TodoFieldUpdatedAt, updated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !(TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpEqual, Value: tt.base}).Match(todo) {
				t.Fatal("eq should match")
			}
			if (TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpNotEqual, Value: tt.base}).Match(todo) {
				t.Fatal("ne same should not match")
			}
			if !(TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpNotEqual, Value: tt.base.Add(time.Second)}).Match(todo) {
				t.Fatal("ne different should match")
			}
			ops := []struct {
				op    FilterOp
				value time.Time
				want  bool
			}{
				{OpLessThan, tt.base.Add(time.Second), true},
				{OpLessThan, tt.base, false},
				{OpLessThanOrEqual, tt.base, true},
				{OpLessThanOrEqual, tt.base.Add(-time.Second), false},
				{OpGreaterThan, tt.base.Add(-time.Second), true},
				{OpGreaterThan, tt.base, false},
				{OpGreaterThanOrEqual, tt.base, true},
				{OpGreaterThanOrEqual, tt.base.Add(time.Second), false},
				{FilterOp(99), tt.base, false},
			}
			for _, op := range ops {
				filter := TodoFilter{Kind: FilterCompare, Field: tt.field, Op: op.op, Value: op.value}
				if got := filter.Match(todo); got != op.want {
					t.Fatalf("%s op=%d Match() = %v, want %v", tt.name, op.op, got, op.want)
				}
			}
			// 类型不匹配返回 false。
			if (TodoFilter{Kind: FilterCompare, Field: tt.field, Op: OpEqual, Value: "2026-01-02T03:04:05Z"}).Match(todo) {
				t.Fatal("time field wrong value type matched")
			}
		})
	}
}

func TestTodoFilterMatchUnknownField(t *testing.T) {
	todo := &Todo{Title: "beta"}
	if (TodoFilter{Kind: FilterCompare, Field: "unknown", Op: OpEqual, Value: "x"}).Match(todo) {
		t.Fatal("unknown field matched")
	}
}

func TestTodoPatchIsEmpty(t *testing.T) {
	if !(TodoPatch{}).IsEmpty() {
		t.Fatal("empty patch IsEmpty() = false")
	}
	title := "title"
	content := "content"
	completed := true
	if (TodoPatch{Title: &title}).IsEmpty() {
		t.Fatal("title patch IsEmpty() = true")
	}
	if (TodoPatch{Content: &content}).IsEmpty() {
		t.Fatal("content patch IsEmpty() = true")
	}
	if (TodoPatch{Completed: &completed}).IsEmpty() {
		t.Fatal("completed patch IsEmpty() = true")
	}
}

func TestTodoFieldValidators(t *testing.T) {
	for _, field := range []string{
		TodoFieldID, TodoFieldTitle, TodoFieldContent,
		TodoFieldCompleted, TodoFieldCreatedAt, TodoFieldUpdatedAt,
	} {
		if !IsValidTodoFilterField(field) {
			t.Fatalf("IsValidTodoFilterField(%q) = false", field)
		}
	}
	if IsValidTodoFilterField("unknown") || IsValidTodoFilterField("") {
		t.Fatal("IsValidTodoFilterField accepted unknown field")
	}

	for _, field := range []string{TodoFieldID, TodoFieldTitle, TodoFieldCreatedAt, TodoFieldUpdatedAt} {
		if !IsValidTodoOrderField(field) {
			t.Fatalf("IsValidTodoOrderField(%q) = false", field)
		}
	}
	for _, field := range []string{TodoFieldContent, TodoFieldCompleted, "unknown", ""} {
		if IsValidTodoOrderField(field) {
			t.Fatalf("IsValidTodoOrderField(%q) = true", field)
		}
	}
}

func TestNormalizePageSize(t *testing.T) {
	tests := []struct {
		in   int32
		want int
	}{
		{-1, DefaultPageSize},
		{0, DefaultPageSize},
		{1, 1},
		{MaxPageSize, MaxPageSize},
		{MaxPageSize + 1, MaxPageSize},
	}
	for _, tt := range tests {
		if got := NormalizePageSize(tt.in); got != tt.want {
			t.Fatalf("NormalizePageSize(%d) = %d, want %d", tt.in, got, tt.want)
		}
	}
}

func TestNormalizeListOptions(t *testing.T) {
	options, err := NormalizeListOptions()
	if err != nil {
		t.Fatalf("NormalizeListOptions() error = %v", err)
	}
	if options.Limit != DefaultPageSize || options.Offset != 0 || !options.Filter.IsZero() || len(options.OrderBy) != 0 {
		t.Fatalf("default options = %+v", options)
	}

	filter := TodoFilter{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: "x"}
	orders := []TodoOrder{{Field: TodoFieldTitle}, {Field: TodoFieldID, Desc: true}}
	options, err = NormalizeListOptions(
		nil,
		ListFilter(filter),
		ListOrderBy(orders...),
		ListOffset(5),
		ListLimit(10),
	)
	if err != nil {
		t.Fatalf("NormalizeListOptions(opts) error = %v", err)
	}
	if options.Filter.Field != TodoFieldTitle || options.Offset != 5 || options.Limit != 10 {
		t.Fatalf("options = %+v", options)
	}
	if len(options.OrderBy) != 2 || options.OrderBy[0] != orders[0] || options.OrderBy[1] != orders[1] {
		t.Fatalf("options.OrderBy = %+v", options.OrderBy)
	}
	// ListOrderBy 拷贝切片，调用方后续修改不影响选项。
	orders[0].Field = TodoFieldContent
	if options.OrderBy[0].Field != TodoFieldTitle {
		t.Fatalf("ListOrderBy aliased input slice: %+v", options.OrderBy)
	}

	if _, err := NormalizeListOptions(ListLimit(MaxListLimit)); err != nil {
		t.Fatalf("NormalizeListOptions(MaxListLimit) error = %v", err)
	}
	if _, err := NormalizeListOptions(ListLimit(MaxListLimit + 1)); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("NormalizeListOptions(MaxListLimit+1) error = %v, want invalid argument", err)
	}

	for _, opts := range [][]ListOption{
		{ListOffset(-1)},
		{ListLimit(0)},
		{ListLimit(-1)},
		{ListLimit(MaxListLimit + 1)},
		{ListOffset(1), ListLimit(-5)},
	} {
		got, err := NormalizeListOptions(opts...)
		if !errors.Is(err, ErrTodoInvalidArgument) {
			t.Fatalf("NormalizeListOptions(%d opts) error = %v, want invalid argument", len(opts), err)
		}
		if got.Limit != 0 || got.Offset != 0 || !got.Filter.IsZero() || len(got.OrderBy) != 0 {
			t.Fatalf("NormalizeListOptions invalid returned %+v, want zero", got)
		}
	}
}

func TestFakeTodoRepoMatchesRepositoryContract(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTodoRepo()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := []uuid.UUID{
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000003"),
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000001"),
		uuid.MustParse("0190f5f0-0000-7000-8000-000000000002"),
	}
	for _, id := range ids {
		repo.order = append(repo.order, id)
		repo.todos[id] = &Todo{ID: id, Title: "same", Status: TodoStatusActive, CreatedAt: base, UpdatedAt: base}
	}

	// 排序字段并列时按 id 升序兜底，与真实仓库一致。
	todos, err := repo.ListTodos(ctx, ListOrderBy(TodoOrder{Field: TodoFieldTitle}), ListLimit(10))
	if err != nil {
		t.Fatalf("ListTodos() error = %v", err)
	}
	if len(todos) != 3 || todos[0].ID != ids[1] || todos[1].ID != ids[2] || todos[2].ID != ids[0] {
		t.Fatalf("ListTodos(tie order) = %+v, want id ascending", todos)
	}

	// 非法过滤字段/类型/操作符与排序字段均返回 invalid argument。
	invalidList := []ListOption{
		ListFilter(TodoFilter{Kind: FilterCompare, Field: "unknown", Op: OpEqual, Value: "x"}),
		ListFilter(TodoFilter{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: 1}),
		ListFilter(TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpEqual, Value: "bad"}),
		ListFilter(TodoFilter{Kind: FilterCompare, Field: TodoFieldID, Op: OpLessThan, Value: ids[0].String()}),
		ListFilter(TodoFilter{Kind: FilterCompare, Field: TodoFieldCompleted, Op: OpLessThan, Value: true}),
		ListFilter(TodoFilter{Kind: FilterCompare, Field: TodoFieldCreatedAt, Op: OpEqual, Value: "bad"}),
		ListFilter(TodoFilter{Kind: FilterKind(99)}),
		ListOrderBy(TodoOrder{Field: TodoFieldCompleted}),
	}
	for _, opt := range invalidList {
		if _, err := repo.ListTodos(ctx, opt); !errors.Is(err, ErrTodoInvalidArgument) {
			t.Fatalf("ListTodos(invalid option) error = %v, want invalid argument", err)
		}
	}
	// And/Or/Not 结构的非法子条件同样被拒绝。
	for _, filter := range []TodoFilter{
		{Kind: FilterAnd, Children: []TodoFilter{{Kind: FilterCompare, Field: "unknown"}}},
		{Kind: FilterOr, Children: []TodoFilter{{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: 1}}},
		{Kind: FilterNot, Child: &TodoFilter{Kind: FilterCompare, Field: "unknown"}},
	} {
		if _, err := repo.ListTodos(ctx, ListFilter(filter)); !errors.Is(err, ErrTodoInvalidArgument) {
			t.Fatalf("ListTodos(invalid tree) error = %v, want invalid argument", err)
		}
	}
	if _, err := repo.CreateTodo(ctx, nil); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("CreateTodo(nil) error = %v, want invalid argument", err)
	}
	if _, err := repo.UpdateTodo(ctx, uuid.Nil, TodoPatch{Title: stringPtrForTest("x")}); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("UpdateTodo(nil id) error = %v, want invalid argument", err)
	}
	if _, err := repo.UpdateTodo(ctx, ids[0], TodoPatch{}); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("UpdateTodo(empty patch) error = %v, want invalid argument", err)
	}

	// 软删除后记录隐藏，读取/更新/再次删除均返回 not found。
	if err := repo.DeleteTodo(ctx, ids[0]); err != nil {
		t.Fatalf("DeleteTodo() error = %v", err)
	}
	if _, err := repo.FindByID(ctx, ids[0]); !errors.Is(err, ErrTodoNotFound) {
		t.Fatalf("FindByID(deleted) error = %v, want not found", err)
	}
	if _, err := repo.UpdateTodo(ctx, ids[0], TodoPatch{Title: stringPtrForTest("y")}); !errors.Is(err, ErrTodoNotFound) {
		t.Fatalf("UpdateTodo(deleted) error = %v, want not found", err)
	}
	if err := repo.DeleteTodo(ctx, ids[0]); !errors.Is(err, ErrTodoNotFound) {
		t.Fatalf("DeleteTodo(deleted) error = %v, want not found", err)
	}
	todos, err = repo.ListTodos(ctx, ListLimit(10))
	if err != nil || len(todos) != 2 {
		t.Fatalf("ListTodos(after delete) len=%d err=%v, want 2", len(todos), err)
	}
}

func TestFakeTodoRepoCreatePreservesExplicitFields(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTodoRepo()
	id := uuid.MustParse("0190f5f0-0000-7000-8000-000000000055")
	createdAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	updatedAt := createdAt.Add(2 * time.Hour)
	created, err := repo.CreateTodo(ctx, &Todo{
		ID:        id,
		Title:     "explicit",
		Content:   "fields",
		Completed: true,
		Status:    TodoStatusDeleted,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if created.ID != id || created.Status != TodoStatusActive || !created.CreatedAt.Equal(createdAt) || !created.UpdatedAt.Equal(updatedAt) {
		t.Fatalf("CreateTodo() = %+v, want explicit id/timestamps preserved and status active", created)
	}
	got, err := repo.FindByID(ctx, id)
	if err != nil {
		t.Fatalf("FindByID(explicit) error = %v", err)
	}
	if got.ID != id || !got.CreatedAt.Equal(createdAt) || !got.UpdatedAt.Equal(updatedAt) || got.Status != TodoStatusActive {
		t.Fatalf("FindByID(explicit) = %+v", got)
	}
}

func stringPtrForTest(value string) *string { return &value }

func TestTodoUsecaseValidation(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTodoRepo()
	uc := NewTodoUsecase(repo)
	id := uuid.Must(uuid.NewV7())
	blankTitle := "  "
	title := "valid"

	if _, err := uc.GetTodo(ctx, uuid.Nil); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("GetTodo(nil id) error = %v, want invalid argument", err)
	}
	if _, err := uc.CreateTodo(ctx, nil); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("CreateTodo(nil) error = %v, want invalid argument", err)
	}
	if _, err := uc.CreateTodo(ctx, &Todo{Title: "  "}); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("CreateTodo(blank title) error = %v, want invalid argument", err)
	}
	if _, err := uc.UpdateTodo(ctx, uuid.Nil, TodoPatch{Title: &title}); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("UpdateTodo(nil id) error = %v, want invalid argument", err)
	}
	if _, err := uc.UpdateTodo(ctx, id, TodoPatch{}); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("UpdateTodo(empty patch) error = %v, want invalid argument", err)
	}
	if _, err := uc.UpdateTodo(ctx, id, TodoPatch{Title: &blankTitle}); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("UpdateTodo(blank title) error = %v, want invalid argument", err)
	}
	if err := uc.DeleteTodo(ctx, uuid.Nil); !errors.Is(err, ErrTodoInvalidArgument) {
		t.Fatalf("DeleteTodo(nil id) error = %v, want invalid argument", err)
	}

	// 校验必须在访问仓库之前拒绝请求。
	if repo.findCalls != 0 || repo.createCalls != 0 || repo.updateCalls != 0 || repo.deleteCalls != 0 {
		t.Fatalf("validation reached repo: %+v", repo)
	}
}

func TestTodoUsecaseLifecycle(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTodoRepo()
	uc := NewTodoUsecase(repo)

	created, err := uc.CreateTodo(ctx, &Todo{Title: "write tests", Content: "usecase"})
	if err != nil {
		t.Fatalf("CreateTodo() error = %v", err)
	}
	if created.ID == uuid.Nil || created.Status != TodoStatusActive {
		t.Fatalf("CreateTodo() = %+v", created)
	}

	got, err := uc.GetTodo(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetTodo() error = %v", err)
	}
	if got.Title != "write tests" {
		t.Fatalf("GetTodo() title = %q", got.Title)
	}

	title := "updated"
	completed := true
	updated, err := uc.UpdateTodo(ctx, created.ID, TodoPatch{Title: &title, Completed: &completed})
	if err != nil {
		t.Fatalf("UpdateTodo() error = %v", err)
	}
	if updated.Title != "updated" || !updated.Completed || updated.Content != "usecase" {
		t.Fatalf("UpdateTodo() = %+v", updated)
	}
	if updated.Status != TodoStatusActive || !updated.CreatedAt.Equal(created.CreatedAt) {
		t.Fatalf("UpdateTodo() changed readonly fields: %+v", updated)
	}

	// 显式零值 false 与空 content 必须被应用，其他字段保持不变。
	completed = false
	empty := ""
	updated, err = uc.UpdateTodo(ctx, created.ID, TodoPatch{Completed: &completed, Content: &empty})
	if err != nil {
		t.Fatalf("UpdateTodo(zero values) error = %v", err)
	}
	if updated.Completed || updated.Content != "" || updated.Title != "updated" {
		t.Fatalf("UpdateTodo(zero values) = %+v", updated)
	}

	// 不存在的 id 返回 not found。
	if _, err := uc.UpdateTodo(ctx, uuid.Must(uuid.NewV7()), TodoPatch{Title: &title}); !errors.Is(err, ErrTodoNotFound) {
		t.Fatalf("UpdateTodo(missing) error = %v, want not found", err)
	}
	content := "restored"
	updated, err = uc.UpdateTodo(ctx, created.ID, TodoPatch{Content: &content})
	if err != nil {
		t.Fatalf("UpdateTodo(content only) error = %v", err)
	}
	if updated.Content != "restored" || updated.Title != "updated" || updated.Completed {
		t.Fatalf("UpdateTodo(content only) = %+v", updated)
	}

	if err := uc.DeleteTodo(ctx, created.ID); err != nil {
		t.Fatalf("DeleteTodo() error = %v", err)
	}
	if _, err := uc.GetTodo(ctx, created.ID); !errors.Is(err, ErrTodoNotFound) {
		t.Fatalf("GetTodo(after delete) error = %v, want not found", err)
	}
	if err := uc.DeleteTodo(ctx, created.ID); !errors.Is(err, ErrTodoNotFound) {
		t.Fatalf("DeleteTodo(after delete) error = %v, want not found", err)
	}
}

func TestTodoUsecaseListOptionsApplyFilterSortAndPagination(t *testing.T) {
	ctx := context.Background()
	repo := newFakeTodoRepo()
	uc := NewTodoUsecase(repo)

	for _, todo := range []*Todo{
		{Title: "second", Content: "b"},
		{Title: "first", Content: "a"},
		{Title: "third", Content: "c"},
	} {
		if _, err := uc.CreateTodo(ctx, todo); err != nil {
			t.Fatalf("CreateTodo(%q) error = %v", todo.Title, err)
		}
	}

	filter := TodoFilter{
		Kind: FilterOr,
		Children: []TodoFilter{
			{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: "first"},
			{Kind: FilterCompare, Field: TodoFieldTitle, Op: OpEqual, Value: "third"},
		},
	}
	todos, err := uc.ListTodos(ctx,
		ListFilter(filter),
		ListOrderBy(TodoOrder{Field: TodoFieldTitle, Desc: true}),
		ListOffset(1),
		ListLimit(1),
	)
	if err != nil {
		t.Fatalf("ListTodos() error = %v", err)
	}
	if len(todos) != 1 || todos[0].Title != "first" {
		t.Fatalf("ListTodos() = %+v, want first (filtered,sorted,offset)", todos)
	}
	if repo.lastOptions.Filter.Kind != FilterOr || len(repo.lastOptions.Filter.Children) != 2 {
		t.Fatalf("filter forwarded = %+v", repo.lastOptions.Filter)
	}
	if len(repo.lastOptions.OrderBy) != 1 || repo.lastOptions.OrderBy[0] != (TodoOrder{Field: TodoFieldTitle, Desc: true}) {
		t.Fatalf("order_by forwarded = %+v", repo.lastOptions.OrderBy)
	}
	if repo.lastOptions.Offset != 1 || repo.lastOptions.Limit != 1 {
		t.Fatalf("pagination forwarded = %+v", repo.lastOptions)
	}

	// 偏移超出结果集返回空切片。
	todos, err = uc.ListTodos(ctx, ListFilter(filter), ListOffset(10), ListLimit(10))
	if err != nil {
		t.Fatalf("ListTodos(offset past end) error = %v", err)
	}
	if len(todos) != 0 {
		t.Fatalf("ListTodos(offset past end) = %+v, want empty", todos)
	}

	// 默认分页大小由用例归一后透传给仓库。
	repo.lastOptions = ListOptions{}
	if _, err := uc.ListTodos(ctx); err != nil {
		t.Fatalf("ListTodos(default) error = %v", err)
	}
	if repo.lastOptions.Limit != DefaultPageSize || repo.lastOptions.Offset != 0 {
		t.Fatalf("ListTodos(default) options = %+v, want default pagination", repo.lastOptions)
	}

	// 非法分页参数由用例在访问仓库前校验并返回 invalid argument。
	callsBefore := repo.listCalls
	for _, opt := range []ListOption{
		ListOffset(-1),
		ListLimit(0),
		ListLimit(MaxListLimit + 1),
	} {
		if _, err := uc.ListTodos(ctx, opt); !errors.Is(err, ErrTodoInvalidArgument) {
			t.Fatalf("ListTodos(invalid pagination) error = %v, want invalid argument", err)
		}
	}
	if repo.listCalls != callsBefore {
		t.Fatalf("invalid ListTodos reached repo: calls=%d, want %d", repo.listCalls, callsBefore)
	}
}

func TestTodoErrors(t *testing.T) {
	cause := errors.New("cause")
	conflict := ErrTodoConflict.WithCause(cause)
	if !errors.Is(conflict, ErrTodoConflict) || !errors.Is(conflict, cause) {
		t.Fatalf("ErrTodoConflict.WithCause() = %v, want match error and cause", conflict)
	}
	if conflict.Code() != 409 || conflict.Reason() != "TODO_CONFLICT" {
		t.Fatalf("ErrTodoConflict code/reason = %d/%q", conflict.Code(), conflict.Reason())
	}
	unavailable := ErrTodoUnavailable.WithCause(cause)
	if !errors.Is(unavailable, ErrTodoUnavailable) || !errors.Is(unavailable, cause) {
		t.Fatalf("ErrTodoUnavailable.WithCause() = %v, want match error and cause", unavailable)
	}
	if unavailable.Code() != 503 || unavailable.Reason() != "TODO_UNAVAILABLE" {
		t.Fatalf("ErrTodoUnavailable code/reason = %d/%q", unavailable.Code(), unavailable.Reason())
	}
}

func TestTodoUsecasePropagatesRepoErrors(t *testing.T) {
	ctx := context.Background()
	repoErr := errors.New("storage unavailable")
	repo := newFakeTodoRepo()
	repo.err = repoErr
	uc := NewTodoUsecase(repo)
	title := "valid"

	if _, err := uc.GetTodo(ctx, uuid.Must(uuid.NewV7())); !errors.Is(err, repoErr) {
		t.Fatalf("GetTodo() error = %v, want repo error", err)
	}
	if _, err := uc.ListTodos(ctx); !errors.Is(err, repoErr) {
		t.Fatalf("ListTodos() error = %v, want repo error", err)
	}
	if _, err := uc.CreateTodo(ctx, &Todo{Title: "valid"}); !errors.Is(err, repoErr) {
		t.Fatalf("CreateTodo() error = %v, want repo error", err)
	}
	if _, err := uc.UpdateTodo(ctx, uuid.Must(uuid.NewV7()), TodoPatch{Title: &title}); !errors.Is(err, repoErr) {
		t.Fatalf("UpdateTodo() error = %v, want repo error", err)
	}
	if err := uc.DeleteTodo(ctx, uuid.Must(uuid.NewV7())); !errors.Is(err, repoErr) {
		t.Fatalf("DeleteTodo() error = %v, want repo error", err)
	}
}
