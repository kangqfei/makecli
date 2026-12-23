// [INPUT]: 出站请求、配置基址、访问令牌本地有效期、可选 savedCredOrigin 可信源约束与 Git 克隆地址。
// [OUTPUT]: 在不修改共享 httpClient 的前提下，拒绝本地已过期 JWT、非本机明文 http://、非法协议、userinfo、基址查询/片段、非法/跨源凭据覆写与所有自动重定向；对外提供 ValidateServerURL / ValidateGitCloneURL。
// [POS]: internal/api 传输层统一安全守卫，所有出站请求经 doHTTP 发送前强制执行。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	transportEmbeddedURLRe = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	transportOpaqueCredRe  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*:[^\s"'<>/@]+@[^\s"'<>]+`)
)

func (c *Client) doHTTP(req *http.Request) (*http.Response, error) {
	if err := CheckTokenExpired(c.token, c.nowTime()); err != nil {
		return nil, &PreSendError{Err: err}
	}
	if err := c.validateRequestURL(req.URL); err != nil {
		return nil, err
	}
	hc := *c.httpClient
	existing := hc.CheckRedirect
	hc.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if existing != nil {
			if err := existing(next, via); err != nil {
				return err
			}
		}
		return refuseRedirect(next, via)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, SanitizeTransportError(err)
	}
	return resp, nil
}

func refuseRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	origOrigin, origErr := canonicalURLOrigin(via[0].URL)
	nextOrigin, nextErr := canonicalURLOrigin(req.URL)
	if origErr != nil || nextErr != nil || origOrigin != nextOrigin {
		return fmt.Errorf("refusing cross-origin redirect from %s to %s", sanitizeURL(via[0].URL), sanitizeURL(req.URL))
	}
	return fmt.Errorf("refusing HTTP redirect from %s to %s", sanitizeURL(via[0].URL), sanitizeURL(req.URL))
}

func (c *Client) validateRequestURL(u *url.URL) error {
	if err := ValidateServerURL(c.baseURL); err != nil {
		return fmt.Errorf("invalid server base URL: %w", err)
	}
	if err := validateTransportURL(u); err != nil {
		return err
	}
	if c.savedCredOriginErr != nil {
		return fmt.Errorf("refusing to send saved credentials: %w", c.savedCredOriginErr)
	}
	if c.savedCredOrigin != "" {
		gotOrigin, err := canonicalURLOrigin(u)
		if err != nil {
			return fmt.Errorf("refusing to send saved credentials: %w", err)
		}
		if gotOrigin != c.savedCredOrigin {
			return fmt.Errorf("refusing to send saved credentials to overridden server %q (expected %q); pass --access-token / $MAKE_ACCESS_TOKEN explicitly or configure the profile/context", gotOrigin, c.savedCredOrigin)
		}
	}
	return nil
}

// ValidateServerURL 校验配置的 Make 服务基址：仅允许 https://（或本机回环 http://），禁止 userinfo、query 与 fragment。
func ValidateServerURL(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("empty server URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("malformed server URL")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("server URL must not include query or fragment")
	}
	return validateTransportURL(u)
}

// ValidateGitCloneURL 在携带用户 Token 进行 Git 传输前校验 cloneURL：
// 要求合法协议（非回环必须 https://）、禁止 userinfo/query/fragment，且指定 repoServerURL 时 origin 必须严格一致。
func ValidateGitCloneURL(cloneURL, repoServerURL string) error {
	trimmed := strings.TrimSpace(cloneURL)
	if trimmed == "" {
		return fmt.Errorf("empty git clone URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return fmt.Errorf("malformed git clone URL")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("git clone URL must not include query or fragment")
	}
	if err := validateTransportURL(u); err != nil {
		return fmt.Errorf("unsafe git clone URL: %w", err)
	}
	if repoServerURL != "" {
		wantOrigin, err := canonicalOrigin(repoServerURL)
		if err != nil {
			return fmt.Errorf("invalid trusted repository server URL: %w", err)
		}
		gotOrigin, err := canonicalURLOrigin(u)
		if err != nil {
			return fmt.Errorf("unsafe git clone URL: %w", err)
		}
		if gotOrigin != wantOrigin {
			return fmt.Errorf("refusing git transport to untrusted host %q (expected %q)", gotOrigin, wantOrigin)
		}
	}
	return nil
}

func validateTransportURL(u *url.URL) error {
	if u == nil || u.Scheme == "" {
		return fmt.Errorf("invalid request URL")
	}
	if u.User != nil {
		return fmt.Errorf("refusing request URL with embedded userinfo")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("unsupported server URL scheme %q; use https://", u.Scheme)
	}
	if _, err := canonicalURLOrigin(u); err != nil {
		return err
	}
	if scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return fmt.Errorf("refusing to send credentials over plaintext http:// to non-loopback host %q; use https://", u.Hostname())
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.Unmap().IsLoopback()
	}
	return false
}

func canonicalOrigin(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("empty server URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("malformed server URL")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("server URL must not include query or fragment")
	}
	return canonicalURLOrigin(u)
}

func canonicalURLOrigin(u *url.URL) (string, error) {
	if u == nil || u.Scheme == "" || u.Hostname() == "" {
		return "", fmt.Errorf("invalid request URL")
	}
	if u.User != nil {
		return "", fmt.Errorf("URL must not include userinfo")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", fmt.Errorf("unsupported server URL scheme %q; use https://", u.Scheme)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if addr, err := netip.ParseAddr(host); err == nil {
		host = addr.Unmap().String()
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("invalid port %q", port)
		}
		if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
			port = ""
		}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

// SanitizeURL 移除 URL 中的 userinfo 并脱敏敏感查询参数，供错误消息与调试输出复用。
func SanitizeURL(u *url.URL) string {
	return sanitizeURL(u)
}

// SanitizeURLString 解析并脱敏原始 URL 字符串；解析失败时返回 [REDACTED_URL]，避免泄露畸形凭据地址。
func SanitizeURLString(raw string) string {
	return sanitizeDebugURL(raw)
}

// SanitizeTransportError 清理 net/http 与 go-git 返回的 *url.Error 中携带的原始重定向或敏感目标 URL，
// 同时保持底层错误链与 errors.Is / errors.As 语义不变。
func SanitizeTransportError(err error) error {
	if err == nil {
		return nil
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		sanitized := *ue
		sanitized.URL = sanitizeDebugURL(ue.URL)
		if sanitized.Err != nil {
			sanitized.Err = sanitizeRedirectErrText(sanitized.Err)
		}
		return &sanitized
	}
	return sanitizeRedirectErrText(err)
}

func sanitizeRedirectErrText(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "failed to parse Location header") {
		return fmt.Errorf("refusing HTTP redirect with malformed Location header")
	}
	if strings.Contains(msg, "http redirect: redirects disabled to ") {
		prefix, rawURL, ok := strings.Cut(msg, "http redirect: redirects disabled to ")
		if ok {
			return fmt.Errorf("%shttp redirect: redirects disabled to %s", prefix, sanitizeDebugURL(strings.TrimSpace(rawURL)))
		}
	}
	scrubbed := msg
	if transportEmbeddedURLRe.MatchString(scrubbed) {
		scrubbed = transportEmbeddedURLRe.ReplaceAllStringFunc(scrubbed, func(raw string) string {
			trimmed := strings.TrimRight(raw, ".,;)]}")
			suffix := raw[len(trimmed):]
			return sanitizeDebugURL(trimmed) + suffix
		})
	}
	if transportOpaqueCredRe.MatchString(scrubbed) {
		scrubbed = transportOpaqueCredRe.ReplaceAllString(scrubbed, "[REDACTED_URL]")
	}
	if scrubbed != msg {
		return fmt.Errorf("%s", scrubbed)
	}
	return err
}

func sanitizeURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	// 非空 Opaque（如 https:demo:secret@host）、带 scheme 但无合法主机名（如 https://:443/... 或 file:///...）
	// 或无 scheme 却含 @（userinfo 片段）均统一返回占位符，避免回显畸形凭据地址。
	if cp.Opaque != "" {
		return "[REDACTED_URL]"
	}
	if cp.Scheme != "" && cp.Hostname() == "" {
		return "[REDACTED_URL]"
	}
	if cp.Scheme == "" && strings.Contains(cp.Path, "@") {
		return "[REDACTED_URL]"
	}
	cp.User = nil
	cp.Fragment = ""
	cp.RawFragment = ""
	if cp.RawQuery != "" {
		q, err := url.ParseQuery(cp.RawQuery)
		if err != nil {
			cp.RawQuery = "redacted=1"
		} else {
			changed := false
			for k := range q {
				if isSensitiveQueryParam(k) {
					q.Set(k, "[REDACTED]")
					changed = true
				}
			}
			if changed {
				cp.RawQuery = q.Encode()
			}
		}
	}
	return cp.String()
}

func sanitizeDebugURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[REDACTED_URL]"
	}
	return sanitizeURL(u)
}

func isSensitiveQueryParam(name string) bool {
	norm := strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(strings.TrimSpace(name)))
	switch norm {
	case "token", "accesstoken", "refreshtoken", "idtoken", "authtoken", "apitoken", "code", "state", "secret", "clientsecret", "appsecret", "password", "passwd", "apikey", "key", "auth", "authorization", "cookie", "signature", "sig":
		return true
	}
	return strings.Contains(norm, "token") || strings.Contains(norm, "secret") || strings.Contains(norm, "password") || strings.Contains(norm, "apikey")
}
