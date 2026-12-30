package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultOAuth2Timeout    = 2 * time.Second
	defaultOAuth2CacheTTL   = 30 * time.Second
	maxOAuth2ResponseBytes  = 1 << 20
	oauth2IntrospectionHint = "access_token"
)

// OAuth2Options 配置 RFC 7662 Token Introspection 校验。
type OAuth2Options struct {
	Endpoint     string
	ClientID     string
	ClientSecret string
	Timeout      time.Duration
	// Client 可选，用于注入自定义 HTTP 客户端。重定向始终被禁止。
	Client *http.Client
	// CacheTTL 可选，控制活跃 Token 校验结果的短期缓存时长；<=0 时使用默认值。
	CacheTTL time.Duration
	// Now 可选，用于测试注入当前时间；nil 时使用 time.Now。
	Now func() time.Time
}

type oauth2CacheEntry struct {
	principal *Principal
	expiresAt time.Time
}

// OAuth2Verifier 通过 Introspection 端点校验访问令牌。
type OAuth2Verifier struct {
	endpoint     string
	clientID     string
	clientSecret string
	client       *http.Client
	cacheTTL     time.Duration
	now          func() time.Time
	cacheMu      sync.Mutex
	cache        map[string]oauth2CacheEntry
	nextCleanup  time.Time
}

// NewOAuth2Verifier 创建 OAuth2 令牌校验器。
func NewOAuth2Verifier(opts OAuth2Options) (*OAuth2Verifier, error) {
	if strings.TrimSpace(opts.Endpoint) == "" {
		return nil, errors.New("auth: oauth2 introspection endpoint is required")
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultOAuth2Timeout
	}
	var client *http.Client
	if opts.Client == nil {
		client = &http.Client{Timeout: timeout}
	} else {
		cloned := *opts.Client
		client = &cloned
		if client.Timeout <= 0 {
			client.Timeout = timeout
		}
	}
	// 禁止跟随重定向，避免把 BasicAuth 凭据与 Token 重放到其他主机。
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	cacheTTL := opts.CacheTTL
	if cacheTTL <= 0 {
		cacheTTL = defaultOAuth2CacheTTL
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &OAuth2Verifier{
		endpoint:     opts.Endpoint,
		clientID:     opts.ClientID,
		clientSecret: opts.ClientSecret,
		client:       client,
		cacheTTL:     cacheTTL,
		now:          now,
		cache:        make(map[string]oauth2CacheEntry),
	}, nil
}

type introspectionResponse struct {
	Active    bool     `json:"active"`
	Sub       string   `json:"sub"`
	Scope     string   `json:"scope"`
	Username  string   `json:"username"`
	Exp       int64    `json:"exp"`
	ClientID  string   `json:"client_id"`
	TokenType string   `json:"token_type"`
	Roles     []string `json:"roles"`
}

// SupportsTokenShape 表明 OAuth2 Introspection 仅适用于非 JWT 形态令牌。
func (v *OAuth2Verifier) SupportsTokenShape(shape TokenShape) bool {
	return shape != TokenShapeJWT
}

// Verify 调用 Introspection 端点校验 Token，命中短期缓存时不再访问 IdP。
func (v *OAuth2Verifier) Verify(ctx context.Context, token string) (*Principal, error) {
	if token == "" {
		return nil, errors.New("auth: token is empty")
	}
	now := v.now()
	if cached, ok := v.cachedPrincipal(token, now); ok {
		return cached, nil
	}
	form := url.Values{}
	form.Set("token", token)
	form.Set("token_type_hint", oauth2IntrospectionHint)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%w: create introspection request: %w", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if v.clientID != "" || v.clientSecret != "" {
		req.SetBasicAuth(v.clientID, v.clientSecret)
	}
	resp, err := v.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: introspection request failed: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: oauth2 introspection failed: %s", ErrUnavailable, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuth2ResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read introspection response: %w", ErrUnavailable, err)
	}
	if len(body) > maxOAuth2ResponseBytes {
		return nil, fmt.Errorf("%w: introspection response exceeds %d bytes", ErrUnavailable, maxOAuth2ResponseBytes)
	}
	var result introspectionResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("%w: decode introspection response: %w", ErrUnavailable, err)
	}
	if !result.Active {
		return nil, errors.New("auth: oauth2 token is not active")
	}
	tokenExpires := time.Time{}
	if result.Exp > 0 {
		tokenExpires = time.Unix(result.Exp, 0)
		if !tokenExpires.After(now) {
			return nil, errors.New("auth: oauth2 token is expired")
		}
	}
	subject := result.Sub
	if subject == "" {
		subject = result.Username
	}
	if subject == "" {
		subject = result.ClientID
	}
	if subject == "" {
		return nil, errors.New("auth: oauth2 token has no subject")
	}
	principal := &Principal{
		Subject:  subject,
		Roles:    append([]string(nil), result.Roles...),
		Scopes:   strings.Fields(result.Scope),
		Provider: "oauth2",
		Extra: map[string]any{
			"client_id": result.ClientID,
		},
	}
	if !tokenExpires.IsZero() {
		principal.ExpiresAt = tokenExpires
	}
	cacheExpires := now.Add(v.cacheTTL)
	if !tokenExpires.IsZero() && tokenExpires.Before(cacheExpires) {
		cacheExpires = tokenExpires
	}
	v.storeCached(token, principal, cacheExpires, now)
	return principal.Clone(), nil
}

func (v *OAuth2Verifier) cachedPrincipal(token string, now time.Time) (*Principal, bool) {
	v.cacheMu.Lock()
	defer v.cacheMu.Unlock()
	entry, ok := v.cache[token]
	if !ok {
		return nil, false
	}
	if !entry.expiresAt.After(now) {
		delete(v.cache, token)
		return nil, false
	}
	return entry.principal.Clone(), true
}

func (v *OAuth2Verifier) storeCached(token string, principal *Principal, expiresAt, now time.Time) {
	v.cacheMu.Lock()
	defer v.cacheMu.Unlock()
	if !now.Before(v.nextCleanup) {
		for key, entry := range v.cache {
			if !entry.expiresAt.After(now) {
				delete(v.cache, key)
			}
		}
		v.nextCleanup = now.Add(v.cacheTTL)
	}
	v.cache[token] = oauth2CacheEntry{
		principal: principal.Clone(),
		expiresAt: expiresAt,
	}
}
