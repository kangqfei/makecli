// 单绑定读写。config 使用指针区分省略与显式空对象。
package api

import "fmt"

const bindingPath = "agent/plugin-binding"

type BindingTarget struct {
	AppKey    string `json:"appKey"`
	AgentKey  string `json:"agentKey"`
	BindingID string `json:"bindingId,omitempty"`
	PluginKey string `json:"pluginKey,omitempty"`
}

type BindingMutation struct {
	BindingTarget
	ExpectedConfigVersionID string `json:"expectedConfigVersionId,omitempty"`
	RequestID               string `json:"requestId,omitempty"`
	DryRun                  bool   `json:"dryRun,omitempty"`
}

type BindingPatch struct {
	BindingMutation
	VersionPolicy string          `json:"versionPolicy,omitempty"`
	PluginVersion *int            `json:"pluginVersion,omitempty"`
	Enabled       *bool           `json:"enabled,omitempty"`
	Config        *map[string]any `json:"config,omitempty"`
}

func (c *Client) ReadBinding(t BindingTarget, verify bool) (*AgentPlugin, error) {
	verb := "GetResource"
	if verify {
		verb = "StatusResource"
	}
	b, err := agentCall[AgentPlugin](c, t.AppKey, bindingPath, verb, t)
	if err == nil && (b.ID == "" || b.ID != t.BindingID) {
		return nil, fmt.Errorf("bindingId mismatch")
	}
	return b, err
}

func (c *Client) PatchBinding(p BindingPatch) (*Agent, error) {
	return c.mutateBinding(p.BindingTarget, "UpdateResource", p)
}

func (c *Client) DeleteBinding(p BindingMutation) (*Agent, error) {
	return c.mutateBinding(p.BindingTarget, "DeleteResource", p)
}

func (c *Client) mutateBinding(t BindingTarget, verb string, body any) (*Agent, error) {
	a, err := agentCall[Agent](c, t.AppKey, bindingPath, verb, body)
	if err != nil {
		return nil, err
	}
	return checkedAgent(a, t.AgentKey, t.AppKey)
}
