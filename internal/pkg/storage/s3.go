package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/minio/minio-go/v7/pkg/s3utils"
)

const (
	// MinPresignExpiry 是预签名 URL 的最短有效期。
	MinPresignExpiry = time.Second
	// MaxPresignExpiry 是预签名 URL 的最长有效期（7 天，S3 协议上限）。
	MaxPresignExpiry = 7 * 24 * time.Hour

	// defaultS3ContentType 是 S3 在未指定 Content-Type 时保存的默认媒体类型。
	defaultS3ContentType = "application/octet-stream"
)

// normalizeS3ContentType 将空 Content-Type 归一化为 S3 的默认媒体类型，使
// Put 返回值与之后 Get/Stat 读回的值一致。
func normalizeS3ContentType(contentType string) string {
	if contentType == "" {
		return defaultS3ContentType
	}
	return contentType
}

// S3Options 配置 S3Store。Endpoint、Bucket 与凭证为必填项；S3 兼容服务
// （MinIO、COS、OSS 等）通过 Endpoint、Region 与 PathStyle 适配。
type S3Options struct {
	// Endpoint 为 S3 服务地址，例如 s3.amazonaws.com:443 或
	// http://127.0.0.1:9000。携带 scheme 时必须与 Secure 一致。
	Endpoint string
	// Region 为存储桶所在地域，例如 us-east-1；为空时由客户端推断。
	Region string
	// Bucket 为存储桶名称，需满足 S3 桶命名规则。
	Bucket string
	// AccessKey 与 SecretKey 为静态访问凭证；使用 IAM/STS 等凭证链时设置 Credentials。
	AccessKey string
	// SecretKey 为静态访问密钥。
	SecretKey string
	// SessionToken 为可选的临时凭证会话令牌。
	SessionToken string
	// Credentials 可选；非空时优先于静态 AccessKey/SecretKey。
	Credentials *credentials.Credentials
	// Secure 为 true 时使用 HTTPS。
	Secure bool
	// PathStyle 为 true 时强制使用 path-style 访问（MinIO/COS 等常用）。
	PathStyle bool
	// PartSize 为分片上传大小（字节）；0 使用 SDK 默认值。
	PartSize uint64
	// Concurrency 为分片上传并发数；0 使用 SDK 默认值。
	Concurrency uint
	// Transport 可选自定义 HTTP RoundTripper。
	Transport http.RoundTripper
	// MaxRetries 为请求最大重试次数；0 使用 SDK 默认值。
	MaxRetries int
}

// S3Store 是基于 S3 协议的对象存储实现，满足 ObjectStore 接口，并额外提供
// Stat、List、预签名 URL 与存储桶管理能力。大对象由底层客户端自动转为分片
// 上传；Put 对可 Seek 的 reader 自动计算对象大小，非 Seek reader 以未知大小
// 流式上传。
type S3Store struct {
	bucket  string
	backend s3Backend
}

// s3ObjectMeta 是 S3Store 内部使用的最小对象元数据，与 SDK 类型解耦。
type s3ObjectMeta struct {
	size        int64
	contentType string
	modTime     time.Time
}

// s3ListedObject 是列举接口返回的条目。
type s3ListedObject struct {
	key         string
	size        int64
	contentType string
	modTime     time.Time
}

// s3Backend 抽象 S3 操作，生产实现为 minioBackend，测试可注入 fake。
type s3Backend interface {
	putObject(ctx context.Context, bucket, key string, r io.Reader, size int64, contentType string) (int64, error)
	getObject(ctx context.Context, bucket, key string) (io.ReadCloser, s3ObjectMeta, error)
	statObject(ctx context.Context, bucket, key string) (s3ObjectMeta, error)
	removeObject(ctx context.Context, bucket, key string) error
	listObjects(ctx context.Context, bucket, prefix string) ([]s3ListedObject, error)
	presignedGetObject(ctx context.Context, bucket, key string, expiry time.Duration) (string, error)
	presignedPutObject(ctx context.Context, bucket, key string, expiry time.Duration) (string, error)
	bucketExists(ctx context.Context, bucket string) (bool, error)
	makeBucket(ctx context.Context, bucket string) error
}

// NewS3Store 校验配置并创建 S3Store。
func NewS3Store(opts S3Options) (*S3Store, error) {
	endpoint := strings.TrimSpace(opts.Endpoint)
	if endpoint == "" {
		return nil, errors.New("storage: s3 endpoint is required")
	}
	bucket := strings.TrimSpace(opts.Bucket)
	if err := s3utils.CheckValidBucketName(bucket); err != nil {
		return nil, fmt.Errorf("storage: invalid s3 bucket %q: %w", opts.Bucket, err)
	}
	creds, err := s3Credentials(opts)
	if err != nil {
		return nil, err
	}
	if opts.MaxRetries < 0 {
		return nil, errors.New("storage: s3 max retries must not be negative")
	}
	lookup := minio.BucketLookupAuto
	if opts.PathStyle {
		lookup = minio.BucketLookupPath
	}
	client, err := minio.New(endpoint, &minio.Options{
		Creds:        creds,
		Secure:       opts.Secure,
		Transport:    opts.Transport,
		Region:       strings.TrimSpace(opts.Region),
		BucketLookup: lookup,
		MaxRetries:   opts.MaxRetries,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: create s3 client: %w", err)
	}
	return &S3Store{
		bucket: bucket,
		backend: &minioBackend{
			client:      client,
			partSize:    opts.PartSize,
			concurrency: opts.Concurrency,
		},
	}, nil
}

// s3Credentials 优先使用显式 Credentials；否则要求 AccessKey 与 SecretKey 成对
// 提供并构造静态 V4 凭证。
func s3Credentials(opts S3Options) (*credentials.Credentials, error) {
	if opts.Credentials != nil {
		return opts.Credentials, nil
	}
	hasAccess := strings.TrimSpace(opts.AccessKey) != ""
	hasSecret := strings.TrimSpace(opts.SecretKey) != ""
	if !hasAccess && !hasSecret {
		return nil, errors.New("storage: s3 credentials are required")
	}
	if !hasAccess || !hasSecret {
		return nil, errors.New("storage: s3 access key and secret key must be provided together")
	}
	return credentials.NewStaticV4(opts.AccessKey, opts.SecretKey, opts.SessionToken), nil
}

// Bucket 返回当前存储桶名称。
func (s *S3Store) Bucket() string {
	return s.bucket
}

// Put 上传对象并返回元数据。空 contentType 会归一化为
// application/octet-stream 并写入 S3；上传成功后通过 Stat 尽力回填服务端
// 元数据（Size/ContentType/ModTime）。Stat 失败不否定已提交的上传，此时返回
// 上传响应得到的 Size 与归一化 ContentType，ModTime 保持零值。
func (s *S3Store) Put(ctx context.Context, key string, r io.Reader, contentType string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	if err := validateKey(key); err != nil {
		return ObjectInfo{}, err
	}
	if r == nil {
		return ObjectInfo{}, errors.New("storage: reader is required")
	}
	size, err := remainingSize(r)
	if err != nil {
		return ObjectInfo{}, err
	}
	contentType = normalizeS3ContentType(contentType)
	var source io.Reader = contextReader{ctx: ctx, r: r}
	if rs, ok := r.(io.ReadSeeker); ok {
		source = contextReadSeeker{ctx: ctx, rs: rs}
	}
	uploaded, err := s.backend.putObject(ctx, s.bucket, key, source, size, contentType)
	if err != nil {
		return ObjectInfo{}, mapS3Error(key, err)
	}
	info := ObjectInfo{Key: key, Size: uploaded, ContentType: contentType}
	meta, err := s.backend.statObject(ctx, s.bucket, key)
	if err != nil {
		return info, nil
	}
	if meta.size > 0 || uploaded == 0 {
		info.Size = meta.size
	}
	if meta.contentType != "" {
		info.ContentType = meta.contentType
	}
	if !meta.modTime.IsZero() {
		info.ModTime = meta.modTime
	}
	return info, nil
}

// contextReadSeeker 在保留 Seek 能力（供 SDK 重试回卷）的同时，于每次 Read 前
// 检查上下文取消。
type contextReadSeeker struct {
	ctx context.Context
	rs  io.ReadSeeker
}

// Read 在上下文已取消时返回取消错误，否则透传底层读取。
func (r contextReadSeeker) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.rs.Read(p)
}

// Seek 透传底层 Seek，使 Put 重试可以回到对象起始位置。
func (r contextReadSeeker) Seek(offset int64, whence int) (int64, error) {
	return r.rs.Seek(offset, whence)
}

// remainingSize 计算可 Seek reader 从当前位置到末尾的剩余字节数；不可 Seek 或
// 探测失败返回 -1 交由 SDK 以未知大小流式上传；恢复位置失败返回错误。
func remainingSize(r io.Reader) (int64, error) {
	seeker, ok := r.(io.Seeker)
	if !ok {
		return -1, nil
	}
	current, err := seeker.Seek(0, io.SeekCurrent)
	if err != nil {
		return -1, nil
	}
	end, err := seeker.Seek(0, io.SeekEnd)
	if err != nil {
		return -1, nil
	}
	restored, err := seeker.Seek(current, io.SeekStart)
	if err != nil {
		return 0, fmt.Errorf("storage: restore reader position: %w", err)
	}
	if end < restored {
		return 0, errors.New("storage: invalid reader size")
	}
	return end - restored, nil
}

// Get 读取对象并返回读取流与元数据；调用方负责关闭返回的 ReadCloser。
func (s *S3Store) Get(ctx context.Context, key string) (io.ReadCloser, ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, ObjectInfo{}, err
	}
	if err := validateKey(key); err != nil {
		return nil, ObjectInfo{}, err
	}
	reader, meta, err := s.backend.getObject(ctx, s.bucket, key)
	if err != nil {
		return nil, ObjectInfo{}, mapS3Error(key, err)
	}
	return reader, ObjectInfo{Key: key, Size: meta.size, ContentType: meta.contentType, ModTime: meta.modTime}, nil
}

// Stat 返回对象元数据；对象不存在时返回 ErrNotFound。
func (s *S3Store) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	if err := validateKey(key); err != nil {
		return ObjectInfo{}, err
	}
	meta, err := s.backend.statObject(ctx, s.bucket, key)
	if err != nil {
		return ObjectInfo{}, mapS3Error(key, err)
	}
	return ObjectInfo{Key: key, Size: meta.size, ContentType: meta.contentType, ModTime: meta.modTime}, nil
}

// Delete 删除对象；对象不存在时按幂等语义返回 nil。
func (s *S3Store) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	if err := s.backend.removeObject(ctx, s.bucket, key); err != nil {
		mapped := mapS3Error(key, err)
		if errors.Is(mapped, ErrNotFound) {
			return nil
		}
		return mapped
	}
	return nil
}

// Exists 判断对象是否存在。
func (s *S3Store) Exists(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateKey(key); err != nil {
		return false, err
	}
	if _, err := s.backend.statObject(ctx, s.bucket, key); err != nil {
		mapped := mapS3Error(key, err)
		if errors.Is(mapped, ErrNotFound) {
			return false, nil
		}
		return false, mapped
	}
	return true, nil
}

// List 递归列举指定前缀下的对象；prefix 为空表示列出整个存储桶。
func (s *S3Store) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if prefix != "" {
		trimmed := strings.TrimSuffix(prefix, "/")
		if trimmed == "" || validateKey(trimmed) != nil {
			return nil, ErrInvalidKey
		}
	}
	items, err := s.backend.listObjects(ctx, s.bucket, prefix)
	if err != nil {
		return nil, mapS3Error(prefix, err)
	}
	out := make([]ObjectInfo, 0, len(items))
	for _, item := range items {
		out = append(out, ObjectInfo{
			Key:         item.key,
			Size:        item.size,
			ContentType: item.contentType,
			ModTime:     item.modTime,
		})
	}
	return out, nil
}

// PresignGet 生成预签名下载 URL。
func (s *S3Store) PresignGet(ctx context.Context, key string, expiry time.Duration) (string, error) {
	return s.presign(ctx, key, expiry, s.backend.presignedGetObject)
}

// PresignPut 生成预签名上传 URL。
func (s *S3Store) PresignPut(ctx context.Context, key string, expiry time.Duration) (string, error) {
	return s.presign(ctx, key, expiry, s.backend.presignedPutObject)
}

func (s *S3Store) presign(
	ctx context.Context,
	key string,
	expiry time.Duration,
	sign func(context.Context, string, string, time.Duration) (string, error),
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := validateKey(key); err != nil {
		return "", err
	}
	if expiry < MinPresignExpiry || expiry > MaxPresignExpiry {
		return "", errors.New("storage: presign expiry must be between 1s and 7 days")
	}
	return sign(ctx, s.bucket, key, expiry)
}

// BucketExists 判断存储桶是否存在。
func (s *S3Store) BucketExists(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return s.backend.bucketExists(ctx, s.bucket)
}

// EnsureBucket 在存储桶不存在时创建它；已存在时直接返回 nil。
func (s *S3Store) EnsureBucket(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	exists, err := s.backend.bucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("storage: check bucket %q: %w", s.bucket, err)
	}
	if exists {
		return nil
	}
	if err := s.backend.makeBucket(ctx, s.bucket); err != nil {
		return fmt.Errorf("storage: create bucket %q: %w", s.bucket, err)
	}
	return nil
}

// mapS3Error 按显式 S3 错误码将对象不存在类错误映射为 ErrNotFound（保留原始
// cause 以便 errors.As/Is 检查）；上下文取消错误与其他错误（如 NoSuchBucket、
// AccessDenied、SlowDown）保持原样，避免把桶级或权限故障误判为对象不存在。
func mapS3Error(key string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var resp minio.ErrorResponse
	if errors.As(err, &resp) {
		switch resp.Code {
		case "NoSuchKey", "NoSuchObject", "NotFound":
			return fmt.Errorf("%w: %w", notFound(key), err)
		}
	}
	return err
}

// minioBackend 是对 minio.Client 的最小适配层，便于业务测试替身与隔离 SDK 类型。
type minioBackend struct {
	client      *minio.Client
	partSize    uint64
	concurrency uint
}

var _ s3Backend = (*minioBackend)(nil)

func (b *minioBackend) putObject(ctx context.Context, bucket, key string, r io.Reader, size int64, contentType string) (int64, error) {
	info, err := b.client.PutObject(ctx, bucket, key, r, size, minio.PutObjectOptions{
		ContentType: contentType,
		PartSize:    b.partSize,
		NumThreads:  b.concurrency,
	})
	if err != nil {
		return 0, err
	}
	return info.Size, nil
}

func (b *minioBackend) getObject(ctx context.Context, bucket, key string) (io.ReadCloser, s3ObjectMeta, error) {
	obj, err := b.client.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, s3ObjectMeta{}, err
	}
	stat, err := obj.Stat()
	if err != nil {
		_ = obj.Close()
		return nil, s3ObjectMeta{}, err
	}
	return obj, s3MetaFromMinio(stat), nil
}

func (b *minioBackend) statObject(ctx context.Context, bucket, key string) (s3ObjectMeta, error) {
	info, err := b.client.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return s3ObjectMeta{}, err
	}
	return s3MetaFromMinio(info), nil
}

func (b *minioBackend) removeObject(ctx context.Context, bucket, key string) error {
	return b.client.RemoveObject(ctx, bucket, key, minio.RemoveObjectOptions{})
}

func (b *minioBackend) listObjects(ctx context.Context, bucket, prefix string) ([]s3ListedObject, error) {
	var out []s3ListedObject
	for item := range b.client.ListObjects(ctx, bucket, minio.ListObjectsOptions{
		Prefix:       prefix,
		Recursive:    true,
		WithMetadata: true,
	}) {
		if item.Err != nil {
			return nil, item.Err
		}
		out = append(out, s3ListedObject{
			key:         item.Key,
			size:        item.Size,
			contentType: s3ListedContentType(item),
			modTime:     item.LastModified,
		})
	}
	return out, nil
}

// s3ListedContentType 从列举条目提取 Content-Type：优先 ContentType 字段，
// 其次 MinIO WithMetadata 返回的 UserMetadata（键名大小写不敏感）。
func s3ListedContentType(info minio.ObjectInfo) string {
	if info.ContentType != "" {
		return info.ContentType
	}
	for key, value := range info.UserMetadata {
		if strings.EqualFold(key, "content-type") {
			return value
		}
	}
	return ""
}

func (b *minioBackend) presignedGetObject(ctx context.Context, bucket, key string, expiry time.Duration) (string, error) {
	u, err := b.client.PresignedGetObject(ctx, bucket, key, expiry, nil)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (b *minioBackend) presignedPutObject(ctx context.Context, bucket, key string, expiry time.Duration) (string, error) {
	u, err := b.client.PresignedPutObject(ctx, bucket, key, expiry)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func (b *minioBackend) bucketExists(ctx context.Context, bucket string) (bool, error) {
	return b.client.BucketExists(ctx, bucket)
}

func (b *minioBackend) makeBucket(ctx context.Context, bucket string) error {
	return b.client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{})
}

// s3MetaFromMinio 将 MinIO 元数据转换为内部元数据。
func s3MetaFromMinio(info minio.ObjectInfo) s3ObjectMeta {
	return s3ObjectMeta{
		size:        info.Size,
		contentType: info.ContentType,
		modTime:     info.LastModified,
	}
}
