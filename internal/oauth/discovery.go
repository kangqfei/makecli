/**
 * [INPUT]: 依赖 context、encoding/json、fmt、io、net/http、strings
 * [OUTPUT]: 对外提供 ServerMetadata 类型、Discover 函数
 * [POS]: 单跳发现设备授权、授权码和令牌端点，校验所选流程的 HTTPS 地址
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ServerMetadata 是 OAuth 授权服务器元数据中本流程关心的子集。
type ServerMetadata struct {
	Issuer                      string `json:"issuer"`
	AuthorizationEndpoint       string `json:"authorization_endpoint"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
	TokenEndpoint               string `json:"token_endpoint"`
	RegistrationEndpoint        string `json:"registration_endpoint"`
}

// Discover 拉取 authorization-server metadata URL，返回端点集合。
func Discover(ctx context.Context, client *http.Client, metadataURL string) (*ServerMetadata, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build discovery request: %w", err)
	}

	resp, err := doOAuthRequest(client, req)
	if err != nil {
		return nil, fmt.Errorf("perform discovery request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("discovery failed with status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	var meta ServerMetadata
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return nil, fmt.Errorf("decode discovery response: %w", err)
	}
	if err := meta.validateEndpoints(); err != nil {
		return nil, err
	}
	return &meta, nil
}

// 仅校验本次登录会使用的端点，避免未启用的授权方式影响登录。
func (meta ServerMetadata) validateEndpoints() error {
	if meta.TokenEndpoint == "" {
		return fmt.Errorf("discovery response missing token_endpoint")
	}
	if meta.AuthorizationEndpoint == "" && meta.DeviceAuthorizationEndpoint == "" {
		return fmt.Errorf("discovery response missing device_authorization_endpoint and authorization_endpoint")
	}
	if err := validateEndpoint("token_endpoint", meta.TokenEndpoint); err != nil {
		return err
	}
	if meta.DeviceAuthorizationEndpoint != "" {
		return validateEndpoint("device_authorization_endpoint", meta.DeviceAuthorizationEndpoint)
	}
	if err := validateEndpoint("authorization_endpoint", meta.AuthorizationEndpoint); err != nil {
		return err
	}
	if meta.RegistrationEndpoint != "" {
		return validateEndpoint("registration_endpoint", meta.RegistrationEndpoint)
	}
	return nil
}
