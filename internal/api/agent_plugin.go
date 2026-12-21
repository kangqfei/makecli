// 应用级插件目录、不可变版本文件和 Skill 发布回执。
package api

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

type AgentPluginDefinition struct {
	Capabilities   `json:"-"`
	Key            string          `json:"key"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	Status         string          `json:"status"`
	Version        int             `json:"version"`
	Type           string          `json:"type"`
	ConfigSchema   map[string]any  `json:"configSchema"`
	OwnerScope     string          `json:"ownerScope,omitempty"`
	AllowedActions []string        `json:"allowedActions,omitempty"`
	Package        *PluginPackage  `json:"package,omitempty"`
	Spec           json.RawMessage `json:"spec,omitempty"`
	Audit          json.RawMessage `json:"audit,omitempty"`
	Usage          *PluginUsage    `json:"usage,omitempty"`
}

type PluginPackage struct {
	SourceType     string      `json:"sourceType"`
	EntryPath      string      `json:"entryPath"`
	ManifestDigest string      `json:"manifestDigest"`
	Files          []FileEntry `json:"files,omitempty"`
}

type FileEntry struct {
	Path      string `json:"path"`
	MediaType string `json:"mediaType"`
	Size      int    `json:"size"`
	Digest    string `json:"digestSha256"`
}

type PluginUsage struct {
	Count        int               `json:"count"`
	ImpactDigest string            `json:"impactDigest"`
	Agents       []json.RawMessage `json:"agents"`
}

type PluginFile struct {
	FileEntry
	Key      string `json:"key"`
	Version  int    `json:"version"`
	Encoding string `json:"encoding"`
	Content  string `json:"content"`
}

type PluginSource struct {
	URL                    string `json:"url,omitempty"`
	Kind                   string `json:"kind"`
	FileName               string `json:"fileName,omitempty"`
	Content                string `json:"content,omitempty"`
	Archive                string `json:"archiveBase64,omitempty"`
	ExpectedManifestDigest string `json:"expectedManifestDigest,omitempty"`
}

type PluginWrite struct {
	RequestID       string       `json:"requestId"`
	AppKey          string       `json:"appKey"`
	Key             string       `json:"key,omitempty"`
	Type            string       `json:"type,omitempty"`
	ExpectedVersion int          `json:"expectedVersion,omitempty"`
	DryRun          bool         `json:"dryRun"`
	Source          PluginSource `json:"source"`
}

type PluginWriteResult struct {
	Capabilities
	RequestID  string `json:"requestId"`
	DryRun     bool   `json:"dryRun"`
	Status     string `json:"status"`
	SourceKind string `json:"sourceKind"`
	Candidate  *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Package     PluginPackage   `json:"package"`
		Spec        json.RawMessage `json:"spec,omitempty"`
		Size        int             `json:"size"`
	} `json:"candidate,omitempty"`
	Warnings []json.RawMessage      `json:"warnings"`
	Conflict json.RawMessage        `json:"conflict,omitempty"`
	Plugin   *AgentPluginDefinition `json:"plugin,omitempty"`
}

type PluginDeleteResult struct {
	Key               string   `json:"key"`
	DeletedVersion    int      `json:"deletedVersion"`
	UnboundAgentCount int      `json:"unboundAgentCount"`
	UnboundAgentKeys  []string `json:"unboundAgentKeys"`
}

func (c *Client) ListAgentPlugins(app string, page, size int, filter string, expand []string) ([]AgentPluginDefinition, int, error) {
	body := map[string]any{"appKey": app, "pagination": map[string]int{"page": page, "size": size}}
	if filter != "" {
		body["filter"] = expression(filter)
	}
	if len(expand) > 0 {
		body["expand"] = expand
	}
	var r agentEnvelope[[]AgentPluginDefinition]
	if err := c.ForApp(app).do("MakeService.ListResources", "/agent/v1/plugin", body, &r); err != nil {
		return nil, 0, fmt.Errorf("Agent 插件列表响应: %w", err)
	}
	if r.Data == nil {
		r.Data = []AgentPluginDefinition{}
	}
	return r.Data, r.Pagination.Total, nil
}

func (c *Client) GetPlugin(app, key string, version int, expand ...string) (*AgentPluginDefinition, error) {
	body := map[string]any{"appKey": app, "key": key}
	if version != 0 {
		body["version"] = version
	}
	if len(expand) > 0 {
		body["expand"] = expand
	}
	p, err := agentCall[AgentPluginDefinition](c, app, "plugin", "GetResource", body)
	if err == nil && (p.Key != key || p.Version < 1 || version != 0 && p.Version != version) {
		return nil, fmt.Errorf("plugin key/version mismatch")
	}
	return p, err
}

func (c *Client) GetPluginFile(app, key string, version int, path string) (*PluginFile, error) {
	f, err := agentCall[PluginFile](c, app, "plugin/file", "GetResource", map[string]any{"appKey": app, "key": key, "version": version, "path": path})
	if err == nil && (f.Key != key || f.Version != version || f.Path != path) {
		return nil, fmt.Errorf("plugin file key/version/path mismatch")
	}
	return f, err
}

func (c *Client) WriteSkill(req PluginWrite) (*PluginWriteResult, error) {
	return c.WriteSkillContext(context.Background(), req)
}

func (c *Client) WriteSkillContext(ctx context.Context, req PluginWrite) (*PluginWriteResult, error) {
	// GitHub imports can spend 28s fetching before the server finishes scanning.
	if req.Source.Kind == "github" {
		scoped, h := *c, *c.httpClient
		h.Timeout = 45 * time.Second
		scoped.httpClient = &h
		c = &scoped
	}
	verb := "CreateResource"
	if req.Key == "" {
		req.Type = "skill"
	} else {
		verb = "UpdateResource"
		req.Type = ""
	}
	return agentCallContext[PluginWriteResult](ctx, c, req.AppKey, "plugin", verb, req)
}

func (c *Client) SkillStatus(app, id string) (*PluginWriteResult, error) {
	r, err := agentCall[PluginWriteResult](c, app, "plugin", "StatusResource", map[string]string{"appKey": app, "requestId": id})
	if err == nil && r.RequestID != id {
		return nil, fmt.Errorf("requestId mismatch")
	}
	return r, err
}

func (c *Client) DeleteSkill(app, key, id string, version int, digest string) (*PluginDeleteResult, error) {
	return agentCall[PluginDeleteResult](c, app, "plugin", "DeleteResource", map[string]any{"appKey": app, "key": key, "requestId": id, "expectedVersion": version, "expectedImpactDigest": digest})
}
