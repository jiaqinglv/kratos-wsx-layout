package auth

import (
	"context"
	"errors"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// JWTOptions 配置 JWT 签发与校验。
type JWTOptions struct {
	Secret []byte
	Issuer string
	TTL    time.Duration
	Now    func() time.Time
	// SigningMethod 可选，支持 HS256（默认）、HS384、HS512。
	SigningMethod string
}

type jwtClaims struct {
	Roles []string       `json:"roles,omitempty"`
	Extra map[string]any `json:"extra,omitempty"`
	jwt.RegisteredClaims
}

// JWTManager 使用 HMAC 签名算法签发和校验 JWT。
type JWTManager struct {
	secret        []byte
	issuer        string
	ttl           time.Duration
	now           func() time.Time
	signingMethod jwt.SigningMethod
}

// NewJWTManager 创建 JWT 管理器。
func NewJWTManager(opts JWTOptions) (*JWTManager, error) {
	if len(opts.Secret) == 0 {
		return nil, errors.New("auth: jwt secret is required")
	}
	if opts.Issuer == "" {
		return nil, errors.New("auth: jwt issuer is required")
	}
	signingMethod, err := parseSigningMethod(opts.SigningMethod)
	if err != nil {
		return nil, err
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &JWTManager{
		secret:        append([]byte(nil), opts.Secret...),
		issuer:        opts.Issuer,
		ttl:           ttl,
		now:           now,
		signingMethod: signingMethod,
	}, nil
}

func parseSigningMethod(name string) (jwt.SigningMethod, error) {
	switch name {
	case "", jwt.SigningMethodHS256.Alg():
		return jwt.SigningMethodHS256, nil
	case jwt.SigningMethodHS384.Alg():
		return jwt.SigningMethodHS384, nil
	case jwt.SigningMethodHS512.Alg():
		return jwt.SigningMethodHS512, nil
	default:
		return nil, errors.New("auth: unsupported jwt signing method")
	}
}

// Generate 为指定主体签发 JWT。
func (m *JWTManager) Generate(subject string, roles []string, extra map[string]any) (string, error) {
	if subject == "" {
		return "", errors.New("auth: subject is required")
	}
	now := m.now()
	claims := jwtClaims{
		Roles: append([]string(nil), roles...),
		Extra: extra,
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    m.issuer,
			Subject:   subject,
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(m.ttl)),
		},
	}
	token := jwt.NewWithClaims(m.signingMethod, claims)
	return token.SignedString(m.secret)
}

// Verify 校验 JWT 并返回身份。
func (m *JWTManager) Verify(_ context.Context, token string) (*Principal, error) {
	if token == "" {
		return nil, errors.New("auth: token is empty")
	}
	claims := new(jwtClaims)
	_, err := jwt.ParseWithClaims(
		token,
		claims,
		func(t *jwt.Token) (any, error) {
			return m.secret, nil
		},
		jwt.WithValidMethods([]string{m.signingMethod.Alg()}),
		jwt.WithIssuer(m.issuer),
		jwt.WithExpirationRequired(),
		jwt.WithTimeFunc(m.now),
	)
	if err != nil {
		return nil, err
	}
	if claims.Subject == "" {
		return nil, errors.New("auth: jwt subject is empty")
	}
	expiresAt := time.Time{}
	if claims.ExpiresAt != nil {
		expiresAt = claims.ExpiresAt.Time
	}
	return &Principal{
		Subject:   claims.Subject,
		Roles:     append([]string(nil), claims.Roles...),
		Extra:     claims.Extra,
		ExpiresAt: expiresAt,
		Provider:  "jwt",
	}, nil
}
