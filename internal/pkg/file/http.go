package file

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"kratos-wsx-layout/internal/pkg/errs"
	"kratos-wsx-layout/internal/pkg/response"
	"kratos-wsx-layout/internal/pkg/storage"
)

const (
	// DefaultFileField 是 multipart 上传表单默认文件字段名。
	DefaultFileField = "file"
	// DefaultKeyQueryParam 是下载接口默认 key 查询参数名。
	DefaultKeyQueryParam = "key"
)

// HTTPOptions 配置 HTTP 上传下载处理器。
type HTTPOptions struct {
	// FileField 为 multipart 文件字段名；为空默认 "file"。
	FileField string
	// KeyQueryParam 为下载接口 key 查询参数名；为空默认 "key"。
	KeyQueryParam string
	// KeyPathPrefix 为可选的下载路径前缀（如 "/files/"）；设置后优先从 URL
	// 路径中提取 key，未匹配时回退到 KeyQueryParam。
	KeyPathPrefix string
	// Inline 为 true 时下载响应使用 Content-Disposition: inline，否则 attachment。
	Inline bool
}

// HTTPHandler 提供 multipart 上传与流式下载的 net/http 处理器。
type HTTPHandler struct {
	service *Service
	field   string
	query   string
	prefix  string
	inline  bool
}

// NewHTTPHandler 校验配置并创建 HTTP 处理器；service 为必填项。
func NewHTTPHandler(service *Service, opts HTTPOptions) (*HTTPHandler, error) {
	if service == nil {
		return nil, errors.New("file: service is required")
	}
	field := strings.TrimSpace(opts.FileField)
	if field == "" {
		field = DefaultFileField
	}
	query := strings.TrimSpace(opts.KeyQueryParam)
	if query == "" {
		query = DefaultKeyQueryParam
	}
	prefix := strings.TrimSpace(opts.KeyPathPrefix)
	if prefix != "" {
		if !strings.HasPrefix(prefix, "/") {
			prefix = "/" + prefix
		}
		if !strings.HasSuffix(prefix, "/") {
			prefix = prefix + "/"
		}
		trimmed := strings.Trim(prefix, "/")
		if trimmed == "" || storage.ValidateKey(trimmed) != nil {
			return nil, errors.New("file: invalid key path prefix")
		}
	}
	return &HTTPHandler{
		service: service,
		field:   field,
		query:   query,
		prefix:  prefix,
		inline:  opts.Inline,
	}, nil
}

// uploadResponse 是上传成功响应信封的 data 结构。
type uploadResponse struct {
	Key         string    `json:"key"`
	Filename    string    `json:"filename"`
	Size        int64     `json:"size"`
	ContentType string    `json:"content_type"`
	ModTime     time.Time `json:"mod_time"`
}

// Upload 处理 multipart/form-data 单文件上传，流式读取文件部分并返回统一
// 响应信封；文件字段由 HTTPOptions.FileField 指定。
func (h *HTTPHandler) Upload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeHTTPError(w, r, errs.New(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed"))
		return
	}
	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		writeHTTPError(w, r, errs.BadRequest("INVALID_MULTIPART", "multipart/form-data request is required"))
		return
	}
	reader := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeHTTPError(w, r, errs.BadRequest("INVALID_MULTIPART", "invalid multipart body"))
			return
		}
		if part.FormName() != h.field || part.FileName() == "" {
			_ = part.Close()
			continue
		}
		info, uploadErr := h.service.Upload(r.Context(), UploadInput{
			Filename:    part.FileName(),
			ContentType: part.Header.Get("Content-Type"),
			Reader:      part,
			Size:        -1,
		})
		_ = part.Close()
		if uploadErr != nil {
			writeHTTPError(w, r, uploadErr)
			return
		}
		_ = response.EncodeResponse(w, r, uploadResponse{
			Key:         info.Key,
			Filename:    info.Filename,
			Size:        info.Size,
			ContentType: info.ContentType,
			ModTime:     info.ModTime,
		})
		return
	}
	writeHTTPError(w, r, errs.BadRequest("FILE_REQUIRED", "file field is required"))
}

// Download 处理 GET/HEAD 文件下载：自动选择 Content-Type 与 Content-Disposition；
// 底层读取流支持 Seek 时委托 http.ServeContent 提供 Range/条件请求，否则返回
// 完整流式响应。
func (h *HTTPHandler) Download(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeHTTPError(w, r, errs.New(http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed"))
		return
	}
	key, err := h.keyFromRequest(r)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	rc, info, err := h.service.Download(r.Context(), key)
	if err != nil {
		writeHTTPError(w, r, err)
		return
	}
	defer func() { _ = rc.Close() }()

	seeker, isSeeker := rc.(io.ReadSeeker)
	if !isSeeker && r.Header.Get("Range") != "" {
		writeHTTPError(w, r, ErrRangeNotSupported)
		return
	}
	contentType := info.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", contentDisposition(info.Filename, h.inline))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if isSeeker {
		http.ServeContent(w, r, info.Filename, info.ModTime, seeker)
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, rc)
}

// keyFromRequest 按 KeyPathPrefix 优先、查询参数回退的顺序提取下载 key。
func (h *HTTPHandler) keyFromRequest(r *http.Request) (string, error) {
	if h.prefix != "" && strings.HasPrefix(r.URL.Path, h.prefix) {
		if key := strings.TrimPrefix(r.URL.Path, h.prefix); key != "" {
			return key, nil
		}
	}
	if key := r.URL.Query().Get(h.query); key != "" {
		return key, nil
	}
	return "", errs.BadRequest("FILE_KEY_REQUIRED", "file key is required")
}

// contentDisposition 生成安全的 Content-Disposition 头：ASCII 回退文件名替换
// 控制字符/引号/反斜杠与非 ASCII 字符，同时提供 RFC 5987 filename*。
func contentDisposition(filename string, inline bool) string {
	kind := "attachment"
	if inline {
		kind = "inline"
	}
	ascii := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '"' || r == '\\' || r > 0x7e {
			return '_'
		}
		return r
	}, filename)
	return fmt.Sprintf("%s; filename=\"%s\"; filename*=UTF-8''%s", kind, ascii, url.PathEscape(filename))
}

// writeHTTPError 将业务错误归一化后写入统一错误响应信封。
func writeHTTPError(w http.ResponseWriter, r *http.Request, err error) {
	response.EncodeError(w, r, normalizeHTTPError(err))
}

// normalizeHTTPError 将文件与存储错误映射为带稳定 Reason 的 errs.Error；
// 未识别错误交由 errs.Normalize 归一化为 500 并隐藏内部消息。
func normalizeHTTPError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, storage.ErrNotFound):
		return errs.NotFound("FILE_NOT_FOUND", "file not found")
	case errors.Is(err, ErrFileTooLarge):
		return errs.New(http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", err.Error())
	case errors.Is(err, ErrUnsupportedContentType):
		return errs.New(http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", err.Error())
	case errors.Is(err, ErrUnsupportedExtension):
		return errs.New(http.StatusUnsupportedMediaType, "UNSUPPORTED_FILE_EXTENSION", err.Error())
	case errors.Is(err, ErrInvalidFilename):
		return errs.BadRequest("INVALID_FILENAME", err.Error())
	case errors.Is(err, storage.ErrInvalidKey):
		return errs.BadRequest("INVALID_FILE_KEY", err.Error())
	case errors.Is(err, ErrNilReader):
		return errs.BadRequest("INVALID_FILE_REQUEST", err.Error())
	case errors.Is(err, ErrPresignUnsupported):
		return errs.New(http.StatusNotImplemented, "PRESIGN_UNSUPPORTED", err.Error())
	case errors.Is(err, ErrRangeNotSupported):
		return errs.New(http.StatusRequestedRangeNotSatisfiable, "RANGE_NOT_SUPPORTED", err.Error())
	default:
		return errs.Normalize(err)
	}
}
