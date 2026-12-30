package configx

import (
	"testing"
)

func TestResolver(t *testing.T) {
	t.Setenv("TEST_RESOLVER_ENV", "from-env")
	t.Setenv("TEST_RESOLVER_INT", "42")
	input := map[string]any{
		"nested": map[string]any{
			"literal":    "value",
			"fromEnv":    "${TEST_RESOLVER_ENV:default}",
			"default":    "${TEST_RESOLVER_MISSING:fallback}",
			"empty":      "${TEST_RESOLVER_MISSING:}",
			"typedInt":   "${TEST_RESOLVER_INT:0}",
			"typedBool":  "${TEST_RESOLVER_MISSING:true}",
			"typedFloat": "${TEST_RESOLVER_MISSING:1.5}",
			"quoted":     "${TEST_RESOLVER_MISSING:\"quoted\"}",
			"partial":    "http://${TEST_RESOLVER_ENV}:8080",
			"fromConfig": "${nested.literal}",
		},
		"list": []any{"${TEST_RESOLVER_ENV}", map[string]any{"k": "${TEST_RESOLVER_ENV}"}},
	}
	if err := Resolver(input); err != nil {
		t.Fatalf("Resolver() error = %v", err)
	}
	nested := input["nested"].(map[string]any)
	if nested["fromEnv"] != "from-env" || nested["default"] != "fallback" || nested["empty"] != "" {
		t.Fatalf("nested strings = %+v", nested)
	}
	if nested["typedInt"] != int64(42) || nested["typedBool"] != true || nested["typedFloat"] != 1.5 || nested["quoted"] != "quoted" {
		t.Fatalf("nested typed = %#v", nested)
	}
	if nested["partial"] != "http://from-env:8080" || nested["fromConfig"] != "value" {
		t.Fatalf("nested partial = %+v", nested)
	}
	list := input["list"].([]any)
	if list[0] != "from-env" || list[1].(map[string]any)["k"] != "from-env" {
		t.Fatalf("list = %+v", list)
	}
	// invalid expression without closing brace remains unchanged
	if got, err := expandValue("${BROKEN", map[string]any{}); err != nil || got != "${BROKEN" {
		t.Fatalf("expandValue(broken) = %v, %v", got, err)
	}
	// multi placeholder string
	if got, err := expandValue("${A:1}-${B:2}", map[string]any{}); err != nil || got != "1-2" {
		t.Fatalf("expandValue(multi) = %v, %v", got, err)
	}
}

func TestResolverChainedReferences(t *testing.T) {
	t.Setenv("TEST_CHAIN_ENV", "final")
	input := map[string]any{
		"nested": map[string]any{
			"a": "${nested.b}",
			"b": "${nested.c}",
			"c": "${TEST_CHAIN_ENV}",
		},
		"list": []any{"${nested.a}", map[string]any{"v": "${nested.b}"}},
	}
	if err := Resolver(input); err != nil {
		t.Fatalf("Resolver() error = %v", err)
	}
	nested := input["nested"].(map[string]any)
	if nested["a"] != "final" || nested["b"] != "final" || nested["c"] != "final" {
		t.Fatalf("chained nested = %+v", nested)
	}
	list := input["list"].([]any)
	if list[0] != "final" || list[1].(map[string]any)["v"] != "final" {
		t.Fatalf("chained list = %+v", list)
	}
	// self reference must be detected as cyclic instead of silently converging
	self := map[string]any{"a": "${a}"}
	if err := Resolver(self); err == nil {
		t.Fatalf("self reference = %+v, want error", self)
	}
	// list with non-string/non-map items and unchanged strings
	unchanged := map[string]any{"v": "plain", "list": []any{"plain", 1, map[string]any{"x": "plain"}}}
	if err := Resolver(unchanged); err != nil {
		t.Fatalf("Resolver(unchanged) error = %v", err)
	}
	// nested lists are resolved recursively
	nestedList := map[string]any{"list": []any{[]any{"${TEST_CHAIN_ENV}", []any{"${TEST_CHAIN_ENV}"}}}}
	if err := Resolver(nestedList); err != nil {
		t.Fatalf("Resolver(nested list) error = %v", err)
	}
	outer := nestedList["list"].([]any)[0].([]any)
	if outer[0] != "final" || outer[1].([]any)[0] != "final" {
		t.Fatalf("nested list = %+v", outer)
	}
}

func TestResolverNonConvergingReference(t *testing.T) {
	input := map[string]any{"nested": map[string]any{"a": "x${nested.a}"}}
	if err := Resolver(input); err == nil {
		t.Fatal("Resolver(self-expanding reference) error = nil")
	}
}
