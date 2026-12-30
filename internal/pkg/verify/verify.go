// Package verify 提供验证码生成、存储、校验与重发冷却。
package verify

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"kratos-wsx-layout/internal/pkg/random"
)

// digitsGenerator 是随机数字生成的可替换接缝，生产代码默认委托 random.Digits。
var digitsGenerator = random.Digits

var (
	ErrNotFound        = errors.New("verify: code not found or expired")
	ErrMismatch        = errors.New("verify: code mismatch")
	ErrTooManyTries    = errors.New("verify: too many attempts")
	ErrCooldown        = errors.New("verify: resend cooldown active")
	ErrInvalidLength   = random.ErrInvalidLength
	ErrLengthTooLarge  = random.ErrLengthTooLarge
	ErrSubjectEmpty    = errors.New("verify: subject is empty")
	ErrSubjectTooLong  = errors.New("verify: subject exceeds maximum length")
	ErrTooManySubjects = errors.New("verify: too many subjects")
)

const (
	defaultLength           = 6
	defaultTTL              = 5 * time.Minute
	defaultMaxAttempts      = 5
	defaultMaxLength        = 64
	maxAllowedLength        = 1024
	defaultMaxSubjects      = 10000
	defaultMaxSubjectLength = 256
	maxAllowedSubjectLength = 4096
)

// Store 是验证码管理器的行为接口，便于在依赖注入时解耦具体实现。
type Store interface {
	Issue(subject string) (string, error)
	Verify(subject, code string) error
}

// Options 配置验证码管理器。MaxLength、MaxSubjects 与 MaxSubjectLength 为 0
// 时使用默认上限。
type Options struct {
	Length           int
	TTL              time.Duration
	MaxAttempts      int
	Cooldown         time.Duration
	Now              func() time.Time
	MaxLength        int
	MaxSubjects      int
	MaxSubjectLength int
}

type entry struct {
	code      string
	expiresAt time.Time
	attempts  int
	issuedAt  time.Time
}

// Manager 是进程内验证码管理器。
type Manager struct {
	opts         Options
	mu           sync.Mutex
	data         map[string]*entry
	cooldowns    map[string]time.Time
	cleanupEvery time.Duration
	nextCleanup  time.Time
}

// New 创建验证码管理器。
func New(opts Options) *Manager {
	if opts.Length <= 0 {
		opts.Length = defaultLength
	}
	if opts.TTL <= 0 {
		opts.TTL = defaultTTL
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = defaultMaxAttempts
	}
	if opts.MaxLength <= 0 {
		opts.MaxLength = defaultMaxLength
	}
	if opts.MaxLength > maxAllowedLength {
		opts.MaxLength = maxAllowedLength
	}
	if opts.MaxSubjects <= 0 {
		opts.MaxSubjects = defaultMaxSubjects
	}
	if opts.MaxSubjectLength <= 0 {
		opts.MaxSubjectLength = defaultMaxSubjectLength
	}
	if opts.MaxSubjectLength > maxAllowedSubjectLength {
		opts.MaxSubjectLength = maxAllowedSubjectLength
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	cleanupEvery := opts.TTL
	if opts.Cooldown > 0 && opts.Cooldown < cleanupEvery {
		cleanupEvery = opts.Cooldown
	}
	return &Manager{
		opts:         opts,
		data:         make(map[string]*entry),
		cooldowns:    make(map[string]time.Time),
		cleanupEvery: cleanupEvery,
	}
}

func validateSubject(subject string, maxLength int) error {
	if strings.TrimSpace(subject) == "" {
		return ErrSubjectEmpty
	}
	if len(subject) > maxLength {
		return ErrSubjectTooLong
	}
	return nil
}

// Issue 为 subject 生成验证码。随机数生成在锁外执行，写入前在锁内复核冷却与容量。
func (m *Manager) Issue(subject string) (string, error) {
	if err := validateSubject(subject, m.opts.MaxSubjectLength); err != nil {
		return "", err
	}
	if m.opts.Length <= 0 {
		return "", ErrInvalidLength
	}
	if m.opts.Length > m.opts.MaxLength {
		return "", ErrLengthTooLarge
	}
	m.mu.Lock()
	now := m.opts.Now()
	m.maybeCleanupLocked(now)
	if err := m.checkIssueLocked(subject, now); err != nil {
		m.mu.Unlock()
		return "", err
	}
	m.mu.Unlock()

	code, err := randomDigits(m.opts.Length)
	if err != nil {
		return "", err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now = m.opts.Now()
	m.maybeCleanupLocked(now)
	if err := m.checkIssueLocked(subject, now); err != nil {
		return "", err
	}
	if m.opts.Cooldown > 0 {
		m.cooldowns[subject] = now.Add(m.opts.Cooldown)
	}
	m.data[subject] = &entry{
		code:      code,
		expiresAt: now.Add(m.opts.TTL),
		issuedAt:  now,
	}
	return code, nil
}

func (m *Manager) checkIssueLocked(subject string, now time.Time) error {
	if until, ok := m.cooldowns[subject]; ok {
		if now.Before(until) {
			return ErrCooldown
		}
		delete(m.cooldowns, subject)
	}
	if item, ok := m.data[subject]; ok {
		if item.expiresAt.After(now) {
			return nil
		}
		// 过期条目不再占用容量，也不能借此绕过容量检查覆盖成新验证码。
		delete(m.data, subject)
	}
	if m.subjectCountLocked(now) >= m.opts.MaxSubjects {
		return ErrTooManySubjects
	}
	return nil
}

// subjectCountLocked 返回 now 时刻 data 与 cooldowns 中未过期的唯一 subject
// 数量。同一 subject 同时存在有效验证码与冷却时只占用一个容量名额；已过期
// 条目即使尚未被周期清理也不占用容量。
func (m *Manager) subjectCountLocked(now time.Time) int {
	count := 0
	for _, item := range m.data {
		if item.expiresAt.After(now) {
			count++
		}
	}
	for subject, until := range m.cooldowns {
		if !until.After(now) {
			continue
		}
		if item, ok := m.data[subject]; ok && item.expiresAt.After(now) {
			continue
		}
		count++
	}
	return count
}

// Verify 校验验证码，成功后失效。
func (m *Manager) Verify(subject, code string) error {
	if err := validateSubject(subject, m.opts.MaxSubjectLength); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.opts.Now()
	m.maybeCleanupLocked(now)
	item, ok := m.data[subject]
	if !ok {
		return ErrNotFound
	}
	if !item.expiresAt.After(now) {
		delete(m.data, subject)
		return ErrNotFound
	}
	if item.attempts >= m.opts.MaxAttempts {
		delete(m.data, subject)
		return ErrTooManyTries
	}
	item.attempts++
	if subtle.ConstantTimeCompare([]byte(item.code), []byte(code)) != 1 {
		if item.attempts >= m.opts.MaxAttempts {
			delete(m.data, subject)
			return ErrTooManyTries
		}
		return ErrMismatch
	}
	delete(m.data, subject)
	return nil
}

func (m *Manager) maybeCleanupLocked(now time.Time) {
	if now.Before(m.nextCleanup) {
		return
	}
	m.cleanupLocked(now)
	m.nextCleanup = now.Add(m.cleanupEvery)
}

func (m *Manager) cleanupLocked(now time.Time) {
	for subject, item := range m.data {
		if !item.expiresAt.After(now) {
			delete(m.data, subject)
		}
	}
	for subject, until := range m.cooldowns {
		if !until.After(now) {
			delete(m.cooldowns, subject)
		}
	}
}

func randomDigits(length int) (string, error) {
	if length <= 0 {
		return "", ErrInvalidLength
	}
	if length > maxAllowedLength {
		return "", ErrLengthTooLarge
	}
	return digitsGenerator(length)
}

// String 返回便于调试的描述。
func (m *Manager) String() string {
	return fmt.Sprintf("verify.Manager{ttl=%s,maxAttempts=%d}", m.opts.TTL, m.opts.MaxAttempts)
}
