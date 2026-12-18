/**
 * [INPUT]: 依赖 context、encoding/json、fmt、io、net、net/http、net/url、os/exec、runtime、strings、sync、time
 * [OUTPUT]: 对外提供 Token / AuthorizationRequest / TokenExchangeRequest / CallbackServer 类型、BuildAuthorizationURL / ExchangeAuthorizationCode / StartCallbackServer / OpenBrowser 函数
 * [POS]: 设备与授权码登录共用令牌解析、等待错误和浏览器打开逻辑，授权码保留本机 HTTP 回调
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Token 是换取成功后的访问令牌。makecli 仅持久化 AccessToken，
// 其余字段用于成功提示（如 Expiry）。
type Token struct {
	AccessToken  string
	TokenType    string
	Scope        string
	RefreshToken string
	Expiry       time.Time
}

// AuthorizationRequest 是构建授权 URL 所需的参数集。
type AuthorizationRequest struct {
	AuthorizationEndpoint string
	BusinessType          string
	ClientID              string
	RedirectURL           string
	Resource              string
	Scopes                []string
	State                 string
	CodeChallenge         string
}

// TokenExchangeRequest 是 authorization_code 换 token 的参数集。
type TokenExchangeRequest struct {
	TokenEndpoint string
	ClientID      string
	Code          string
	CodeVerifier  string
	RedirectURL   string
	Resource      string
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	RefreshToken string `json:"refresh_token"`
}

// BuildAuthorizationURL 把 AuthorizationRequest 拼成授权端点的完整 URL。
// Resource 为空时不带 resource 参数。
func BuildAuthorizationURL(request AuthorizationRequest) (string, error) {
	parsed, err := url.Parse(request.AuthorizationEndpoint)
	if err != nil {
		return "", fmt.Errorf("parse authorization endpoint: %w", err)
	}

	query := parsed.Query()
	query.Set("business_type", request.BusinessType)
	query.Set("client_id", request.ClientID)
	query.Set("code_challenge", request.CodeChallenge)
	query.Set("code_challenge_method", "S256")
	query.Set("redirect_uri", request.RedirectURL)
	if request.Resource != "" {
		query.Set("resource", request.Resource)
	}
	query.Set("response_type", "code")
	query.Set("scope", strings.Join(request.Scopes, " "))
	query.Set("state", request.State)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// ExchangeAuthorizationCode 用授权码换 token。
func ExchangeAuthorizationCode(ctx context.Context, client *http.Client, request TokenExchangeRequest) (*Token, error) {
	form := url.Values{}
	form.Set("client_id", request.ClientID)
	form.Set("code", request.Code)
	form.Set("code_verifier", request.CodeVerifier)
	form.Set("grant_type", "authorization_code")
	form.Set("redirect_uri", request.RedirectURL)
	if request.Resource != "" {
		form.Set("resource", request.Resource)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, request.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build token request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := doOAuthRequest(client, httpRequest)
	if err != nil {
		return nil, fmt.Errorf("perform token request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("token request failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	return decodeToken(resp.Body)
}

func decodeToken(body io.Reader) (*Token, error) {
	var payload tokenResponse
	if err := json.NewDecoder(body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode token response: %w", err)
	}
	if payload.AccessToken == "" {
		return nil, fmt.Errorf("token response missing access_token")
	}

	token := &Token{
		AccessToken:  payload.AccessToken,
		TokenType:    payload.TokenType,
		Scope:        payload.Scope,
		RefreshToken: payload.RefreshToken,
	}
	if payload.ExpiresIn > 0 {
		token.Expiry = time.Now().Add(time.Duration(payload.ExpiresIn) * time.Second)
	}
	return token, nil
}

// ---------------------------------- 回调服务器 ----------------------------------

// CallbackServer 是登陆时临时起的本地 HTTP 服务，接收授权码回调。
// 绑定 127.0.0.1:0（OS 分配空闲端口），消除固定端口被占的特殊情况。
type CallbackServer struct {
	listener net.Listener
	server   *http.Server
	results  chan callbackResult
	once     sync.Once
}

type callbackResult struct {
	code  string
	state string
	err   string
}

// callbackSuccessHTML 是回调成功后浏览器展示的极简页面，不泄露任何 URL / 调试信息。
const callbackSuccessHTML = `<!doctype html><html lang="zh"><head><meta charset="utf-8"><title>makecli</title></head>` +
	`<body style="font-family:-apple-system,system-ui,sans-serif;text-align:center;padding-top:15vh;color:#1a1a1a">` +
	`<h2 style="margin:0 0 .4em">✓ 登录成功</h2>` +
	`<p style="color:#666">已获取访问令牌，可关闭本页返回终端。</p></body></html>`

// StartCallbackServer 在 127.0.0.1 上绑定一个空闲端口并开始监听 /callback，
// 返回服务器句柄与实际 redirectURL（含动态端口）。
func StartCallbackServer() (*CallbackServer, string, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", fmt.Errorf("listen on loopback: %w", err)
	}
	addr, ok := listener.Addr().(*net.TCPAddr)
	if !ok {
		_ = listener.Close()
		return nil, "", fmt.Errorf("unexpected listener address type %T", listener.Addr())
	}
	redirectURL := fmt.Sprintf("http://127.0.0.1:%d/callback", addr.Port)

	callback := &CallbackServer{
		listener: listener,
		results:  make(chan callbackResult, 1),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		code, state, authErr := query.Get("code"), query.Get("state"), query.Get("error")

		// 只认携带授权结果（code 或 error）的真实回调；浏览器预取、首次授权的中转跳转等
		// 杂散空 /callback 请求一律忽略——否则空请求会抢先占满 cap-1 channel，
		// 让 Wait 读到空 state → "state mismatch"。
		if code == "" && authErr == "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		select {
		case callback.results <- callbackResult{code: code, state: state, err: authErr}:
		default: // 首个真实回调已入队，后续重复请求直接忽略
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, callbackSuccessHTML)
	})

	callback.server = &http.Server{Handler: mux}
	go func() { _ = callback.server.Serve(listener) }()

	return callback, redirectURL, nil
}

// 终端只显示实际停止原因，调用方仍可通过 errors.Is 判断原始上下文错误。
type authorizationWaitError struct {
	message string
	cause   error
}

func (e *authorizationWaitError) Error() string { return e.message }
func (e *authorizationWaitError) Unwrap() error { return e.cause }

// Wait 阻塞直到收到回调、ctx 超时或取消；校验 state 后返回授权码。
func (s *CallbackServer) Wait(ctx context.Context, expectedState string) (string, error) {
	defer s.Close()

	select {
	case <-ctx.Done():
		if ctx.Err() == context.Canceled {
			return "", &authorizationWaitError{"authorization canceled", context.Canceled}
		}
		return "", &authorizationWaitError{"authorization timed out", context.DeadlineExceeded}
	case result := <-s.results:
		if result.err != "" {
			return "", fmt.Errorf("authorization failed: %s", result.err)
		}
		if result.state != expectedState {
			return "", fmt.Errorf("authorization state mismatch")
		}
		if result.code == "" {
			return "", fmt.Errorf("authorization callback missing code")
		}
		return result.code, nil
	}
}

// Close 幂等关闭回调服务器。
func (s *CallbackServer) Close() {
	s.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.server.Shutdown(ctx)
	})
}

// ---------------------------------- 浏览器 ----------------------------------

// OpenBrowser 用平台默认方式打开 URL。
func OpenBrowser(authURL string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", authURL)
	case "linux":
		cmd = exec.Command("xdg-open", authURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", authURL)
	default:
		return fmt.Errorf("unsupported platform for browser auto-open")
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
