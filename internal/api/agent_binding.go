// 单绑定读写。config 使用指针区分省略与显式空对象。
package api

import (
	"context"
	"fmt"
	"net/http"
)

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
	return c.PatchBindingContext(context.Background(), p)
}

// PatchBindingContext 在可取消上下文中执行单绑定更新（供本机安全输入页等需继承会话生命周期的调用方使用）。
func (c *Client) PatchBindingContext(ctx context.Context, p BindingPatch) (*Agent, error) {
	a, err := c.mutateBindingContext(ctx, p.BindingTarget, "UpdateResource", p)
	if err != nil && p.Config != nil {
		var secrets []string
		for _, secretKey := range []string{"appSecret", "encryptKey", "verificationToken", "agentToken"} {
			if raw, ok := (*p.Config)[secretKey].(string); ok && raw != "" {
				secrets = append(secrets, raw)
			}
		}
		if len(secrets) > 0 {
			err = redactAgentSecretError(err, secrets...)
		}
	}
	return a, err
}

func (c *Client) DeleteBinding(p BindingMutation) (*Agent, error) {
	return c.mutateBindingContext(context.Background(), p.BindingTarget, "DeleteResource", p)
}

func (c *Client) mutateBindingContext(ctx context.Context, t BindingTarget, verb string, body any) (*Agent, error) {
	a, err := agentCallContext[Agent](ctx, c, t.AppKey, bindingPath, verb, body)
	if err != nil {
		return nil, err
	}
	checked, err := checkedAgent(a, t.AgentKey, t.AppKey)
	if err != nil {
		return nil, &AmbiguousResponseError{HTTPStatus: http.StatusOK, Err: err}
	}
	return checked, nil
}
