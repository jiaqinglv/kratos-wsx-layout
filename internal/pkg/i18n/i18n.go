// Package i18n 提供服务端多语言资源、语言协商以及错误消息本地化中间件。
//
// 语言标签使用 BCP 47（如 en、zh-CN）。HTTP 通过 X-Language 与
// Accept-Language 解析；gRPC 通过 x-language 与 accept-language metadata 解析。
// 错误身份（Code/Reason）永不翻译，只有可读的 Message 会按语言替换。
package i18n

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync"

	"kratos-wsx-layout/internal/pkg/consts"
	"kratos-wsx-layout/internal/pkg/errs"
	"github.com/go-kratos/kratos/v3/middleware"
	"github.com/go-kratos/kratos/v3/transport"
	"golang.org/x/text/language"
	grpcmetadata "google.golang.org/grpc/metadata"
)

const (
	// HeaderLanguage 是显式语言覆盖头，供 BFF/网关或客户端指定语言。
	HeaderLanguage = "X-Language"
	// HeaderAcceptLanguage 是标准语言协商头。
	HeaderAcceptLanguage = "Accept-Language"
	// DefaultLanguage 是默认回退语言。
	DefaultLanguage = "en"
)

const (
	grpcHeaderLanguage       = "x-language"
	grpcHeaderAcceptLanguage = "accept-language"
)

var (
	// ErrInvalidCatalogs 表示语言目录为空或缺少默认语言。
	ErrInvalidCatalogs = errors.New("i18n: catalogs are empty or missing fallback language")
	// ErrInvalidLanguage 表示语言标签或默认语言非法。
	ErrInvalidLanguage = errors.New("i18n: invalid language tag")
)

// Bundle 保存已加载的翻译目录与语言匹配器。
type Bundle struct {
	fallback string
	tags     []language.Tag
	matcher  language.Matcher
	catalogs map[string]map[string]string
}

//go:embed locales/*.json
var localeFS embed.FS

var (
	defaultOnce   sync.Once
	defaultBundle *Bundle
)

// Default 返回内嵌 en/zh-CN 目录的默认 Bundle，首次调用时懒加载。
func Default() *Bundle {
	defaultOnce.Do(func() {
		catalogs, _ := loadCatalogs(localeFS, "locales")
		bundle, _ := New(catalogs, DefaultLanguage)
		defaultBundle = bundle
	})
	return defaultBundle
}

// New 根据 catalogs（语言标签 → reason → message）和默认语言构建 Bundle。
// 默认语言必须存在对应目录；语言标签会规范化为 BCP 47 字符串。
func New(catalogs map[string]map[string]string, fallback string) (*Bundle, error) {
	if len(catalogs) == 0 {
		return nil, ErrInvalidCatalogs
	}
	fallbackTag, err := language.Parse(strings.TrimSpace(fallback))
	if err != nil {
		return nil, fmt.Errorf("%w: fallback %q: %v", ErrInvalidLanguage, fallback, err)
	}
	fallbackKey := fallbackTag.String()
	normalized := make(map[string]map[string]string, len(catalogs))
	var orderedTags []language.Tag
	for rawTag, catalog := range catalogs {
		tag, err := language.Parse(strings.TrimSpace(rawTag))
		if err != nil {
			return nil, fmt.Errorf("%w: %q: %v", ErrInvalidLanguage, rawTag, err)
		}
		key := tag.String()
		if _, exists := normalized[key]; exists {
			continue
		}
		normalized[key] = catalog
		if key != fallbackKey {
			orderedTags = append(orderedTags, tag)
		}
	}
	if _, ok := normalized[fallbackKey]; !ok {
		return nil, fmt.Errorf("%w: %q", ErrInvalidCatalogs, fallbackKey)
	}
	sort.Slice(orderedTags, func(i, j int) bool { return orderedTags[i].String() < orderedTags[j].String() })
	// 保证默认语言在首位，language.Matcher 会把第一位作为 fallback。
	orderedTags = append([]language.Tag{fallbackTag}, orderedTags...)
	return &Bundle{
		fallback: fallbackKey,
		tags:     orderedTags,
		matcher:  language.NewMatcher(orderedTags),
		catalogs: normalized,
	}, nil
}

// Resolve 解析显式语言（X-Language）与 Accept-Language，返回支持的语言标签。
// 显式语言优先；都不可用时返回默认语言。
func (b *Bundle) Resolve(explicit, acceptLanguage string) string {
	if b == nil {
		return DefaultLanguage
	}
	candidates := make([]string, 0, 2)
	if value := strings.TrimSpace(explicit); value != "" {
		candidates = append(candidates, value)
	}
	if value := strings.TrimSpace(acceptLanguage); value != "" {
		candidates = append(candidates, value)
	}
	_, index := language.MatchStrings(b.matcher, candidates...)
	if index <= 0 || index >= len(b.tags) {
		return b.fallback
	}
	return b.tags[index].String()
}

// Translate 返回指定语言的 reason 对应消息；缺少翻译时回退默认语言目录，
// 再不匹配则返回 fallbackMessage。
func (b *Bundle) Translate(lang, reason, fallbackMessage string) string {
	if b == nil || reason == "" {
		return fallbackMessage
	}
	key := b.Resolve(lang, "")
	if catalog := b.catalogs[key]; catalog != nil {
		if message, ok := catalog[reason]; ok && message != "" {
			return message
		}
	}
	if catalog := b.catalogs[b.fallback]; catalog != nil {
		if message, ok := catalog[reason]; ok && message != "" {
			return message
		}
	}
	return fallbackMessage
}

// Languages 返回支持的规范化语言标签列表（默认语言在首位）。
func (b *Bundle) Languages() []string {
	if b == nil {
		return nil
	}
	result := make([]string, 0, len(b.tags))
	for _, tag := range b.tags {
		result = append(result, tag.String())
	}
	return result
}

// TranslateError 按 context 中的语言本地化错误 Message；Code/Reason/元数据/
// cause/grpcCode 保持不变。非 errs.Error 会先经过 errs.Normalize。
func (b *Bundle) TranslateError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errs.IsRedirect(err) {
		if errs.RedirectSupported(ctx) {
			return err
		}
		return errs.UnsupportedRedirect()
	}
	var appErr *errs.Error
	if !errors.As(err, &appErr) {
		appErr = errs.Normalize(err)
	}
	if appErr == nil {
		return err
	}
	lang := consts.LanguageFromContext(ctx)
	if lang == "" {
		lang = b.fallback
	}
	return appErr.WithMessage(b.Translate(lang, appErr.Reason(), appErr.Message()))
}

// HTTPFilter 解析 X-Language/Accept-Language，写入请求上下文并设置
// Content-Language 与 Vary 响应头，供 BFF/网关显式指定语言。
func HTTPFilter(b *Bundle) func(http.Handler) http.Handler {
	if b == nil {
		b = Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lang := b.Resolve(r.Header.Get(HeaderLanguage), r.Header.Get(HeaderAcceptLanguage))
			ctx := consts.WithLanguage(r.Context(), lang)
			w.Header().Set("Content-Language", lang)
			w.Header().Add("Vary", HeaderAcceptLanguage)
			w.Header().Add("Vary", HeaderLanguage)
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// Language 返回服务端中间件，从 gRPC metadata 解析语言并写入 context。
// 已由 HTTP filter 设置语言时保持原值。
func Language(b *Bundle) middleware.Middleware {
	if b == nil {
		b = Default()
	}
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			if consts.LanguageFromContext(ctx) != "" {
				return handler(ctx, req)
			}
			explicit, acceptLanguage := languageFromContext(ctx)
			return handler(consts.WithLanguage(ctx, b.Resolve(explicit, acceptLanguage)), req)
		}
	}
}

// Errors 返回错误翻译中间件：应在 errs.Server 之后（外层）使用，使错误先被
// 归一化再按请求语言替换 Message。适用于 HTTP 与 gRPC、一元与流式 RPC。
func Errors(b *Bundle) middleware.Middleware {
	if b == nil {
		b = Default()
	}
	return func(handler middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			reply, err := handler(ctx, req)
			if err != nil {
				return reply, b.TranslateError(ctx, err)
			}
			return reply, nil
		}
	}
}

func languageFromContext(ctx context.Context) (explicit, acceptLanguage string) {
	if tr, ok := transport.FromServerContext(ctx); ok && tr.RequestHeader() != nil {
		explicit = tr.RequestHeader().Get(HeaderLanguage)
		acceptLanguage = tr.RequestHeader().Get(HeaderAcceptLanguage)
		if explicit != "" || acceptLanguage != "" {
			return explicit, acceptLanguage
		}
	}
	md, ok := grpcmetadata.FromIncomingContext(ctx)
	if !ok {
		return "", ""
	}
	if values := md.Get(grpcHeaderLanguage); len(values) > 0 {
		explicit = values[0]
	}
	if values := md.Get(grpcHeaderAcceptLanguage); len(values) > 0 {
		acceptLanguage = values[0]
	}
	return explicit, acceptLanguage
}

// loadCatalogs 从 fsys 的 dir 下读取所有 .json 目录文件（文件名作为语言标签）。
func loadCatalogs(fsys fs.FS, dir string) (map[string]map[string]string, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("i18n: read locale directory: %w", err)
	}
	catalogs := make(map[string]map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		data, err := fs.ReadFile(fsys, dir+"/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("i18n: read %s: %w", entry.Name(), err)
		}
		var catalog map[string]string
		if err := json.Unmarshal(data, &catalog); err != nil {
			return nil, fmt.Errorf("i18n: parse %s: %w", entry.Name(), err)
		}
		catalogs[strings.TrimSuffix(entry.Name(), ".json")] = catalog
	}
	return catalogs, nil
}
