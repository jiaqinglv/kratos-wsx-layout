package tdengine

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// isTDengineDriver 判断是否为内置 TDengine 驱动，仅对内置驱动校验 DSN 格式。
func isTDengineDriver(driverName string) bool {
	switch driverName {
	case "taosWS", "taosRestful", "taosSql":
		return true
	default:
		return false
	}
}

// dsnParamKind DSN 参数值类型。
type dsnParamKind int

const (
	dsnParamBool dsnParamKind = iota
	dsnParamInt
	dsnParamDuration
	dsnParamLoc
	dsnParamToken
)

// driverDSNParams 各内置驱动 parseDSNParams 显式识别的参数表。
// 其它未知参数会按驱动默认分支进行 URL 转义校验后透传到 params map；
// 属于其他内置驱动但不属于当前驱动的参数会被拒绝，避免拼写错误被静默忽略。
var driverDSNParams = map[string]map[string]dsnParamKind{
	"taosWS": {
		"interpolateParams": dsnParamBool,
		"token":             dsnParamToken,
		"enableCompression": dsnParamBool,
		"readTimeout":       dsnParamDuration,
		"writeTimeout":      dsnParamDuration,
	},
	"taosRestful": {
		"interpolateParams":  dsnParamBool,
		"disableCompression": dsnParamBool,
		"readBufferSize":     dsnParamInt,
		"token":              dsnParamToken,
		"skipVerify":         dsnParamBool,
	},
	"taosSql": {
		"interpolateParams":       dsnParamBool,
		"loc":                     dsnParamLoc,
		"cgoThread":               dsnParamInt,
		"cgoAsyncHandlerPoolSize": dsnParamInt,
	},
}

// validateDSN 校验 DSN 是否为空以及内置驱动 DSN 的格式。
func validateDSN(driverName, dsn string) error {
	if dsn == "" {
		return ErrEmptyDSN
	}
	if !isTDengineDriver(driverName) {
		return nil
	}
	if err := parseTDengineDSN(driverName, dsn); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidDSN, err)
	}
	return nil
}

// parseTDengineDSN 按 driver-go 的规范
// [user[:password]@][net[(addr)]]/dbname[?param=value&...] 校验 DSN。
// taosSql 额外支持 configPath 形式 net 为 cfg(/path)。
func parseTDengineDSN(driverName, dsn string) error {
	slash := strings.LastIndexByte(dsn, '/')
	if slash < 0 {
		return fmt.Errorf("missing the slash separating the database name")
	}
	if err := validateDSNPrefix(driverName, dsn[:slash]); err != nil {
		return err
	}
	rest := dsn[slash+1:]
	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		return validateDSNParams(driverName, rest[idx+1:])
	}
	return nil
}

// validateDSNPrefix 校验 DSN 中 / 之前的部分，例如 user:pass@ws(host:6041)。
func validateDSNPrefix(driverName, prefix string) error {
	if prefix == "" {
		return nil
	}
	netPart := prefix
	if at := strings.LastIndexByte(prefix, '@'); at >= 0 {
		netPart = prefix[at+1:]
	}
	open := strings.IndexByte(netPart, '(')
	if open < 0 {
		return nil
	}
	if !strings.HasSuffix(netPart, ")") {
		return fmt.Errorf("network address not terminated (missing closing brace)")
	}
	netName := netPart[:open]
	addr := netPart[open+1 : len(netPart)-1]
	if driverName == "taosSql" && netName == "cfg" {
		if addr == "" {
			return fmt.Errorf("cfg path must not be empty")
		}
		return nil
	}
	parts := strings.Split(addr, ":")
	if len(parts) < 2 {
		return fmt.Errorf("network address %q must be host:port", addr)
	}
	// 与 driver-go 保持一致：host 为空时驱动不会解析端口（例如 ws(:abc) 会被驱动接受），
	// 因此这里同样只在 host 非空时校验端口为整数。
	if parts[0] != "" {
		if _, err := strconv.Atoi(parts[1]); err != nil {
			return fmt.Errorf("network port is not a valid number")
		}
	}
	return nil
}

// validateDSNParams 按驱动校验 DSN 查询参数。
//
// 与 driver-go parseDSNParams 一致，不含 "=" 的无值参数项（例如 ?readTimeout）
// 会被驱动忽略，这里同样不校验其值；但注入逻辑不会把这类无值项视为已显式
// 配置，避免错误地跳过有效超时注入。
func validateDSNParams(driverName, params string) error {
	allowed := driverDSNParams[driverName]
	for _, item := range strings.Split(params, "&") {
		kv := strings.SplitN(item, "=", 2)
		if len(kv) != 2 {
			continue
		}
		key, value := kv[0], kv[1]
		kind, ok := allowed[key]
		if !ok {
			if belongsToOtherDriver(driverName, key) {
				return fmt.Errorf("parameter %q is not supported by %s", key, driverName)
			}
			if _, err := url.QueryUnescape(value); err != nil {
				return err
			}
			continue
		}
		switch kind {
		case dsnParamBool:
			if _, err := strconv.ParseBool(value); err != nil {
				return fmt.Errorf("invalid bool value: %s", value)
			}
		case dsnParamInt:
			if _, err := strconv.Atoi(value); err != nil {
				return fmt.Errorf("invalid int value: %s", value)
			}
		case dsnParamDuration:
			if _, err := time.ParseDuration(value); err != nil {
				return fmt.Errorf("invalid duration value: %s", value)
			}
		case dsnParamLoc:
			decoded, err := url.QueryUnescape(value)
			if err != nil {
				return fmt.Errorf("invalid loc value: %s", value)
			}
			if _, err := time.LoadLocation(decoded); err != nil {
				return fmt.Errorf("invalid loc value: %s", value)
			}
		case dsnParamToken:
			// 驱动对 token 取原始值，不做 QueryUnescape，因此这里也不解码，避免
			// 含 %xx 的 token 被误判为非法转义。
		}
	}
	// taosRestful 允许 interpolateParams=false：驱动遇到带参数查询时会返回 driver.ErrSkip
	// 并交由 database/sql Prepare 降级，而 taosRestful 未实现服务端 Prepare，因此直接使用
	// DataBase 带参数查询会失败；本封装始终先用 BindParams 内联参数再以无参 SQL 发送，
	// 不会触发该限制。
	return nil
}

// belongsToOtherDriver 判断参数是否被其他内置驱动显式支持。
func belongsToOtherDriver(driverName, key string) bool {
	for name, params := range driverDSNParams {
		if name == driverName {
			continue
		}
		if _, ok := params[key]; ok {
			return true
		}
	}
	return false
}

// injectTaosWSDSNTimeouts 在 taosWS DSN 中注入驱动级 readTimeout/writeTimeout。
//
// driver-go v3.5.6 taosWS 的 DSN 参数接受 Go duration 字符串（time.ParseDuration，如 "5s"）。
// driver-go 仅提供全局 readTimeout/writeTimeout，无法分别约束连接认证与查询阶段：
// 优先采用 QueryTimeoutS 同时作为 readTimeout 与 writeTimeout；QueryTimeoutS 为 0 时
// 均回退为 ConnectTimeoutS（默认 5 秒），避免连接探测或查询读写无限等待。若 DSN 已显式
// 配置对应参数则保留用户值，不覆盖。WebSocket 握手/认证阶段仍可能受驱动固定超时影响。
func injectTaosWSDSNTimeouts(dsn string, connectTimeout, queryTimeout time.Duration) string {
	if connectTimeout <= 0 {
		connectTimeout = defaultConnectTimeout
	}
	slash := strings.LastIndexByte(dsn, '/')
	if slash < 0 {
		return dsn
	}
	base := dsn[:slash+1]
	rest := dsn[slash+1:]
	query := ""
	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		base += rest[:idx]
		query = rest[idx+1:]
	} else {
		base += rest
	}
	var params []string
	if query != "" {
		params = strings.Split(query, "&")
	}
	hasRead, hasWrite := false, false
	for _, item := range params {
		// 与驱动 parseDSNParams 对齐：无 "=" 的参数项（如 ?readTimeout）会被驱动
		// 忽略，不能视为已显式配置，否则会阻止注入有效超时。
		idx := strings.IndexByte(item, '=')
		if idx < 0 {
			continue
		}
		switch item[:idx] {
		case "readTimeout":
			hasRead = true
		case "writeTimeout":
			hasWrite = true
		}
	}
	effectiveTimeout := connectTimeout
	if queryTimeout > 0 {
		effectiveTimeout = queryTimeout
	}
	if !hasRead {
		params = append(params, "readTimeout="+effectiveTimeout.String())
	}
	if !hasWrite {
		params = append(params, "writeTimeout="+effectiveTimeout.String())
	}
	return base + "?" + strings.Join(params, "&")
}
