package conf

import (
	"testing"

	"google.golang.org/protobuf/types/known/durationpb"
)

func validBootstrap() *Bootstrap {
	return &Bootstrap{
		Server: &Server{
			Http: &Server_HTTP{Addr: "127.0.0.1:0"},
			Grpc: &Server_GRPC{Addr: "127.0.0.1:0"},
		},
		Data: &Data{
			Database: &Data_Database{Driver: "postgres"},
		},
		Metrics:     &Metrics{Enabled: true, Path: "/metrics"},
		RateLimit:   &RateLimit{Enabled: true, Qps: 1, Burst: 1},
		Idempotency: &Idempotency{Enabled: true, Ttl: durationpb.New(1)},
		Client:      &Client{BreakerEnabled: true, BreakerThreshold: 1},
		Registry:    &Registry{Kind: "direct"},
		Cache:       &Cache{Kind: "memory"},
		Lock:        &Lock{Kind: "memory"},
		Jobs:        &Jobs{LeaderLockEnabled: true},
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(validBootstrap()); err != nil {
		t.Fatalf("Validate(valid) error = %v", err)
	}
	if err := Validate(nil); err == nil {
		t.Fatal("Validate(nil) error = nil, want error")
	}

	cases := []struct {
		name string
		edit func(*Bootstrap)
	}{
		{"missing http addr", func(b *Bootstrap) { b.Server.Http = nil }},
		{"bad tracing ratio", func(b *Bootstrap) { b.Tracing = &Tracing{SampleRatio: 2} }},
		{"auth missing secret", func(b *Bootstrap) { b.Auth = &Auth{Enabled: true, Issuer: "x"} }},
		{"auth missing issuer", func(b *Bootstrap) { b.Auth = &Auth{Enabled: true, Secret: "x"} }},
		{"auth non positive ttl", func(b *Bootstrap) {
			b.Auth = &Auth{Enabled: true, Issuer: "x", Secret: "s", Ttl: durationpb.New(0)}
		}},
		{"auth session ttl", func(b *Bootstrap) {
			b.Auth = &Auth{Enabled: true, Issuer: "x", Secret: "s", SessionEnabled: true, SessionTtl: durationpb.New(-1)}
		}},
		{"rate limit qps", func(b *Bootstrap) { b.RateLimit.Qps = 0 }},
		{"idempotency ttl", func(b *Bootstrap) { b.Idempotency.Ttl = durationpb.New(-1) }},
		{"bad metrics path", func(b *Bootstrap) { b.Metrics.Path = "metrics" }},
		{"client retries", func(b *Bootstrap) { b.Client.MaxRetries = -1 }},
		{"bad registry kind", func(b *Bootstrap) { b.Registry.Kind = "unknown" }},
		{"static without nodes", func(b *Bootstrap) { b.Registry.Kind = "static" }},
		{"dns without name", func(b *Bootstrap) { b.Registry.Kind = "dns" }},
		{"bad cache kind", func(b *Bootstrap) { b.Cache.Kind = "disk" }},
		{"bad lock kind", func(b *Bootstrap) { b.Lock.Kind = "disk" }},
		{"bad mq kind", func(b *Bootstrap) {
			b.Mq = &MQ{Enabled: true, Kind: "kafka", Concurrency: 1}
		}},
		{"mq concurrency", func(b *Bootstrap) { b.Mq = &MQ{Enabled: true} }},
		{"mq retries", func(b *Bootstrap) { b.Mq = &MQ{Enabled: true, Concurrency: 1, MaxRetries: -1} }},
		{"jobs timeout", func(b *Bootstrap) { b.Jobs.Timeout = durationpb.New(0) }},
		{"jobs retries", func(b *Bootstrap) { b.Jobs.MaxRetries = -1 }},
		{"missing driver", func(b *Bootstrap) { b.Data.Database.Driver = "" }},
		{"unsupported driver", func(b *Bootstrap) { b.Data.Database.Driver = "oracle" }},
		{"negative db limits", func(b *Bootstrap) { b.Data.Database.MaxOpenConns = -1 }},
		{"redis addr", func(b *Bootstrap) { b.Data.Redis = &Data_Redis{Enabled: true} }},
		{"redis limits", func(b *Bootstrap) { b.Data.Redis = &Data_Redis{Db: -1} }},
		{"log ratio", func(b *Bootstrap) { b.Log = &Log{SampleRatio: 2} }},
		{"log remote endpoint", func(b *Bootstrap) { b.Log = &Log{Remote: &Log_RemoteLog{Enabled: true}} }},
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

func TestValidateAuthDisabled(t *testing.T) {
	b := validBootstrap()
	b.Auth = &Auth{Enabled: false}
	if err := Validate(b); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}
