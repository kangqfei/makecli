/**
 * [INPUT]: 依赖 context、encoding/json、errors、fmt、net/http、strings、time，复用 client.go 与 secret.go 的 hideBody 隔离和 redactSecretError 错误脱敏
 * [OUTPUT]: 对外提供 VaultError / VaultScope / VaultCredentialInput / VaultCredentialMetadata / VaultListResult / VaultListRequest / VaultCreateRequest / VaultReplaceRequest / VaultLifecycle* 及 Client.ListVaultCredentials / GetVaultCredential / CreateVaultCredential / ReplaceVaultCredential / DeleteVaultCredential / ListMyVaultAuthorizations / RevokeMyVaultAuthorization
 * [POS]: internal/api 的 Agent 保险箱客户端（POST /secret/v1/vault），仅允许明确列出的元数据与写删轮换接口，严禁封装明文回看（RevealCredentialField）；所有请求隔离 ?appRole=、关闭 X-Dry-Run 并强制隐藏 debug 正文
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	vaultPath = "/secret/v1/vault"

	vaultTargetList         = "Vault.ListCredentials"
	vaultTargetGet          = "Vault.GetCredential"
	vaultTargetCreate       = "Vault.CreateCredential"
	vaultTargetReplace      = "Vault.ReplaceCredential"
	vaultTargetDelete       = "Vault.DeleteCredential"
	vaultTargetListMyAuth   = "Vault.ListMyAuthorizations"
	vaultTargetRevokeMyAuth = "Vault.RevokeMyAuthorization"
)

const (
	VaultCategoryShared   = "shared"
	VaultCategoryPersonal = "personal"

	VaultKindSecret          = "secret"
	VaultKindAccountPassword = "account_password"

	VaultScopeTypeAppShared    = "APP_SHARED"
	VaultScopeTypeTenantShared = "TENANT_SHARED"
	VaultScopeTypeUserPersonal = "USER_PERSONAL"

	VaultLifecycleManual         = "manual"
	VaultLifecycleConnectorBound = "connector_bound"
)

// VaultError 保留保险箱服务端返回的结构化业务码与操作名，便于 --output json 与脚本精确分类处理。
type VaultError struct {
	HTTPStatus int    `json:"httpStatus,omitempty"`
	Code       int    `json:"code,omitempty"`
	Target     string `json:"target,omitempty"`
	Message    string `json:"msg"`
	cause      error
}

func (e *VaultError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	if e.Code == 0 && e.HTTPStatus != 0 {
		return fmt.Sprintf("保险箱 API 错误 [HTTP %d]: %s", e.HTTPStatus, e.Message)
	}
	return fmt.Sprintf("保险箱 API 错误 [%d]: %s", e.Code, e.Message)
}

func (e *VaultError) Unwrap() error { return e.cause }

// DefiniteSubmitOutcome 标记保险箱服务端已返回明确业务错误码或确定 4xx HTTP 拒绝（排除网关 502/504），避免被安全输入层误判为结果未知。
func (e *VaultError) DefiniteSubmitOutcome() bool {
	if e == nil || isAmbiguousGatewayCode(e.Code) || isAmbiguousGatewayCode(e.HTTPStatus) {
		return false
	}
	return e.Code != 0 || (e.HTTPStatus >= 400 && e.HTTPStatus < 500)
}

// VaultScope 定位保险箱所属的物理应用环境（beta 的 appKey 以 _beta_ 结尾且 appId 为 Beta 实例 ID）。
type VaultScope struct {
	AppID   string `json:"appId"`
	AppKey  string `json:"appKey"`
	AppRole string `json:"appRole"`
}

// VaultCredentialInput 承载写入或轮换保险箱时的凭据本体，永不记录进日志或错误消息。
type VaultCredentialInput struct {
	Value    *string `json:"value,omitempty"`
	Username *string `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
}

// VaultCredentialMetadata 表示保险箱连接的脱敏元数据投影（不含明文密值）。
type VaultCredentialMetadata struct {
	ConnectionID  string    `json:"connectionId"`
	Category      string    `json:"category"`
	ScopeType     string    `json:"scopeType,omitempty"`
	AppFamilyID   string    `json:"appFamilyId,omitempty"`
	ProviderID    string    `json:"providerId,omitempty"`
	TargetKey     string    `json:"targetKey,omitempty"`
	Status        string    `json:"status,omitempty"`
	Lifecycle     string    `json:"lifecycle,omitempty"`
	DeliveryMode  string    `json:"deliveryMode,omitempty"`
	AllowedHosts  []string  `json:"allowedHosts,omitempty"`
	ReferenceName string    `json:"referenceName"`
	Target        string    `json:"target"`
	Kind          string    `json:"kind"`
	CreatedBy     string    `json:"createdBy"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	Version       int64     `json:"version"`
}

// VaultListResult 是游标分页的保险箱元数据列表响应。
type VaultListResult struct {
	Items     []VaultCredentialMetadata `json:"items"`
	NextAfter string                    `json:"nextAfter,omitempty"`
}

// VaultListRequest 列出物理应用下的保险箱连接元数据。
type VaultListRequest struct {
	VaultScope
	Category   string `json:"category"`
	ScopeType  string `json:"scopeType,omitempty"`
	ProviderID string `json:"providerId,omitempty"`
	Limit      *int   `json:"limit,omitempty"`
	After      string `json:"after,omitempty"`
}

// VaultCreateRequest 在保险箱创建一条新凭据。
type VaultCreateRequest struct {
	VaultScope
	Category      string                `json:"category"`
	ScopeType     string                `json:"scopeType,omitempty"`
	ProviderID    string                `json:"providerId,omitempty"`
	TargetKey     string                `json:"targetKey,omitempty"`
	ReferenceName string                `json:"referenceName"`
	Target        string                `json:"target"`
	Kind          string                `json:"kind"`
	Credential    *VaultCredentialInput `json:"credential"`
}

// VaultReplaceRequest 基于版本乐观锁轮换既有保险箱凭据密值。
type VaultReplaceRequest struct {
	VaultScope
	Category     string                `json:"category"`
	ConnectionID string                `json:"connectionId"`
	Version      int64                 `json:"version"`
	Credential   *VaultCredentialInput `json:"credential"`
}

// vaultClient 返回隔离 appRole query、关闭 X-Dry-Run 且强制隐藏 debug 正文的副本。
func (c *Client) vaultClient(appKey string) *Client {
	scoped := *c.secretClient()
	scoped.appRole = ""
	scoped.dryRun = false
	scoped.appKey = appKey
	return &scoped
}

type vaultEnvelope struct {
	httpStatus int
	Code       *int            `json:"code"`
	Message    string          `json:"msg"`
	Data       json.RawMessage `json:"data"`
}

func (e *vaultEnvelope) setHTTPStatus(code int) { e.httpStatus = code }

func vaultDo[T any](ctx context.Context, c *Client, appKey, target string, body any, requireData bool) (*T, error) {
	switch target {
	case vaultTargetList, vaultTargetGet, vaultTargetCreate, vaultTargetReplace, vaultTargetDelete, vaultTargetListMyAuth, vaultTargetRevokeMyAuth:
	default:
		return nil, errors.New("CLI 不支持该保险箱操作")
	}
	var envelope vaultEnvelope
	if err := c.vaultClient(appKey).requestContext(ctx, http.MethodPost, target, vaultPath, body, &envelope); err != nil {
		return nil, err
	}
	if envelope.Code == nil {
		if envelope.httpStatus >= 400 && envelope.httpStatus < 500 {
			msg := strings.TrimSpace(envelope.Message)
			if msg == "" {
				msg = http.StatusText(envelope.httpStatus)
			}
			var cause error
			switch envelope.httpStatus {
			case http.StatusUnauthorized:
				msg = sanitizeServerMessage(msg, [][2]string{{"Authorization", "Bearer " + c.token}})
				cause = authFailedErr(envelope.httpStatus, msg)
			case http.StatusNotFound:
				cause = fmt.Errorf("%w: %s", ErrNotFound, msg)
			}
			return nil, &VaultError{HTTPStatus: envelope.httpStatus, Target: target, Message: msg, cause: cause}
		}
		return nil, &AmbiguousResponseError{HTTPStatus: envelope.httpStatus, Err: fmt.Errorf("无效的保险箱响应: 缺少 code")}
	}
	code := *envelope.Code
	if isAmbiguousGatewayCode(envelope.httpStatus) || isAmbiguousGatewayCode(code) {
		return nil, &AmbiguousResponseError{HTTPStatus: envelope.httpStatus, Err: &VaultError{HTTPStatus: envelope.httpStatus, Code: code, Target: target, Message: envelope.Message}}
	}
	switch code {
	case 200:
	case 401:
		msg := sanitizeServerMessage(envelope.Message, [][2]string{{"Authorization", "Bearer " + c.token}})
		return nil, &VaultError{HTTPStatus: envelope.httpStatus, Code: code, Target: target, Message: msg, cause: authFailedErr(code, msg)}
	case 404:
		return nil, &VaultError{HTTPStatus: envelope.httpStatus, Code: code, Target: target, Message: envelope.Message, cause: fmt.Errorf("%w: %s", ErrNotFound, envelope.Message)}
	case 409:
		return nil, &VaultError{HTTPStatus: envelope.httpStatus, Code: code, Target: target, Message: envelope.Message, cause: writeStatusErr(code, envelope.Message, envelope.Data)}
	default:
		return nil, &VaultError{HTTPStatus: envelope.httpStatus, Code: code, Target: target, Message: envelope.Message}
	}
	trimmed := bytes.TrimSpace(envelope.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		if requireData {
			return nil, &AmbiguousResponseError{HTTPStatus: envelope.httpStatus, Err: fmt.Errorf("保险箱响应缺少 data")}
		}
		var out T
		return &out, nil
	}
	var out T
	if err := json.Unmarshal(trimmed, &out); err != nil {
		return nil, &AmbiguousResponseError{HTTPStatus: envelope.httpStatus, Err: fmt.Errorf("无效的保险箱响应: %w", err)}
	}
	return &out, nil
}

func redactSecretString(s string, values ...*string) string {
	out := s
	for _, value := range values {
		if value == nil || *value == "" {
			continue
		}
		encoded, _ := json.Marshal(*value)
		out = strings.ReplaceAll(out, string(encoded[1:len(encoded)-1]), "[REDACTED]")
		out = strings.ReplaceAll(out, *value, "[REDACTED]")
	}
	return out
}

func redactVaultCredError(err error, cred *VaultCredentialInput) error {
	if err == nil || cred == nil {
		return err
	}
	var ambig *AmbiguousResponseError
	isAmbig := errors.As(err, &ambig)
	var ve *VaultError
	if errors.As(err, &ve) {
		sanitized := *ve
		sanitized.Message = redactSecretString(ve.Message, cred.Value, cred.Username, cred.Password)
		if sanitized.cause != nil {
			sanitized.cause = redactSecretError(sanitized.cause, cred.Value)
			sanitized.cause = redactSecretError(sanitized.cause, cred.Username)
			sanitized.cause = redactSecretError(sanitized.cause, cred.Password)
		}
		if isAmbig {
			status := ambig.HTTPStatus
			if status == 0 {
				status = sanitized.HTTPStatus
			}
			return &AmbiguousResponseError{HTTPStatus: status, Err: &sanitized}
		}
		return &sanitized
	}
	err = redactSecretError(err, cred.Value)
	err = redactSecretError(err, cred.Username)
	err = redactSecretError(err, cred.Password)
	return err
}

type rawVaultListResult struct {
	Items     *[]VaultCredentialMetadata `json:"items"`
	NextAfter string                     `json:"nextAfter,omitempty"`
}

// ListVaultCredentials 查询应用保险箱中的凭据元数据列表。
func (c *Client) ListVaultCredentials(ctx context.Context, req VaultListRequest) (*VaultListResult, error) {
	res, err := vaultDo[rawVaultListResult](ctx, c, req.AppKey, vaultTargetList, req, true)
	if err != nil {
		return nil, err
	}
	if res.Items == nil {
		return nil, fmt.Errorf("保险箱列表响应缺少 items")
	}
	items := *res.Items
	if items == nil {
		items = []VaultCredentialMetadata{}
	}
	return &VaultListResult{Items: items, NextAfter: res.NextAfter}, nil
}

// GetVaultCredential 查询单条保险箱凭据的元数据（永不返回明文）。
func (c *Client) GetVaultCredential(ctx context.Context, scope VaultScope, category, connectionID string) (*VaultCredentialMetadata, error) {
	body := struct {
		VaultScope
		Category     string `json:"category"`
		ConnectionID string `json:"connectionId"`
	}{
		VaultScope:   scope,
		Category:     category,
		ConnectionID: connectionID,
	}
	res, err := vaultDo[VaultCredentialMetadata](ctx, c, scope.AppKey, vaultTargetGet, body, true)
	if err != nil {
		return nil, err
	}
	if res.ConnectionID == "" || res.ConnectionID != connectionID || res.Version < 1 {
		return nil, fmt.Errorf("保险箱响应 connectionId 不一致或缺少有效版本")
	}
	return res, nil
}

// CreateVaultCredential 在保险箱创建一条新凭据，返回脱敏元数据。
func (c *Client) CreateVaultCredential(ctx context.Context, req VaultCreateRequest) (*VaultCredentialMetadata, error) {
	res, err := vaultDo[VaultCredentialMetadata](ctx, c, req.AppKey, vaultTargetCreate, req, true)
	if err != nil {
		return nil, redactVaultCredError(err, req.Credential)
	}
	if res.ConnectionID == "" || res.Version < 1 {
		return nil, &AmbiguousResponseError{HTTPStatus: http.StatusOK, Err: fmt.Errorf("保险箱创建响应缺少 connectionId 或 version")}
	}
	return res, nil
}

// ReplaceVaultCredential 基于当前版本号乐观锁轮换保险箱凭据密值。
func (c *Client) ReplaceVaultCredential(ctx context.Context, req VaultReplaceRequest) (*VaultCredentialMetadata, error) {
	res, err := vaultDo[VaultCredentialMetadata](ctx, c, req.AppKey, vaultTargetReplace, req, true)
	if err != nil {
		return nil, redactVaultCredError(err, req.Credential)
	}
	if res.ConnectionID == "" || res.ConnectionID != req.ConnectionID {
		return nil, &AmbiguousResponseError{HTTPStatus: http.StatusOK, Err: fmt.Errorf("保险箱轮换响应 connectionId 不一致")}
	}
	if res.Version <= req.Version {
		return nil, &AmbiguousResponseError{HTTPStatus: http.StatusOK, Err: fmt.Errorf("保险箱轮换响应版本号未递增（expected > %d, got %d）", req.Version, res.Version)}
	}
	return res, nil
}

// DeleteVaultCredential 删除并撤销指定保险箱凭据。
func (c *Client) DeleteVaultCredential(ctx context.Context, scope VaultScope, category, connectionID string) error {
	body := struct {
		VaultScope
		Category     string `json:"category"`
		ConnectionID string `json:"connectionId"`
	}{
		VaultScope:   scope,
		Category:     category,
		ConnectionID: connectionID,
	}
	_, err := vaultDo[map[string]any](ctx, c, scope.AppKey, vaultTargetDelete, body, false)
	return err
}

// ListMyVaultAuthorizations 列出当前登录用户的全部个人账号授权（不绑定具体应用）。
func (c *Client) ListMyVaultAuthorizations(ctx context.Context, providerID string, limit *int, after string) (*VaultListResult, error) {
	body := struct {
		ProviderID string `json:"providerId,omitempty"`
		Limit      *int   `json:"limit,omitempty"`
		After      string `json:"after,omitempty"`
	}{
		ProviderID: providerID,
		Limit:      limit,
		After:      after,
	}
	res, err := vaultDo[rawVaultListResult](ctx, c, "", vaultTargetListMyAuth, body, true)
	if err != nil {
		return nil, err
	}
	if res.Items == nil {
		return nil, fmt.Errorf("保险箱列表响应缺少 items")
	}
	items := *res.Items
	if items == nil {
		items = []VaultCredentialMetadata{}
	}
	return &VaultListResult{Items: items, NextAfter: res.NextAfter}, nil
}

// RevokeMyVaultAuthorization 撤销当前登录用户的一条个人账号授权。
func (c *Client) RevokeMyVaultAuthorization(ctx context.Context, connectionID string) error {
	body := struct {
		ConnectionID string `json:"connectionId"`
	}{ConnectionID: connectionID}
	_, err := vaultDo[map[string]any](ctx, c, "", vaultTargetRevokeMyAuth, body, false)
	return err
}
