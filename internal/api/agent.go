// Agent 控制面。创建、整体替换与只读投影使用独立类型。
package api

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type CreateAgentRequest struct {
	Key         string              `json:"key"`
	Name        string              `json:"name"`
	AppKey      string              `json:"appKey"`
	RuntimeKey  string              `json:"runtimeKey,omitempty"`
	Description string              `json:"description,omitempty"`
	Prompt      string              `json:"prompt,omitempty"`
	Status      string              `json:"status,omitempty"`
	Plugins     []CreateAgentPlugin `json:"plugins"`
}

type CreateAgentPlugin struct {
	PluginKey     string         `json:"pluginKey"`
	Enabled       *bool          `json:"enabled,omitempty"`
	Config        map[string]any `json:"config"`
	PluginVersion *int           `json:"pluginVersion,omitempty"`
	VersionPolicy string         `json:"versionPolicy,omitempty"`
}

type PluginBindingWrite struct {
	CreateAgentPlugin
	ID string `json:"id,omitempty"`
}

type UpdateAgentRequest struct {
	AppKey                  string                `json:"appKey"`
	Key                     string                `json:"key"`
	Name                    *string               `json:"name,omitempty"`
	Description             *string               `json:"description,omitempty"`
	Prompt                  *string               `json:"prompt,omitempty"`
	RuntimeKey              *string               `json:"runtimeKey,omitempty"`
	Status                  *string               `json:"status,omitempty"`
	Plugins                 *[]PluginBindingWrite `json:"plugins,omitempty"`
	ExpectedConfigVersionID string                `json:"expectedConfigVersionId,omitempty"`
	RequestID               string                `json:"requestId,omitempty"`
	DryRun                  bool                  `json:"dryRun,omitempty"`
}

type AgentSummary struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	AppKey      string `json:"appKey"`
	RuntimeKey  string `json:"runtimeKey"`
	Description string `json:"description,omitempty"`
	Status      string `json:"status"`
	Meta        struct {
		ID        string `json:"id"`
		CreatedAt string `json:"createdAt"`
		UpdatedAt string `json:"updatedAt"`
	} `json:"meta"`
	ConfigVersion struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	} `json:"configVersion"`
}

type Agent struct {
	AgentSummary
	Prompt            string          `json:"prompt"`
	Plugins           []AgentPlugin   `json:"plugins"`
	Related           json.RawMessage `json:"related,omitempty"`
	InputCapabilities json.RawMessage `json:"inputCapabilities,omitempty"`
}

func (a *Agent) Model() string {
	for i := range a.Plugins {
		p := &a.Plugins[i]
		if p.PluginKey == "make_model" && p.Enabled {
			key, _ := p.Config["modelKey"].(string)
			return key
		}
	}
	return ""
}

type AgentPlugin struct {
	ID                    string         `json:"id"`
	PluginKey             string         `json:"pluginKey"`
	Enabled               bool           `json:"enabled"`
	Config                map[string]any `json:"config"`
	VersionPolicy         string         `json:"versionPolicy,omitempty"`
	PluginVersion         *int           `json:"pluginVersion"`
	ResolvedPluginVersion int            `json:"resolvedPluginVersion,omitempty"`
	BindingStatus         *BindingStatus `json:"bindingStatus,omitempty"`
	SecretFields          map[string]struct {
		Configured  bool   `json:"configured"`
		MaskedValue string `json:"maskedValue,omitempty"`
	} `json:"secretFields,omitempty"`
}

type BindingStatus struct {
	State               string          `json:"state"`
	ActivationID        string          `json:"activationId,omitempty"`
	Capabilities        map[string]bool `json:"capabilities,omitempty"`
	Missing             []string        `json:"missing,omitempty"`
	CollectionMode      string          `json:"collectionMode,omitempty"`
	DeploymentReady     *bool           `json:"deploymentReady,omitempty"`
	AgentComponentState string          `json:"agentComponentState,omitempty"`
	Endpoint            *struct {
		ServerURL string `json:"serverURL"`
	} `json:"endpoint,omitempty"`
	FeishuPublishState string `json:"feishuPublishState,omitempty"`
	UnauditVersionID   string `json:"unauditVersionId,omitempty"`
	CanAutoSyncConfig  *bool  `json:"canAutoSyncConfig,omitempty"`
}

func (c *Client) GetAgent(key, app string) (*Agent, error) {
	a, err := agentCall[Agent](c, app, "agent", "GetResource", map[string]string{"key": key, "appKey": app})
	if err != nil {
		return nil, err
	}
	if a.Key == "" {
		return nil, ErrNotFound
	}
	return checkedAgent(a, key, app)
}

func checkedAgent(a *Agent, key, app string) (*Agent, error) {
	if a.Key != key || a.AppKey != app {
		return nil, fmt.Errorf("Agent 响应与请求的 key/appKey 不一致")
	}
	return a, nil
}

func (c *Client) CreateAgent(req CreateAgentRequest) (*Agent, error) {
	if req.Plugins == nil {
		req.Plugins = []CreateAgentPlugin{}
	}
	a, err := agentCall[Agent](c, req.AppKey, "agent", "CreateResource", req)
	if err != nil {
		return nil, err
	}
	if a.Key == "" {
		return nil, fmt.Errorf("创建 Agent 响应缺少 key")
	}
	return checkedAgent(a, req.Key, req.AppKey)
}

func (c *Client) UpdateAgent(req UpdateAgentRequest) (*Agent, error) {
	a, err := agentCall[Agent](c, req.AppKey, "agent", "UpdateResource", req)
	if err != nil {
		return nil, err
	}
	if req.Status != nil && a.Status != *req.Status {
		return nil, fmt.Errorf("更新 Agent 响应与请求的 status 不一致")
	}
	return checkedAgent(a, req.Key, req.AppKey)
}

func (c *Client) SetAgentStatus(key, app, status string) (*Agent, error) {
	return c.UpdateAgent(UpdateAgentRequest{Key: key, AppKey: app, Status: &status})
}

func (c *Client) DeleteAgent(key, app, expected string) error {
	body := map[string]string{"key": key, "appKey": app}
	if expected != "" {
		body["expectedConfigVersionId"] = expected
	}
	return c.ForApp(app).do("MakeService.DeleteResource", "/agent/v1/agent", body, &struct{}{})
}

func (c *Client) ListAgents(page, size int, filter string) ([]AgentSummary, int, error) {
	var r agentEnvelope[[]AgentSummary]
	body := map[string]any{"filter": expression(filter), "pagination": map[string]int{"page": page, "size": size}}
	if err := c.do("MakeService.ListResources", "/agent/v1/agent", body, &r); err != nil {
		return nil, 0, fmt.Errorf("Agent 列表响应: %w", err)
	}
	if r.Data == nil {
		r.Data = []AgentSummary{}
	}
	return r.Data, r.Pagination.Total, nil
}

// ConfirmAgentAbsent 严格核验精确过滤的 Agent 列表响应：仅当完整返回 code=200、msg、
// 非 null 的空数组 data 以及 page=1 / size>=1 / total=0 的 pagination 时才确认目标不存在。
// 任何残缺成功响应、非空结果（即使返回其他 Agent）或 total != 0 一律拒绝进入创建。
func (c *Client) ConfirmAgentAbsent(appKey, agentKey, filter string) error {
	var raw struct {
		Code       *int            `json:"code"`
		Msg        *string         `json:"msg"`
		Data       json.RawMessage `json:"data"`
		Pagination *struct {
			Page  *int `json:"page"`
			Size  *int `json:"size"`
			Total *int `json:"total"`
		} `json:"pagination"`
	}
	body := map[string]any{"filter": expression(filter), "pagination": map[string]int{"page": 1, "size": 20}}
	if err := c.ForApp(appKey).do("MakeService.ListResources", "/agent/v1/agent", body, &raw); err != nil {
		return fmt.Errorf("Agent 列表确认响应: %w", err)
	}
	if raw.Code == nil || *raw.Code != 200 || raw.Msg == nil {
		return fmt.Errorf("Agent 列表确认响应不完整: 缺少 code 或 msg")
	}
	trimmed := bytes.TrimSpace(raw.Data)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return fmt.Errorf("Agent 列表确认响应不完整: data 必须为数组")
	}
	var items []AgentSummary
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return fmt.Errorf("Agent 列表确认响应解析失败: %w", err)
	}
	if raw.Pagination == nil || raw.Pagination.Page == nil || raw.Pagination.Size == nil || raw.Pagination.Total == nil {
		return fmt.Errorf("Agent 列表确认响应不完整: 缺少 pagination")
	}
	if *raw.Pagination.Page != 1 || *raw.Pagination.Size < 1 {
		return fmt.Errorf("Agent 列表确认响应分页异常: page=%d size=%d", *raw.Pagination.Page, *raw.Pagination.Size)
	}
	if *raw.Pagination.Total != 0 || len(items) != 0 {
		for i := range items {
			if items[i].Key == agentKey && items[i].AppKey == appKey {
				return fmt.Errorf("agent %q exists in ListAgents despite GetAgent 404; refusing to create", agentKey)
			}
		}
		return fmt.Errorf("unexpected non-empty Agent list response (len=%d total=%d) for exact filter; refusing to create", len(items), *raw.Pagination.Total)
	}
	return nil
}
