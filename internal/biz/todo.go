package biz

import (
	"context"
	"strings"
	"time"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/pkg/errs"

	"github.com/google/uuid"
)

const (
	// DefaultPageSize 是列表请求未指定分页大小时的默认值。
	DefaultPageSize = 20
	// MaxPageSize 是单个列表请求允许的最大分页大小。
	MaxPageSize = 1000
	// MaxListLimit 是内部列表查询允许的最大 Limit。service 为判断是否还有下一页
	// 会在 MaxPageSize 基础上多取一条，因此上限为 MaxPageSize+1。
	MaxListLimit = MaxPageSize + 1
)

// Todo 过滤与排序字段常量，service 与 data 共用，避免各层重复硬编码。
const (
	TodoFieldID        = "id"
	TodoFieldTitle     = "title"
	TodoFieldContent   = "content"
	TodoFieldCompleted = "completed"
	TodoFieldCreatedAt = "created_at"
	TodoFieldUpdatedAt = "updated_at"
)

var (
	// ErrTodoNotFound 在 Todo 不存在时返回。
	ErrTodoNotFound = errs.NotFound(v1.ErrorReason_TODO_NOT_FOUND.String(), "todo not found")
	// ErrTodoInvalidArgument 在 Todo 请求非法时返回。
	ErrTodoInvalidArgument = errs.BadRequest(v1.ErrorReason_TODO_INVALID_ARGUMENT.String(), "invalid todo argument")
	// ErrTodoConflict 在 Todo 违反唯一/约束条件时返回。
	ErrTodoConflict = errs.Conflict(v1.ErrorReason_TODO_CONFLICT.String(), "todo conflict")
	// ErrTodoUnavailable 在 Todo 存储连接不可用时返回。
	ErrTodoUnavailable = errs.ServiceUnavailable(v1.ErrorReason_TODO_UNAVAILABLE.String(), "todo storage unavailable")
	// ErrTodoInternal 在 Todo 存储操作失败时返回。
	ErrTodoInternal = errs.InternalServer(v1.ErrorReason_TODO_INTERNAL_ERROR.String(), "todo storage operation failed")
)

// TodoStatus 表示 Todo 的生命周期状态。取值与 API 枚举一致，便于直接映射。
type TodoStatus int32

const (
	// TodoStatusUnspecified 是零值，不会被持久化。
	TodoStatusUnspecified TodoStatus = 0
	// TodoStatusActive 表示有效 Todo。
	TodoStatusActive TodoStatus = 1
	// TodoStatusDeleted 表示软删除的 Todo。记录会保留，但从读取结果中隐藏。
	TodoStatusDeleted TodoStatus = 2
)

// Todo 是 Todo 领域模型。
type Todo struct {
	ID        uuid.UUID
	Title     string
	Content   string
	Completed bool
	Status    TodoStatus
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TodoPatch 只描述允许更新的可变字段；nil 表示该字段不修改。
type TodoPatch struct {
	Title     *string
	Content   *string
	Completed *bool
}

// IsEmpty 报告补丁是否没有任何字段。
func (p TodoPatch) IsEmpty() bool {
	return p.Title == nil && p.Content == nil && p.Completed == nil
}

// FilterKind 是领域过滤树的节点类型。
type FilterKind int

const (
	// FilterAnd 表示所有子条件同时满足；无子条件时视为匹配。
	FilterAnd FilterKind = iota + 1
	// FilterOr 表示任一子条件满足。
	FilterOr
	// FilterNot 表示对子条件取反。
	FilterNot
	// FilterCompare 表示单字段比较。
	FilterCompare
)

// FilterOp 是领域过滤比较运算符。
type FilterOp int

const (
	// OpEqual 表示相等。
	OpEqual FilterOp = iota + 1
	// OpNotEqual 表示不相等。
	OpNotEqual
	// OpLessThan 表示小于。
	OpLessThan
	// OpLessThanOrEqual 表示小于等于。
	OpLessThanOrEqual
	// OpGreaterThan 表示大于。
	OpGreaterThan
	// OpGreaterThanOrEqual 表示大于等于。
	OpGreaterThanOrEqual
)

// TodoFilter 是与存储无关的 Todo 过滤表达式；零值表示不过滤。
type TodoFilter struct {
	Kind     FilterKind
	Children []TodoFilter
	Child    *TodoFilter
	Field    string
	Op       FilterOp
	Value    any
}

// IsZero 报告过滤器是否可以跳过。
func (f TodoFilter) IsZero() bool {
	return f.Kind == 0
}

// Match 在内存中评估过滤表达式，供用例与测试替身共享过滤语义。
func (f TodoFilter) Match(todo *Todo) bool {
	if f.IsZero() {
		return true
	}
	if todo == nil {
		return false
	}
	switch f.Kind {
	case FilterAnd:
		for _, child := range f.Children {
			if !child.Match(todo) {
				return false
			}
		}
		return true
	case FilterOr:
		for _, child := range f.Children {
			if child.Match(todo) {
				return true
			}
		}
		return false
	case FilterNot:
		return f.Child != nil && !f.Child.Match(todo)
	case FilterCompare:
		return matchCompare(f, todo)
	default:
		return false
	}
}

func matchCompare(f TodoFilter, todo *Todo) bool {
	switch f.Field {
	case TodoFieldID:
		value, ok := f.Value.(string)
		if !ok {
			return false
		}
		if f.Op != OpEqual && f.Op != OpNotEqual {
			return false
		}
		id, err := uuid.Parse(value)
		if err != nil {
			return false
		}
		if f.Op == OpEqual {
			return todo.ID == id
		}
		return todo.ID != id
	case TodoFieldTitle:
		value, ok := f.Value.(string)
		if !ok {
			return false
		}
		return compareString(todo.Title, value, f.Op)
	case TodoFieldContent:
		value, ok := f.Value.(string)
		if !ok {
			return false
		}
		return compareString(todo.Content, value, f.Op)
	case TodoFieldCompleted:
		value, ok := f.Value.(bool)
		if !ok {
			return false
		}
		switch f.Op {
		case OpEqual:
			return todo.Completed == value
		case OpNotEqual:
			return todo.Completed != value
		default:
			return false
		}
	case TodoFieldCreatedAt:
		value, ok := f.Value.(time.Time)
		if !ok {
			return false
		}
		return compareTime(todo.CreatedAt, value, f.Op)
	case TodoFieldUpdatedAt:
		value, ok := f.Value.(time.Time)
		if !ok {
			return false
		}
		return compareTime(todo.UpdatedAt, value, f.Op)
	default:
		return false
	}
}

func compareString(left, right string, op FilterOp) bool {
	switch op {
	case OpEqual:
		return left == right
	case OpNotEqual:
		return left != right
	case OpLessThan:
		return left < right
	case OpLessThanOrEqual:
		return left <= right
	case OpGreaterThan:
		return left > right
	case OpGreaterThanOrEqual:
		return left >= right
	default:
		return false
	}
}

func compareTime(left, right time.Time, op FilterOp) bool {
	switch op {
	case OpEqual:
		return left.Equal(right)
	case OpNotEqual:
		return !left.Equal(right)
	case OpLessThan:
		return left.Before(right)
	case OpLessThanOrEqual:
		return !left.After(right)
	case OpGreaterThan:
		return left.After(right)
	case OpGreaterThanOrEqual:
		return !left.Before(right)
	default:
		return false
	}
}

// TodoOrder 是单个排序字段。
type TodoOrder struct {
	Field string
	Desc  bool
}

// IsValidTodoFilterField 报告字段是否可用于过滤。
func IsValidTodoFilterField(field string) bool {
	switch field {
	case TodoFieldID, TodoFieldTitle, TodoFieldContent, TodoFieldCompleted,
		TodoFieldCreatedAt, TodoFieldUpdatedAt:
		return true
	default:
		return false
	}
}

// IsValidTodoOrderField 报告字段是否可用于排序。
func IsValidTodoOrderField(field string) bool {
	switch field {
	case TodoFieldID, TodoFieldTitle, TodoFieldCreatedAt, TodoFieldUpdatedAt:
		return true
	default:
		return false
	}
}

// NormalizePageSize 将未设置的分页大小归一为默认值，并限制最大值。
func NormalizePageSize(pageSize int32) int {
	if pageSize <= 0 {
		return DefaultPageSize
	}
	if pageSize > MaxPageSize {
		return MaxPageSize
	}
	return int(pageSize)
}

//go:generate go tool mockgen -source=todo.go -destination=mocks/mock_todo.go -package mocks

// TodoRepo 是 Todo 仓库接口。
type TodoRepo interface {
	FindByID(context.Context, uuid.UUID) (*Todo, error)
	ListTodos(context.Context, ...ListOption) ([]*Todo, error)
	CreateTodo(context.Context, *Todo) (*Todo, error)
	UpdateTodo(context.Context, uuid.UUID, TodoPatch) (*Todo, error)
	DeleteTodo(context.Context, uuid.UUID) error
}

// ListOption 配置 Todo 列表查询。
type ListOption func(*ListOptions)

// ListOptions 是 Todo 列表查询选项，只包含领域类型，不依赖 AIP 或存储原语。
type ListOptions struct {
	Filter  TodoFilter
	OrderBy []TodoOrder
	Offset  int
	Limit   int
}

// ListFilter 设置领域过滤表达式。
func ListFilter(filter TodoFilter) ListOption {
	return func(o *ListOptions) {
		o.Filter = filter
	}
}

// ListOrderBy 设置领域排序字段。
func ListOrderBy(orders ...TodoOrder) ListOption {
	return func(o *ListOptions) {
		o.OrderBy = append([]TodoOrder(nil), orders...)
	}
}

// ListOffset 设置偏移量。
func ListOffset(offset int) ListOption {
	return func(o *ListOptions) {
		o.Offset = offset
	}
}

// ListLimit 设置数量限制。
func ListLimit(limit int) ListOption {
	return func(o *ListOptions) {
		o.Limit = limit
	}
}

// NormalizeListOptions 应用选项、填充默认分页大小并校验分页参数与上限。
func NormalizeListOptions(opts ...ListOption) (ListOptions, error) {
	options := ListOptions{Limit: DefaultPageSize}
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}
	if options.Offset < 0 || options.Limit <= 0 || options.Limit > MaxListLimit {
		return ListOptions{}, ErrTodoInvalidArgument
	}
	return options, nil
}

// TodoUsecase 是 Todo 用例。
type TodoUsecase struct {
	repo TodoRepo
}

// NewTodoUsecase 创建 Todo 用例。
func NewTodoUsecase(repo TodoRepo) *TodoUsecase {
	return &TodoUsecase{repo: repo}
}

// GetTodo 按 ID 返回 Todo。
func (uc *TodoUsecase) GetTodo(ctx context.Context, id uuid.UUID) (*Todo, error) {
	if id == uuid.Nil {
		return nil, ErrTodoInvalidArgument
	}
	return uc.repo.FindByID(ctx, id)
}

// ListTodos 列出 Todo。用例在访问仓库前统一归一选项并校验分页上限。
func (uc *TodoUsecase) ListTodos(ctx context.Context, opts ...ListOption) ([]*Todo, error) {
	options, err := NormalizeListOptions(opts...)
	if err != nil {
		return nil, err
	}
	return uc.repo.ListTodos(ctx,
		ListFilter(options.Filter),
		ListOrderBy(options.OrderBy...),
		ListOffset(options.Offset),
		ListLimit(options.Limit),
	)
}

// CreateTodo 创建 Todo。
func (uc *TodoUsecase) CreateTodo(ctx context.Context, todo *Todo) (*Todo, error) {
	if err := validateTodo(todo); err != nil {
		return nil, err
	}
	return uc.repo.CreateTodo(ctx, todo)
}

// UpdateTodo 按补丁更新 Todo 可变字段，由仓库原子执行。
func (uc *TodoUsecase) UpdateTodo(ctx context.Context, id uuid.UUID, patch TodoPatch) (*Todo, error) {
	if id == uuid.Nil || patch.IsEmpty() {
		return nil, ErrTodoInvalidArgument
	}
	if patch.Title != nil && strings.TrimSpace(*patch.Title) == "" {
		return nil, ErrTodoInvalidArgument
	}
	return uc.repo.UpdateTodo(ctx, id, patch)
}

// DeleteTodo 软删除 Todo。
func (uc *TodoUsecase) DeleteTodo(ctx context.Context, id uuid.UUID) error {
	if id == uuid.Nil {
		return ErrTodoInvalidArgument
	}
	return uc.repo.DeleteTodo(ctx, id)
}

func validateTodo(todo *Todo) error {
	if todo == nil || strings.TrimSpace(todo.Title) == "" {
		return ErrTodoInvalidArgument
	}
	return nil
}
