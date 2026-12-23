// [INPUT]: 待校验的访问令牌（JWT 或不透明 token）与当前参考时间。
// [OUTPUT]: 对外提供 JWTTimeClaims、InspectJWTTimeClaims、ParseJWTTimeClaims（免验签独立提取精确键名 iat/exp）与 CheckTokenExpired（本地 exp fail-closed 判定，返回包装 ErrAuthFailed 的错误）。
// [POS]: internal/api 令牌本地有效期判定的单一真相源，供 cmd/configure_verify、cmd/client（resolveProfile）、cmd/doctor、Git HTTP 传输与 API 传输层 doHTTP/requestContext 共用，消除「校验已过期但业务命令仍外发」的分裂。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// tokenNow 是包内默认时钟接缝，仅在未通过 WithClock 注入实例级时钟时兜底使用，生产默认 time.Now。
var tokenNow = time.Now

const (
	// RFC 3339 合法 4 位年份区间：0001-01-01T00:00:00Z .. 9999-12-31T23:59:59Z。
	// 超出此区间的极大/极小数值视为畸形 exp（fail-closed），避免静默吞掉溢出值。
	minJWTUnixSec       = -62135596800
	maxJWTUnixSec       = 253402300799
	maxJWTNumberLiteral = 64
	maxJWTExponentAbs   = 20
)

var (
	minJWTUnixRat = big.NewRat(minJWTUnixSec, 1)
	maxJWTUnixRat = big.NewRat(maxJWTUnixSec, 1)
	nanoScaleRat  = big.NewRat(1_000_000_000, 1)
	nanoScaleInt  = big.NewInt(1_000_000_000)
	bigOne        = big.NewInt(1)
	bigTwo        = big.NewInt(2)
)

// JWTTimeClaims 显式区分 JWT payload 中时间声明的三种状态：缺失、有效数值与畸形。
// iat 仅用于展示（缺失或畸形静默忽略，绝不影响 exp）；
// exp 用于 fail-closed 本地判定：缺失（如永不过期 PAT）交由服务端，显式 exp<=0 视为已过期，显式畸形 exp 直接拦截。
type JWTTimeClaims struct {
	IssuedAt     time.Time
	HasIssuedAt  bool
	ExpiresAt    time.Time
	HasExp       bool
	ExpMalformed bool
}

// InspectJWTTimeClaims 免验签检查 token 是否为三段 JWT 并独立提取精确小写键名 "iat" / "exp"。
// 返回 ok=false 表示非 JWT（如不透明令牌或测试桩），交由调用方按非 JWT 策略处理；
// 允许剥离外层空白与 base64url 尾部 '=' 填充，避免带空白或填充的过期 JWT 绕过本地 exp 检查。
func InspectJWTTimeClaims(token string) (claims JWTTimeClaims, ok bool) {
	trimmed := strings.TrimSpace(token)
	parts := strings.Split(trimmed, ".")
	if len(parts) != 3 {
		return JWTTimeClaims{}, false
	}
	headerBytes, err := decodeJWTSegment(parts[0])
	if err != nil {
		return JWTTimeClaims{}, false
	}
	payloadBytes, err := decodeJWTSegment(parts[1])
	if err != nil {
		return JWTTimeClaims{}, false
	}
	if _, err := decodeJWTSegment(parts[2]); err != nil {
		return JWTTimeClaims{}, false
	}
	if !isJSONObject(headerBytes) {
		return JWTTimeClaims{}, false
	}
	parsed, isObj := parseJWTTimeClaimsObject(payloadBytes)
	if !isObj {
		return JWTTimeClaims{}, false
	}
	return parsed, true
}

func decodeJWTSegment(seg string) ([]byte, error) {
	if seg == "" || strings.ContainsAny(seg, " \t\r\n") {
		return nil, fmt.Errorf("invalid base64url segment")
	}
	if decoded, err := base64.RawURLEncoding.DecodeString(seg); err == nil {
		return decoded, nil
	}
	if strings.Contains(seg, "=") {
		return base64.URLEncoding.DecodeString(seg)
	}
	return nil, fmt.Errorf("invalid base64url segment")
}

func isJSONObject(raw []byte) bool {
	var obj map[string]json.RawMessage
	return json.Unmarshal(raw, &obj) == nil && obj != nil
}

// parseJWTTimeClaimsObject 逐键扫描顶层 JSON 对象，精确区分大小写键名 "iat" / "exp"：
// - "iat" 异常或缺失仅跳过，绝不干扰 "exp" 解析；
// - "exp" 重复出现或值非合法有限数值时显式标记 ExpMalformed=true（fail-closed）；
// - 非对象或畸形 JSON 返回 ok=false。
func parseJWTTimeClaimsObject(payload []byte) (JWTTimeClaims, bool) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	tok, err := dec.Token()
	if err != nil {
		return JWTTimeClaims{}, false
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim || delim != '{' {
		return JWTTimeClaims{}, false
	}

	var claims JWTTimeClaims
	expSeen := 0
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return JWTTimeClaims{}, false
		}
		key, isStr := keyTok.(string)
		if !isStr {
			return JWTTimeClaims{}, false
		}
		var rawVal json.RawMessage
		if err := dec.Decode(&rawVal); err != nil {
			return JWTTimeClaims{}, false
		}
		switch key {
		case "iat":
			if t, valid := parseJWTNumericDate(rawVal); valid && t.Unix() > 0 {
				claims.IssuedAt = t
				claims.HasIssuedAt = true
			}
		case "exp":
			expSeen++
			claims.HasExp = true
			if expSeen > 1 {
				claims.ExpMalformed = true
				claims.ExpiresAt = time.Time{}
				continue
			}
			if t, valid := parseJWTNumericDate(rawVal); valid {
				claims.ExpiresAt = t
			} else {
				claims.ExpMalformed = true
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return JWTTimeClaims{}, false
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return JWTTimeClaims{}, false
	}
	if extra, err := dec.Token(); err != io.EOF || extra != nil {
		return JWTTimeClaims{}, false
	}
	return claims, true
}

func parseJWTNumericDate(raw json.RawMessage) (time.Time, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > maxJWTNumberLiteral {
		return time.Time{}, false
	}
	first := trimmed[0]
	if first != '-' && (first < '0' || first > '9') {
		return time.Time{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return time.Time{}, false
	}
	num, ok := tok.(json.Number)
	if !ok {
		return time.Time{}, false
	}
	if extra, err := dec.Token(); err != io.EOF || extra != nil {
		return time.Time{}, false
	}
	numStr := string(num)
	if sec, err := strconv.ParseInt(numStr, 10, 64); err == nil {
		if sec < minJWTUnixSec || sec > maxJWTUnixSec {
			return time.Time{}, false
		}
		return time.Unix(sec, 0), true
	}
	// 先限制科学计数法指数范围，防止超大指数导致 big.Rat 内存膨胀。
	if idx := strings.IndexAny(numStr, "eE"); idx >= 0 {
		expVal, err := strconv.Atoi(numStr[idx+1:])
		if err != nil || expVal > maxJWTExponentAbs || expVal < -maxJWTExponentAbs {
			return time.Time{}, false
		}
	}
	r, ok := new(big.Rat).SetString(numStr)
	if !ok || r.Cmp(minJWTUnixRat) < 0 || r.Cmp(maxJWTUnixRat) > 0 {
		return time.Time{}, false
	}
	// 用精确有理数换算到纳秒，消除 float64 对 .2 等十进制小数的纳秒级舍入偏差。
	nsRat := new(big.Rat).Mul(r, nanoScaleRat)
	numInt := nsRat.Num()
	denInt := nsRat.Denom()
	totalNs, rem := new(big.Int).QuoRem(numInt, denInt, new(big.Int))
	if rem.Sign() != 0 {
		twiceRem := new(big.Int).Mul(new(big.Int).Abs(rem), bigTwo)
		if twiceRem.Cmp(denInt) >= 0 {
			if numInt.Sign() >= 0 {
				totalNs.Add(totalNs, bigOne)
			} else {
				totalNs.Sub(totalNs, bigOne)
			}
		}
	}
	secInt, nsecInt := new(big.Int).QuoRem(totalNs, nanoScaleInt, new(big.Int))
	return time.Unix(secInt.Int64(), nsecInt.Int64()), true
}

// ParseJWTTimeClaims 免验签提取 JWT payload 中的 iat/exp（独立解析，畸形 iat 不影响 exp）：
// 缺失的 claim 返回零值 time.Time；显式 exp 畸形或非 JWT 返回错误。
func ParseJWTTimeClaims(token string) (issuedAt, expiresAt time.Time, err error) {
	claims, ok := InspectJWTTimeClaims(token)
	if !ok {
		return time.Time{}, time.Time{}, fmt.Errorf("not a JWT")
	}
	if claims.HasIssuedAt {
		issuedAt = claims.IssuedAt
	}
	if claims.HasExp {
		if claims.ExpMalformed {
			return issuedAt, time.Time{}, fmt.Errorf("invalid exp claim in JWT")
		}
		expiresAt = claims.ExpiresAt
	}
	return issuedAt, expiresAt, nil
}

// CheckTokenExpired 对携带 exp claim 的 JWT 执行本地 fail-closed 过期判定（RFC 7519：now >= exp 即过期）：
//   - 非 JWT（如测试桩或不透明令牌）及缺失 exp 的令牌（如永不过期 PAT）不下本地结论，返回 nil 交由服务端裁决；
//   - 显式携带但畸形的 exp（非数值、null、溢出或重复键）按 fail-closed 拦截并返回 ErrAuthFailed；
//   - 显式数值 exp（含 exp=0 与负数）满足 now >= exp 时直接拦截并返回 ErrAuthFailed。
func CheckTokenExpired(token string, now time.Time) error {
	claims, ok := InspectJWTTimeClaims(token)
	if !ok || !claims.HasExp {
		return nil
	}
	if claims.ExpMalformed {
		return fmt.Errorf("%w: invalid exp claim in JWT", ErrAuthFailed)
	}
	if !now.Before(claims.ExpiresAt) {
		return fmt.Errorf("%w: token expired at %s", ErrAuthFailed, claims.ExpiresAt.Format(time.RFC3339))
	}
	return nil
}
