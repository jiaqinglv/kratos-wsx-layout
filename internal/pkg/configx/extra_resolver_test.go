package configx

import (
	"strings"
	"testing"
)

func TestResolverExtraBranches(t *testing.T) {
	if _, err := resolveKey("MISSING_NO_DEFAULT", map[string]any{}); err == nil {
		t.Fatal("resolveKey(no default) error = nil")
	}
	if _, ok := lookup(map[string]any{"a": "string"}, "a.b"); ok {
		t.Fatal("lookup(non-map traversal) = true")
	}
	if got, ok := lookup(map[string]any{"a": nil}, "a"); !ok || got != "" {
		t.Fatalf("lookup(nil value) = %q, %v", got, ok)
	}
	if got, ok := lookup(map[string]any{"a": "value"}, "a"); !ok || got != "value" {
		t.Fatalf("lookup(value) = %q, %v", got, ok)
	}
	for value, want := range map[any]string{
		"str": "str", true: "true", int(7): "7", int64(8): "8", float64(1.5): "1.5", struct{}{}: "",
	} {
		if got := toString(value); got != want {
			t.Fatalf("toString(%#v) = %q, want %q", value, got, want)
		}
	}
	if stringify(nil) != "" || stringify("s") != "s" || stringify(int64(9)) != "9" {
		t.Fatal("stringify branches failed")
	}
}

func TestResolverMissingPlaceholderErrors(t *testing.T) {
	tests := []struct {
		name  string
		input map[string]any
	}{
		{"whole", map[string]any{"a": "${MISSING_KEY_NO_DEFAULT}"}},
		{"embedded", map[string]any{"a": "v-${MISSING_KEY_NO_DEFAULT}"}},
		{"nested map", map[string]any{"a": map[string]any{"b": "${MISSING_KEY_NO_DEFAULT}"}}},
		{"list", map[string]any{"a": []any{"${MISSING_KEY_NO_DEFAULT}"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Resolver(tt.input)
			if err == nil || !strings.Contains(err.Error(), "MISSING_KEY_NO_DEFAULT") {
				t.Fatalf("Resolver() error = %v, want unresolved placeholder", err)
			}
		})
	}
}

func TestResolverEscapesAndTypePreservation(t *testing.T) {
	t.Setenv("TEST_ESC_NUM", "00123")
	t.Setenv("TEST_ESC_INT", "42")
	t.Setenv("TEST_ESC_BOOL", "true")
	t.Setenv("TEST_ESC_FLOAT", "2.5")
	input := map[string]any{
		"escaped": "$${NOT_EXPANDED}",
		"mixed":   "$${LITERAL}-${TEST_ESC_INT:0}",
		"nested":  map[string]any{"e": "$${NESTED_LITERAL}"},
		"list":    []any{"$${LIST_LITERAL}", map[string]any{"e": "$${INNER}"}, int64(3)},
		// 无默认值环境变量保持字符串，不因数字样式被强转。
		"envNoDefault": "${TEST_ESC_NUM}",
		// 默认值为普通字符串时同样保持字符串，保留前导零。
		"envStringDefault": "${TEST_ESC_NUM:000}",
		// 显式类型默认值驱动转换。
		"envInt":   "${TEST_ESC_INT:0}",
		"envBool":  "${TEST_ESC_BOOL:false}",
		"envFloat": "${TEST_ESC_FLOAT:1.5}",
		// 配置键自身的类型保留。
		"typed":  map[string]any{"b": true, "i": int64(5), "f": 1.25, "nil": nil, "s": "v", "bad": struct{}{}},
		"refB":   "${typed.b}",
		"refI":   "${typed.i}",
		"refF":   "${typed.f}",
		"refNil": "${typed.nil}",
		"refBad": "${typed.bad}",
		// 数字样式默认值不强行转换。
		"leadingZeroDefault": "${TEST_MISSING_LEADING:007}",
		"floatDefault":       "${TEST_MISSING_FLOAT:1.5}",
		"intDefault":         "${TEST_MISSING_INT:7}",
		"plainDefault":       "${TEST_MISSING_PLAIN:abc}",
	}
	if err := Resolver(input); err != nil {
		t.Fatalf("Resolver() error = %v", err)
	}
	if input["escaped"] != "${NOT_EXPANDED}" {
		t.Fatalf("escaped = %#v", input["escaped"])
	}
	if input["mixed"] != "${LITERAL}-42" {
		t.Fatalf("mixed = %#v", input["mixed"])
	}
	if input["nested"].(map[string]any)["e"] != "${NESTED_LITERAL}" {
		t.Fatal("nested escape not preserved")
	}
	list := input["list"].([]any)
	if list[0] != "${LIST_LITERAL}" || list[1].(map[string]any)["e"] != "${INNER}" || list[2] != int64(3) {
		t.Fatalf("list = %#v", list)
	}
	if input["envNoDefault"] != "00123" {
		t.Fatalf("envNoDefault = %#v, want string", input["envNoDefault"])
	}
	if input["envStringDefault"] != "00123" {
		t.Fatalf("envStringDefault = %#v, want string", input["envStringDefault"])
	}
	if input["envInt"] != int64(42) || input["envBool"] != true || input["envFloat"] != 2.5 {
		t.Fatalf("typed env = %#v %#v %#v", input["envInt"], input["envBool"], input["envFloat"])
	}
	if input["refB"] != true || input["refI"] != int64(5) || input["refF"] != 1.25 || input["refNil"] != "" || input["refBad"] != "" {
		t.Fatalf("typed refs = %#v %#v %#v %#v %#v", input["refB"], input["refI"], input["refF"], input["refNil"], input["refBad"])
	}
	if input["leadingZeroDefault"] != "007" {
		t.Fatalf("leadingZeroDefault = %#v, want string", input["leadingZeroDefault"])
	}
	if input["floatDefault"] != 1.5 || input["intDefault"] != int64(7) || input["plainDefault"] != "abc" {
		t.Fatalf("defaults = %#v %#v %#v", input["floatDefault"], input["intDefault"], input["plainDefault"])
	}
}

func TestResolverInvalidTypedOverride(t *testing.T) {
	t.Setenv("TEST_BAD_BOOL", "not-bool")
	t.Setenv("TEST_BAD_INT", "x")
	t.Setenv("TEST_BAD_FLOAT", "y")
	tests := []struct {
		name string
		expr string
	}{
		{"bool", "${TEST_BAD_BOOL:false}"},
		{"int", "${TEST_BAD_INT:0}"},
		{"float", "${TEST_BAD_FLOAT:1.5}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Resolver(map[string]any{"v": tt.expr}); err == nil {
				t.Fatalf("Resolver(%s) error = nil", tt.expr)
			}
		})
	}
}

func TestResolverConvertTypeBranches(t *testing.T) {
	tests := []struct {
		in   string
		want any
	}{
		{`"quoted"`, "quoted"},
		{"true", true},
		{"false", false},
		{"1.5", 1.5},
		{"1.50", "1.50"},
		{"42", int64(42)},
		{"007", "007"},
		{"plain", "plain"},
	}
	for _, tt := range tests {
		got := convertType(tt.in)
		if got != tt.want {
			t.Fatalf("convertType(%q) = %#v, want %#v", tt.in, got, tt.want)
		}
	}
}
