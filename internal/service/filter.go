package service

import (
	"time"

	"kratos-wsx-layout/internal/biz"

	"github.com/google/uuid"
	"go.einride.tech/aip/filtering"
	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

const (
	todoFilterTrue  = "true"
	todoFilterFalse = "false"
)

// todoFilterDeclarations 声明 Todo 过滤表达式支持的字段及标准函数。
// 字段名与 biz 层共享常量，避免 service 与 biz 各自硬编码。
var todoFilterDeclarations = func() (*filtering.Declarations, error) {
	return filtering.NewDeclarations(
		filtering.DeclareStandardFunctions(),
		filtering.DeclareIdent(biz.TodoFieldID, filtering.TypeString),
		filtering.DeclareIdent(biz.TodoFieldTitle, filtering.TypeString),
		filtering.DeclareIdent(biz.TodoFieldContent, filtering.TypeString),
		filtering.DeclareIdent(biz.TodoFieldCompleted, filtering.TypeBool),
		filtering.DeclareIdent(biz.TodoFieldCreatedAt, filtering.TypeTimestamp),
		filtering.DeclareIdent(biz.TodoFieldUpdatedAt, filtering.TypeTimestamp),
		// 声明布尔字面量，使 `completed = true` / `completed != false` 可通过解析与类型检查。
		filtering.DeclareIdent(todoFilterTrue, filtering.TypeBool),
		filtering.DeclareIdent(todoFilterFalse, filtering.TypeBool),
	)
}

// convertTodoFilter 将 AIP 过滤 AST 转译为与存储无关的领域过滤树。
func convertTodoFilter(filter filtering.Filter) (biz.TodoFilter, error) {
	if filter.CheckedExpr == nil || filter.CheckedExpr.GetExpr() == nil {
		return biz.TodoFilter{}, nil
	}
	return convertTodoFilterExpr(filter.CheckedExpr.GetExpr())
}

func convertTodoFilterExpr(e *expr.Expr) (biz.TodoFilter, error) {
	if e == nil {
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
	switch kind := e.GetExprKind().(type) {
	case *expr.Expr_CallExpr:
		return convertTodoFilterCall(kind.CallExpr)
	case *expr.Expr_IdentExpr:
		return convertTodoFilterIdent(kind.IdentExpr.GetName())
	case *expr.Expr_ConstExpr:
		return convertTodoFilterConst(kind.ConstExpr)
	default:
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
}

func convertTodoFilterCall(call *expr.Expr_Call) (biz.TodoFilter, error) {
	if call == nil {
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
	function := call.GetFunction()
	args := call.GetArgs()
	switch function {
	case filtering.FunctionAnd, filtering.FunctionOr:
		if len(args) != 2 {
			return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
		}
		children := make([]biz.TodoFilter, 0, len(args))
		for _, arg := range args {
			child, err := convertTodoFilterExpr(arg)
			if err != nil {
				return biz.TodoFilter{}, err
			}
			children = append(children, child)
		}
		kind := biz.FilterAnd
		if function == filtering.FunctionOr {
			kind = biz.FilterOr
		}
		return biz.TodoFilter{Kind: kind, Children: children}, nil
	case filtering.FunctionNot:
		if len(args) != 1 {
			return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
		}
		child, err := convertTodoFilterExpr(args[0])
		if err != nil {
			return biz.TodoFilter{}, err
		}
		return biz.TodoFilter{Kind: biz.FilterNot, Child: &child}, nil
	case filtering.FunctionEquals,
		filtering.FunctionNotEquals,
		filtering.FunctionLessThan,
		filtering.FunctionLessEquals,
		filtering.FunctionGreaterThan,
		filtering.FunctionGreaterEquals,
		filtering.FunctionHas:
		if len(args) != 2 {
			return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
		}
		return convertTodoFilterComparison(function, args[0], args[1])
	default:
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
}

func convertTodoFilterIdent(name string) (biz.TodoFilter, error) {
	switch name {
	case todoFilterTrue:
		return biz.TodoFilter{Kind: biz.FilterAnd}, nil
	case todoFilterFalse:
		return biz.TodoFilter{Kind: biz.FilterOr}, nil
	case biz.TodoFieldCompleted:
		// 裸布尔字段等价于 completed = true。
		return biz.TodoFilter{
			Kind:  biz.FilterCompare,
			Field: biz.TodoFieldCompleted,
			Op:    biz.OpEqual,
			Value: true,
		}, nil
	default:
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
}

func convertTodoFilterConst(constant *expr.Constant) (biz.TodoFilter, error) {
	if constant == nil {
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
	switch kind := constant.GetConstantKind().(type) {
	case *expr.Constant_BoolValue:
		if kind.BoolValue {
			return biz.TodoFilter{Kind: biz.FilterAnd}, nil
		}
		return biz.TodoFilter{Kind: biz.FilterOr}, nil
	default:
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
}

func convertTodoFilterComparison(function string, lhs, rhs *expr.Expr) (biz.TodoFilter, error) {
	op, ok := todoFilterOp(function)
	if !ok {
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
	field, err := todoFilterField(lhs)
	if err != nil {
		return biz.TodoFilter{}, err
	}
	if field == biz.TodoFieldID && op != biz.OpEqual && op != biz.OpNotEqual {
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
	if field == biz.TodoFieldCompleted && op != biz.OpEqual && op != biz.OpNotEqual {
		return biz.TodoFilter{}, biz.ErrTodoInvalidArgument
	}
	value, err := todoFilterValue(field, rhs)
	if err != nil {
		return biz.TodoFilter{}, err
	}
	return biz.TodoFilter{
		Kind:  biz.FilterCompare,
		Field: field,
		Op:    op,
		Value: value,
	}, nil
}

func todoFilterField(e *expr.Expr) (string, error) {
	if e == nil {
		return "", biz.ErrTodoInvalidArgument
	}
	ident, ok := e.GetExprKind().(*expr.Expr_IdentExpr)
	if !ok || ident.IdentExpr == nil {
		return "", biz.ErrTodoInvalidArgument
	}
	field := ident.IdentExpr.GetName()
	if !biz.IsValidTodoFilterField(field) {
		return "", biz.ErrTodoInvalidArgument
	}
	return field, nil
}

func todoFilterOp(function string) (biz.FilterOp, bool) {
	switch function {
	case filtering.FunctionEquals, filtering.FunctionHas:
		return biz.OpEqual, true
	case filtering.FunctionNotEquals:
		return biz.OpNotEqual, true
	case filtering.FunctionLessThan:
		return biz.OpLessThan, true
	case filtering.FunctionLessEquals:
		return biz.OpLessThanOrEqual, true
	case filtering.FunctionGreaterThan:
		return biz.OpGreaterThan, true
	case filtering.FunctionGreaterEquals:
		return biz.OpGreaterThanOrEqual, true
	default:
		return 0, false
	}
}

func todoFilterValue(field string, e *expr.Expr) (any, error) {
	switch field {
	case biz.TodoFieldID:
		value, ok := todoFilterStringValue(e)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		// 在 service 边界校验并规范化 UUID，避免 fake 按原始字符串比较、
		// 真实仓库解析规范化后产生不一致语义。
		id, err := uuid.Parse(value)
		if err != nil {
			return nil, biz.ErrTodoInvalidArgument
		}
		return id.String(), nil
	case biz.TodoFieldTitle, biz.TodoFieldContent:
		value, ok := todoFilterStringValue(e)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		return value, nil
	case biz.TodoFieldCompleted:
		value, ok := todoFilterBoolValue(e)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		return value, nil
	case biz.TodoFieldCreatedAt, biz.TodoFieldUpdatedAt:
		value, ok := todoFilterTimeValue(e)
		if !ok {
			return nil, biz.ErrTodoInvalidArgument
		}
		return value, nil
	default:
		return nil, biz.ErrTodoInvalidArgument
	}
}

func todoFilterStringConst(constant *expr.Constant) (string, bool) {
	if constant == nil {
		return "", false
	}
	kind, ok := constant.GetConstantKind().(*expr.Constant_StringValue)
	if !ok || kind == nil {
		return "", false
	}
	return kind.StringValue, true
}

func todoFilterStringValue(e *expr.Expr) (string, bool) {
	if e == nil {
		return "", false
	}
	return todoFilterStringConst(e.GetConstExpr())
}

func todoFilterBoolValue(e *expr.Expr) (bool, bool) {
	if e == nil {
		return false, false
	}
	switch kind := e.GetExprKind().(type) {
	case *expr.Expr_ConstExpr:
		constant, ok := kind.ConstExpr.GetConstantKind().(*expr.Constant_BoolValue)
		if !ok || constant == nil {
			return false, false
		}
		return constant.BoolValue, true
	case *expr.Expr_IdentExpr:
		switch kind.IdentExpr.GetName() {
		case todoFilterTrue:
			return true, true
		case todoFilterFalse:
			return false, true
		default:
			return false, false
		}
	default:
		return false, false
	}
}

func todoFilterTimeValue(e *expr.Expr) (time.Time, bool) {
	if e == nil {
		return time.Time{}, false
	}
	if constant := e.GetConstExpr(); constant != nil {
		return todoFilterParseTime(constant)
	}
	call := e.GetCallExpr()
	if call == nil || call.GetFunction() != filtering.FunctionTimestamp || len(call.GetArgs()) != 1 {
		return time.Time{}, false
	}
	value, ok := todoFilterStringValue(call.GetArgs()[0])
	if !ok {
		return time.Time{}, false
	}
	return todoFilterParseTimeString(value)
}

func todoFilterParseTime(constant *expr.Constant) (time.Time, bool) {
	value, ok := todoFilterStringConst(constant)
	if !ok {
		return time.Time{}, false
	}
	return todoFilterParseTimeString(value)
}

func todoFilterParseTimeString(value string) (time.Time, bool) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}
