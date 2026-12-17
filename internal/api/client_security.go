// [INPUT]: 出站请求与可选 savedCredOrigin 可信源约束。
// [OUTPUT]: 在不修改共享 httpClient 的前提下，拒绝非本机明文 http://、非法协议、跨源凭据覆写与跨源重定向。
// [POS]: internal/api 传输层统一安全守卫，所有出站请求经 doHTTP 发送前强制执行。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

func (c *Client) doHTTP(req *http.Request) (*http.Response, error) {
	if err := c.validateRequestURL(req.URL); err != nil {
		return nil, err
	}
	hc := *c.httpClient
	if hc.CheckRedirect == nil {
		hc.CheckRedirect = checkSameOriginRedirect
	}
	return hc.Do(req)
}

func checkSameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	orig := via[0].URL
	if !strings.EqualFold(req.URL.Scheme, orig.Scheme) || !strings.EqualFold(req.URL.Host, orig.Host) {
		return fmt.Errorf("refusing cross-origin redirect from %s://%s to %s://%s", orig.Scheme, orig.Host, req.URL.Scheme, req.URL.Host)
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

func (c *Client) validateRequestURL(u *url.URL) error {
	if u == nil || u.Scheme == "" {
		return fmt.Errorf("invalid request URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return fmt.Errorf("unsupported server URL scheme %q; use https://", u.Scheme)
	}
	if u.Hostname() == "" {
		return fmt.Errorf("invalid request URL")
	}
	loopback := isLoopbackHost(u.Hostname())
	if scheme == "http" && !loopback {
		return fmt.Errorf("refusing to send credentials over plaintext http:// to non-loopback host %q; use https://", u.Hostname())
	}
	if c.savedCredOrigin != "" && !loopback {
		gotOrigin := canonicalURLOrigin(u)
		if gotOrigin != c.savedCredOrigin {
			return fmt.Errorf("refusing to send saved credentials to overridden server %q (expected %q); pass --access-token / $MAKE_ACCESS_TOKEN explicitly or configure the profile/context", gotOrigin, c.savedCredOrigin)
		}
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		return addr.IsLoopback()
	}
	return false
}

func canonicalOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return canonicalURLOrigin(u)
}

func canonicalURLOrigin(u *url.URL) string {
	if u == nil || u.Scheme == "" || u.Hostname() == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port
	}
	return scheme + "://" + host
}
