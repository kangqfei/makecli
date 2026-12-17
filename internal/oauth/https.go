/**
 * [INPUT]: OAuth 服务端 URL、HTTP 客户端和请求
 * [OUTPUT]: 校验 HTTPS 端点和每次重定向的目标
 * [POS]: 发现、设备授权、注册和令牌交换共用的出站约束，不处理本机浏览器回调
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package oauth

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

func validHTTPS(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

func validateEndpoint(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || !validHTTPS(u) {
		return fmt.Errorf("invalid %s: expected an HTTPS URL without userinfo", field)
	}
	return nil
}

func doOAuthRequest(client *http.Client, req *http.Request) (*http.Response, error) {
	if !validHTTPS(req.URL) {
		return nil, errors.New("OAuth request requires an HTTPS URL without userinfo")
	}
	if client == nil {
		client = http.DefaultClient
	}
	// 不修改调用方的客户端。每次跳转都先校验目标，再沿用调用方或 net/http 的默认策略。
	secured := *client
	secured.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !validHTTPS(next.URL) {
			return errors.New("OAuth redirect requires an HTTPS URL without userinfo")
		}
		if client.CheckRedirect != nil {
			return client.CheckRedirect(next, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	req.Header.Set("X-Make-Source", "cli")
	return secured.Do(req)
}
