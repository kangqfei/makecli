/**
 * [INPUT]: 依赖 client.go 的 Client.do 与 agentEnvelope，encoding/json、fmt
 * [OUTPUT]: 对外提供 AgentModel 类型和 Client.ListAgentModels 方法
 * [POS]: internal/api 的 Agent 模型目录只读层，POST /agent/v1/model，不按 App 限定目录
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package api

import (
	"encoding/json"
	"fmt"
)

// AgentModel 是获权模型目录项，Key 用于 make_model 绑定的 config.modelKey。
type AgentModel struct {
	Key             string `json:"key"`
	Name            string `json:"name"`
	Provider        string `json:"provider"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	IsMultiModal    bool   `json:"isMultiModal"`
}

func (c *Client) ListAgentModels(page, size int) ([]AgentModel, int, error) {
	body := map[string]any{"pagination": map[string]int{"page": page, "size": size}}
	var result agentEnvelope[json.RawMessage]
	if err := c.do("MakeService.ListResources", "/agent/v1/model", body, &result); err != nil {
		return nil, 0, err
	}
	var models []AgentModel
	if err := json.Unmarshal(result.Data, &models); err != nil {
		return nil, 0, fmt.Errorf("无效的 Agent 模型列表响应: %w", err)
	}
	if models == nil {
		models = []AgentModel{}
	}
	return models, result.Pagination.Total, nil
}
