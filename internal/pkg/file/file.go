// Package file 封装基于对象存储的文件上传与下载能力：Service 提供存储层
// 流式上传、大小与类型限制、key 策略、下载/元数据/删除/预签名；HTTPHandler
// 提供 multipart 上传与流式/Range 下载的 HTTP 处理器封装。
package file

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"strings"
	"time"

	"kratos-wsx-layout/internal/pkg/idgen"
	"kratos-wsx-layout/internal/pkg/storage"
)

var (
	// ErrFileTooLarge 表示上传文件超过 MaxSize 限制。
	ErrFileTooLarge = errors.New("file: file exceeds maximum size")
	// ErrUnsupportedContentType 表示文件类型不在 AllowedContentTypes 中。
	ErrUnsupportedContentType = errors.New("file: unsupported content type")
	// ErrUnsupportedExtension 表示文件扩展名不在 AllowedExtensions 中。
	ErrUnsupportedExtension = errors.New("file: unsupported file extension")
	// ErrInvalidFilename 表示文件名缺失或包含非法字符/路径。
	ErrInvalidFilename = errors.New("file: invalid filename")
	// ErrNilReader 表示上传未提供 Reader。
	ErrNilReader = errors.New("file: reader is required")
	// ErrPresignUnsupported 表示底层 ObjectStore 不支持预签名 URL。
	ErrPresignUnsupported = errors.New("file: presigned URL is not supported")
	// ErrInvalidExpiry 表示预签名有效期不在 [storage.MinPresignExpiry, storage.MaxPresignExpiry] 内。
	ErrInvalidExpiry = errors.New("file: presign expiry must be between 1s and 7 days")
	// ErrRangeNotSupported 表示底层下载流不支持 Seek，无法处理 Range 请求。
	ErrRangeNotSupported = errors.New("file: range request is not supported for streaming download")
)

// KeyFunc 根据原始文件名与解析后的 Content-Type 生成对象 key。
type KeyFunc func(ctx context.Context, filename, contentType string) (string, error)

// Options 配置文件上传服务。KeyPrefix 仅作用于自动生成的 key；显式传入
// UploadInput.Key 时按原 key 使用。
type Options struct {
	// MaxSize 为单文件最大字节数；0 表示不限制，负数非法。
	MaxSize int64
	// AllowedContentTypes 为允许的媒体类型，支持精确类型（如 image/png）、
	// 类型通配（如 image/*）与 "*"/"*/*" 表示全部；为空表示不限制。
	AllowedContentTypes []string
	// AllowedExtensions 为允许的扩展名（如 .png 或 png），大小写不敏感；
	// 为空表示不限制。
	AllowedExtensions []string
	// KeyPrefix 为自动生成 key 的路径前缀（如 uploads），会被规范化为无首尾
	// 斜杠的合法 key。
	KeyPrefix string
	// KeyFunc 可选自定义自动生成 key 的策略；返回值必须通过 storage.ValidateKey。
	KeyFunc KeyFunc
}

// UploadInput 描述一次上传请求。
type UploadInput struct {
	// Filename 为原始文件名；为空时若提供 Key，则使用 Key 的最后一段作为显示名。
	Filename string
	// ContentType 为客户端声明的类型；为空时按扩展名推断，仍未知则使用
	// application/octet-stream。
	ContentType string
	// Reader 为文件内容流；上传过程中按 MaxSize 强制限制并响应 context 取消。
	Reader io.Reader
	// Key 为可选显式对象 key；为空时由 KeyFunc 或默认策略生成。
	Key string
	// Size 为可选已知大小；>= 0 时用于上传前快速超限判断，< 0 表示未知。
	// 无论是否提供，流式读取时都会再次受 MaxSize 约束。
	Size int64
}

// Info 描述上传或下载的文件信息；Filename 为清理后的原始文件名（上传）或
// key 的最后一段（下载/元数据查询）。
type Info struct {
	storage.ObjectInfo
	Filename string
}

// Service 是文件上传下载的高层封装。
type Service struct {
	store        storage.ObjectStore
	maxSize      int64
	allowedTypes []string // 已归一化的小写类型规则
	allowedExts  []string // 已归一化的小写 .ext 规则
	prefix       string   // 已去除首尾斜杠的 key 前缀
	keyFunc      KeyFunc
	presigner    Presigner              // 底层存储支持预签名时非 nil
	newUUID      func() (string, error) // 测试可替换的 key 标识生成器
}

// Presigner 是 ObjectStore 可选实现的预签名能力接口（如 S3Store）；
// 底层存储需显式实现该接口，Service 在构造时探测并缓存。
type Presigner interface {
	PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error)
	PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error)
}

// statter 是 ObjectStore 可选实现的元数据查询能力接口（如 S3Store）；
// 实现时 Service.Stat 直接调用，避免打开并关闭对象读取流。
type statter interface {
	Stat(ctx context.Context, key string) (storage.ObjectInfo, error)
}

// NewService 校验配置并创建文件服务。store 为必填项。
func NewService(store storage.ObjectStore, opts Options) (*Service, error) {
	if store == nil {
		return nil, errors.New("file: object store is required")
	}
	if opts.MaxSize < 0 {
		return nil, errors.New("file: max size must not be negative")
	}
	prefix := strings.Trim(strings.TrimSpace(opts.KeyPrefix), "/")
	if prefix != "" {
		if err := storage.ValidateKey(prefix); err != nil {
			return nil, fmt.Errorf("file: invalid key prefix: %w", err)
		}
	}
	types, err := normalizeContentTypes(opts.AllowedContentTypes)
	if err != nil {
		return nil, err
	}
	exts, err := normalizeExtensions(opts.AllowedExtensions)
	if err != nil {
		return nil, err
	}
	svc := &Service{
		store:        store,
		maxSize:      opts.MaxSize,
		allowedTypes: types,
		allowedExts:  exts,
		prefix:       prefix,
		keyFunc:      opts.KeyFunc,
		newUUID:      idgen.NewUUIDStringWithError,
	}
	if p, ok := store.(Presigner); ok {
		svc.presigner = p
	}
	return svc, nil
}

// normalizeContentTypes 归一化允许的媒体类型规则，拒绝非法通配写法。
func normalizeContentTypes(rules []string) ([]string, error) {
	out := make([]string, 0, len(rules))
	for _, raw := range rules {
		rule := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case rule == "":
			continue
		case rule == "*" || rule == "*/*":
			out = append(out, "*/*")
		case strings.HasSuffix(rule, "/*"):
			prefix := strings.TrimSuffix(rule, "/*")
			if prefix == "" || strings.ContainsAny(prefix, "*/") {
				return nil, fmt.Errorf("file: invalid allowed content type %q", raw)
			}
			out = append(out, rule)
		default:
			mediaType, _, err := mime.ParseMediaType(rule)
			if err != nil || mediaType == "" || strings.Contains(mediaType, "*") {
				return nil, fmt.Errorf("file: invalid allowed content type %q", raw)
			}
			out = append(out, mediaType)
		}
	}
	return out, nil
}

// normalizeExtensions 归一化扩展名为小写且带前导点的形式，拒绝非法字符。
func normalizeExtensions(rules []string) ([]string, error) {
	out := make([]string, 0, len(rules))
	for _, raw := range rules {
		ext := strings.ToLower(strings.TrimSpace(raw))
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		if ext == "." || strings.ContainsAny(ext, "/\\ \t\r\n") {
			return nil, fmt.Errorf("file: invalid allowed extension %q", raw)
		}
		out = append(out, ext)
	}
	return out, nil
}

// sanitizeFilename 清理文件名为安全的最后一段：拒绝空名、./..、控制字符与超长
// 名称，去除尾随点与空格，防止路径穿越与隐藏后缀歧义。
func sanitizeFilename(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", ErrInvalidFilename
	}
	name = strings.ReplaceAll(name, "\\", "/")
	base := path.Base(name)
	if base == "." || base == ".." || base == "/" {
		return "", ErrInvalidFilename
	}
	for _, r := range base {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalidFilename
		}
	}
	base = strings.TrimRight(base, ". ")
	if base == "" || len(base) > 255 {
		return "", ErrInvalidFilename
	}
	return base, nil
}

// resolveContentType 解析显式 Content-Type（去除参数、转小写）；为空时按扩展名
// 推断，无法推断则返回 application/octet-stream。
func resolveContentType(raw, filename string) (string, error) {
	if raw = strings.TrimSpace(raw); raw != "" {
		mediaType, _, err := mime.ParseMediaType(raw)
		if err != nil {
			return "", fmt.Errorf("file: invalid content type %q: %w", raw, err)
		}
		return strings.ToLower(mediaType), nil
	}
	if ext := path.Ext(filename); ext != "" {
		if ct := mime.TypeByExtension(strings.ToLower(ext)); ct != "" {
			if mediaType, _, err := mime.ParseMediaType(ct); err == nil {
				return strings.ToLower(mediaType), nil
			}
		}
	}
	return "application/octet-stream", nil
}

// contentTypeAllowed 判断媒体类型是否匹配规则列表；空规则表示不限制。
func contentTypeAllowed(contentType string, rules []string) bool {
	if len(rules) == 0 {
		return true
	}
	for _, rule := range rules {
		if rule == "*/*" || rule == contentType {
			return true
		}
		if strings.HasSuffix(rule, "/*") && strings.HasPrefix(contentType, strings.TrimSuffix(rule, "*")) {
			return true
		}
	}
	return false
}

// extensionAllowed 判断文件扩展名是否匹配规则列表；空规则表示不限制。
func extensionAllowed(filename string, rules []string) bool {
	if len(rules) == 0 {
		return true
	}
	ext := strings.ToLower(path.Ext(filename))
	for _, rule := range rules {
		if ext == rule {
			return true
		}
	}
	return false
}

// Upload 按配置校验并流式上传文件。流式读取超过 MaxSize 时返回
// ErrFileTooLarge 且不会提交对象；key 与文件名非法返回相应错误。
func (s *Service) Upload(ctx context.Context, in UploadInput) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if in.Reader == nil {
		return Info{}, ErrNilReader
	}
	if in.Key != "" {
		if err := storage.ValidateKey(in.Key); err != nil {
			return Info{}, err
		}
	}
	filename := in.Filename
	if filename == "" {
		if in.Key == "" {
			return Info{}, ErrInvalidFilename
		}
		filename = path.Base(in.Key)
	} else {
		var err error
		filename, err = sanitizeFilename(filename)
		if err != nil {
			return Info{}, err
		}
	}
	contentType, err := resolveContentType(in.ContentType, filename)
	if err != nil {
		return Info{}, err
	}
	if !contentTypeAllowed(contentType, s.allowedTypes) {
		return Info{}, fmt.Errorf("%w: %s", ErrUnsupportedContentType, contentType)
	}
	if !extensionAllowed(filename, s.allowedExts) {
		return Info{}, fmt.Errorf("%w: %s", ErrUnsupportedExtension, path.Ext(filename))
	}
	if s.maxSize > 0 && in.Size > s.maxSize {
		return Info{}, ErrFileTooLarge
	}
	key := in.Key
	if key == "" {
		if s.keyFunc != nil {
			key, err = s.keyFunc(ctx, filename, contentType)
			if err != nil {
				return Info{}, fmt.Errorf("file: generate key: %w", err)
			}
		} else {
			key, err = s.defaultKey(filename)
			if err != nil {
				return Info{}, err
			}
		}
		if err := storage.ValidateKey(key); err != nil {
			return Info{}, err
		}
	}
	var reader io.Reader = in.Reader
	if s.maxSize > 0 {
		reader = &limitReader{r: in.Reader, remaining: s.maxSize}
	}
	obj, err := s.store.Put(ctx, key, reader, contentType)
	if err != nil {
		return Info{}, err
	}
	return Info{ObjectInfo: obj, Filename: filename}, nil
}

// defaultKey 生成 "KeyPrefix/ + UUIDv7 + 小写扩展名" 形式的对象 key。
func (s *Service) defaultKey(filename string) (string, error) {
	id, err := s.newUUID()
	if err != nil {
		return "", fmt.Errorf("file: generate object key: %w", err)
	}
	key := id + strings.ToLower(path.Ext(filename))
	if s.prefix != "" {
		key = s.prefix + "/" + key
	}
	return key, nil
}

// limitReader 在读取超过 remaining 字节时返回 ErrFileTooLarge，避免对象存储
// 在超限后仍继续读取或提交对象。
type limitReader struct {
	r         io.Reader
	remaining int64
}

func (l *limitReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for l.remaining == 0 {
		var buf [1]byte
		n, err := l.r.Read(buf[:])
		if n > 0 {
			return 0, ErrFileTooLarge
		}
		if err != nil {
			return 0, err
		}
	}
	if int64(len(p)) > l.remaining {
		p = p[:l.remaining]
	}
	n, err := l.r.Read(p)
	l.remaining -= int64(n)
	return n, err
}

// Download 打开对象读取流并返回文件信息；调用方负责关闭 ReadCloser。
func (s *Service) Download(ctx context.Context, key string) (io.ReadCloser, Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, Info{}, err
	}
	if err := storage.ValidateKey(key); err != nil {
		return nil, Info{}, err
	}
	rc, obj, err := s.store.Get(ctx, key)
	if err != nil {
		return nil, Info{}, err
	}
	return rc, Info{ObjectInfo: obj, Filename: path.Base(key)}, nil
}

// Stat 返回文件信息；底层存储实现 Stat 时直接调用，否则通过 Download 打开
// 后立即关闭读取流。
func (s *Service) Stat(ctx context.Context, key string) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	if err := storage.ValidateKey(key); err != nil {
		return Info{}, err
	}
	if st, ok := s.store.(statter); ok {
		obj, err := st.Stat(ctx, key)
		if err != nil {
			return Info{}, err
		}
		return Info{ObjectInfo: obj, Filename: path.Base(key)}, nil
	}
	rc, info, err := s.Download(ctx, key)
	if err != nil {
		return Info{}, err
	}
	if err := rc.Close(); err != nil {
		return Info{}, fmt.Errorf("file: close object reader: %w", err)
	}
	return info, nil
}

// Delete 删除对象。
func (s *Service) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := storage.ValidateKey(key); err != nil {
		return err
	}
	return s.store.Delete(ctx, key)
}

// Exists 判断对象是否存在。
func (s *Service) Exists(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := storage.ValidateKey(key); err != nil {
		return false, err
	}
	return s.store.Exists(ctx, key)
}

// PresignGet 生成预签名下载 URL；底层存储需实现 Presigner（如 S3Store）。
func (s *Service) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error) {
	return s.presign(ctx, key, expiry, true)
}

// PresignPut 生成预签名上传 URL；底层存储需实现 Presigner（如 S3Store）。
// 生成的 URL 直接写入对象存储，不经过 Service.Upload 的大小/类型/扩展名
// 与覆盖策略校验，调用方应使用受控 key 并自行约束使用范围。
func (s *Service) PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error) {
	return s.presign(ctx, key, expiry, false)
}

// presign 统一校验预签名请求并分发到 GET/PUT 签名实现；先校验输入再检查
// 底层能力，避免不支持预签名时掩盖非法 key 或有效期。
func (s *Service) presign(ctx context.Context, key string, expiry time.Duration, get bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := storage.ValidateKey(key); err != nil {
		return "", err
	}
	if expiry < storage.MinPresignExpiry || expiry > storage.MaxPresignExpiry {
		return "", ErrInvalidExpiry
	}
	if s.presigner == nil {
		return "", ErrPresignUnsupported
	}
	if get {
		return s.presigner.PresignGet(ctx, key, expiry)
	}
	return s.presigner.PresignPut(ctx, key, expiry)
}
