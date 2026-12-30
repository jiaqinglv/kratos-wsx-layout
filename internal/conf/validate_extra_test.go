package conf

import (
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
)

func TestValidateExtraBranches(t *testing.T) {
	// valid optional disabled sections
	b := validBootstrap()
	b.RateLimit = &RateLimit{Enabled: false}
	b.Idempotency = &Idempotency{Enabled: false}
	b.Mq = &MQ{Enabled: true, Kind: "memory", Concurrency: 1, MaxRetries: 0}
	b.Data.Redis = &Data_Redis{Enabled: true, Addr: "127.0.0.1:6379"}
	b.Cache = &Cache{Kind: "redis", Ttl: durationpb.New(1), NegativeTtl: durationpb.New(1)}
	b.Lock = &Lock{Kind: "redis", Ttl: durationpb.New(1)}
	b.Pool = &Pool{Size: -1, PreAlloc: false}
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(extra valid) error = %v", err)
	}

	// metrics path 为空时使用默认 /metrics，不应报错
	b = validBootstrap()
	b.Metrics = &Metrics{Enabled: true}
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(metrics default path) error = %v", err)
	}
	// server timeout 为 0 合法
	b = validBootstrap()
	b.Server.Http.Timeout = durationpb.New(0)
	b.Server.Grpc.Timeout = durationpb.New(0)
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(zero server timeout) error = %v", err)
	}
	// security trusted_proxies 合法配置（IP 与 CIDR、空白忽略）
	b = validBootstrap()
	b.Security = &Security{
		Cors: &Security_Cors{
			Enabled:          true,
			AllowedOrigins:   []string{"https://app.example"},
			AllowCredentials: true,
		},
		TrustedProxies: []string{"", "  ", "10.0.0.0/8", "192.168.1.10"},
	}
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(security valid) error = %v", err)
	}
	// 数据库驱动别名合法
	for _, driver := range []string{"postgresql", "mysql", "sqlite", "sqlite3"} {
		b = validBootstrap()
		b.Data.Database.Driver = driver
		if err := Validate(b); err != nil {
			t.Fatalf("Validate(driver %q) error = %v", driver, err)
		}
	}

	cases := []struct {
		name string
		edit func(*Bootstrap)
	}{
		{"log slow threshold negative", func(b *Bootstrap) { b.Log = &Log{SlowThreshold: durationpb.New(-1)} }},
		{"server missing grpc addr", func(b *Bootstrap) { b.Server.Grpc = nil }},
		{"server http timeout negative", func(b *Bootstrap) { b.Server.Http.Timeout = durationpb.New(-1) }},
		{"server grpc timeout negative", func(b *Bootstrap) { b.Server.Grpc.Timeout = durationpb.New(-1) }},
		{"security cors wildcard credentials", func(b *Bootstrap) {
			b.Security = &Security{Cors: &Security_Cors{
				Enabled:          true,
				AllowedOrigins:   []string{"*"},
				AllowCredentials: true,
			}}
		}},
		{"security cors negative max age", func(b *Bootstrap) {
			b.Security = &Security{Cors: &Security_Cors{
				Enabled: true,
				MaxAge:  durationpb.New(-1),
			}}
		}},
		{"security trusted proxies invalid cidr", func(b *Bootstrap) {
			b.Security = &Security{TrustedProxies: []string{"10.0.0.0/99"}}
		}},
		{"security trusted proxies invalid ip", func(b *Bootstrap) {
			b.Security = &Security{TrustedProxies: []string{"not-an-ip"}}
		}},
		{"cache redis without redis enabled", func(b *Bootstrap) { b.Cache.Kind = "redis" }},
		{"lock redis without redis enabled", func(b *Bootstrap) { b.Lock.Kind = "redis" }},
		{"tracing missing endpoint", func(b *Bootstrap) { b.Tracing = &Tracing{Enabled: true} }},
		{"oauth2 missing endpoint", func(b *Bootstrap) {
			b.Auth = &Auth{Enabled: true, Issuer: "i", Secret: "s", Oauth2: &Auth_OAuth2{Enabled: true}}
		}},
		{"rate limit burst", func(b *Bootstrap) { b.RateLimit = &RateLimit{Enabled: true, Qps: 1} }},
		{"client timeout negative", func(b *Bootstrap) { b.Client.Timeout = durationpb.New(-1) }},
		{"client breaker threshold", func(b *Bootstrap) { b.Client = &Client{BreakerEnabled: true, BreakerThreshold: 0} }},
		{"cache ttl negative", func(b *Bootstrap) { b.Cache.Ttl = durationpb.New(-1) }},
		{"cache negative ttl negative", func(b *Bootstrap) { b.Cache.NegativeTtl = durationpb.New(-1) }},
		{"lock ttl negative", func(b *Bootstrap) { b.Lock.Ttl = durationpb.New(-1) }},
		{"jobs lock ttl non positive", func(b *Bootstrap) { b.Jobs.LockTtl = durationpb.New(0) }},
		{"pool size below -1", func(b *Bootstrap) { b.Pool = &Pool{Size: -2} }},
		{"pool unlimited with pre_alloc", func(b *Bootstrap) { b.Pool = &Pool{Size: -1, PreAlloc: true} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := validBootstrap()
			tc.edit(b)
			if err := Validate(b); err == nil {
				t.Fatal("Validate() error = nil, want error")
			}
		})
	}
}

func TestValidateSecurityAndOAuth2Extra(t *testing.T) {
	validAuth := func(o *Auth_OAuth2) *Auth {
		return &Auth{Enabled: true, Issuer: "i", Secret: "s", Oauth2: o}
	}

	// OAuth2 合法分支：公开客户端与机密客户端均可，timeout 可选且为正。
	b := validBootstrap()
	b.Auth = validAuth(&Auth_OAuth2{
		Enabled:               true,
		IntrospectionEndpoint: "https://idp.example/introspect",
		Timeout:               durationpb.New(time.Second),
	})
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(oauth2 public client) error = %v", err)
	}
	b = validBootstrap()
	b.Auth = validAuth(&Auth_OAuth2{
		Enabled:               true,
		IntrospectionEndpoint: "https://idp.example/introspect",
		ClientId:              "client",
		ClientSecret:          "secret",
	})
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(oauth2 confidential client) error = %v", err)
	}

	// Security 合法分支：空项忽略、通配符与前缀头均为合法 token。
	b = validBootstrap()
	b.Security = &Security{
		Cors: &Security_Cors{
			AllowedMethods: []string{"", "GET", "POST", "*"},
			AllowedHeaders: []string{"", "Content-Type", "x-md-global-", "*"},
		},
		RequestId: &Security_RequestId{Enabled: true, Header: "X-Request-ID"},
		Metadata:  &Security_MetadataPolicy{StripHeaders: []string{"", "cookie", "set-cookie"}},
	}
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(security tokens valid) error = %v", err)
	}
	b = validBootstrap()
	b.Security = &Security{RequestId: &Security_RequestId{Enabled: true}}
	if err := Validate(b); err != nil {
		t.Fatalf("Validate(empty request id header) error = %v", err)
	}

	if !isHTTPToken("X-Request-ID_1") || isHTTPToken("") || isHTTPToken("bad header") || isHTTPToken("bad:header") {
		t.Fatal("isHTTPToken() returned unexpected result")
	}

	cases := []struct {
		name string
		edit func(*Bootstrap)
	}{
		{"oauth2 timeout zero", func(b *Bootstrap) {
			b.Auth = validAuth(&Auth_OAuth2{
				Enabled:               true,
				IntrospectionEndpoint: "https://idp.example/introspect",
				Timeout:               durationpb.New(0),
			})
		}},
		{"oauth2 timeout negative", func(b *Bootstrap) {
			b.Auth = validAuth(&Auth_OAuth2{
				Enabled:               true,
				IntrospectionEndpoint: "https://idp.example/introspect",
				Timeout:               durationpb.New(-1),
			})
		}},
		{"oauth2 client id without secret", func(b *Bootstrap) {
			b.Auth = validAuth(&Auth_OAuth2{
				Enabled:               true,
				IntrospectionEndpoint: "https://idp.example/introspect",
				ClientId:              "client",
			})
		}},
		{"oauth2 client secret without id", func(b *Bootstrap) {
			b.Auth = validAuth(&Auth_OAuth2{
				Enabled:               true,
				IntrospectionEndpoint: "https://idp.example/introspect",
				ClientSecret:          "secret",
			})
		}},
		{"request id header invalid", func(b *Bootstrap) {
			b.Security = &Security{RequestId: &Security_RequestId{Enabled: true, Header: "Bad Header"}}
		}},
		{"request id header invalid char", func(b *Bootstrap) {
			b.Security = &Security{RequestId: &Security_RequestId{Enabled: true, Header: "X-Request-ID:"}}
		}},
		{"strip headers invalid", func(b *Bootstrap) {
			b.Security = &Security{Metadata: &Security_MetadataPolicy{StripHeaders: []string{"cookie", "bad header"}}}
		}},
		{"allowed methods invalid", func(b *Bootstrap) {
			b.Security = &Security{Cors: &Security_Cors{AllowedMethods: []string{"GET POST"}}}
		}},
		{"allowed headers invalid", func(b *Bootstrap) {
			b.Security = &Security{Cors: &Security_Cors{AllowedHeaders: []string{"Content-Type", "bad:header"}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := validBootstrap()
			tc.edit(b)
			if err := Validate(b); err == nil {
				t.Fatal("Validate() error = nil, want error")
			}
		})
	}
}
