// Package storage 提供对象存储抽象、本地文件实现与基于 S3 协议的远端实现。
package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ObjectInfo 描述对象元数据。
type ObjectInfo struct {
	// Key 为调用方请求的规范对象 key。
	Key string
	// Size 为对象字节数。
	Size int64
	// ContentType 为对象媒体类型；本地实现空值表示未记录类型，S3 实现
	// 对空值按服务端默认 application/octet-stream 归一化。
	ContentType string
	// ModTime 为对象最后修改时间；底层无法提供服务端元数据时 Put 的返回可能
	// 为零值（例如 S3 Put 后的 Stat 失败），此时应以 Stat/Get 为准。
	ModTime time.Time
}

// ObjectStore 是对象存储接口，LocalStore 与 S3Store 均实现该接口。实现需保持
// 统一契约：Get 返回的 ReadCloser 由调用方关闭；不存在对象时 Get 返回
// ErrNotFound（兼容 os.ErrNotExist），Exists 返回 false, nil，Delete 返回 nil；
// key 非法返回 ErrInvalidKey；所有操作响应 ctx 取消。
type ObjectStore interface {
	// Put 流式写入对象并返回元数据；失败时不应提交半成品对象。
	Put(ctx context.Context, key string, r io.Reader, contentType string) (ObjectInfo, error)
	// Get 打开对象读取流并返回元数据；调用方负责关闭读取流。
	Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error)
	// Delete 删除对象；对象不存在按幂等语义返回 nil。
	Delete(ctx context.Context, key string) error
	// Exists 判断对象是否存在。
	Exists(ctx context.Context, key string) (bool, error)
}

var (
	// ErrNotFound 表示目标对象不存在；同时兼容 errors.Is(err, os.ErrNotExist)。
	ErrNotFound = fmt.Errorf("storage: object not found: %w", os.ErrNotExist)
	// ErrInvalidKey 表示对象 key 非法，或路径解析到存储根目录之外/符号链接。
	ErrInvalidKey = errors.New("storage: invalid object key")
	// ErrKeyConflict 表示目标路径可能属于其他 key 的旧布局对象，无法安全判定
	// 归属时拒绝覆盖，避免旧对象被新写入破坏。
	ErrKeyConflict = errors.New("storage: object key conflicts with legacy layout")
	// ErrCommitted 表示 Put 已越过数据 rename 提交点，对象数据已可见，但后续
	// 元数据或 stat 收尾失败；返回该错误时对象可能已部分提交，调用方不得
	// 当作完全未写入处理。
	ErrCommitted = errors.New("storage: object committed but finalization failed")
)

func closeFile(f *os.File) error { return f.Close() }

var (
	absPath           = filepath.Abs
	defaultCreateTemp = os.CreateTemp
	createTempFile    = defaultCreateTemp
	closeTempFile     = closeFile
	defaultRenameFile = os.Rename
	renameFile        = defaultRenameFile
	defaultStatFile   = os.Stat
	statFile          = defaultStatFile
	defaultLstatFile  = os.Lstat
	lstatFile         = defaultLstatFile
	defaultOpenFile   = os.Open
	openFile          = defaultOpenFile
	tempSeq           atomic.Uint64
)

// seamOverridden 判断测试接缝是否被替换；未替换的调用走 os.Root 的
// 目录句柄语义，避免路径校验与文件操作之间的符号链接 TOCTOU。
func seamOverridden(current, def any) bool {
	return reflect.ValueOf(current).Pointer() != reflect.ValueOf(def).Pointer()
}

// LocalStore 将对象保存到本地目录，适合开发与测试。
type LocalStore struct {
	baseDir string
	mu      sync.Mutex
}

// NewLocalStore 创建本地对象存储。
func NewLocalStore(baseDir string) (*LocalStore, error) {
	if strings.TrimSpace(baseDir) == "" {
		return nil, errors.New("storage: base dir is required")
	}
	abs, err := absPath(baseDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return &LocalStore{baseDir: abs}, nil
}

func (s *LocalStore) openRoot() (*os.Root, error) {
	return os.OpenRoot(s.baseDir)
}

func (s *LocalStore) pathFor(key string) (string, error) {
	if err := validateKey(key); err != nil {
		return "", err
	}
	cleaned := filepath.Clean("/" + encodeKey(key))
	return s.joinPath(cleaned)
}

// ValidateKey 校验对象 key 是否为受支持的规范形式：拒绝空段、"."/".."、
// 前导/尾随/重复分隔符、反斜杠、控制字符以及各段尾随点/空格。各存储实现共用
// 该规则，避免不同后端对同一 key 产生不一致或越界语义。
func ValidateKey(key string) error {
	return validateKey(key)
}

// validateKey 强制 key 为唯一规范形式：拒绝空段、"."/".."、前导/尾随/重复
// 分隔符、反斜杠、控制字符以及各段尾随点/空格，避免不同 key 或跨平台行为
// 映射到同一存储路径。
func validateKey(key string) error {
	if key == "" || strings.ContainsAny(key, "\\\x00") {
		return ErrInvalidKey
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return ErrInvalidKey
		}
		if strings.HasSuffix(segment, ".") || strings.HasSuffix(segment, " ") {
			return ErrInvalidKey
		}
		for i := 0; i < len(segment); i++ {
			if segment[i] < 0x20 || segment[i] == 0x7f {
				return ErrInvalidKey
			}
		}
	}
	return nil
}

func (s *LocalStore) joinPath(cleaned string) (string, error) {
	joined := filepath.Join(s.baseDir, cleaned)
	if joined == s.baseDir || !strings.HasPrefix(joined, s.baseDir+string(os.PathSeparator)) {
		return "", ErrInvalidKey
	}
	return joined, nil
}

// ensureWithin 确保 path 位于 baseDir 内，且路径上已有的各级组件都不是
// 符号链接，防止通过 symlink 逃逸出存储根目录。仅当组件不存在时交由实际
// 文件操作决定结果；其他 lstat 错误必须向上传播。
func (s *LocalStore) ensureWithin(path string) error {
	rel, err := filepath.Rel(s.baseDir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return ErrInvalidKey
	}
	cur := s.baseDir
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		cur = filepath.Join(cur, part)
		info, err := lstatFile(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink in path", ErrInvalidKey)
		}
	}
	return nil
}

// legacyPath 返回升级前（未转义）的对象路径，用于兼容读取与删除旧对象。
// 普通 key 的新旧路径一致，磁盘布局保持不变。若旧路径可能与其他 key 的
// 新布局对象/元数据路径冲突，则禁用 fallback，避免跨 key 读写或误删；这类
// 冲突 key 需要显式迁移。
func (s *LocalStore) legacyPath(root *os.Root, key, primary string) (string, bool) {
	legacy, err := s.joinPath(filepath.Clean("/" + key))
	if err != nil || legacy == primary || s.legacyMetaConflict(root, key) {
		return "", false
	}
	rel, _ := filepath.Rel(s.baseDir, legacy)
	if owner, ok := canonicalKeyForPath(filepath.ToSlash(rel)); ok && owner != key {
		return "", false
	}
	return legacy, true
}

func (s *LocalStore) legacyMetaConflict(root *os.Root, key string) bool {
	slash := filepath.ToSlash(key)
	idx := strings.LastIndex(slash, "/")
	last := slash[idx+1:]
	if len(last) <= len(".meta") || !strings.HasSuffix(last, ".meta") {
		return false
	}
	ownerKey := slash[:idx+1] + strings.TrimSuffix(last, ".meta")
	ownerPrimary, err := s.pathFor(ownerKey)
	if err != nil {
		return false
	}
	if _, err := s.statPath(root, ownerPrimary); err == nil {
		return true
	}
	if ownerLegacy, err := s.joinPath(filepath.Clean("/" + ownerKey)); err == nil && ownerLegacy != ownerPrimary {
		if _, err := s.statPath(root, ownerLegacy); err == nil {
			return true
		}
	}
	return false
}

// encodeKey 对会与 .meta 元数据文件冲突的路径段做转义，保证任意对象 key
// 都不会覆盖其他对象的元数据，也不会被元数据清理误删。
func encodeKey(key string) string {
	segments := strings.Split(key, "/")
	for i, segment := range segments {
		segment = strings.ReplaceAll(segment, "%", "%25")
		if strings.HasSuffix(segment, ".meta") {
			segment = strings.TrimSuffix(segment, ".meta") + "%2Emeta"
		}
		segments[i] = segment
	}
	return strings.Join(segments, "/")
}

// canonicalKeyForPath 判断相对路径是否是某个 key 的规范新布局路径。
func canonicalKeyForPath(rel string) (string, bool) {
	decoded, ok := decodeKey(rel)
	if !ok {
		return "", false
	}
	if encodeKey(decoded) != rel {
		return "", false
	}
	return decoded, true
}

func (s *LocalStore) relSlash(path string) string {
	rel, _ := filepath.Rel(s.baseDir, path)
	return filepath.ToSlash(rel)
}

// ambiguousLegacyPath 判断 rel 是否可能是另一个 key（即裸 key rel 本身）的
// 旧布局路径：只要 encodeKey(rel) != rel，rel 就不是 key rel 的规范新布局
// 路径，指向它的文件可能来自升级前的旧布局对象。
func ambiguousLegacyPath(rel string) bool {
	return encodeKey(rel) != rel
}

func (s *LocalStore) statIfExists(root *os.Root, path string) (os.FileInfo, bool, error) {
	info, err := s.statPath(root, path)
	if err == nil {
		return info, true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	return nil, false, err
}

// checkPutConflicts 在提交 rename 前检查新布局目标路径是否会覆盖其他 key 的
// 旧布局对象。裸 key 等于目标相对路径的旧对象无法与当前 key 此前写入的
// 新布局对象区分，因此只要非目录文件已存在就拒绝覆盖。
func (s *LocalStore) checkPutConflicts(root *os.Root, key, path, metaPath string) error {
	if rel := s.relSlash(path); ambiguousLegacyPath(rel) {
		info, exists, err := s.statIfExists(root, path)
		if err != nil {
			return err
		}
		if exists && !info.IsDir() {
			return fmt.Errorf("%w: %q would overwrite legacy object %q", ErrKeyConflict, key, rel)
		}
	}
	// metaPath 总以 .meta 结尾，encodeKey 会转义该后缀，因此必然是可能属于
	// 裸 key relMeta 的旧布局路径。
	relMeta := s.relSlash(metaPath)
	info, exists, err := s.statIfExists(root, metaPath)
	if err != nil || !exists || info.IsDir() {
		return err
	}
	// 当前 key 的数据已存在时，metaPath 视为其元数据（与 legacyMetaConflict
	// 语义一致）；否则它可能是裸 key relMeta 的旧布局对象，拒绝写入或删除。
	_, dataExists, err := s.statIfExists(root, path)
	if err != nil {
		return err
	}
	if !dataExists {
		return fmt.Errorf("%w: %q metadata would overwrite legacy object %q", ErrKeyConflict, key, relMeta)
	}
	return nil
}

// decodeKey 是 encodeKey 的逆操作；遇到非法转义返回 false。
func decodeKey(encoded string) (string, bool) {
	segments := strings.Split(encoded, "/")
	for i, segment := range segments {
		var b strings.Builder
		for j := 0; j < len(segment); {
			if segment[j] != '%' {
				b.WriteByte(segment[j])
				j++
				continue
			}
			if strings.HasPrefix(segment[j:], "%25") {
				b.WriteByte('%')
				j += 3
				continue
			}
			if segment[j:] == "%2Emeta" {
				b.WriteString(".meta")
				j = len(segment)
				continue
			}
			return "", false
		}
		segments[i] = b.String()
	}
	return strings.Join(segments, "/"), true
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type localMeta struct {
	ContentType string `json:"content_type"`
}

func notFound(key string) error {
	return fmt.Errorf("%w: %q", ErrNotFound, key)
}

func wrapNotExist(key string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return notFound(key)
	}
	return err
}

func (s *LocalStore) openPath(root *os.Root, path string) (*os.File, error) {
	if err := s.ensureWithin(path); err != nil {
		return nil, err
	}
	if seamOverridden(openFile, defaultOpenFile) {
		return openFile(path)
	}
	rel, _ := filepath.Rel(s.baseDir, path)
	return root.Open(rel)
}

func (s *LocalStore) statPath(root *os.Root, path string) (os.FileInfo, error) {
	if err := s.ensureWithin(path); err != nil {
		return nil, err
	}
	if seamOverridden(statFile, defaultStatFile) {
		return statFile(path)
	}
	rel, _ := filepath.Rel(s.baseDir, path)
	return root.Stat(rel)
}

func (s *LocalStore) removeFile(root *os.Root, path string) error {
	rel, _ := filepath.Rel(s.baseDir, path)
	return root.Remove(rel)
}

func (s *LocalStore) renamePath(root *os.Root, oldPath, newPath string) error {
	if seamOverridden(renameFile, defaultRenameFile) {
		return renameFile(oldPath, newPath)
	}
	oldRel, _ := filepath.Rel(s.baseDir, oldPath)
	newRel, _ := filepath.Rel(s.baseDir, newPath)
	return root.Rename(oldRel, newRel)
}

func (s *LocalStore) mkdirAll(root *os.Root, dir string) error {
	rel, _ := filepath.Rel(s.baseDir, dir)
	if rel == "." {
		return nil
	}
	return root.MkdirAll(rel, 0o755)
}

func (s *LocalStore) createTemp(root *os.Root, dir, pattern string) (*os.File, error) {
	if seamOverridden(createTempFile, defaultCreateTemp) {
		return createTempFile(dir, pattern)
	}
	dirRel, _ := filepath.Rel(s.baseDir, dir)
	prefix := strings.TrimSuffix(pattern, "*")
	name := filepath.Join(dirRel, prefix+strconv.Itoa(os.Getpid())+"-"+strconv.FormatUint(tempSeq.Add(1), 10))
	return root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
}

func (s *LocalStore) readMeta(root *os.Root, metaPath string) ([]byte, error) {
	if err := s.ensureWithin(metaPath); err != nil {
		return nil, err
	}
	rel, _ := filepath.Rel(s.baseDir, metaPath)
	return root.ReadFile(rel)
}

// prepareMetaTemp 在对象提交前完成元数据临时文件的写入与关闭，把大部分
// 可能的元数据写入失败提前到对象可见之前。
func (s *LocalStore) prepareMetaTemp(root *os.Root, metaPath string, data []byte) (string, error) {
	tmp, err := s.createTemp(root, filepath.Dir(metaPath), ".meta-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = closeTempFile(tmp)
		_ = s.removeFile(root, tmpName)
		return "", err
	}
	if err := closeTempFile(tmp); err != nil {
		_ = s.removeFile(root, tmpName)
		return "", err
	}
	return tmpName, nil
}

// Put 写入对象，使用临时文件加 rename 保证原子性。数据 rename 是提交点：
// 一旦成功对象数据即可见；其后元数据或 stat 收尾失败会返回包装 ErrCommitted
// 的错误并保留已提交的数据，调用方应据此判断对象可能已写入。若目标路径
// 可能属于其他 key 的旧布局且已存在，Put 返回 ErrKeyConflict 而不覆盖。
func (s *LocalStore) Put(ctx context.Context, key string, r io.Reader, contentType string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	path, err := s.pathFor(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	if err := s.ensureWithin(path); err != nil {
		return ObjectInfo{}, err
	}
	root, err := s.openRoot()
	if err != nil {
		return ObjectInfo{}, err
	}
	defer func() { _ = root.Close() }()
	if err := s.mkdirAll(root, filepath.Dir(path)); err != nil {
		return ObjectInfo{}, fmt.Errorf("storage: create object directory: %w", err)
	}
	tmp, err := s.createTemp(root, filepath.Dir(path), ".upload-*")
	if err != nil {
		return ObjectInfo{}, fmt.Errorf("storage: create temporary object: %w", err)
	}
	tmpName := tmp.Name()
	size, copyErr := io.Copy(tmp, contextReader{ctx: ctx, r: r})
	closeErr := closeTempFile(tmp)
	if copyErr != nil {
		_ = s.removeFile(root, tmpName)
		return ObjectInfo{}, copyErr
	}
	if closeErr != nil {
		_ = s.removeFile(root, tmpName)
		return ObjectInfo{}, fmt.Errorf("storage: close temporary object: %w", closeErr)
	}
	if err := ctx.Err(); err != nil {
		_ = s.removeFile(root, tmpName)
		return ObjectInfo{}, err
	}
	metaPath := path + ".meta"
	var metaTmp string
	if contentType != "" {
		meta, _ := json.Marshal(localMeta{ContentType: contentType})
		metaTmp, err = s.prepareMetaTemp(root, metaPath, meta)
		if err != nil {
			_ = s.removeFile(root, tmpName)
			return ObjectInfo{}, wrapNotExist(key, fmt.Errorf("storage: write object metadata: %w", err))
		}
	}
	// rename 是提交点：一旦 rename 成功对象即已可见，之后不再因上下文取消
	// 中断元数据收尾，避免对象与元数据不一致或返回误导性的取消错误。
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.checkPutConflicts(root, key, path, metaPath); err != nil {
		_ = s.removeFile(root, tmpName)
		if metaTmp != "" {
			_ = s.removeFile(root, metaTmp)
		}
		return ObjectInfo{}, err
	}
	if err := s.renamePath(root, tmpName, path); err != nil {
		_ = s.removeFile(root, tmpName)
		if metaTmp != "" {
			_ = s.removeFile(root, metaTmp)
		}
		return ObjectInfo{}, wrapNotExist(key, fmt.Errorf("storage: commit object: %w", err))
	}
	info := ObjectInfo{Key: key, Size: size, ContentType: contentType}
	if metaTmp != "" {
		if err := s.renamePath(root, metaTmp, metaPath); err != nil {
			_ = s.removeFile(root, metaTmp)
			return info, fmt.Errorf("%w: %w", ErrCommitted, wrapNotExist(key, fmt.Errorf("storage: write object metadata: %w", err)))
		}
	} else if err := s.removeFile(root, metaPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return info, fmt.Errorf("%w: %w", ErrCommitted, fmt.Errorf("storage: remove object metadata: %w", err))
	}
	stat, err := s.statPath(root, path)
	if err != nil {
		return info, fmt.Errorf("%w: %w", ErrCommitted, wrapNotExist(key, fmt.Errorf("storage: stat object: %w", err)))
	}
	info.ModTime = stat.ModTime()
	return info, nil
}

// Get 读取对象，新路径不存在时回退读取旧布局路径。
func (s *LocalStore) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectInfo{}, err
	}
	path, err := s.pathFor(key)
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	root, err := s.openRoot()
	if err != nil {
		return nil, ObjectInfo{}, err
	}
	defer func() { _ = root.Close() }()
	s.mu.Lock()
	defer s.mu.Unlock()
	actualPath := path
	file, err := s.openPath(root, actualPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, ObjectInfo{}, err
		}
		legacy, ok := s.legacyPath(root, key, path)
		if !ok {
			return nil, ObjectInfo{}, notFound(key)
		}
		actualPath = legacy
		file, err = s.openPath(root, actualPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, ObjectInfo{}, notFound(key)
			}
			return nil, ObjectInfo{}, err
		}
	}
	stat, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, ObjectInfo{}, fmt.Errorf("storage: stat object: %w", err)
	}
	info := ObjectInfo{Key: key, Size: stat.Size(), ModTime: stat.ModTime()}
	metaPath := actualPath + ".meta"
	if metaBytes, err := s.readMeta(root, metaPath); err == nil {
		var meta localMeta
		if json.Unmarshal(metaBytes, &meta) == nil {
			info.ContentType = meta.ContentType
		}
	}
	return file, info, nil
}

func (s *LocalStore) removeObject(root *os.Root, path string) error {
	if err := s.ensureWithin(path); err != nil {
		return err
	}
	if err := s.removeFile(root, path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("storage: delete object: %w", err)
	}
	if err := s.removeFile(root, path+".meta"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("storage: delete object metadata: %w", err)
	}
	return nil
}

// Delete 删除对象及旧布局路径上的残留对象。
func (s *LocalStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := s.pathFor(key)
	if err != nil {
		return err
	}
	root, err := s.openRoot()
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.removeObject(root, path); err != nil {
		return err
	}
	if legacy, ok := s.legacyPath(root, key, path); ok {
		return s.removeObject(root, legacy)
	}
	return nil
}

// Exists 判断对象是否存在，新路径不存在时回退检查旧布局路径。
func (s *LocalStore) Exists(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	path, err := s.pathFor(key)
	if err != nil {
		return false, err
	}
	root, err := s.openRoot()
	if err != nil {
		return false, err
	}
	defer func() { _ = root.Close() }()
	_, err = s.statPath(root, path)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if legacy, ok := s.legacyPath(root, key, path); ok {
		_, err = s.statPath(root, legacy)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}
