package auth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"sync"
	"time"
)

var randRead = rand.Read

const maxSessionCleanupInterval = time.Minute

type sessionEntry struct {
	principal *Principal
	expiresAt time.Time
}

// SessionManager 管理进程内不透明 Session Token。生产环境可替换为 Redis 等共享存储。
type SessionManager struct {
	ttl             time.Duration
	now             func() time.Time
	mu              sync.Mutex
	sessions        map[string]sessionEntry
	cleanupInterval time.Duration
	nextCleanup     time.Time
}

// NewSessionManager 创建 Session 管理器。
func NewSessionManager(ttl time.Duration) *SessionManager {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	cleanupInterval := ttl
	if cleanupInterval > maxSessionCleanupInterval {
		cleanupInterval = maxSessionCleanupInterval
	}
	return &SessionManager{
		ttl:             ttl,
		now:             time.Now,
		sessions:        make(map[string]sessionEntry),
		cleanupInterval: cleanupInterval,
	}
}

// Create 创建 Session Token。过期条目按清理周期惰性回收，避免每次创建都全表扫描。
func (m *SessionManager) Create(subject string, roles []string) (string, error) {
	if subject == "" {
		return "", errors.New("auth: subject is required")
	}
	buf := make([]byte, 32)
	if _, err := randRead(buf); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	now := m.now()
	expiresAt := now.Add(m.ttl)
	m.mu.Lock()
	if !now.Before(m.nextCleanup) {
		m.cleanupLocked(now)
		m.nextCleanup = now.Add(m.cleanupInterval)
	}
	m.sessions[token] = sessionEntry{
		principal: &Principal{
			Subject:   subject,
			Roles:     append([]string(nil), roles...),
			ExpiresAt: expiresAt,
			Provider:  "session",
		},
		expiresAt: expiresAt,
	}
	m.mu.Unlock()
	return token, nil
}

// Verify 校验 Session Token。
func (m *SessionManager) Verify(_ context.Context, token string) (*Principal, error) {
	if token == "" {
		return nil, errors.New("auth: token is empty")
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.sessions[token]
	if !ok {
		return nil, errors.New("auth: session not found")
	}
	if !entry.expiresAt.After(now) {
		delete(m.sessions, token)
		return nil, errors.New("auth: session expired")
	}
	return entry.principal.Clone(), nil
}

// Revoke 撤销 Session Token。
func (m *SessionManager) Revoke(token string) {
	m.mu.Lock()
	delete(m.sessions, token)
	m.mu.Unlock()
}

// Len 返回当前未过期的 Session 数量。
func (m *SessionManager) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.cleanupLocked(now)
	m.nextCleanup = now.Add(m.cleanupInterval)
	return len(m.sessions)
}

func (m *SessionManager) cleanupLocked(now time.Time) {
	for token, entry := range m.sessions {
		if !entry.expiresAt.After(now) {
			delete(m.sessions, token)
		}
	}
}
