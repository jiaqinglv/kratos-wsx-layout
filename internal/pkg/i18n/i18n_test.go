package i18n

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	kratoserrors "github.com/go-kratos/kratos/v3/errors"
	"github.com/go-kratos/kratos/v3/transport"

	grpcmetadata "google.golang.org/grpc/metadata"
)

func testBundle(t *testing.T) *Bundle {
	t.Helper()
	bundle, err := New(map[string]map[string]string{
		"en": {
			"TODO_NOT_FOUND": "Todo not found",
			"INTERNAL_ERROR": "Internal error",
		},
		"zh-CN": {
			"TODO_NOT_FOUND": "Todo 不存在",
		},
	}, "en")
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return bundle
}

func TestNewAndDefault(t *testing.T) {
	bundle := testBundle(t)
	if got, want := bundle.fallback, "en"; got != want {
		t.Fatalf("fallback = %q, want %q", got, want)
	}
	if languages := bundle.Languages(); len(languages) != 2 || languages[0] != "en" {
		t.Fatalf("Languages() = %v", languages)
	}
	if bundle.catalogs["zh-CN"]["TODO_NOT_FOUND"] == "" {
		t.Fatal("zh-CN catalog missing")
	}

	if _, err := New(nil, "en"); !errors.Is(err, ErrInvalidCatalogs) {
		t.Fatalf("New(nil) error = %v", err)
	}
	if _, err := New(map[string]map[string]string{"en": {}}, "not a tag!"); !errors.Is(err, ErrInvalidLanguage) {
		t.Fatalf("New(invalid fallback) error = %v", err)
	}
	if _, err := New(map[string]map[string]string{"not a tag!": {}, "en": {}}, "en"); !errors.Is(err, ErrInvalidLanguage) {
		t.Fatalf("New(invalid catalog tag) error = %v", err)
	}
	if _, err := New(map[string]map[string]string{"zh-CN": {}}, "en"); !errors.Is(err, ErrInvalidCatalogs) {
		t.Fatalf("New(missing fallback catalog) error = %v", err)
	}
	duplicate, err := New(map[string]map[string]string{"en": {}, "EN": {}}, "en")
	if err != nil {
		t.Fatalf("New(duplicate canonical tag) error = %v", err)
	}
	if got := duplicate.Languages(); len(got) != 1 || got[0] != "en" {
		t.Fatalf("New(duplicate).Languages() = %v", got)
	}
	multi, err := New(map[string]map[string]string{
		"en":    {},
		"zh-CN": {},
		"ja":    {},
	}, "en")
	if err != nil {
		t.Fatalf("New(multi) error = %v", err)
	}
	if got := multi.Languages(); len(got) != 3 || got[0] != "en" || got[1] != "ja" || got[2] != "zh-CN" {
		t.Fatalf("New(multi).Languages() = %v", got)
	}

	if Default() == nil {
		t.Fatal("Default() = nil")
	}
	if Default() != Default() {
		t.Fatal("Default() not stable")
	}
	if got := Default().Translate("zh-CN", "TODO_NOT_FOUND", "fallback"); got != "Todo 不存在" {
		t.Fatalf("Default().Translate() = %q", got)
	}
	if got := Default().Languages(); len(got) < 2 {
		t.Fatalf("Default().Languages() = %v", got)
	}
}

func TestResolveAndTranslate(t *testing.T) {
	bundle := testBundle(t)
	cases := []struct {
		name     string
		explicit string
		accept   string
		want     string
	}{
		{name: "explicit", explicit: "zh-CN", accept: "en", want: "zh-CN"},
		{name: "accept", explicit: "", accept: "zh-CN,en;q=0.8", want: "zh-CN"},
		{name: "invalid explicit falls back to accept", explicit: "not a tag", accept: "zh-CN", want: "zh-CN"},
		{name: "unsupported", explicit: "ja", accept: "ja", want: "en"},
		{name: "empty", explicit: "", accept: "", want: "en"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := bundle.Resolve(tc.explicit, tc.accept); got != tc.want {
				t.Fatalf("Resolve(%q,%q) = %q, want %q", tc.explicit, tc.accept, got, tc.want)
			}
		})
	}

	if got := bundle.Translate("zh-CN", "TODO_NOT_FOUND", "fallback"); got != "Todo 不存在" {
		t.Fatalf("Translate(zh) = %q", got)
	}
	if got := bundle.Translate("zh-CN", "INTERNAL_ERROR", "fallback"); got != "Internal error" {
		t.Fatalf("Translate(fallback catalog) = %q", got)
	}
	if got := bundle.Translate("zh-CN", "UNKNOWN", "fallback"); got != "fallback" {
		t.Fatalf("Translate(unknown) = %q", got)
	}
	if got := bundle.Translate("", "", "fallback"); got != "fallback" {
		t.Fatalf("Translate(empty reason) = %q", got)
	}
	var nilBundle *Bundle
	if got := nilBundle.Resolve("zh-CN", ""); got != DefaultLanguage {
		t.Fatalf("nil Resolve() = %q", got)
	}
	if got := nilBundle.Translate("zh-CN", "X", "fallback"); got != "fallback" {
		t.Fatalf("nil Translate() = %q", got)
	}
	if got := nilBundle.Languages(); got != nil {
		t.Fatalf("nil Languages() = %v", got)
	}
}

func TestTranslateError(t *testing.T) {
	bundle := testBundle(t)
	appErr := errs.NotFound("TODO_NOT_FOUND", "todo not found").
		WithMetadata(map[string]string{"field": "id"})
	ctx := consts.WithLanguage(context.Background(), "zh-CN")
	localized := bundle.TranslateError(ctx, appErr)
	var got *errs.Error
	if !errors.As(localized, &got) {
		t.Fatalf("TranslateError() type = %T", localized)
	}
	if got.Code() != 404 || got.Reason() != "TODO_NOT_FOUND" || got.Message() != "Todo 不存在" {
		t.Fatalf("TranslateError() = code=%d reason=%q message=%q", got.Code(), got.Reason(), got.Message())
	}
	if metadata := kratoserrors.FromError(got).Metadata["field"]; metadata != "id" {
		t.Fatalf("TranslateError() metadata = %v", metadata)
	}
	if bundle.TranslateError(ctx, nil) != nil {
		t.Fatal("TranslateError(nil) != nil")
	}
	// 重定向错误不参与错误翻译，保持原始错误类型与内容。
	rd := redirectTestError{}
	if got := bundle.TranslateError(ctx, rd); got != rd {
		t.Fatalf("TranslateError(redirect) = %v", got)
	}
	// Missing language uses fallback; typed nil error is handled safely.
	if got := bundle.TranslateError(context.Background(), (*errs.Error)(nil)); got == nil {
		t.Fatal("TranslateError(typed nil) = nil")
	}
	if got := bundle.TranslateError(context.Background(), appErr); got == nil {
		t.Fatal("TranslateError(no language) = nil")
	}
	// Generic errors are normalized before translation.
	if got := bundle.TranslateError(ctx, errors.New("boom")); got == nil {
		t.Fatal("TranslateError(generic) = nil")
	}
	// Missing reason falls back to the original message.
	fallback := bundle.TranslateError(consts.WithLanguage(context.Background(), "zh-CN"), errs.BadRequest("UNKNOWN_REASON", "original"))
	var fb *errs.Error
	if !errors.As(fallback, &fb) || fb.Message() != "original" {
		t.Fatalf("TranslateError(missing reason) = %v", fallback)
	}
}

func TestHTTPFilterAndLanguageMiddleware(t *testing.T) {
	bundle := testBundle(t)
	handler := HTTPFilter(bundle)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := consts.LanguageFromContext(r.Context()); got != "zh-CN" {
			t.Fatalf("context language = %q", got)
		}
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(HeaderLanguage, "zh-CN")
	req.Header.Set(HeaderAcceptLanguage, "en")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Language"); got != "zh-CN" {
		t.Fatalf("Content-Language = %q", got)
	}
	if vary := rec.Header().Values("Vary"); !slices.Contains(vary, HeaderAcceptLanguage) || !slices.Contains(vary, HeaderLanguage) {
		t.Fatalf("Vary = %v", vary)
	}

	// gRPC metadata language middleware.
	mdCtx := grpcmetadata.NewIncomingContext(context.Background(), grpcmetadata.Pairs(
		grpcHeaderLanguage, "zh-CN",
		grpcHeaderAcceptLanguage, "en",
	))
	languageMiddleware := Language(bundle)
	_, err := languageMiddleware(func(ctx context.Context, _ any) (any, error) {
		if got := consts.LanguageFromContext(ctx); got != "zh-CN" {
			t.Fatalf("gRPC language = %q", got)
		}
		return nil, nil
	})(mdCtx, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Existing language is not overwritten.
	existing := consts.WithLanguage(context.Background(), "zh-CN")
	_, err = languageMiddleware(func(ctx context.Context, _ any) (any, error) {
		if got := consts.LanguageFromContext(ctx); got != "zh-CN" {
			t.Fatalf("existing language = %q", got)
		}
		return nil, nil
	})(existing, nil)
	if err != nil {
		t.Fatal(err)
	}

	// No metadata uses fallback.
	_, err = languageMiddleware(func(ctx context.Context, _ any) (any, error) {
		if got := consts.LanguageFromContext(ctx); got != "en" {
			t.Fatalf("fallback language = %q", got)
		}
		return nil, nil
	})(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Language is also resolved from a Kratos transport header.
	trCtx := transport.NewServerContext(context.Background(), fakeTransport{header: fakeHeader{HeaderLanguage: "zh-CN"}})
	_, err = languageMiddleware(func(ctx context.Context, _ any) (any, error) {
		if got := consts.LanguageFromContext(ctx); got != "zh-CN" {
			t.Fatalf("transport language = %q", got)
		}
		return nil, nil
	})(trCtx, nil)
	if err != nil {
		t.Fatal(err)
	}

	// nil bundle uses Default.
	handler = HTTPFilter(nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	if Language(nil) == nil || Errors(nil) == nil {
		t.Fatal("nil bundle middleware = nil")
	}
}

func TestErrorsMiddleware(t *testing.T) {
	bundle := testBundle(t)
	ctx := consts.WithLanguage(context.Background(), "zh-CN")
	mw := Errors(bundle)
	_, err := mw(func(context.Context, any) (any, error) {
		return nil, errs.NotFound("TODO_NOT_FOUND", "todo not found")
	})(ctx, nil)
	var appErr *errs.Error
	if !errors.As(err, &appErr) || appErr.Message() != "Todo 不存在" || appErr.Reason() != "TODO_NOT_FOUND" {
		t.Fatalf("Errors() = %v", err)
	}
	if _, err := mw(func(context.Context, any) (any, error) {
		return "ok", nil
	})(ctx, nil); err != nil {
		t.Fatalf("Errors() nil error = %v", err)
	}
	// A nil bundle still yields a usable middleware.
	var nilBundle *Bundle
	if _, err := Errors(nilBundle)(func(context.Context, any) (any, error) {
		return nil, errors.New("boom")
	})(ctx, nil); err == nil {
		t.Fatal("Errors(nil bundle) nil error")
	}
}

func TestLoadCatalogs(t *testing.T) {
	fsys := fstest.MapFS{
		"locales/en.json":     {Data: []byte(`{"A":"a"}`)},
		"locales/zh-CN.json":  {Data: []byte(`{"A":"甲"}`)},
		"locales/README.md":   {Data: []byte("ignored")},
		"locales/subdir":      {Mode: fs.ModeDir},
		"locales/ignored.txt": {Data: []byte("ignored")},
	}
	catalogs, err := loadCatalogs(fsys, "locales")
	if err != nil {
		t.Fatalf("loadCatalogs() error = %v", err)
	}
	if catalogs["en"]["A"] != "a" || catalogs["zh-CN"]["A"] != "甲" {
		t.Fatalf("loadCatalogs() = %v", catalogs)
	}

	if _, err := loadCatalogs(fsys, "missing"); err == nil {
		t.Fatal("loadCatalogs(missing dir) error = nil")
	}
	if _, err := loadCatalogs(fstest.MapFS{"locales/bad.json": &fstest.MapFile{Data: []byte("{")}}, "locales"); err == nil {
		t.Fatal("loadCatalogs(invalid json) error = nil")
	}
}

type fakeHeader map[string]string

func (h fakeHeader) Get(key string) string { return h[key] }
func (h fakeHeader) Set(key, value string) { h[key] = value }
func (h fakeHeader) Add(key, value string) { h[key] = value }
func (h fakeHeader) Keys() []string        { return nil }
func (h fakeHeader) Values(key string) []string {
	if value, ok := h[key]; ok {
		return []string{value}
	}
	return nil
}

type fakeTransport struct {
	kind   transport.Kind
	header fakeHeader
}

func (t fakeTransport) Kind() transport.Kind {
	if t.kind == "" {
		return transport.KindHTTP
	}
	return t.kind
}
func (t fakeTransport) Endpoint() string                { return "" }
func (t fakeTransport) Operation() string               { return "" }
func (t fakeTransport) RequestHeader() transport.Header { return t.header }
func (t fakeTransport) ReplyHeader() transport.Header   { return t.header }

type failingReadFS struct{}

func (failingReadFS) Open(string) (fs.File, error) { return nil, errors.New("open failed") }
func (failingReadFS) ReadDir(string) ([]fs.DirEntry, error) {
	return []fs.DirEntry{fileEntry("broken.json")}, nil
}

type fileEntry string

func (f fileEntry) Name() string               { return string(f) }
func (f fileEntry) IsDir() bool                { return false }
func (f fileEntry) Type() fs.FileMode          { return 0 }
func (f fileEntry) Info() (fs.FileInfo, error) { return nil, errors.New("not implemented") }

func TestLoadCatalogsReadError(t *testing.T) {
	if _, err := loadCatalogs(failingReadFS{}, "locales"); err == nil {
		t.Fatal("loadCatalogs(read error) error = nil")
	}
}

type redirectTestError struct{}

func (redirectTestError) Error() string           { return "redirect" }
func (redirectTestError) Redirect() (string, int) { return "/v2", 301 }

func TestTranslateErrorRedirectTransport(t *testing.T) {
	bundle := testBundle(t)
	ctx := consts.WithLanguage(context.Background(), "zh-CN")
	rd := redirectTestError{}
	httpCtx := transport.NewServerContext(ctx, fakeTransport{kind: transport.KindHTTP, header: fakeHeader{}})
	if got := bundle.TranslateError(httpCtx, rd); got != rd {
		t.Fatalf("TranslateError(HTTP redirect) = %v", got)
	}
	grpcCtx := transport.NewServerContext(ctx, fakeTransport{kind: transport.KindGRPC, header: fakeHeader{}})
	got := bundle.TranslateError(grpcCtx, rd)
	var appErr *errs.Error
	if !errors.As(got, &appErr) {
		t.Fatalf("TranslateError(gRPC redirect) type = %T, want *errs.Error", got)
	}
	if appErr.Code() != 501 || appErr.Reason() != errs.RedirectUnsupportedReason {
		t.Fatalf("TranslateError(gRPC redirect) = code=%d reason=%q", appErr.Code(), appErr.Reason())
	}
	if strings.Contains(appErr.Message(), "/v2") {
		t.Fatalf("TranslateError(gRPC redirect) leaked location: %q", appErr.Message())
	}
}
