/**
 * [INPUT]: 依赖 context、fmt，复用 agent_transport.go 的 agentCallContext 与 secret.go 的 redactSecretError
 * [OUTPUT]: 对外提供 ChannelAvailabilityScope / FeishuRegistrationStartRequest / FeishuRegistrationStartResponse / FeishuRegistrationPollRequest / FeishuRegistrationPollResponse / FeishuProvisionStep / FeishuProvisionSyncRequest / FeishuProvisionSyncResponse / FeishuCredentialsUpdateRequest / FeishuCredentialsUpdateResponse 及 Client.StartFeishuRegistration / PollFeishuRegistration / SyncFeishuProvision / UpdateFeishuCredentials
 * [POS]: internal/api 的飞书群聊接入控制面协议客户端，对齐 /agent/v1/feishu-registration{,/provision,/credential} 与标准 MakeService 动词，凭据更新错误强制脱敏且调试正文隐藏
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

const (
	feishuRegistrationPath           = "feishu-registration"
	feishuRegistrationProvisionPath  = "feishu-registration/provision"
	feishuRegistrationCredentialPath = "feishu-registration/credential"
)

const (
	FeishuRegistrationModeCreate        = "create"
	FeishuRegistrationModeUpgradeScopes = "upgrade_scopes"

	FeishuRegistrationStatusWaiting        = "waiting"
	FeishuRegistrationStatusExpired        = "expired"
	FeishuRegistrationStatusDenied         = "denied"
	FeishuRegistrationStatusTenantMismatch = "tenant_mismatch"
	FeishuRegistrationStatusCompleted      = "completed"

	FeishuPrecheckStatusPending  = "pending"
	FeishuPrecheckStatusMismatch = "mismatch"
	FeishuPrecheckStatusVerified = "verified"
)

// ChannelAvailabilityScope 表达飞书渠道的可用范围（全员或部分成员/部门）。
type ChannelAvailabilityScope struct {
	Mode                  string   `json:"mode"`
	MemberIDs             []string `json:"memberIds"`
	DepartmentIDs         []string `json:"departmentIds"`
	IncludeSubdepartments bool     `json:"includeSubdepartments"`
}

// FeishuRegistrationStartRequest 发起飞书扫码创建或增量补权限会话。
type FeishuRegistrationStartRequest struct {
	AppKey                  string                    `json:"appKey"`
	AgentKey                string                    `json:"agentKey"`
	Mode                    string                    `json:"mode"`
	BotName                 string                    `json:"botName,omitempty"`
	BotDesc                 string                    `json:"botDesc,omitempty"`
	InvocationMode          string                    `json:"invocationMode,omitempty"`
	AgentToken              string                    `json:"agentToken,omitempty"`
	AvailabilityScope       *ChannelAvailabilityScope `json:"availabilityScope,omitempty"`
	ReceiveAllGroupMessages *bool                     `json:"receiveAllGroupMessages,omitempty"`
	ReplacingAppID          string                    `json:"replacingAppId,omitempty"`
	TargetAppID             string                    `json:"targetAppId,omitempty"`
}

// FeishuRegistrationStartResponse 返回飞书扫码会话坐标、可选扫码预检链接与授权链接（不含任何应用密钥）。
type FeishuRegistrationStartResponse struct {
	SessionID         string `json:"sessionId"`
	VerificationURL   string `json:"verificationUrl"`
	QrVerificationURL string `json:"qrVerificationUrl,omitempty"`
	PrecheckEnabled   bool   `json:"precheckEnabled,omitempty"`
	ExpectedOrgName   string `json:"expectedOrgName,omitempty"`
	UserCode          string `json:"userCode,omitempty"`
	ExpiresIn         int    `json:"expiresIn"`
	PollInterval      int    `json:"pollInterval"`
}

// LaunchURL 返回实际应打开的扫码入口：启用企业归属预检且返回 qrVerificationUrl 时优先使用预检链接。
func (r *FeishuRegistrationStartResponse) LaunchURL() string {
	if r == nil {
		return ""
	}
	if r.PrecheckEnabled && r.QrVerificationURL != "" {
		return r.QrVerificationURL
	}
	return r.VerificationURL
}

// FeishuRegistrationPollRequest 轮询扫码结果并在通过后推进自动配置与发布。
type FeishuRegistrationPollRequest struct {
	AppKey    string `json:"appKey"`
	AgentKey  string `json:"agentKey"`
	SessionID string `json:"sessionId"`
}

// FeishuProvisionStep 表示飞书自动配置阶段的单步进度。
type FeishuProvisionStep struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// FeishuRegistrationPollResponse 描述飞书扫码轮询与自动配置编排的当前态或终态。
type FeishuRegistrationPollResponse struct {
	Status                string                `json:"status"`
	PollInterval          int                   `json:"pollInterval,omitempty"`
	AppID                 string                `json:"appId,omitempty"`
	ExpectedOrgName       string                `json:"expectedOrgName,omitempty"`
	ActualOrgName         string                `json:"actualOrgName,omitempty"`
	PrecheckStatus        string                `json:"precheckStatus,omitempty"`
	PrecheckMismatchOrg   string                `json:"precheckMismatchOrg,omitempty"`
	PrecheckMismatchCount int                   `json:"precheckMismatchCount,omitempty"`
	FeishuPublishState    string                `json:"feishuPublishState,omitempty"`
	UnauditVersionID      string                `json:"unauditVersionId,omitempty"`
	CanAutoSyncConfig     *bool                 `json:"canAutoSyncConfig,omitempty"`
	Steps                 []FeishuProvisionStep `json:"steps,omitempty"`
	ErrorCode             string                `json:"errorCode,omitempty"`
	Message               string                `json:"message,omitempty"`
	Agent                 *Agent                `json:"agent,omitempty"`
}

// FeishuProvisionSyncRequest 幂等续跑已落库绑定的自动配置或刷新审批发布状态。
type FeishuProvisionSyncRequest struct {
	AppKey    string `json:"appKey"`
	AgentKey  string `json:"agentKey"`
	BindingID string `json:"bindingId,omitempty"`
}

// FeishuProvisionSyncResponse 返回刷新后的飞书绑定投影与发布态。
type FeishuProvisionSyncResponse struct {
	BindingStatus      *BindingStatus        `json:"bindingStatus,omitempty"`
	FeishuPublishState string                `json:"feishuPublishState,omitempty"`
	UnauditVersionID   string                `json:"unauditVersionId,omitempty"`
	CanAutoSyncConfig  *bool                 `json:"canAutoSyncConfig,omitempty"`
	Steps              []FeishuProvisionStep `json:"steps,omitempty"`
	Message            string                `json:"message,omitempty"`
	Agent              *Agent                `json:"agent,omitempty"`
}

// FeishuCredentialsUpdateRequest 受控更新已绑定飞书应用的密钥材料。
type FeishuCredentialsUpdateRequest struct {
	AppKey            string `json:"appKey"`
	AgentKey          string `json:"agentKey"`
	BindingID         string `json:"bindingId,omitempty"`
	AppSecret         string `json:"appSecret,omitempty"`
	EncryptKey        string `json:"encryptKey,omitempty"`
	VerificationToken string `json:"verificationToken,omitempty"`
	AgentToken        string `json:"agentToken,omitempty"`
	SyncToFeishu      *bool  `json:"syncToFeishu,omitempty"`
}

// FeishuCredentialsUpdateResponse 返回凭据更新结果及飞书侧同步状态（不含明文）。
type FeishuCredentialsUpdateResponse struct {
	SyncedToFeishu     bool   `json:"syncedToFeishu"`
	SyncWarning        string `json:"syncWarning,omitempty"`
	FeishuPublishState string `json:"feishuPublishState,omitempty"`
	UnauditVersionID   string `json:"unauditVersionId,omitempty"`
	Agent              *Agent `json:"agent,omitempty"`
}

func redactSecretsFromErr(err error, values ...string) error {
	return redactAgentSecretError(err, values...)
}

type feishuRegistrationStartWire struct {
	SessionID         string `json:"sessionId"`
	VerificationURL   string `json:"verificationUrl"`
	QRVerificationURL string `json:"qrVerificationUrl,omitempty"`
	PrecheckEnabled   bool   `json:"precheckEnabled,omitempty"`
	ExpectedOrgName   string `json:"expectedOrgName,omitempty"`
	UserCode          string `json:"userCode,omitempty"`
	ExpiresIn         *int   `json:"expiresIn"`
	PollInterval      *int   `json:"pollInterval"`
}

// StartFeishuRegistration 发起飞书扫码一键创建或补权限会话。
func (c *Client) StartFeishuRegistration(ctx context.Context, req FeishuRegistrationStartRequest) (*FeishuRegistrationStartResponse, error) {
	wire, err := agentCallContext[feishuRegistrationStartWire](ctx, c, req.AppKey, feishuRegistrationPath, "CreateResource", req)
	if err != nil {
		return nil, redactSecretsFromErr(err, req.AgentToken)
	}
	if wire.SessionID == "" || wire.VerificationURL == "" || wire.ExpiresIn == nil || wire.PollInterval == nil || *wire.ExpiresIn < 0 || *wire.PollInterval < 0 {
		return nil, &AmbiguousResponseError{HTTPStatus: http.StatusOK, Err: fmt.Errorf("飞书注册响应缺少必填字段或时间字段为负数")}
	}
	return &FeishuRegistrationStartResponse{
		SessionID:         wire.SessionID,
		VerificationURL:   wire.VerificationURL,
		QrVerificationURL: wire.QRVerificationURL,
		PrecheckEnabled:   wire.PrecheckEnabled,
		ExpectedOrgName:   wire.ExpectedOrgName,
		UserCode:          wire.UserCode,
		ExpiresIn:         *wire.ExpiresIn,
		PollInterval:      *wire.PollInterval,
	}, nil
}

type optionalNonNegInt struct {
	value int
}

func (o *optionalNonNegInt) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("field must not be null")
	}
	var v int
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return err
	}
	if v < 0 {
		return fmt.Errorf("field must be non-negative")
	}
	o.value = v
	return nil
}

type feishuRegistrationPollWire struct {
	Status                string                `json:"status"`
	AppID                 string                `json:"appId,omitempty"`
	Message               string                `json:"message,omitempty"`
	ErrorCode             string                `json:"errorCode,omitempty"`
	PollInterval          optionalNonNegInt     `json:"pollInterval,omitempty"`
	ExpectedOrgName       string                `json:"expectedOrgName,omitempty"`
	ActualOrgName         string                `json:"actualOrgName,omitempty"`
	PrecheckStatus        string                `json:"precheckStatus,omitempty"`
	PrecheckMismatchOrg   string                `json:"precheckMismatchOrg,omitempty"`
	PrecheckMismatchCount optionalNonNegInt     `json:"precheckMismatchCount,omitempty"`
	FeishuPublishState    string                `json:"feishuPublishState,omitempty"`
	UnauditVersionID      string                `json:"unauditVersionId,omitempty"`
	CanAutoSyncConfig     *bool                 `json:"canAutoSyncConfig,omitempty"`
	Steps                 []FeishuProvisionStep `json:"steps,omitempty"`
	Agent                 *Agent                `json:"agent,omitempty"`
}

// PollFeishuRegistration 轮询扫码结果并推进自动配置。
func (c *Client) PollFeishuRegistration(ctx context.Context, req FeishuRegistrationPollRequest) (*FeishuRegistrationPollResponse, error) {
	wire, err := agentCallContext[feishuRegistrationPollWire](ctx, c, req.AppKey, feishuRegistrationPath, "StatusResource", req)
	if err != nil {
		return nil, err
	}
	if wire.Status == "" {
		return nil, fmt.Errorf("飞书注册轮询响应缺少 status")
	}
	return &FeishuRegistrationPollResponse{
		Status:                wire.Status,
		AppID:                 wire.AppID,
		Message:               wire.Message,
		ErrorCode:             wire.ErrorCode,
		PollInterval:          wire.PollInterval.value,
		ExpectedOrgName:       wire.ExpectedOrgName,
		ActualOrgName:         wire.ActualOrgName,
		PrecheckStatus:        wire.PrecheckStatus,
		PrecheckMismatchOrg:   wire.PrecheckMismatchOrg,
		PrecheckMismatchCount: wire.PrecheckMismatchCount.value,
		FeishuPublishState:    wire.FeishuPublishState,
		UnauditVersionID:      wire.UnauditVersionID,
		CanAutoSyncConfig:     wire.CanAutoSyncConfig,
		Steps:                 wire.Steps,
		Agent:                 wire.Agent,
	}, nil
}

// SyncFeishuProvision 续跑 pending_config 或刷新 pending_approval 发布状态。
func (c *Client) SyncFeishuProvision(ctx context.Context, req FeishuProvisionSyncRequest) (*FeishuProvisionSyncResponse, error) {
	return agentCallContext[FeishuProvisionSyncResponse](ctx, c, req.AppKey, feishuRegistrationProvisionPath, "CreateResource", req)
}

type feishuCredentialsUpdateWire struct {
	SyncedToFeishu     *bool  `json:"syncedToFeishu"`
	SyncWarning        string `json:"syncWarning,omitempty"`
	FeishuPublishState string `json:"feishuPublishState,omitempty"`
	UnauditVersionID   string `json:"unauditVersionId,omitempty"`
	Agent              *Agent `json:"agent,omitempty"`
}

// UpdateFeishuCredentials 受控更新已绑定飞书应用的密钥并按需同步飞书后台。
func (c *Client) UpdateFeishuCredentials(ctx context.Context, req FeishuCredentialsUpdateRequest) (*FeishuCredentialsUpdateResponse, error) {
	wire, err := agentCallContext[feishuCredentialsUpdateWire](ctx, c, req.AppKey, feishuRegistrationCredentialPath, "UpdateResource", req)
	if err != nil {
		return nil, redactSecretsFromErr(err, req.AppSecret, req.EncryptKey, req.VerificationToken, req.AgentToken)
	}
	if wire.SyncedToFeishu == nil {
		return nil, &AmbiguousResponseError{HTTPStatus: http.StatusOK, Err: fmt.Errorf("飞书凭据更新响应缺少 syncedToFeishu")}
	}
	return &FeishuCredentialsUpdateResponse{
		SyncedToFeishu:     *wire.SyncedToFeishu,
		SyncWarning:        wire.SyncWarning,
		FeishuPublishState: wire.FeishuPublishState,
		UnauditVersionID:   wire.UnauditVersionID,
		Agent:              wire.Agent,
	}, nil
}
