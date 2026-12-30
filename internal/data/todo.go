package data

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"reflect"
	"strings"
	"time"

	"kratos-wsx-layout/internal/biz"
	"kratos-wsx-layout/internal/data/ent"
	"kratos-wsx-layout/internal/data/ent/predicate"
	"kratos-wsx-layout/internal/data/ent/todo"
	"kratos-wsx-layout/internal/pkg/database/dberr"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/google/uuid"
)

// data 层拥有的持久化状态常量，取值与 biz 状态常量保持一致。
const (
	todoStatusActive  int32 = int32(biz.TodoStatusActive)
	todoStatusDeleted int32 = int32(biz.TodoStatusDeleted)
)

// 明确表示数据库无法建立或维持连接的 dberr 基础设施 sentinel。与之相对，
// ErrNilContext/ErrInvalidTimeout/ErrPlaceholderMismatch/ErrEmptySQL 等属于
// 调用方编程或参数校验错误，不应被误判为 503，仍归入 ErrTodoInternal。
var unavailableDatabaseErrors = []error{
	dberr.ErrNilConfig,
	dberr.ErrNilDB,
	dberr.ErrUnsupportedDBType,
	dberr.ErrInvalidPoolConfig,
	dberr.ErrEmptyDSN,
	dberr.ErrInvalidDSN,
}

func mapRepoError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ent.IsNotFound(err) {
		return biz.ErrTodoNotFound
	}
	if ent.IsConstraintError(err) {
		return biz.ErrTodoConflict.WithCause(err)
	}
	if isUnavailableError(err) {
		return biz.ErrTodoUnavailable.WithCause(err)
	}
	return biz.ErrTodoInternal.WithCause(err)
}

func isUnavailableError(err error) bool {
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	for _, sentinel := range unavailableDatabaseErrors {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

func toBizStatus(status int32) biz.TodoStatus {
	switch status {
	case todoStatusActive:
		return biz.TodoStatusActive
	case todoStatusDeleted:
		return biz.TodoStatusDeleted
	default:
		return biz.TodoStatusUnspecified
	}
}

func fromBizStatus(status biz.TodoStatus) int32 {
	switch status {
	case biz.TodoStatusActive:
		return todoStatusActive
	case biz.TodoStatusDeleted:
		return todoStatusDeleted
	default:
		return int32(biz.TodoStatusUnspecified)
	}
}

// newTodo 将领域 Todo（DO）转换为 Ent 持久化对象（PO），供写入路径使用。
func newTodo(do *biz.Todo) *ent.Todo {
	if do == nil {
		return nil
	}
	return &ent.Todo{
		ID:        do.ID,
		Title:     do.Title,
		Content:   do.Content,
		Completed: do.Completed,
		Status:    fromBizStatus(do.Status),
		CreatedAt: do.CreatedAt,
		UpdatedAt: do.UpdatedAt,
	}
}

// toBiz 将持久化 Todo（PO）转换为领域表示（DO）。
func toBiz(po *ent.Todo) *biz.Todo {
	if po == nil {
		return nil
	}
	return &biz.Todo{
		ID:        po.ID,
		Title:     po.Title,
		Content:   po.Content,
		Completed: po.Completed,
		Status:    toBizStatus(po.Status),
		CreatedAt: po.CreatedAt,
		UpdatedAt: po.UpdatedAt,
	}
}

type todoRepo struct {
	data *Data
}

// NewTodoRepo 创建 TodoRepo 实例。
func NewTodoRepo(data *Data) biz.TodoRepo {
	return &todoRepo{data: data}
}

// FindByID 查询未软删除的 Todo 并映射驱动错误。
func (r *todoRepo) FindByID(ctx context.Context, id uuid.UUID) (*biz.Todo, error) {
	po, err := r.data.db.Todo.Query().
		Where(todo.IDEQ(id), todo.StatusEQ(todoStatusActive)).
		Only(ctx)
	if err != nil {
		return nil, mapRepoError(err)
	}
	return toBiz(po), nil
}

// ListTodos 按领域过滤/排序/分页选项查询 Todo 列表。
//
// 过滤树与排序在 data 层转换为 Ent predicate/order；调用方传入的类型不匹配、
// 未知字段或不支持的运算符会返回 biz.ErrTodoInvalidArgument。查询保持 Ent
// 单一 ORM 边界，复杂报表应通过 Data.DB() / Data.Database() 在 data 层内部执行。
func (r *todoRepo) ListTodos(ctx context.Context, opts ...biz.ListOption) ([]*biz.Todo, error) {
	options, err := biz.NormalizeListOptions(opts...)
	if err != nil {
		return nil, err
	}
	query := r.data.db.Todo.Query().Where(todo.StatusEQ(todoStatusActive))
	if !options.Filter.IsZero() {
		filterPredicate, err := buildTodoFilter(options.Filter)
		if err != nil {
			return nil, err
		}
		if filterPredicate != nil {
			query = query.Where(filterPredicate)
		}
	}
	// Offset 分页需要全序，因此始终保证 id 出现在最后一个排序键（调用方已指定
	// id 排序时不重复追加）。UUIDv7 按时间有序，未指定排序时单独使用 id 是合理默认值。
	orderOptions, err := buildTodoOrders(options.OrderBy)
	if err != nil {
		return nil, err
	}
	pos, err := query.
		Order(orderOptions...).
		Offset(options.Offset).
		Limit(options.Limit).
		All(ctx)
	if err != nil {
		return nil, mapRepoError(err)
	}
	todos := make([]*biz.Todo, 0, len(pos))
	for _, po := range pos {
		todos = append(todos, toBiz(po))
	}
	return todos, nil
}

func falseTodoPredicate() predicate.Todo {
	return func(s *entsql.Selector) {
		s.Where(entsql.P().False())
	}
}

func buildTodoFilter(f biz.TodoFilter) (predicate.Todo, error) {
	if f.IsZero() {
		return nil, nil
	}
	switch f.Kind {
	case biz.FilterAnd:
		predicates := make([]predicate.Todo, 0, len(f.Children))
		for _, child := range f.Children {
			p, err := buildTodoFilter(child)
			if err != nil {
				return nil, err
			}
			if p != nil {
				predicates = append(predicates, p)
			}
		}
		switch len(predicates) {
		case 0:
			return nil, nil
		case 1:
			return predicates[0], nil
		default:
			return todo.And(predicates...), nil
		}
	case biz.FilterOr:
		if len(f.Children) == 0 {
			return falseTodoPredicate(), nil
		}
		predicates := make([]predicate.Todo, 0, len(f.Children))
		anyTrue := false
		for _, child := range f.Children {
			p, err := buildTodoFilter(child)
			if err != nil {
				return nil, err
			}
			// 任一子条件为空真（不过滤）时整个 OR 恒真；仍需先递归校验其余
			// 子节点，保证与 biz/service 假仓库的非法字段校验一致。
			if p == nil {
				anyTrue = true
				continue
			}
			predicates = append(predicates, p)
		}
		if anyTrue {
			return nil, nil
		}
		if len(predicates) == 1 {
			return predicates[0], nil
		}
		return todo.Or(predicates...), nil
	case biz.FilterNot:
		if f.Child == nil {
			return falseTodoPredicate(), nil
		}
		p, err := buildTodoFilter(*f.Child)
		if err != nil {
			return nil, err
		}
		if p == nil {
			return falseTodoPredicate(), nil
		}
		return todo.Not(p), nil
	case biz.FilterCompare:
		return buildTodoCompare(f.Field, f.Op, f.Value)
	default:
		return nil, biz.ErrTodoInvalidArgument
	}
}

func buildTodoCompare(field string, op biz.FilterOp, value any) (predicate.Todo, error) {
	switch field {
	case biz.TodoFieldID:
		text, ok := value.(string)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		id, err := uuid.Parse(text)
		if err != nil {
			return nil, biz.ErrTodoInvalidArgument
		}
		switch op {
		case biz.OpEqual:
			return todo.IDEQ(id), nil
		case biz.OpNotEqual:
			return todo.IDNEQ(id), nil
		default:
			return nil, biz.ErrTodoInvalidArgument
		}
	case biz.TodoFieldTitle:
		text, ok := value.(string)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		return comparePredicate(op, text,
			todo.TitleEQ, todo.TitleNEQ, todo.TitleLT, todo.TitleLTE, todo.TitleGT, todo.TitleGTE)
	case biz.TodoFieldContent:
		text, ok := value.(string)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		return comparePredicate(op, text,
			todo.ContentEQ, todo.ContentNEQ, todo.ContentLT, todo.ContentLTE, todo.ContentGT, todo.ContentGTE)
	case biz.TodoFieldCompleted:
		flag, ok := value.(bool)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		switch op {
		case biz.OpEqual:
			return todo.CompletedEQ(flag), nil
		case biz.OpNotEqual:
			return todo.CompletedNEQ(flag), nil
		default:
			return nil, biz.ErrTodoInvalidArgument
		}
	case biz.TodoFieldCreatedAt:
		ts, ok := value.(time.Time)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		return comparePredicate(op, ts,
			todo.CreatedAtEQ, todo.CreatedAtNEQ, todo.CreatedAtLT, todo.CreatedAtLTE, todo.CreatedAtGT, todo.CreatedAtGTE)
	case biz.TodoFieldUpdatedAt:
		ts, ok := value.(time.Time)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		return comparePredicate(op, ts,
			todo.UpdatedAtEQ, todo.UpdatedAtNEQ, todo.UpdatedAtLT, todo.UpdatedAtLTE, todo.UpdatedAtGT, todo.UpdatedAtGTE)
	default:
		return nil, biz.ErrTodoInvalidArgument
	}
}

func comparePredicate[T any](
	op biz.FilterOp,
	value T,
	eq, neq, lt, lte, gt, gte func(T) predicate.Todo,
) (predicate.Todo, error) {
	switch op {
	case biz.OpEqual:
		return eq(value), nil
	case biz.OpNotEqual:
		return neq(value), nil
	case biz.OpLessThan:
		return lt(value), nil
	case biz.OpLessThanOrEqual:
		return lte(value), nil
	case biz.OpGreaterThan:
		return gt(value), nil
	case biz.OpGreaterThanOrEqual:
		return gte(value), nil
	default:
		return nil, biz.ErrTodoInvalidArgument
	}
}

func buildTodoOrders(orders []biz.TodoOrder) ([]todo.OrderOption, error) {
	result := make([]todo.OrderOption, 0, len(orders)+1)
	hasID := false
	for _, order := range orders {
		if !biz.IsValidTodoOrderField(order.Field) {
			return nil, biz.ErrTodoInvalidArgument
		}
		termOptions := make([]entsql.OrderTermOption, 0, 1)
		if order.Desc {
			termOptions = append(termOptions, entsql.OrderDesc())
		}
		switch order.Field {
		case biz.TodoFieldID:
			hasID = true
			result = append(result, todo.ByID(termOptions...))
		case biz.TodoFieldTitle:
			result = append(result, todo.ByTitle(termOptions...))
		case biz.TodoFieldCreatedAt:
			result = append(result, todo.ByCreatedAt(termOptions...))
		case biz.TodoFieldUpdatedAt:
			result = append(result, todo.ByUpdatedAt(termOptions...))
		}
	}
	if !hasID {
		result = append(result, todo.ByID())
	}
	return result, nil
}

// applyTodoPO 将 newTodo 转换出的 PO 全部字段写入 Ent Create builder，新增
// DO/PO 字段时无需在 CreateTodo 逐项补 Set*，避免遗漏字段赋值。零值 ID 与
// 时间戳保持未设置，以便沿用 Ent schema 的服务端默认生成。
func applyTodoPO(create *ent.TodoCreate, po *ent.Todo) {
	mutation := create.Mutation()
	value := reflect.ValueOf(*po)
	typ := value.Type()
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		column, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		// 生成代码的 Mutation.SetField 不处理 ID，需通过 create.SetID 显式设置。
		if column == todo.FieldID {
			continue
		}
		switch column {
		case todo.FieldCreatedAt:
			if po.CreatedAt.IsZero() {
				continue
			}
		case todo.FieldUpdatedAt:
			if po.UpdatedAt.IsZero() {
				continue
			}
		}
		_ = mutation.SetField(column, value.Field(i).Interface())
	}
	if po.ID != uuid.Nil {
		create.SetID(po.ID)
	}
}

// CreateTodo 持久化新的 Todo。写入路径统一通过 newTodo 构造 PO 再整体写入
// Ent builder，保留调用方显式提供的非零 ID 与时间戳；缺失字段交给 Ent schema
// 默认值，status 始终强制为 active。
func (r *todoRepo) CreateTodo(ctx context.Context, t *biz.Todo) (*biz.Todo, error) {
	po := newTodo(t)
	if po == nil {
		return nil, biz.ErrTodoInvalidArgument
	}
	po.Status = todoStatusActive
	create := r.data.db.Todo.Create()
	applyTodoPO(create, po)
	created, err := create.Save(ctx)
	if err != nil {
		return nil, mapRepoError(err)
	}
	return toBiz(created), nil
}

// UpdateTodo 使用单次原子 UPDATE 更新 Todo 可变字段，仅设置 patch 中非 nil 的字段。
func (r *todoRepo) UpdateTodo(ctx context.Context, id uuid.UUID, patch biz.TodoPatch) (*biz.Todo, error) {
	if id == uuid.Nil || patch.IsEmpty() {
		return nil, biz.ErrTodoInvalidArgument
	}
	update := r.data.db.Todo.UpdateOneID(id).
		Where(todo.StatusEQ(todoStatusActive))
	if patch.Title != nil {
		update = update.SetTitle(*patch.Title)
	}
	if patch.Content != nil {
		update = update.SetContent(*patch.Content)
	}
	if patch.Completed != nil {
		update = update.SetCompleted(*patch.Completed)
	}
	po, err := update.Save(ctx)
	if err != nil {
		return nil, mapRepoError(err)
	}
	return toBiz(po), nil
}

// DeleteTodo 通过将 status 改为 deleted 实现软删除。记录会保留以便审计，
// 所有读取路径都会将其过滤掉。
func (r *todoRepo) DeleteTodo(ctx context.Context, id uuid.UUID) error {
	affected, err := r.data.db.Todo.Update().
		Where(todo.IDEQ(id), todo.StatusEQ(todoStatusActive)).
		SetStatus(todoStatusDeleted).
		Save(ctx)
	if err != nil {
		return mapRepoError(err)
	}
	if affected == 0 {
		return biz.ErrTodoNotFound
	}
	return nil
}
