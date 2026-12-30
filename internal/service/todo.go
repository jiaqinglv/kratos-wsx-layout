package service

import (
	"context"
	"errors"
	"io"
	"strings"

	v1 "kratos-wsx-layout/api/todo/v1"
	"kratos-wsx-layout/internal/biz"

	"buf.build/go/protovalidate"
	"github.com/google/uuid"
	"go.einride.tech/aip/filtering"
	"go.einride.tech/aip/ordering"
	"go.einride.tech/aip/pagination"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// TodoService 是 Todo 服务。
type TodoService struct {
	v1.UnimplementedTodoServiceServer

	uc *biz.TodoUsecase
}

// NewTodoService 创建 Todo 服务。
func NewTodoService(uc *biz.TodoUsecase) *TodoService {
	return &TodoService{uc: uc}
}

// todoListRequest 是 List/Watch 共用的过滤、排序与分页请求契约。
type todoListRequest interface {
	pagination.Request
	GetFilter() string
	GetOrderBy() string
}

// todoListParams 是解析并校验后的领域列表查询参数。
type todoListParams struct {
	filter    biz.TodoFilter
	orders    []biz.TodoOrder
	pageSize  int
	offset    int
	pageToken pagination.PageToken
}

// parseTodoListParams 统一解析 ListTodos 与 WatchTodos 的 filter、order_by 和分页参数。
func parseTodoListParams(req todoListRequest) (todoListParams, error) {
	declarations, err := todoFilterDeclarations()
	if err != nil {
		return todoListParams{}, err
	}
	parsedFilter, err := filtering.ParseFilter(req, declarations)
	if err != nil {
		return todoListParams{}, biz.ErrTodoInvalidArgument
	}
	filter, err := convertTodoFilter(parsedFilter)
	if err != nil {
		return todoListParams{}, err
	}
	pageToken, err := pagination.ParsePageToken(req)
	if err != nil {
		return todoListParams{}, biz.ErrTodoInvalidArgument
	}
	orderBy, err := ordering.ParseOrderBy(req)
	if err != nil {
		return todoListParams{}, biz.ErrTodoInvalidArgument
	}
	orders, err := convertTodoOrderBy(orderBy)
	if err != nil {
		return todoListParams{}, err
	}
	return todoListParams{
		filter:    filter,
		orders:    orders,
		pageSize:  biz.NormalizePageSize(req.GetPageSize()),
		offset:    int(pageToken.Offset),
		pageToken: pageToken,
	}, nil
}

// convertTodoOrderBy 校验 AIP 排序字段并转译为业务排序结构。
func convertTodoOrderBy(orderBy ordering.OrderBy) ([]biz.TodoOrder, error) {
	orders := make([]biz.TodoOrder, 0, len(orderBy.Fields))
	for _, field := range orderBy.Fields {
		if !biz.IsValidTodoOrderField(field.Path) {
			return nil, biz.ErrTodoInvalidArgument
		}
		orders = append(orders, biz.TodoOrder{Field: field.Path, Desc: field.Desc})
	}
	return orders, nil
}

// CreateTodo 创建 Todo 项。
func (s *TodoService) CreateTodo(ctx context.Context, req *v1.CreateTodoRequest) (*v1.Todo, error) {
	in := convertTodo(req.GetTodo())
	todo, err := s.uc.CreateTodo(ctx, in)
	if err != nil {
		return nil, err
	}
	return convertTodoReply(todo), nil
}

// GetTodo 按 ID 返回 Todo 项。
func (s *TodoService) GetTodo(ctx context.Context, req *v1.GetTodoRequest) (*v1.Todo, error) {
	id, err := parseTodoID(req.GetId())
	if err != nil {
		return nil, err
	}
	todo, err := s.uc.GetTodo(ctx, id)
	if err != nil {
		return nil, err
	}
	return convertTodoReply(todo), nil
}

// ListTodos 列出 Todo 项。
func (s *TodoService) ListTodos(ctx context.Context, req *v1.ListTodosRequest) (*v1.TodoSet, error) {
	params, err := parseTodoListParams(req)
	if err != nil {
		return nil, err
	}
	todos, err := s.uc.ListTodos(ctx,
		biz.ListFilter(params.filter),
		biz.ListOrderBy(params.orders...),
		// 多取一条用于判断是否还有下一页，避免在恰好满页时返回无效令牌。
		biz.ListLimit(params.pageSize+1),
		biz.ListOffset(params.offset),
	)
	if err != nil {
		return nil, err
	}
	hasMore := len(todos) > params.pageSize
	if hasMore {
		todos = todos[:params.pageSize]
	}
	set := &v1.TodoSet{
		Todos: make([]*v1.Todo, 0, len(todos)),
	}
	if hasMore {
		nextReq := &v1.ListTodosRequest{PageSize: int32(params.pageSize), PageToken: req.GetPageToken()}
		set.NextPageToken = params.pageToken.Next(nextReq).String()
	}
	for _, todo := range todos {
		set.Todos = append(set.Todos, convertTodoReply(todo))
	}
	return set, nil
}

// UpdateTodo 更新 Todo 项。
func (s *TodoService) UpdateTodo(ctx context.Context, req *v1.UpdateTodoRequest) (*v1.Todo, error) {
	todo := req.GetTodo()
	if todo == nil {
		return nil, biz.ErrTodoInvalidArgument
	}
	id, err := parseTodoID(todo.GetId())
	if err != nil {
		return nil, err
	}
	patch, err := buildTodoPatch(todo, req.GetUpdateMask().GetPaths())
	if err != nil {
		return nil, err
	}
	updated, err := s.uc.UpdateTodo(ctx, id, patch)
	if err != nil {
		return nil, err
	}
	return convertTodoReply(updated), nil
}

// DeleteTodo 软删除 Todo 项。
func (s *TodoService) DeleteTodo(ctx context.Context, req *v1.DeleteTodoRequest) (*emptypb.Empty, error) {
	id, err := parseTodoID(req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.uc.DeleteTodo(ctx, id); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

// WatchTodos 从服务端向客户端流式发送一页 Todo 快照（action 为 "snapshot"），
// 发送完毕后结束流；它不订阅后续变更事件。
func (s *TodoService) WatchTodos(req *v1.WatchTodosRequest, stream v1.TodoService_WatchTodosServer) error {
	params, err := parseTodoListParams(req)
	if err != nil {
		return err
	}
	todos, err := s.uc.ListTodos(stream.Context(),
		biz.ListFilter(params.filter),
		biz.ListOrderBy(params.orders...),
		biz.ListLimit(params.pageSize),
		biz.ListOffset(params.offset),
	)
	if err != nil {
		return err
	}
	for _, todo := range todos {
		if err := stream.Send(newTodoEvent("snapshot", convertTodoReply(todo))); err != nil {
			return err
		}
	}
	return nil
}

// SyncTodos 双向交换 Todo 变更。
func (s *TodoService) SyncTodos(stream v1.TodoService_SyncTodosServer) error {
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := protovalidate.Validate(req); err != nil {
			return biz.ErrTodoInvalidArgument
		}
		var event *v1.TodoEvent
		switch strings.ToLower(req.GetAction()) {
		case "create":
			todo, err := s.CreateTodo(stream.Context(), &v1.CreateTodoRequest{Todo: req.GetTodo()})
			if err != nil {
				return err
			}
			event = newTodoEvent("created", todo)
		case "update":
			if req.GetTodo() == nil {
				return biz.ErrTodoInvalidArgument
			}
			id := req.GetId()
			if id == "" {
				id = req.GetTodo().GetId()
			}
			payload := proto.Clone(req.GetTodo()).(*v1.Todo)
			payload.Id = id
			todo, err := s.UpdateTodo(stream.Context(), &v1.UpdateTodoRequest{
				Todo:       payload,
				UpdateMask: req.GetUpdateMask(),
			})
			if err != nil {
				return err
			}
			event = newTodoEvent("updated", todo)
		case "delete":
			id := req.GetId()
			if id == "" {
				id = req.GetTodo().GetId()
			}
			parsed, err := parseTodoID(id)
			if err != nil {
				return err
			}
			if _, err := s.DeleteTodo(stream.Context(), &v1.DeleteTodoRequest{Id: id}); err != nil {
				return err
			}
			// 记录现在已从读取路径隐藏，因此只有 id 和结果状态有意义。
			// 事件回填规范化后的 UUID，避免大写或 URN 形式原样泄露给客户端。
			event = newTodoEvent("deleted", &v1.Todo{
				Id:     parsed.String(),
				Status: v1.TodoStatus_TODO_STATUS_DELETED,
			})
		default:
			return biz.ErrTodoInvalidArgument
		}
		if err := stream.Send(event); err != nil {
			return err
		}
	}
}

// buildTodoPatch 根据 update_mask 构建只包含被更新字段的补丁。
func buildTodoPatch(todo *v1.Todo, paths []string) (biz.TodoPatch, error) {
	if len(paths) == 0 {
		return biz.TodoPatch{}, biz.ErrTodoInvalidArgument
	}
	if len(paths) == 1 && paths[0] == "*" {
		title := todo.GetTitle()
		content := todo.GetContent()
		completed := todo.GetCompleted()
		return biz.TodoPatch{Title: &title, Content: &content, Completed: &completed}, nil
	}
	var patch biz.TodoPatch
	for _, path := range paths {
		switch path {
		case "*":
			// 通配符只能单独出现。
			return biz.TodoPatch{}, biz.ErrTodoInvalidArgument
		case biz.TodoFieldTitle:
			value := todo.GetTitle()
			patch.Title = &value
		case biz.TodoFieldContent:
			value := todo.GetContent()
			patch.Content = &value
		case biz.TodoFieldCompleted:
			value := todo.GetCompleted()
			patch.Completed = &value
		default:
			// 只读字段与未知路径一律拒绝。
			return biz.TodoPatch{}, biz.ErrTodoInvalidArgument
		}
	}
	return patch, nil
}

// parseTodoID 在 service 边界校验传入的 todo id。
func parseTodoID(id string) (uuid.UUID, error) {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return uuid.Nil, biz.ErrTodoInvalidArgument
	}
	return parsed, nil
}

// convertTodo 将传入的 Proto 解析为 DO。省略时间戳：它们由服务端赋值且只读，
// 因此只转换可变字段。创建路径忽略客户端提供的 id，由存储层分配。
func convertTodo(in *v1.Todo) *biz.Todo {
	if in == nil {
		return nil
	}
	return &biz.Todo{
		ID:        uuid.Nil,
		Title:     in.GetTitle(),
		Content:   in.GetContent(),
		Completed: in.GetCompleted(),
	}
}

// newTodoEvent 将出站 todo 包装为流事件。它直接接收回复结构，避免已持有回复
// 的 Handler 再经过 DO 往返转换而丢失服务端赋值的时间戳。
func newTodoEvent(action string, todo *v1.Todo) *v1.TodoEvent {
	return &v1.TodoEvent{
		Action:    action,
		Todo:      todo,
		EventTime: timestamppb.Now(),
	}
}

func convertTodoReply(in *biz.Todo) *v1.Todo {
	if in == nil {
		return nil
	}
	return &v1.Todo{
		Id:        in.ID.String(),
		Title:     in.Title,
		Content:   in.Content,
		Completed: in.Completed,
		Status:    convertTodoStatus(in.Status),
		CreatedAt: timestamppb.New(in.CreatedAt),
		UpdatedAt: timestamppb.New(in.UpdatedAt),
	}
}

// convertTodoStatus 将领域状态映射为 API 枚举。两者数值一致，但这里显式写出
// 映射，避免任一侧静默偏移。
func convertTodoStatus(in biz.TodoStatus) v1.TodoStatus {
	switch in {
	case biz.TodoStatusActive:
		return v1.TodoStatus_TODO_STATUS_ACTIVE
	case biz.TodoStatusDeleted:
		return v1.TodoStatus_TODO_STATUS_DELETED
	default:
		return v1.TodoStatus_TODO_STATUS_UNSPECIFIED
	}
}
