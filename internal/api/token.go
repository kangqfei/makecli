// [INPUT]: 待校验的访问令牌（JWT 或不透明 token）与当前参考时间。
// [OUTPUT]: 对外提供 ParseJWTTimeClaims（免验签提取 iat/exp）与 CheckTokenExpired（本地 exp fail-closed 判定，返回包装 ErrAuthFailed 的错误）。
// [POS]: internal/api 令牌本地有效期判定的单一真相源，供 cmd/configure_verify、cmd/client（resolveProfile）、cmd/doctor 与传输层 doHTTP/requestContext 共用，消除「校验已过期但业务命令仍外发」的分裂。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// tokenNow 是包内时钟接缝，仅在单元测试中替换，生产默认 time.Now。
var tokenNow = time.Now

// ParseJWTTimeClaims 免验签提取 JWT payload 中的 iat/exp——过期判定不依赖签名真伪：
// exp 已过则无论签名是否有效或服务端是否滑动续期，本地均按过期处理（fail-closed）；
// 缺失的 claim 返回零值 time.Time，由调用方按「无法本地判定，交由服务端验证」处理。
func ParseJWTTimeClaims(token string) (issuedAt, expiresAt time.Time, err error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, time.Time{}, fmt.Errorf("not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	var claims struct {
		Iat *float64 `json:"iat"`
		Exp *float64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return time.Time{}, time.Time{}, err
	}
	if claims.Iat != nil {
		issuedAt = parseJWTNumericDate(*claims.Iat)
	}
	if claims.Exp != nil {
		expiresAt = parseJWTNumericDate(*claims.Exp)
	}
	return issuedAt, expiresAt, nil
}

func parseJWTNumericDate(v float64) time.Time {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || v >= 1e15 {
		return time.Time{}
	}
	sec, frac := math.Modf(v)
	return time.Unix(int64(sec), int64(math.Round(frac*1e9)))
}

// CheckTokenExpired 对携带 exp claim 的 JWT 执行本地 fail-closed 过期判定（RFC 7519：now >= exp 即过期）。
// 非 JWT（如测试桩或不透明令牌）及无 exp 的令牌（如永不过期 PAT）不下本地结论，返回 nil 交由服务端裁决。
func CheckTokenExpired(token string, now time.Time) error {
	_, expiresAt, err := ParseJWTTimeClaims(token)
	if err != nil || expiresAt.IsZero() {
		return nil
	}
	if !now.Before(expiresAt) {
		return fmt.Errorf("%w: token expired at %s", ErrAuthFailed, expiresAt.Format(time.RFC3339))
	}
	return nil
}
