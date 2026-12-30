package configx

import (
	"bytes"
	"encoding/gob"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	kratosconfig "github.com/go-kratos/kratos/v3/config"
	"github.com/go-kratos/kratos/v3/config/file"
)

type fakeWatcher struct {
	next []*kratosconfig.KeyValue
	err  error
	stop error
}

func (w *fakeWatcher) Next() ([]*kratosconfig.KeyValue, error) {
	if w.err != nil {
		return nil, w.err
	}
	return w.next, nil
}

func (w *fakeWatcher) Stop() error { return w.stop }

type fakeSource struct {
	kvs     []*kratosconfig.KeyValue
	loadErr error
	watch   kratosconfig.Watcher
	werr    error
}

func (s *fakeSource) Load() ([]*kratosconfig.KeyValue, error) {
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.kvs, nil
}

func (s *fakeSource) Watch() (kratosconfig.Watcher, error) {
	if s.werr != nil {
		return nil, s.werr
	}
	return s.watch, nil
}

func TestEnvValuesMapping(t *testing.T) {
	environ := []string{
		"NOEQUALS",
		"=emptykey",
		"KRATOS",
		"KRATOS_",
		"KRATOSFOO",
		"KRATOS_LOG=scalar",
		"KRATOS_LOG_LEVEL=debug",
		"KRATOS_LOG_ADD_SOURCE=true",
		"KRATOS_RATE_LIMIT_QPS=5",
		"KRATOS_SERVER.HTTP.ADDR=:8000",
		"OTHER=value",
		"KRATOS___EMPTY",
		"KRATOS_=",
		"KRATOS_.=x",
	}
	values := envValues(environ, []string{"KRATOS"})
	log := values["log"].(map[string]any)
	if log["level"] != "debug" || log["add_source"] != true {
		t.Fatalf("log mapping = %+v", log)
	}
	// KRATOS_LOG=scalar was inserted before nested keys and replaced by map.
	rate := values["rate_limit"].(map[string]any)
	if rate["qps"] != int64(5) {
		t.Fatalf("rate_limit mapping = %+v", rate)
	}
	server := values["server"].(map[string]any)
	httpMap := server["http"].(map[string]any)
	if httpMap["addr"] != ":8000" {
		t.Fatalf("server mapping = %+v", values["server"])
	}
	if _, ok := values["other"]; ok {
		// No prefix list means all variables included; with prefix it is skipped.
		t.Fatalf("unexpected unprefixed key: %+v", values)
	}
	all := envValues(environ, nil)
	if all["other"] != "value" {
		t.Fatalf("unprefixed mapping = %+v", all)
	}

	for in, want := range map[string][]string{
		"":                         nil,
		" LOG_LEVEL ":              {"log", "level"},
		"A..B":                     {"a", "b"},
		"A__B":                     {"a", "b"},
		"LOG_ADD_SOURCE":           {"log", "add_source"},
		"RATE_LIMIT_ENABLED":       {"rate_limit", "enabled"},
		"MAX_AGE_DAYS":             {"max_age_days"},
		"DATA_REDIS_POOL_SIZE":     {"data", "redis", "pool_size"},
		"DATA_REDIS_READ_TIMEOUT":  {"data", "redis", "read_timeout"},
		"DATA_REDIS_WRITE_TIMEOUT": {"data", "redis", "write_timeout"},
		"SECURITY_TRUSTED_PROXIES": {"security", "trusted_proxies"},
	} {
		got := envKeyToPath(in)
		if len(got) != len(want) {
			t.Fatalf("envKeyToPath(%q) = %v, want %v", in, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("envKeyToPath(%q) = %v, want %v", in, got, want)
			}
		}
	}

	for in, want := range map[string]any{
		"true": true, "FALSE": false, "5": int64(5), "1.5": 1.5,
		"00123": "00123", "1.50": "1.50", "debug": "debug", "-1": int64(-1),
		"[broken": "[broken", "{broken": "{broken",
	} {
		if got := parseEnvValue(in); got != want {
			t.Fatalf("parseEnvValue(%q) = %#v, want %#v", in, got, want)
		}
	}
	if got := parseEnvValue(` ["a", "b"] `); !reflect.DeepEqual(got, []any{"a", "b"}) {
		t.Fatalf("parseEnvValue(json array) = %#v", got)
	}
	if got := parseEnvValue(`{"k":"v"}`); !reflect.DeepEqual(got, map[string]any{"k": "v"}) {
		t.Fatalf("parseEnvValue(json object) = %#v", got)
	}
}

func TestEnvPrefixBoundaryAndOrderIndependence(t *testing.T) {
	// Prefix requires the "_" boundary; KRATOSFOO must not match KRATOS.
	stopped := envValues([]string{"KRATOS_LOG_LEVEL=debug", "KRATOSFOO=bar"}, []string{"KRATOS"})
	if _, ok := stopped["foo"]; ok {
		t.Fatalf("KRATOSFOO matched KRATOS prefix: %+v", stopped)
	}
	if stopped["log"].(map[string]any)["level"] != "debug" {
		t.Fatalf("stopped mapping = %+v", stopped)
	}
	// Empty prefix keeps matching every variable.
	emptyPrefix := envValues([]string{"FOO=1", "_BAR=2"}, []string{""})
	if emptyPrefix["foo"] != int64(1) || emptyPrefix["bar"] != int64(2) {
		t.Fatalf("empty prefix mapping = %+v", emptyPrefix)
	}
	if _, ok := matchEnvPrefix([]string{"KRATOS"}, "KRATOS"); ok {
		t.Fatal("bare prefix without separator matched")
	}
	if prefix, ok := matchEnvPrefix([]string{"OTHER", "KRATOS"}, "KRATOS_LOG"); !ok || prefix != "KRATOS" {
		t.Fatalf("matchEnvPrefix = %q, %v", prefix, ok)
	}

	// KRATOS_LOG and KRATOS_LOG_LEVEL are deterministic in both orders.
	orders := [][]string{
		{"KRATOS_LOG=scalar", "KRATOS_LOG_LEVEL=debug"},
		{"KRATOS_LOG_LEVEL=debug", "KRATOS_LOG=scalar"},
	}
	for _, environ := range orders {
		values := envValues(environ, []string{"KRATOS"})
		logMap, ok := values["log"].(map[string]any)
		if !ok || logMap["level"] != "debug" {
			t.Fatalf("order %v mapping = %+v", environ, values["log"])
		}
	}
	// Duplicate / alternate spellings of same path are deterministic too.
	dup := envValues([]string{
		"KRATOS_LOG__LEVEL=second",
		"KRATOS_LOG_LEVEL=first",
		"KRATOS_LOG_LEVEL=zlast",
	}, []string{"KRATOS"})
	if got := dup["log"].(map[string]any)["level"]; got != "second" {
		t.Fatalf("duplicate mapping level = %#v, want second", got)
	}
}

func TestEnvSourceLoadAndConfigOverride(t *testing.T) {
	t.Setenv("KRATOS_LOG_LEVEL", "warn")
	t.Setenv("KRATOS_LOG_ADD_SOURCE", "true")
	t.Setenv("KRATOS_RATE_LIMIT_QPS", "5")
	src := EnvSource("KRATOS")
	kvs, err := src.Load()
	if err != nil || len(kvs) != 1 || kvs[0].Format != "json" {
		t.Fatalf("EnvSource.Load() = %#v, %v", kvs, err)
	}
	w, err := src.Watch()
	if err != nil {
		t.Fatalf("EnvSource.Watch() error = %v", err)
	}
	if err := w.Stop(); err != nil {
		t.Fatalf("Watcher.Stop() error = %v", err)
	}

	dir := t.TempDir()
	writeConfig(t, dir, "config.yaml", "log:\n  level: info\n  add_source: false\nrate_limit:\n  qps: 1\n")
	writeConfig(t, dir, "config.dev.yaml", "log:\n  level: debug\n")
	sources, err := Sources(dir, "dev")
	if err != nil {
		t.Fatal(err)
	}
	sources = WithEnvPriority(sources, "KRATOS")
	c := kratosconfig.New(
		kratosconfig.WithSource(sources...),
		kratosconfig.WithResolver(Resolver),
	)
	defer c.Close()
	if err := c.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	var cfg struct {
		Log struct {
			Level     string `json:"level"`
			AddSource bool   `json:"add_source"`
		} `json:"log"`
		RateLimit struct {
			QPS float64 `json:"qps"`
		} `json:"rate_limit"`
	}
	if err := c.Scan(&cfg); err != nil {
		t.Fatalf("Scan() error = %v", err)
	}
	if cfg.Log.Level != "warn" || !cfg.Log.AddSource || cfg.RateLimit.QPS != 5 {
		t.Fatalf("env override not applied: %+v", cfg)
	}

	// No matching env vars returns empty source.
	empty := EnvSource("CONFIGX_NO_SUCH_PREFIX_XYZ")
	if kvs, err := empty.Load(); err != nil || len(kvs) != 0 {
		t.Fatalf("EnvSource(empty).Load() = %#v, %v", kvs, err)
	}

	// Marshal error branch via seam.
	origMarshal := envJSONMarshal
	envJSONMarshal = func(any) ([]byte, error) { return nil, errors.New("marshal failed") }
	defer func() { envJSONMarshal = origMarshal }()
	if _, err := src.Load(); err == nil {
		t.Fatal("EnvSource.Load(marshal error) error = nil")
	}
}

func TestEnvPrioritySourceBranches(t *testing.T) {
	// Empty source list still yields env source.
	if got := WithEnvPriority(nil, "KRATOS"); len(got) != 1 {
		t.Fatalf("WithEnvPriority(nil) len = %d, want 1", len(got))
	}

	base := &fakeSource{kvs: []*kratosconfig.KeyValue{{Key: "a.yaml", Format: "yaml", Value: []byte("a: 1\n")}}}
	wrapped := WithEnvPriority([]kratosconfig.Source{base}, "KRATOS")
	ws := wrapped[0].(*envPrioritySource)
	kvs, err := ws.Load()
	if err != nil || len(kvs) != 1 {
		t.Fatalf("Load() = %v, %v", kvs, err)
	}

	// Base Load error.
	base.loadErr = errors.New("base load failed")
	if _, err := ws.Load(); err == nil {
		t.Fatal("Load(base error) error = nil")
	}
	base.loadErr = nil

	// Env Load error.
	ws.env = &fakeSource{loadErr: errors.New("env load failed")}
	if _, err := ws.Load(); err == nil {
		t.Fatal("Load(env error) error = nil")
	}
	ws.env = EnvSource("KRATOS")

	// Watch base error.
	base.werr = errors.New("watch failed")
	if _, err := ws.Watch(); err == nil {
		t.Fatal("Watch(base error) error = nil")
	}
	base.werr = nil

	// Watch nil base watcher.
	if w, err := ws.Watch(); err != nil || w != nil {
		t.Fatalf("Watch(nil) = %v, %v", w, err)
	}

	// Watch success and Next branches.
	fw := &fakeWatcher{next: []*kratosconfig.KeyValue{{Key: "a.yaml", Format: "yaml", Value: []byte("a: 2\n")}}}
	base.watch = fw
	w, err := ws.Watch()
	if err != nil || w == nil {
		t.Fatalf("Watch() = %v, %v", w, err)
	}
	next, err := w.Next()
	if err != nil || len(next) < 1 || next[0].Key != "a.yaml" {
		t.Fatalf("Next() = %v, %v", next, err)
	}
	if err := w.Stop(); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}

	fw.err = errors.New("next failed")
	if _, err := w.Next(); err == nil {
		t.Fatal("Next(base error) error = nil")
	}
	fw.err = nil
	ws.env = &fakeSource{loadErr: errors.New("env load failed")}
	w, err = ws.Watch()
	if err != nil || w == nil {
		t.Fatalf("Watch(env error source) = %v, %v", w, err)
	}
	if _, err := w.Next(); err == nil {
		t.Fatal("Next(env error) error = nil")
	}
}

func TestResolverBytesAndIdempotentEscapes(t *testing.T) {
	t.Setenv("CONFIGX_IDEM_ENV", "resolved")
	input := map[string]any{
		"bytesEnv": []byte("${CONFIGX_IDEM_ENV}"),
		"bytesRaw": []byte("plain"),
		"ref":      "${bytesEnv}",
		"escaped":  "$${CONFIGX_LITERAL}",
		"mixed":    "$${CONFIGX_MIXED}-${CONFIGX_IDEM_ENV}",
		"nested":   map[string]any{"e": "$${NESTED_LITERAL}"},
		"list":     []any{"$${LIST_LITERAL}"},
	}
	if err := Resolver(input); err != nil {
		t.Fatalf("Resolver() error = %v", err)
	}
	if input["bytesEnv"] != "resolved" || input["bytesRaw"] != "plain" || input["ref"] != "resolved" {
		t.Fatalf("bytes resolution = %#v %#v %#v", input["bytesEnv"], input["bytesRaw"], input["ref"])
	}
	wantEscaped := map[string]string{
		"escaped": "${CONFIGX_LITERAL}",
		"mixed":   "${CONFIGX_MIXED}-resolved",
	}
	for k, want := range wantEscaped {
		if input[k] != want {
			t.Fatalf("%s = %#v, want %q", k, input[k], want)
		}
	}
	if input["nested"].(map[string]any)["e"] != "${NESTED_LITERAL}" ||
		input["list"].([]any)[0] != "${LIST_LITERAL}" {
		t.Fatalf("nested escapes = %#v", input)
	}
	// Second Resolver invocation (config hot reload) must stay idempotent.
	if err := Resolver(input); err != nil {
		t.Fatalf("Resolver(second) error = %v", err)
	}
	for k, want := range wantEscaped {
		if input[k] != want {
			t.Fatalf("second %s = %#v, want %q", k, input[k], want)
		}
	}
	if input["nested"].(map[string]any)["e"] != "${NESTED_LITERAL}" ||
		input["list"].([]any)[0] != "${LIST_LITERAL}" {
		t.Fatalf("second nested escapes = %#v", input)
	}
	// Embedded already escaped literal is not expanded again.
	state := newEscapeState()
	state.remember("${CONFIGX_LITERAL}")
	got, err := expandStringState("${CONFIGX_LITERAL}-${CONFIGX_IDEM_ENV}", map[string]any{}, state)
	if err != nil || got != "${CONFIGX_LITERAL}-resolved" {
		t.Fatalf("expandString(embedded escaped) = %q, %v", got, err)
	}
	if got, err := expandString("${CONFIGX_IDEM_ENV}", map[string]any{}); err != nil || got != "resolved" {
		t.Fatalf("expandString() = %q, %v", got, err)
	}
	if state.isEscaped("") || newEscapeState().isEscaped("${X}") {
		t.Fatal("escapeState.isEscaped unexpected true")
	}
}

func TestResolverCycleAndResidualBranches(t *testing.T) {
	cases := []map[string]any{
		{"a": "${a}"},
		{"a": "${b}", "b": "${a}"},
		{"a": map[string]any{"b": "${a.b}"}},
	}
	for i, input := range cases {
		if err := Resolver(input); err == nil || !strings.Contains(err.Error(), "unresolved placeholder") {
			t.Fatalf("case %d Resolver() error = %v, want residual error", i, err)
		}
	}
	if _, ok := findResidualPlaceholder([]any{"${MISSING}"}); !ok {
		t.Fatal("list residual not detected")
	}
	// Unclosed placeholder is not treated as residual.
	if _, ok := findResidualInString("${BROKEN"); ok {
		t.Fatal("unclosed placeholder reported as residual")
	}
	if _, ok := findResidualInString("$${SKIP}"); ok {
		t.Fatal("escaped placeholder reported as residual")
	}
	if _, ok := findResidualInString("plain"); ok {
		t.Fatal("plain string reported as residual")
	}
	state := newEscapeState()
	state.remember("${CONFIGX_RESIDUAL_REGISTERED}")
	if got, ok := findResidualInStringState("${CONFIGX_RESIDUAL_REGISTERED}-x", state); ok {
		t.Fatalf("registered literal reported as residual: %q", got)
	}
	// Escaped literal is skipped when scanning residuals.
	if got, ok := findResidualInStringState("${CONFIGX_RESIDUAL_REGISTERED}", state); ok {
		t.Fatalf("registered whole literal reported as residual: %q", got)
	}
	if got := normalizeConfigValue([]byte("bytes")); got != "bytes" {
		t.Fatalf("normalizeConfigValue(bytes) = %#v", got)
	}
	if _, err := expandValue(string([]byte("${CONFIGX_MISSING_BYTES}")), map[string]any{}); err == nil {
		t.Fatal("expandValue(missing) error = nil")
	}
	if err := Resolver(map[string]any{"v": []byte("${CONFIGX_MISSING_BYTES}")}); err == nil {
		t.Fatal("Resolver(bytes missing) error = nil")
	}
	if _, ok := findResidualPlaceholder(123); ok {
		t.Fatal("non-string reported as residual")
	}
	if got := toString([]byte("bytes")); got != "bytes" {
		t.Fatalf("toString(bytes) = %q", got)
	}
}

func TestConfiguredWatchReloadEnvPriority(t *testing.T) {
	t.Setenv("KRATOS_LOG_LEVEL", "warn")
	base := file.NewSource(writeTempFile(t, "a.yaml", "log:\n  level: info\n"))
	wrapped := WithEnvPriority([]kratosconfig.Source{base}, "KRATOS")
	ws := wrapped[0].(*envPrioritySource)
	kvs, err := ws.Load()
	if err != nil || len(kvs) != 2 {
		t.Fatalf("Load() = %d kvs, %v", len(kvs), err)
	}
	// Ensure the env source appended after the base source has priority.
	if kvs[len(kvs)-1].Format != "json" {
		t.Fatalf("last kv = %+v, want env json source", kvs[len(kvs)-1])
	}
}

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestResolverEscapeStatePerConfigAndReload(t *testing.T) {
	t.Setenv("CONFIGX_SHARED_LITERAL", "expanded")
	first := map[string]any{"v": "$${CONFIGX_SHARED_LITERAL}"}
	if err := Resolver(first); err != nil {
		t.Fatalf("Resolver(first) error = %v", err)
	}
	if first["v"] != "${CONFIGX_SHARED_LITERAL}" {
		t.Fatalf("first escaped = %#v", first["v"])
	}
	// A separate config map must not inherit the escape state of another config.
	second := map[string]any{"v": "${CONFIGX_SHARED_LITERAL}"}
	if err := Resolver(second); err != nil {
		t.Fatalf("Resolver(second) error = %v", err)
	}
	if second["v"] != "expanded" {
		t.Fatalf("second resolved = %#v, want expanded", second["v"])
	}

	// Reload idempotency carries state inside the same config map only.
	reload := map[string]any{"a": "$${CONFIGX_SHARED_LITERAL}", "b": "plain"}
	if err := Resolver(reload); err != nil {
		t.Fatalf("Resolver(reload) error = %v", err)
	}
	if err := Resolver(reload); err != nil {
		t.Fatalf("Resolver(reload second) error = %v", err)
	}
	if reload["a"] != "${CONFIGX_SHARED_LITERAL}" {
		t.Fatalf("reload escaped = %#v", reload["a"])
	}

	// Removed escaped values are pruned from the persisted state.
	pruned := map[string]any{"keep": "$${CONFIGX_KEEP_LITERAL}", "drop": "$${CONFIGX_DROP_LITERAL}"}
	if err := Resolver(pruned); err != nil {
		t.Fatalf("Resolver(pruned) error = %v", err)
	}
	delete(pruned, "drop")
	if err := Resolver(pruned); err != nil {
		t.Fatalf("Resolver(pruned second) error = %v", err)
	}
	persisted := loadEscapeState(pruned)
	if !persisted.isEscaped("${CONFIGX_KEEP_LITERAL}") {
		t.Fatal("kept escape literal lost")
	}
	if persisted.isEscaped("${CONFIGX_DROP_LITERAL}") {
		t.Fatal("removed escape literal was not pruned")
	}
	storeEscapeState(pruned, newEscapeState())
	if _, ok := pruned[escapeStateKey]; ok {
		t.Fatal("empty escape state was not removed")
	}
	withState := map[string]any{escapeStateKey: "ignored", "v": "$${CONFIGX_LIT}"}
	st := newEscapeState()
	st.remember("${CONFIGX_LIT}")
	storeEscapeState(withState, st)
	unclosed := map[string]any{"v": "$${CONFIGX_UNCLOSED"}
	if err := Resolver(unclosed); err != nil {
		t.Fatalf("Resolver(unclosed) error = %v", err)
	}
	if unclosed["v"] != "${CONFIGX_UNCLOSED" {
		t.Fatalf("unclosed escaped = %#v", unclosed["v"])
	}
	if err := Resolver(unclosed); err != nil {
		t.Fatalf("Resolver(unclosed second) error = %v", err)
	}
	if err := Resolver(map[string]any{
		"nested": map[string]any{"v": "$${NESTED_STATE_LITERAL}"},
		"list":   []any{"$${LIST_STATE_LITERAL}"},
	}); err != nil {
		t.Fatalf("Resolver(nested state) error = %v", err)
	}

	// Malformed or missing persisted state is ignored safely.
	for _, raw := range []any{123, "", "not-json"} {
		input := map[string]any{escapeStateKey: raw, "v": "plain"}
		if err := Resolver(input); err != nil {
			t.Fatalf("Resolver(state %#v) error = %v", raw, err)
		}
	}
}

func TestResolverEscapeStateSurvivesKratosClone(t *testing.T) {
	input := map[string]any{
		"literal": "$${CONFIGX_KEEP}",
		"nested":  map[string]any{"e": "$${CONFIGX_NESTED}"},
	}
	if err := Resolver(input); err != nil {
		t.Fatalf("Resolver() error = %v", err)
	}
	gob.Register(map[string]any{})
	gob.Register([]any{})
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(input); err != nil {
		t.Fatalf("gob Encode() error = %v", err)
	}
	var cloned map[string]any
	if err := gob.NewDecoder(&buf).Decode(&cloned); err != nil {
		t.Fatalf("gob Decode() error = %v", err)
	}
	if err := Resolver(cloned); err != nil {
		t.Fatalf("Resolver(cloned) error = %v", err)
	}
	if cloned["literal"] != "${CONFIGX_KEEP}" || cloned["nested"].(map[string]any)["e"] != "${CONFIGX_NESTED}" {
		t.Fatalf("cloned escapes = %#v", cloned)
	}
}
