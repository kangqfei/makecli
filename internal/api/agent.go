// Agent 控制面。创建、整体替换与只读投影使用独立类型。
package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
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
	ReferenceStatus     string          `json:"referenceStatus,omitempty"`
	Connectivity        string          `json:"connectivity,omitempty"`
	CheckedAt           string          `json:"checkedAt,omitempty"`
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

const (
	maxSafeJSONInt      int64 = 9007199254740991
	maxEnvelopeMsgChars int   = 4096
)

// ConfirmAgentAbsent 严格核验精确过滤的 Agent 列表响应：仅当 HTTP 200 且响应完整返回
// 精确大小写、无重复/未知键的 code=200、string 类型且长度不超过 4096 字符的 msg、非 null 空数组 data 及
// page=1 / 1<=size<=9007199254740991 / total=0 的 pagination 时才确认目标不存在。
// 任何非 200 状态、残缺/重复/大小写冲突字段、越界分页、非空结果或 total != 0 一律拒绝进入创建。
func (c *Client) ConfirmAgentAbsent(appKey, agentKey, filter string) error {
	var raw json.RawMessage
	body := map[string]any{"filter": expression(filter), "pagination": map[string]int{"page": 1, "size": 20}}
	if err := c.ForApp(appKey).do("MakeService.ListResources", "/agent/v1/agent", body, &raw); err != nil {
		return fmt.Errorf("Agent 列表确认响应: %w", err)
	}
	fields, err := decodeStrictJSONObject(raw, []string{"code", "msg", "data", "pagination"}, nil)
	if err != nil {
		return fmt.Errorf("Agent 列表确认响应不合法: %w", err)
	}
	code, err := decodeExactInt64(fields["code"])
	if err != nil || code != 200 {
		return fmt.Errorf("Agent 列表确认响应不完整: code 必须为 200")
	}
	msg, err := decodeExactString(fields["msg"])
	if err != nil || utf8.RuneCountInString(msg) > maxEnvelopeMsgChars {
		return fmt.Errorf("Agent 列表确认响应不完整: msg 必须为不超过 %d 字符的字符串", maxEnvelopeMsgChars)
	}
	trimmedData := bytes.TrimSpace(fields["data"])
	if len(trimmedData) == 0 || trimmedData[0] != '[' {
		return fmt.Errorf("Agent 列表确认响应不完整: data 必须为数组")
	}
	var items []AgentSummary
	if err := json.Unmarshal(trimmedData, &items); err != nil {
		return fmt.Errorf("Agent 列表确认响应解析失败: %w", err)
	}
	pageFields, err := decodeStrictJSONObject(fields["pagination"], []string{"page", "size", "total"}, nil)
	if err != nil {
		return fmt.Errorf("Agent 列表确认响应 pagination 不合法: %w", err)
	}
	page, err := decodeExactInt64(pageFields["page"])
	if err != nil {
		return fmt.Errorf("Agent 列表确认响应 pagination.page 非法: %w", err)
	}
	size, err := decodeExactInt64(pageFields["size"])
	if err != nil {
		return fmt.Errorf("Agent 列表确认响应 pagination.size 非法: %w", err)
	}
	total, err := decodeExactInt64(pageFields["total"])
	if err != nil {
		return fmt.Errorf("Agent 列表确认响应 pagination.total 非法: %w", err)
	}
	if page != 1 || size < 1 || size > maxSafeJSONInt {
		return fmt.Errorf("Agent 列表确认响应分页异常: page=%d size=%d", page, size)
	}
	if total != 0 || len(items) != 0 {
		for i := range items {
			if items[i].Key == agentKey && items[i].AppKey == appKey {
				return fmt.Errorf("agent %q exists in ListAgents despite GetAgent 404; refusing to create", agentKey)
			}
		}
		return fmt.Errorf("unexpected non-empty Agent list response (len=%d total=%d) for exact filter; refusing to create", len(items), total)
	}
	return nil
}

// decodeStrictJSONObject 按精确大小写解析 JSON 对象，拒绝非法 UTF-8、重复键、大小写冲突键、未知键、缺失必填键与尾随垃圾数据；
// 错误文本只回显白名单内的标准字段名，绝不回显来自外部响应的未知动态键名。
func decodeStrictJSONObject(raw []byte, required, optional []string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("invalid UTF-8 in JSON response")
	}
	allowed := make(map[string]bool, len(required)+len(optional))
	for _, k := range required {
		allowed[k] = true
	}
	for _, k := range optional {
		allowed[k] = true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, fmt.Errorf("expected JSON object")
	}
	out := make(map[string]json.RawMessage, len(required)+len(optional))
	seenLower := make(map[string]string, len(required)+len(optional))
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("expected string key")
		}
		lower := strings.ToLower(key)
		if prev, dup := seenLower[lower]; dup {
			switch {
			case allowed[prev]:
				return nil, fmt.Errorf("duplicate or case-conflicting field %q", prev)
			case allowed[key]:
				return nil, fmt.Errorf("duplicate or case-conflicting field %q", key)
			default:
				return nil, fmt.Errorf("duplicate or case-conflicting response field")
			}
		}
		seenLower[lower] = key
		if !allowed[key] {
			return nil, fmt.Errorf("unexpected response field")
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, err
		}
		out[key] = val
	}
	endTok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return nil, fmt.Errorf("expected closing brace")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing token")
	}
	for _, k := range required {
		if _, present := out[k]; !present {
			return nil, fmt.Errorf("missing required field %q", k)
		}
	}
	return out, nil
}

func decodeExactInt64(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, fmt.Errorf("missing integer value")
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err != nil {
		return 0, err
	}
	return n, nil
}

func decodeExactString(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", fmt.Errorf("expected JSON string")
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return "", err
	}
	return s, nil
}
