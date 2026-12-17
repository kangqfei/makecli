/**
 * [INPUT]: context、HTTP 表单、设备客户端配置和授权服务器元数据
 * [OUTPUT]: StartDeviceAuthorization 发起设备授权，PollToken 在请求超时时退避，区分取消、命令超时和会话过期
 * [POS]: internal/oauth 的设备授权协议，复用 flow.go 的令牌解析和等待错误，交互与持久化由 cmd 处理
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const deviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"

var errDeviceExpired = errors.New("device authorization expired")

type DeviceRequest struct {
	ClientID string
	Scope    string
	Resource string
}

type DeviceAuthorization struct {
	DeviceCode              string    `json:"device_code"`
	VerificationURIComplete string    `json:"verification_uri_complete"`
	Interval                int32     `json:"interval"`
	ExpiresAt               time.Time `json:"-"`
}

// StartDeviceAuthorization 只接受服务端生成的完整 HTTPS 链接。
func StartDeviceAuthorization(ctx context.Context, client *http.Client, endpoint string, request DeviceRequest) (*DeviceAuthorization, error) {
	form := url.Values{"client_id": {request.ClientID}, "scope": {request.Scope}, "resource": {request.Resource}}
	resp, err := postDeviceForm(ctx, client, endpoint, form)
	if err != nil {
		return nil, fmt.Errorf("start device authorization: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var result struct {
		DeviceAuthorization
		ExpiresIn int32 `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode device authorization: %w", err)
	}
	if err := validateEndpoint("device verification_uri_complete", result.VerificationURIComplete); err != nil {
		return nil, err
	}
	if result.DeviceCode == "" || result.ExpiresIn <= 0 || result.Interval < 0 || result.Interval > result.ExpiresIn {
		return nil, errors.New("invalid device_code, expires_in or interval")
	}
	result.ExpiresAt = time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	return &result.DeviceAuthorization, nil
}

// PollToken 同时受命令超时和服务端会话有效期约束。
func (d *DeviceAuthorization) PollToken(ctx context.Context, client *http.Client, endpoint, clientID string) (*Token, error) {
	return d.poll(ctx, client, endpoint, clientID, waitDevicePoll)
}

func waitDevicePoll(ctx context.Context, interval time.Duration) error {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (d *DeviceAuthorization) poll(ctx context.Context, client *http.Client, endpoint, clientID string, wait func(context.Context, time.Duration) error) (*Token, error) {
	ctx, cancel := context.WithDeadlineCause(ctx, d.ExpiresAt, errDeviceExpired)
	defer cancel()
	form := url.Values{"client_id": {clientID}, "device_code": {d.DeviceCode}, "grant_type": {deviceGrantType}}
	interval := time.Duration(d.Interval) * time.Second
	if interval == 0 {
		// 授权服务默认对单个 device_code 限制每分钟 10 次。
		interval = 6 * time.Second
	}
	for {
		if err := wait(ctx, interval); err != nil {
			return nil, devicePollFailure(ctx, err)
		}
		token, err := requestDeviceToken(ctx, client, endpoint, form)
		if err == nil {
			return token, nil
		}
		if ctx.Err() != nil {
			return nil, devicePollFailure(ctx, err)
		}
		// 仅单次请求超时可重试，后续等待仍由命令和设备会话的截止时间约束。
		if isRequestTimeout(err) {
			interval *= 2
			continue
		}
		var grantErr *deviceGrantError
		if !errors.As(err, &grantErr) {
			return nil, err
		}
		switch grantErr.code {
		case "authorization_pending":
			continue
		case "slow_down":
			interval = max(interval+5*time.Second, grantErr.retryAfter)
		default:
			return nil, err
		}
	}
}

func devicePollFailure(ctx context.Context, err error) error {
	switch ctx.Err() {
	case context.Canceled:
		return &authorizationWaitError{"device authorization canceled", context.Canceled}
	case context.DeadlineExceeded:
		if errors.Is(context.Cause(ctx), errDeviceExpired) {
			return &authorizationWaitError{errDeviceExpired.Error(), context.DeadlineExceeded}
		}
		return &authorizationWaitError{"device authorization timed out", context.DeadlineExceeded}
	default:
		return err
	}
}

func requestDeviceToken(ctx context.Context, client *http.Client, endpoint string, form url.Values) (*Token, error) {
	resp, err := postDeviceForm(ctx, client, endpoint, form)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	return decodeToken(resp.Body)
}

func isRequestTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type deviceGrantError struct {
	code       string
	retryAfter time.Duration
}

func (e *deviceGrantError) Error() string { return "device authorization failed: " + e.code }

// 成功时调用方关闭响应体。错误时只透传已知协议错误码，避免响应正文泄露凭证。
func postDeviceForm(ctx context.Context, client *http.Client, endpoint string, form url.Values) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build device request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := doOAuthRequest(client, req)
	if err != nil {
		return nil, fmt.Errorf("device request: %w", err)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Code string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); isRequestTimeout(err) {
		return nil, err
	} else if err == nil {
		switch body.Code {
		case "authorization_pending", "slow_down", "access_denied", "expired_token",
			"invalid_grant", "invalid_client", "invalid_scope", "invalid_target",
			"invalid_request", "server_error", "temporarily_unavailable":
			seconds, _ := strconv.ParseUint(resp.Header.Get("Retry-After"), 10, 32)
			return nil, &deviceGrantError{code: body.Code, retryAfter: time.Duration(seconds) * time.Second}
		}
	}
	return nil, fmt.Errorf("device request failed with HTTP %d", resp.StatusCode)
}
