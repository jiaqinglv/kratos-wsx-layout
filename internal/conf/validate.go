package conf

import (
	"errors"
	"fmt"
	"net"
	"strings"

	"kratos-wsx-layout/internal/pkg/security"
)

// Validate 在启动阶段校验关键配置，避免错误配置延迟到运行时才暴露。
func Validate(b *Bootstrap) error {
	if b == nil {
		return errors.New("config: bootstrap is nil")
	}
	if err := validateLog(b.GetLog()); err != nil {
		return err
	}
	if err := validatePool(b.GetPool()); err != nil {
		return err
	}
	if err := validateServer(b.GetServer()); err != nil {
		return err
	}
	if err := validateTracing(b.GetTracing()); err != nil {
		return err
	}
	if err := validateMetrics(b.GetMetrics()); err != nil {
		return err
	}
	if err := validateAuth(b.GetAuth()); err != nil {
		return err
	}
	if err := validateSecurity(b.GetSecurity()); err != nil {
		return err
	}
	if err := validateRateLimit(b.GetRateLimit()); err != nil {
		return err
	}
	if err := validateIdempotency(b.GetIdempotency()); err != nil {
		return err
	}
	if err := validateClient(b.GetClient()); err != nil {
		return err
	}
	if err := validateRegistry(b.GetRegistry()); err != nil {
		return err
	}
	if err := validateCacheAndLock(b.GetCache(), b.GetLock(), b.GetData()); err != nil {
		return err
	}
	if err := validateMQ(b.GetMq()); err != nil {
		return err
	}
	if err := validateJobs(b.GetJobs()); err != nil {
		return err
	}
	if err := validateWS(b.GetWs(), b.GetAuth()); err != nil {
		return err
	}
	if err := validateData(b.GetData()); err != nil {
		return err
	}
	return nil
}

func validateLog(c *Log) error {
	if r := c.GetSampleRatio(); r < 0 || r > 1 {
		return fmt.Errorf("config: log.sample_ratio must be in [0, 1], got %v", r)
	}
	if d := c.GetSlowThreshold(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: log.slow_threshold must not be negative")
	}
	if c.GetRemote().GetEnabled() && strings.TrimSpace(c.GetRemote().GetEndpoint()) == "" {
		return errors.New("config: log.remote.endpoint is required when remote logging is enabled")
	}
	return nil
}

func validatePool(c *Pool) error {
	if c.GetSize() < -1 {
		return errors.New("config: pool.size must be -1 (unlimited), 0 (default) or positive")
	}
	if c.GetSize() == -1 && c.GetPreAlloc() {
		return errors.New("config: pool.pre_alloc cannot be used when pool size is -1 (unlimited)")
	}
	return nil
}

func validateServer(c *Server) error {
	if c.GetHttp().GetAddr() == "" {
		return errors.New("config: server.http.addr is required")
	}
	if c.GetGrpc().GetAddr() == "" {
		return errors.New("config: server.grpc.addr is required")
	}
	if d := c.GetHttp().GetTimeout(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: server.http.timeout must not be negative")
	}
	if d := c.GetGrpc().GetTimeout(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: server.grpc.timeout must not be negative")
	}
	return nil
}

func validateTracing(c *Tracing) error {
	if r := c.GetSampleRatio(); r < 0 || r > 1 {
		return fmt.Errorf("config: tracing.sample_ratio must be in [0, 1], got %v", r)
	}
	if c.GetEnabled() && strings.TrimSpace(c.GetEndpoint()) == "" {
		return errors.New("config: tracing.endpoint is required when tracing is enabled")
	}
	return nil
}

func validateMetrics(c *Metrics) error {
	if c.GetEnabled() && c.GetPath() != "" && !strings.HasPrefix(c.GetPath(), "/") {
		return fmt.Errorf("config: metrics.path must start with /, got %q", c.GetPath())
	}
	return nil
}

func validateAuth(c *Auth) error {
	if !c.GetEnabled() {
		return nil
	}
	if strings.TrimSpace(c.GetIssuer()) == "" {
		return errors.New("config: auth.issuer is required when auth is enabled")
	}
	if strings.TrimSpace(c.GetSecret()) == "" {
		return errors.New("config: auth.secret is required when auth is enabled")
	}
	if d := c.GetTtl(); d != nil && d.AsDuration() <= 0 {
		return errors.New("config: auth.ttl must be positive")
	}
	if c.GetSessionEnabled() {
		if d := c.GetSessionTtl(); d != nil && d.AsDuration() <= 0 {
			return errors.New("config: auth.session_ttl must be positive")
		}
	}
	if o := c.GetOauth2(); o.GetEnabled() {
		if strings.TrimSpace(o.GetIntrospectionEndpoint()) == "" {
			return errors.New("config: auth.oauth2.introspection_endpoint is required when oauth2 is enabled")
		}
		if d := o.GetTimeout(); d != nil && d.AsDuration() <= 0 {
			return errors.New("config: auth.oauth2.timeout must be positive")
		}
		clientID := strings.TrimSpace(o.GetClientId())
		clientSecret := strings.TrimSpace(o.GetClientSecret())
		if (clientID == "") != (clientSecret == "") {
			return errors.New("config: auth.oauth2.client_id and client_secret must both be set or both be empty")
		}
	}
	return nil
}

// isHTTPToken 校验 RFC 7230 token：非空且仅包含字母、数字和允许的符号。
func isHTTPToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		if strings.IndexByte("!#$%&'*+-.^_`|~", c) < 0 {
			return false
		}
	}
	return len(s) > 0
}

func validateTokenList(field string, values []string) error {
	for _, raw := range values {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if !isHTTPToken(entry) {
			return fmt.Errorf("config: invalid %s entry %q", field, raw)
		}
	}
	return nil
}

func validateSecurity(c *Security) error {
	cors := c.GetCors()
	if err := security.ValidateCORSOptions(security.CORSOptions{
		Enabled:          cors.GetEnabled(),
		AllowedOrigins:   cors.GetAllowedOrigins(),
		AllowedMethods:   cors.GetAllowedMethods(),
		AllowedHeaders:   cors.GetAllowedHeaders(),
		AllowCredentials: cors.GetAllowCredentials(),
		MaxAge:           cors.GetMaxAge().AsDuration(),
	}); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if d := cors.GetMaxAge(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: security.cors.max_age must not be negative")
	}
	if err := validateTokenList("security.cors.allowed_methods", cors.GetAllowedMethods()); err != nil {
		return err
	}
	if err := validateTokenList("security.cors.allowed_headers", cors.GetAllowedHeaders()); err != nil {
		return err
	}
	if h := c.GetRequestId().GetHeader(); h != "" && !isHTTPToken(h) {
		return fmt.Errorf("config: security.request_id.header must be a valid HTTP header token, got %q", h)
	}
	if err := validateTokenList("security.metadata.strip_headers", c.GetMetadata().GetStripHeaders()); err != nil {
		return err
	}
	for _, entry := range c.GetTrustedProxies() {
		proxy := strings.TrimSpace(entry)
		if proxy == "" {
			continue
		}
		if strings.Contains(proxy, "/") {
			if _, _, err := net.ParseCIDR(proxy); err != nil {
				return fmt.Errorf("config: invalid security.trusted_proxies entry %q", entry)
			}
			continue
		}
		if net.ParseIP(proxy) == nil {
			return fmt.Errorf("config: invalid security.trusted_proxies entry %q", entry)
		}
	}
	return nil
}

func validateRateLimit(c *RateLimit) error {
	if !c.GetEnabled() {
		return nil
	}
	if c.GetQps() <= 0 {
		return errors.New("config: rate_limit.qps must be positive when rate limit is enabled")
	}
	if c.GetBurst() <= 0 {
		return errors.New("config: rate_limit.burst must be positive when rate limit is enabled")
	}
	return nil
}

func validateIdempotency(c *Idempotency) error {
	if !c.GetEnabled() {
		return nil
	}
	if d := c.GetTtl(); d != nil && d.AsDuration() <= 0 {
		return errors.New("config: idempotency.ttl must be positive")
	}
	return nil
}

func validateClient(c *Client) error {
	if d := c.GetTimeout(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: client.timeout must not be negative")
	}
	if c.GetMaxRetries() < 0 {
		return errors.New("config: client.max_retries must not be negative")
	}
	if c.GetBreakerEnabled() && c.GetBreakerThreshold() <= 0 {
		return errors.New("config: client.breaker_threshold must be positive when breaker is enabled")
	}
	return nil
}

func validateRegistry(c *Registry) error {
	switch c.GetKind() {
	case "", "direct":
	case "static":
		if len(c.GetNodes()) == 0 {
			return errors.New("config: registry.nodes is required for static registry")
		}
	case "dns":
		if strings.TrimSpace(c.GetDnsName()) == "" {
			return errors.New("config: registry.dns_name is required for dns registry")
		}
	default:
		return fmt.Errorf("config: unsupported registry.kind %q", c.GetKind())
	}
	return nil
}

func validateCacheAndLock(cache *Cache, lock *Lock, data *Data) error {
	switch cache.GetKind() {
	case "", "memory", "redis":
	default:
		return fmt.Errorf("config: unsupported cache.kind %q", cache.GetKind())
	}
	switch lock.GetKind() {
	case "", "memory", "redis":
	default:
		return fmt.Errorf("config: unsupported lock.kind %q", lock.GetKind())
	}
	redisEnabled := data.GetRedis().GetEnabled()
	if cache.GetKind() == "redis" && !redisEnabled {
		return errors.New("config: cache.kind redis requires data.redis.enabled")
	}
	if lock.GetKind() == "redis" && !redisEnabled {
		return errors.New("config: lock.kind redis requires data.redis.enabled")
	}
	if d := cache.GetTtl(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: cache.ttl must not be negative")
	}
	if d := cache.GetNegativeTtl(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: cache.negative_ttl must not be negative")
	}
	if d := lock.GetTtl(); d != nil && d.AsDuration() < 0 {
		return errors.New("config: lock.ttl must not be negative")
	}
	return nil
}

func validateMQ(c *MQ) error {
	if !c.GetEnabled() {
		return nil
	}
	if c.GetKind() != "" && c.GetKind() != "memory" {
		return fmt.Errorf("config: unsupported mq.kind %q", c.GetKind())
	}
	if c.GetConcurrency() <= 0 {
		return errors.New("config: mq.concurrency must be positive when mq is enabled")
	}
	if c.GetMaxRetries() < 0 {
		return errors.New("config: mq.max_retries must not be negative")
	}
	return nil
}

func validateJobs(c *Jobs) error {
	if c.GetLeaderLockEnabled() && c.GetLockTtl() != nil && c.GetLockTtl().AsDuration() <= 0 {
		return errors.New("config: jobs.lock_ttl must be positive when leader lock is enabled")
	}
	if c.GetTimeout() != nil && c.GetTimeout().AsDuration() <= 0 {
		return errors.New("config: jobs.timeout must be positive")
	}
	if c.GetMaxRetries() < 0 {
		return errors.New("config: jobs.max_retries must not be negative")
	}
	return nil
}

func validateWS(c *WS, authCfg *Auth) error {
	if !c.GetEnabled() {
		return nil
	}
	if authCfg.GetEnabled() && c.GetDefaultAcceptAuth() {
		return errors.New("config: ws.default_accept_auth must be false when auth is enabled")
	}
	if p := c.GetPath(); p != "" && !strings.HasPrefix(p, "/") {
		return fmt.Errorf("config: ws.path must start with /, got %q", p)
	}
	if addr := c.GetAddr(); addr != "" {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return fmt.Errorf("config: ws.addr must be host:port, got %q", addr)
		}
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("config: ws.addr must bind a loopback host, got %q", addr)
		}
	}
	switch c.GetProtocolVersion() {
	case "", "auto", "v1", "v2":
	default:
		return fmt.Errorf("config: unsupported ws.protocol_version %q", c.GetProtocolVersion())
	}
	if c.GetMaxConnections() < 0 {
		return errors.New("config: ws.max_connections must not be negative")
	}
	if c.GetMaxMessageSize() < 0 {
		return errors.New("config: ws.max_message_size must not be negative")
	}
	if c.GetIdleTimeout() < -1 {
		return errors.New("config: ws.idle_timeout must be -1 or greater than or equal to 0")
	}
	if c.GetHeartbeatSleepTime() < 0 || c.GetHeartbeatTimeSeconds() < 0 ||
		c.GetSendQueueSize() < 0 || c.GetWriteTimeoutSeconds() < 0 ||
		c.GetAuthTimeoutSeconds() < 0 {
		return errors.New("config: ws timeouts and queue sizes must not be negative")
	}
	return nil
}

func validateData(c *Data) error {
	db := c.GetDatabase()
	if err := ValidateDatabaseDriver(db.GetDriver()); err != nil {
		return err
	}
	if db.GetMaxIdleConns() < 0 || db.GetMaxOpenConns() < 0 {
		return errors.New("config: data.database connection limits must not be negative")
	}
	redis := c.GetRedis()
	if redis.GetEnabled() && strings.TrimSpace(redis.GetAddr()) == "" {
		return errors.New("config: data.redis.addr is required when redis is enabled")
	}
	if redis.GetDb() < 0 || redis.GetPoolSize() < 0 {
		return errors.New("config: data.redis db and pool_size must not be negative")
	}
	return nil
}
