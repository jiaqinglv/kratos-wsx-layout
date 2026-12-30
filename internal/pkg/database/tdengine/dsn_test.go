package tdengine

import (
	"errors"
	"testing"
	"time"
)

func TestValidateDSN(t *testing.T) {
	if err := validateDSN("taosWS", ""); !errors.Is(err, ErrEmptyDSN) {
		t.Fatalf("validateDSN(empty) error = %v, want ErrEmptyDSN", err)
	}
	if err := validateDSN("custom-driver", "arbitrary-dsn"); err != nil {
		t.Fatalf("validateDSN(custom driver) error = %v", err)
	}

	invalidDSNs := []struct {
		driver string
		dsn    string
	}{
		{driver: "taosWS", dsn: "missing-slash"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?interpolateParams=maybe"},
		{driver: "taosWS", dsn: "user@ws(host)/db"},
		{driver: "taosWS", dsn: "user@ws(host:abc)/db"},
		{driver: "taosWS", dsn: "user@ws(host:6041/db"},
		{driver: "taosWS", dsn: "user@ws(host:6041)extra/db"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?enableCompression=maybe"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?skipVerify=maybe"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?readBufferSize=abc"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?cgoThread=abc"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?readTimeout=bad"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?writeTimeout=bad"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?foo=%zz"},
		{driver: "taosSql", dsn: "user:pass@tcp(host:6030)/?cgoAsyncHandlerPoolSize=abc"},
		{driver: "taosSql", dsn: "user:pass@tcp(host:6030)/?cgoThread=abc"},
		{driver: "taosSql", dsn: "user:pass@tcp(host:6030)/?loc=Not%2FAZone"},
		{driver: "taosSql", dsn: "user:pass@tcp(host:6030)/?loc=%zz"},
		{driver: "taosSql", dsn: "user:pass@cfg()/db"},
		{driver: "taosSql", dsn: "user:pass@cfg(/etc/taos/db"},
		{driver: "taosWS", dsn: "user:pass@cfg(/etc/taos)/db"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?loc=UTC"},
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?disableCompression=true"},
		{driver: "taosRestful", dsn: "user:pass@http(host:6042)/?enableCompression=true"},
		{driver: "taosRestful", dsn: "user:pass@http(host:6042)/?readBufferSize=abc"},
		{driver: "taosSql", dsn: "user:pass@tcp(host:6030)/?skipVerify=true"},
	}
	for _, tc := range invalidDSNs {
		if err := validateDSN(tc.driver, tc.dsn); !errors.Is(err, ErrInvalidDSN) {
			t.Fatalf("validateDSN(%q, %q) error = %v, want ErrInvalidDSN", tc.driver, tc.dsn, err)
		}
	}

	validDSNs := []struct {
		driver string
		dsn    string
	}{
		{driver: "taosWS", dsn: "/"},
		{driver: "taosWS", dsn: "user:pass@ws(host:6041)/db"},
		{driver: "taosWS", dsn: "user@ws(:0)/db?interpolateParams=true&enableCompression=false&readTimeout=1s&writeTimeout=3s&custom=a%20b"},
		{driver: "taosWS", dsn: "user@/db?flag"},
		{driver: "taosWS", dsn: "user@ws(:abc)/db?interpolateParams=false"},
		{driver: "taosRestful", dsn: "user:pass@http(host:6042)/?disableCompression=false&skipVerify=true&interpolateParams=true"},
		{driver: "taosRestful", dsn: "user:pass@http(host:6042)/?interpolateParams=false&interpolateParams=true"},
		// taosRestful 允许 interpolateParams=false；直接使用 DataBase 带参查询会失败，但封装先绑定参数。
		{driver: "taosRestful", dsn: "user:pass@http(host:6042)/?interpolateParams=false"},
		{driver: "taosRestful", dsn: "user:pass@http(host:6042)/?interpolateParams=0"},
		{driver: "taosSql", dsn: "user:pass@tcp(host:6030)/?cgoThread=1&cgoAsyncHandlerPoolSize=2&interpolateParams=false"},
		{driver: "taosSql", dsn: "user:pass@cfg(/etc/taos)/db?interpolateParams=true&loc=Asia%2FShanghai"},
		{driver: "taosSql", dsn: "user:pass@cfg(relative/path)/db?loc=UTC"},
		// 驱动对 token 取原始值，不执行 QueryUnescape，含 % 的 token 应被接受。
		{driver: "taosWS", dsn: "user@ws(host:6041)/db?token=abc%zz&interpolateParams=false"},
		{driver: "taosRestful", dsn: "user:pass@http(host:6042)/?token=abc%zz&skipVerify=true"},
		// 与 driver-go 行为一致：host 为空时驱动不解析端口，因此 ws(:abc) 被接受。
		{driver: "taosWS", dsn: "user@ws(:abc)/db"},
	}
	for _, tc := range validDSNs {
		if err := validateDSN(tc.driver, tc.dsn); err != nil {
			t.Fatalf("validateDSN(%q, %q) error = %v, want nil", tc.driver, tc.dsn, err)
		}
	}
	if err := validateDSN("taosWS", "user@/db?"); err != nil {
		t.Fatalf("validateDSN(trailing ?) error = %v", err)
	}
}

func TestInjectTaosWSDSNTimeouts(t *testing.T) {
	cases := []struct {
		name           string
		dsn            string
		connectTimeout time.Duration
		queryTimeout   time.Duration
		want           string
	}{
		{
			name:           "defaults inject both timeouts",
			dsn:            "root:taosdata@ws(host:6041)/db",
			connectTimeout: 0,
			queryTimeout:   0,
			want:           "root:taosdata@ws(host:6041)/db?readTimeout=5s&writeTimeout=5s",
		},
		{
			name:           "connect and query map to write and read",
			dsn:            "root:taosdata@ws(host:6041)/db",
			connectTimeout: 2 * time.Second,
			queryTimeout:   3 * time.Second,
			want:           "root:taosdata@ws(host:6041)/db?readTimeout=3s&writeTimeout=3s",
		},
		{
			name:           "explicit timeouts preserved and others injected",
			dsn:            "user@ws(host:6041)/db?readTimeout=10s&enableCompression=true",
			connectTimeout: 2 * time.Second,
			queryTimeout:   3 * time.Second,
			want:           "user@ws(host:6041)/db?readTimeout=10s&enableCompression=true&writeTimeout=3s",
		},
		{
			name:           "explicit write timeout preserved",
			dsn:            "user@ws(host:6041)/db?writeTimeout=7s&custom=a%20b",
			connectTimeout: 2 * time.Second,
			queryTimeout:   3 * time.Second,
			want:           "user@ws(host:6041)/db?writeTimeout=7s&custom=a%20b&readTimeout=3s",
		},
		{
			name:           "both explicit preserved",
			dsn:            "user@ws(host:6041)/db?writeTimeout=7s&readTimeout=8s",
			connectTimeout: 2 * time.Second,
			queryTimeout:   3 * time.Second,
			want:           "user@ws(host:6041)/db?writeTimeout=7s&readTimeout=8s",
		},
		{
			name:           "bare query marker appends params",
			dsn:            "user@ws(host:6041)/db?",
			connectTimeout: 2 * time.Second,
			queryTimeout:   0,
			want:           "user@ws(host:6041)/db?readTimeout=2s&writeTimeout=2s",
		},
		{
			name:           "query param without value preserved",
			dsn:            "user@ws(host:6041)/db?flag",
			connectTimeout: 2 * time.Second,
			queryTimeout:   0,
			want:           "user@ws(host:6041)/db?flag&readTimeout=2s&writeTimeout=2s",
		},
		{
			name:           "missing slash returned unchanged",
			dsn:            "malformed",
			connectTimeout: time.Second,
			queryTimeout:   time.Second,
			want:           "malformed",
		},
		{
			name:           "negative connect timeout falls back to default",
			dsn:            "user@ws(host:6041)/db",
			connectTimeout: -time.Second,
			queryTimeout:   0,
			want:           "user@ws(host:6041)/db?readTimeout=5s&writeTimeout=5s",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := injectTaosWSDSNTimeouts(tc.dsn, tc.connectTimeout, tc.queryTimeout); got != tc.want {
				t.Fatalf("injectTaosWSDSNTimeouts() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDSNBareReadTimeoutBoundaries(t *testing.T) {
	// 与驱动 parseDSNParams 一致：无 "=" 的无值参数被忽略（包括已知参数名）。
	for _, dsn := range []string{
		"user@ws(host:6041)/db?readTimeout",
		"user@ws(host:6041)/db?writeTimeout",
		"user@ws(host:6041)/db?readTimeout&enableCompression=true",
	} {
		if err := validateDSN("taosWS", dsn); err != nil {
			t.Fatalf("validateDSN(%q) error = %v, want nil", dsn, err)
		}
	}

	cases := []struct {
		name           string
		dsn            string
		connectTimeout time.Duration
		queryTimeout   time.Duration
		want           string
	}{
		{
			name:           "bare readTimeout does not suppress injection",
			dsn:            "user@ws(host:6041)/db?readTimeout",
			connectTimeout: 2 * time.Second,
			queryTimeout:   3 * time.Second,
			want:           "user@ws(host:6041)/db?readTimeout&readTimeout=3s&writeTimeout=3s",
		},
		{
			name:           "bare writeTimeout does not suppress injection",
			dsn:            "user@ws(host:6041)/db?writeTimeout",
			connectTimeout: 2 * time.Second,
			queryTimeout:   0,
			want:           "user@ws(host:6041)/db?writeTimeout&readTimeout=2s&writeTimeout=2s",
		},
		{
			name:           "bare plus explicit readTimeout preserves explicit",
			dsn:            "user@ws(host:6041)/db?readTimeout&readTimeout=10s",
			connectTimeout: 2 * time.Second,
			queryTimeout:   3 * time.Second,
			want:           "user@ws(host:6041)/db?readTimeout&readTimeout=10s&writeTimeout=3s",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := injectTaosWSDSNTimeouts(tc.dsn, tc.connectTimeout, tc.queryTimeout); got != tc.want {
				t.Fatalf("injectTaosWSDSNTimeouts() = %q, want %q", got, tc.want)
			}
		})
	}
}
