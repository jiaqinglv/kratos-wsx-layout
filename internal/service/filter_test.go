package service

import (
	"testing"
	"time"

	"kratos-wsx-layout/internal/biz"

	"go.einride.tech/aip/filtering"
	expr "google.golang.org/genproto/googleapis/api/expr/v1alpha1"
)

func testTodoFilterDeclarations(t *testing.T) *filtering.Declarations {
	t.Helper()
	declarations, err := todoFilterDeclarations()
	if err != nil {
		t.Fatalf("todoFilterDeclarations() error = %v", err)
	}
	return declarations
}

func parseTodoFilter(t *testing.T, query string) biz.TodoFilter {
	t.Helper()
	parsed, err := filtering.ParseFilterString(query, testTodoFilterDeclarations(t))
	if err != nil {
		t.Fatalf("ParseFilterString(%q) error = %v", query, err)
	}
	filter, err := convertTodoFilter(parsed)
	if err != nil {
		t.Fatalf("convertTodoFilter(%q) error = %v", query, err)
	}
	return filter
}

func checkedFilter(e *expr.Expr) filtering.Filter {
	return filtering.Filter{CheckedExpr: &expr.CheckedExpr{Expr: e}}
}

func boolConstExpr(value bool) *expr.Expr {
	return &expr.Expr{
		ExprKind: &expr.Expr_ConstExpr{
			ConstExpr: &expr.Constant{
				ConstantKind: &expr.Constant_BoolValue{BoolValue: value},
			},
		},
	}
}

func stringConstExpr(value string) *expr.Expr {
	return &expr.Expr{
		ExprKind: &expr.Expr_ConstExpr{
			ConstExpr: &expr.Constant{
				ConstantKind: &expr.Constant_StringValue{StringValue: value},
			},
		},
	}
}

func intConstExpr(value int64) *expr.Expr {
	return &expr.Expr{
		ExprKind: &expr.Expr_ConstExpr{
			ConstExpr: &expr.Constant{
				ConstantKind: &expr.Constant_Int64Value{Int64Value: value},
			},
		},
	}
}

func TestConvertTodoFilterEmpty(t *testing.T) {
	if got, err := convertTodoFilter(filtering.Filter{}); err != nil || !got.IsZero() {
		t.Fatalf("convertTodoFilter(zero) = %+v, %v", got, err)
	}
	if got, err := convertTodoFilter(filtering.Filter{CheckedExpr: &expr.CheckedExpr{}}); err != nil || !got.IsZero() {
		t.Fatalf("convertTodoFilter(nil expr) = %+v, %v", got, err)
	}
}

func TestConvertTodoFilterExpressions(t *testing.T) {
	if got := parseTodoFilter(t, ""); !got.IsZero() {
		t.Fatalf("empty filter = %+v", got)
	}

	// 裸布尔字段等价于 completed = true。
	completed := parseTodoFilter(t, "completed")
	if completed.Kind != biz.FilterCompare || completed.Field != biz.TodoFieldCompleted ||
		completed.Op != biz.OpEqual || completed.Value != true {
		t.Fatalf("completed filter = %+v", completed)
	}

	// NOT 布尔字段。
	notCompleted := parseTodoFilter(t, "NOT completed")
	if notCompleted.Kind != biz.FilterNot || notCompleted.Child == nil ||
		notCompleted.Child.Field != biz.TodoFieldCompleted || notCompleted.Child.Op != biz.OpEqual ||
		notCompleted.Child.Value != true {
		t.Fatalf("NOT completed filter = %+v", notCompleted)
	}

	// AND 与冒号（has）语法。
	and := parseTodoFilter(t, `title:"fix" AND completed`)
	if and.Kind != biz.FilterAnd || len(and.Children) != 2 {
		t.Fatalf("AND filter = %+v", and)
	}
	if and.Children[0].Kind != biz.FilterCompare || and.Children[0].Field != biz.TodoFieldTitle ||
		and.Children[0].Op != biz.OpEqual || and.Children[0].Value != "fix" {
		t.Fatalf("AND left child = %+v", and.Children[0])
	}
	if and.Children[1].Kind != biz.FilterCompare || and.Children[1].Field != biz.TodoFieldCompleted ||
		and.Children[1].Op != biz.OpEqual || and.Children[1].Value != true {
		t.Fatalf("AND right child = %+v", and.Children[1])
	}
	if !and.Match(&biz.Todo{Title: "fix", Completed: true}) {
		t.Fatal("AND filter should match title=fix completed=true")
	}
	if and.Match(&biz.Todo{Title: "fix", Completed: false}) {
		t.Fatal("AND filter should not match completed=false")
	}

	// OR 与 NOT 组合。
	or := parseTodoFilter(t, `NOT (title = "a" OR content = "b")`)
	if or.Kind != biz.FilterNot || or.Child == nil || or.Child.Kind != biz.FilterOr || len(or.Child.Children) != 2 {
		t.Fatalf("NOT(OR) filter = %+v", or)
	}
	if or.Child.Children[0].Field != biz.TodoFieldTitle || or.Child.Children[0].Op != biz.OpEqual ||
		or.Child.Children[0].Value != "a" {
		t.Fatalf("OR left child = %+v", or.Child.Children[0])
	}
	if or.Child.Children[1].Field != biz.TodoFieldContent || or.Child.Children[1].Op != biz.OpEqual ||
		or.Child.Children[1].Value != "b" {
		t.Fatalf("OR right child = %+v", or.Child.Children[1])
	}

	// 布尔常量表达式。
	if got := parseTodoFilter(t, "true"); got.Kind != biz.FilterAnd || !got.Match(&biz.Todo{}) {
		t.Fatalf("true filter = %+v", got)
	}
	if got := parseTodoFilter(t, "false"); got.Kind != biz.FilterOr || got.Match(&biz.Todo{}) {
		t.Fatalf("false filter = %+v", got)
	}
}

func TestConvertTodoFilterComparisons(t *testing.T) {
	stringCases := []struct {
		query string
		field string
		op    biz.FilterOp
		value string
	}{
		{`title = "a"`, biz.TodoFieldTitle, biz.OpEqual, "a"},
		{`title != "a"`, biz.TodoFieldTitle, biz.OpNotEqual, "a"},
		{`title < "a"`, biz.TodoFieldTitle, biz.OpLessThan, "a"},
		{`title <= "a"`, biz.TodoFieldTitle, biz.OpLessThanOrEqual, "a"},
		{`title > "a"`, biz.TodoFieldTitle, biz.OpGreaterThan, "a"},
		{`title >= "a"`, biz.TodoFieldTitle, biz.OpGreaterThanOrEqual, "a"},
		{`title:"a"`, biz.TodoFieldTitle, biz.OpEqual, "a"},
		{`content = "b"`, biz.TodoFieldContent, biz.OpEqual, "b"},
		{`content != "b"`, biz.TodoFieldContent, biz.OpNotEqual, "b"},
		{`id = "0190F5F0-0000-7000-8000-0000000000AA"`, biz.TodoFieldID, biz.OpEqual, "0190f5f0-0000-7000-8000-0000000000aa"},
		{`id != "0190F5F0-0000-7000-8000-0000000000AA"`, biz.TodoFieldID, biz.OpNotEqual, "0190f5f0-0000-7000-8000-0000000000aa"},
		{`id:"0190F5F0-0000-7000-8000-0000000000AA"`, biz.TodoFieldID, biz.OpEqual, "0190f5f0-0000-7000-8000-0000000000aa"},
	}
	for _, tt := range stringCases {
		got := parseTodoFilter(t, tt.query)
		if got.Kind != biz.FilterCompare || got.Field != tt.field || got.Op != tt.op || got.Value != tt.value {
			t.Fatalf("parse(%q) = %+v, want field=%s op=%d value=%q", tt.query, got, tt.field, tt.op, tt.value)
		}
	}

	boolCases := []struct {
		query string
		op    biz.FilterOp
		value bool
	}{
		{`completed = true`, biz.OpEqual, true},
		{`completed = false`, biz.OpEqual, false},
		{`completed != true`, biz.OpNotEqual, true},
		{`completed != false`, biz.OpNotEqual, false},
	}
	for _, tt := range boolCases {
		got := parseTodoFilter(t, tt.query)
		if got.Kind != biz.FilterCompare || got.Field != biz.TodoFieldCompleted || got.Op != tt.op || got.Value != tt.value {
			t.Fatalf("parse(%q) = %+v, want op=%d value=%v", tt.query, got, tt.op, tt.value)
		}
	}

	createdAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	got := parseTodoFilter(t, `created_at >= "2026-01-01T00:00:00Z"`)
	value, ok := got.Value.(time.Time)
	if got.Kind != biz.FilterCompare || got.Field != biz.TodoFieldCreatedAt ||
		got.Op != biz.OpGreaterThanOrEqual || !ok || !value.Equal(createdAt) {
		t.Fatalf("created_at filter = %+v", got)
	}

	updatedAt := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	got = parseTodoFilter(t, `updated_at > timestamp("2026-01-02T03:04:05Z")`)
	value, ok = got.Value.(time.Time)
	if got.Kind != biz.FilterCompare || got.Field != biz.TodoFieldUpdatedAt ||
		got.Op != biz.OpGreaterThan || !ok || !value.Equal(updatedAt) {
		t.Fatalf("updated_at filter = %+v", got)
	}
}

func TestConvertTodoFilterInvalidExpressions(t *testing.T) {
	if _, err := convertTodoFilterExpr(nil); err == nil {
		t.Fatal("convertTodoFilterExpr(nil) error = nil")
	}
	invalidExprs := []struct {
		name string
		e    *expr.Expr
	}{
		{"nil call", &expr.Expr{ExprKind: &expr.Expr_CallExpr{}}},
		{"unsupported kind", &expr.Expr{ExprKind: &expr.Expr_SelectExpr{SelectExpr: &expr.Expr_Select{Field: "x"}}}},
		{"AND zero args", filtering.Function(filtering.FunctionAnd)},
		{"AND one arg", filtering.Function(filtering.FunctionAnd, filtering.Text(biz.TodoFieldCompleted))},
		{
			"AND three args",
			filtering.Function(filtering.FunctionAnd, filtering.Text(biz.TodoFieldCompleted),
				filtering.Text(biz.TodoFieldCompleted), filtering.Text(biz.TodoFieldCompleted)),
		},
		{
			"AND child error",
			filtering.Function(filtering.FunctionAnd, filtering.Text(biz.TodoFieldCompleted), filtering.Text("unknown")),
		},
		{"OR bad args", filtering.Function(filtering.FunctionOr, filtering.Text(biz.TodoFieldCompleted))},
		{
			"OR child error",
			filtering.Function(filtering.FunctionOr, filtering.Text("unknown"), filtering.Text(biz.TodoFieldCompleted)),
		},
		{"NOT zero args", filtering.Function(filtering.FunctionNot)},
		{
			"NOT two args",
			filtering.Function(filtering.FunctionNot, filtering.Text(biz.TodoFieldCompleted), filtering.Text(biz.TodoFieldCompleted)),
		},
		{"NOT child error", filtering.Function(filtering.FunctionNot, filtering.Text("unknown"))},
		{"comparison one arg", filtering.Function(filtering.FunctionEquals, filtering.Text(biz.TodoFieldTitle))},
		{"comparison bad field", filtering.Function(filtering.FunctionEquals, filtering.Text("unknown"), filtering.String("x"))},
		{"comparison nil rhs", filtering.Function(filtering.FunctionEquals, filtering.Text(biz.TodoFieldTitle), nil)},
		{"unsupported function", filtering.Function("bogus", filtering.Text(biz.TodoFieldTitle))},
		{"unknown ident", filtering.Text("unknown")},
		{"non-bool rect ident", filtering.Text(biz.TodoFieldTitle)},
		{"nil const", &expr.Expr{ExprKind: &expr.Expr_ConstExpr{}}},
		{"non-bool const", stringConstExpr("x")},
	}
	for _, tt := range invalidExprs {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := convertTodoFilter(checkedFilter(tt.e)); err == nil {
				t.Fatalf("convertTodoFilter(%s) error = nil", tt.name)
			}
		})
	}
}

func TestConvertTodoFilterIdentifierAndConstantBranches(t *testing.T) {
	if got, err := convertTodoFilterExpr(filtering.Text(todoFilterTrue)); err != nil || got.Kind != biz.FilterAnd {
		t.Fatalf("ident true = %+v, %v", got, err)
	}
	if got, err := convertTodoFilterExpr(filtering.Text(todoFilterFalse)); err != nil || got.Kind != biz.FilterOr {
		t.Fatalf("ident false = %+v, %v", got, err)
	}
	if got, err := convertTodoFilterExpr(boolConstExpr(true)); err != nil || got.Kind != biz.FilterAnd {
		t.Fatalf("const true = %+v, %v", got, err)
	}
	if got, err := convertTodoFilterExpr(boolConstExpr(false)); err != nil || got.Kind != biz.FilterOr {
		t.Fatalf("const false = %+v, %v", got, err)
	}
	if _, err := convertTodoFilterConst(nil); err == nil {
		t.Fatal("convertTodoFilterConst(nil) error = nil")
	}
}

func TestConvertTodoFilterComparisonErrorBranches(t *testing.T) {
	cases := []struct {
		name     string
		function string
		lhs      *expr.Expr
		rhs      *expr.Expr
	}{
		{"unknown op", "bogus", filtering.Text(biz.TodoFieldTitle), filtering.String("x")},
		{"nil lhs", filtering.FunctionEquals, nil, filtering.String("x")},
		{"non-ident lhs", filtering.FunctionEquals, filtering.String("x"), filtering.String("x")},
		{
			"nil ident lhs",
			filtering.FunctionEquals,
			&expr.Expr{ExprKind: &expr.Expr_IdentExpr{}},
			filtering.String("x"),
		},
		{"unknown field", filtering.FunctionEquals, filtering.Text("unknown"), filtering.String("x")},
		{"id ordering", filtering.FunctionLessThan, filtering.Text(biz.TodoFieldID), filtering.String("x")},
		{
			"id ordering equal",
			filtering.FunctionGreaterEquals,
			filtering.Text(biz.TodoFieldID),
			filtering.String("x"),
		},
		{"completed ordering", filtering.FunctionGreaterThan, filtering.Text(biz.TodoFieldCompleted), boolConstExpr(true)},
		{"string type mismatch", filtering.FunctionEquals, filtering.Text(biz.TodoFieldTitle), intConstExpr(1)},
		{"invalid id uuid", filtering.FunctionEquals, filtering.Text(biz.TodoFieldID), filtering.String("not-a-uuid")},
		{"id type mismatch", filtering.FunctionEquals, filtering.Text(biz.TodoFieldID), intConstExpr(1)},
		{"bool type mismatch", filtering.FunctionEquals, filtering.Text(biz.TodoFieldCompleted), filtering.String("true")},
		{"time type mismatch", filtering.FunctionEquals, filtering.Text(biz.TodoFieldCreatedAt), intConstExpr(1)},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := convertTodoFilterComparison(tt.function, tt.lhs, tt.rhs); err == nil {
				t.Fatalf("convertTodoFilterComparison(%s) error = nil", tt.name)
			}
		})
	}

	// 未映射函数的 op 查询返回 false。
	if _, ok := todoFilterOp("bogus"); ok {
		t.Fatal("todoFilterOp(bogus) = true")
	}
	// 未知字段的值转换分支。
	if _, err := todoFilterValue("unknown", filtering.String("x")); err == nil {
		t.Fatal("todoFilterValue(unknown) error = nil")
	}
	// 未识别的比较函数在 todoFilterOp 处失败的分支已由 unknown op 覆盖。
	if _, err := convertTodoFilterComparison(filtering.FunctionEquals, filtering.Text(biz.TodoFieldTitle), nil); err == nil {
		t.Fatal("nil rhs error = nil")
	}
}

func TestTodoFilterValueHelpers(t *testing.T) {
	// todoFilterStringConst / todoFilterStringValue
	if _, ok := todoFilterStringConst(nil); ok {
		t.Fatal("todoFilterStringConst(nil) ok")
	}
	if _, ok := todoFilterStringConst(&expr.Constant{}); ok {
		t.Fatal("todoFilterStringConst(empty) ok")
	}
	if _, ok := todoFilterStringConst(intConstExpr(1).GetConstExpr()); ok {
		t.Fatal("todoFilterStringConst(int) ok")
	}
	if value, ok := todoFilterStringConst(&expr.Constant{
		ConstantKind: &expr.Constant_StringValue{StringValue: "value"},
	}); !ok || value != "value" {
		t.Fatalf("todoFilterStringConst(string) = %q, %v", value, ok)
	}
	if _, ok := todoFilterStringValue(nil); ok {
		t.Fatal("todoFilterStringValue(nil) ok")
	}
	if _, ok := todoFilterStringValue(filtering.Text("x")); ok {
		t.Fatal("todoFilterStringValue(non-const) ok")
	}
	if value, ok := todoFilterStringValue(stringConstExpr("x")); !ok || value != "x" {
		t.Fatalf("todoFilterStringValue(const) = %q, %v", value, ok)
	}

	// todoFilterBoolValue
	if _, ok := todoFilterBoolValue(nil); ok {
		t.Fatal("todoFilterBoolValue(nil) ok")
	}
	if value, ok := todoFilterBoolValue(boolConstExpr(true)); !ok || !value {
		t.Fatalf("todoFilterBoolValue(const true) = %v, %v", value, ok)
	}
	if value, ok := todoFilterBoolValue(filtering.Text(todoFilterTrue)); !ok || !value {
		t.Fatalf("todoFilterBoolValue(ident true) = %v, %v", value, ok)
	}
	if value, ok := todoFilterBoolValue(filtering.Text(todoFilterFalse)); !ok || value {
		t.Fatalf("todoFilterBoolValue(ident false) = %v, %v", value, ok)
	}
	if _, ok := todoFilterBoolValue(filtering.Text(biz.TodoFieldTitle)); ok {
		t.Fatal("todoFilterBoolValue(other ident) ok")
	}
	if _, ok := todoFilterBoolValue(&expr.Expr{ExprKind: &expr.Expr_ConstExpr{}}); ok {
		t.Fatal("todoFilterBoolValue(nil const) ok")
	}
	if _, ok := todoFilterBoolValue(stringConstExpr("true")); ok {
		t.Fatal("todoFilterBoolValue(string const) ok")
	}
	if _, ok := todoFilterBoolValue(filtering.Function("bogus")); ok {
		t.Fatal("todoFilterBoolValue(call) ok")
	}

	// todoFilterTimeValue
	if _, ok := todoFilterTimeValue(nil); ok {
		t.Fatal("todoFilterTimeValue(nil) ok")
	}
	expected := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if value, ok := todoFilterTimeValue(stringConstExpr("2026-01-02T03:04:05Z")); !ok || !value.Equal(expected) {
		t.Fatalf("todoFilterTimeValue(string) = %v, %v", value, ok)
	}
	if _, ok := todoFilterTimeValue(intConstExpr(1)); ok {
		t.Fatal("todoFilterTimeValue(int const) ok")
	}
	if _, ok := todoFilterTimeValue(stringConstExpr("not-a-time")); ok {
		t.Fatal("todoFilterTimeValue(invalid string) ok")
	}
	if _, ok := todoFilterTimeValue(filtering.Text("x")); ok {
		t.Fatal("todoFilterTimeValue(non-const non-call) ok")
	}
	if _, ok := todoFilterTimeValue(filtering.Function(filtering.FunctionDuration, filtering.String("1s"))); ok {
		t.Fatal("todoFilterTimeValue(duration call) ok")
	}
	if _, ok := todoFilterTimeValue(filtering.Function(filtering.FunctionTimestamp)); ok {
		t.Fatal("todoFilterTimeValue(timestamp no args) ok")
	}
	if _, ok := todoFilterTimeValue(filtering.Function(filtering.FunctionTimestamp, intConstExpr(1))); ok {
		t.Fatal("todoFilterTimeValue(timestamp non-string) ok")
	}
	if _, ok := todoFilterTimeValue(filtering.Function(filtering.FunctionTimestamp, filtering.String("bad"))); ok {
		t.Fatal("todoFilterTimeValue(timestamp invalid string) ok")
	}
	if value, ok := todoFilterTimeValue(filtering.Function(
		filtering.FunctionTimestamp,
		filtering.Function(filtering.FunctionDuration, filtering.String("1s")),
	)); ok {
		t.Fatalf("todoFilterTimeValue(timestamp nested call) = %v, true", value)
	}
	if value, ok := todoFilterTimeValue(filtering.Function(
		filtering.FunctionTimestamp,
		filtering.String("2026-01-02T03:04:05Z"),
	)); !ok || !value.Equal(expected) {
		t.Fatalf("todoFilterTimeValue(timestamp call) = %v, %v", value, ok)
	}

	// parse helpers
	if _, ok := todoFilterParseTime(&expr.Constant{}); ok {
		t.Fatal("todoFilterParseTime(empty) ok")
	}
	if _, ok := todoFilterParseTimeString("bad"); ok {
		t.Fatal("todoFilterParseTimeString(bad) ok")
	}
	if value, ok := todoFilterParseTimeString("2026-01-02T03:04:05Z"); !ok || !value.Equal(expected) {
		t.Fatalf("todoFilterParseTimeString(valid) = %v, %v", value, ok)
	}
}
