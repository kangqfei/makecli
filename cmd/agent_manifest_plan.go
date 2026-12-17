// Agent 计划只包含漂移的标量和单绑定操作。先完成整份 Agent 的消歧，再按回执串联版本。
package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/qfeius/makecli/internal/api"
)

type bindingChange struct {
	patch  api.BindingPatch
	remove bool
}

type agentPlan struct {
	update     api.UpdateAgentRequest
	scalars    []string
	bindings   []bindingChange
	postEnable *string
	actions    []string
}

func reconcileAgent(c *api.Client, target *manifestTarget, a *agentManifest, mode manifestMode) (AgentDiff, error) {
	d := AgentDiff{Key: a.key, Status: diffUnchanged}
	plugins, pending, err := resolveManifestBindings(c, a, target)
	if err != nil {
		return d, err
	}
	current, err := c.GetAgent(a.key, target.beta)
	if err != nil {
		// 只允许完整解析且 HTTP/code/reason 一致的真实业务 404 触发创建，
		// 禁止把网关 HTML 404、空 JSON、200 空对象或 403 当成资源不存在。
		var remote *api.AgentError
		if !errors.As(err, &remote) || !remote.IsNotFound() || remote.HTTPStatus != 404 {
			return d, err
		}
		req, err := createFromManifest(a, target.beta, plugins)
		if err != nil {
			return d, err
		}
		d.Status, d.Detail = diffAdded, "create"
		if len(pending) > 0 {
			d.Detail += ", " + strings.Join(pending, ", ")
		}
		switch mode {
		case manifestPreview:
			// Wave 1A AgentCreate 禁止 dryRun，调用即真实落库。
			d.Detail += " (local plan only: AgentCreate does not support dryRun)"
		case manifestApply:
			_, err = c.CreateAgent(req)
			return d, err
		}
		return d, nil
	}
	plan, err := planAgentUpdate(a, current, plugins)
	if err != nil {
		return d, err
	}
	plan.actions = append(plan.actions, pending...)
	if len(plan.actions) == 0 {
		return d, nil
	}
	d.Status, d.Detail = diffChanged, strings.Join(plan.actions, ", ")
	if mode != manifestDiff {
		err = plan.execute(c, current.ConfigVersion.ID, mode == manifestPreview)
	}
	return d, err
}

func resolveManifestBindings(c *api.Client, a *agentManifest, target *manifestTarget) ([]manifestBinding, []string, error) {
	var plugins []manifestBinding
	var pending []string
	seen := make(map[string]bool)
	for _, p := range a.plugins {
		if p.SkillKey != "" {
			key, ok := target.skills[p.SkillKey]
			if !ok {
				return nil, nil, fmt.Errorf("unmapped skillKey %q: supply Make.AgentSkill or the matching scoped lock", p.SkillKey)
			}
			if key == "" {
				// 预检不会分配 pluginKey，不能发送占位键或猜测同名插件。
				if p.State != "absent" {
					pending = append(pending, "bind "+p.SkillKey+" (local plan only: awaiting Skill publication)")
				}
				continue
			}
			// 仅从锁文件解析出的 skillKey 必须先核验远端资源类型确实为 skill，防止误绑或误解绑普通/渠道插件。
			if !target.verifiedSkills[p.SkillKey] {
				remote, err := c.GetPlugin(target.beta, key, 0)
				if err != nil {
					return nil, nil, fmt.Errorf("verify skillKey %q mapping %q: %w", p.SkillKey, key, err)
				}
				if remote.Type != "skill" {
					return nil, nil, fmt.Errorf("skillKey %q lock mapping %q points to non-skill plugin type %q", p.SkillKey, key, remote.Type)
				}
				target.verifiedSkills[p.SkillKey] = true
			}
			p.PluginKey = key
		}
		if seen[p.PluginKey] || a.Model != nil && p.PluginKey == "make_model" {
			return nil, nil, fmt.Errorf("duplicate or conflicting binding for %q", p.PluginKey)
		}
		seen[p.PluginKey] = true
		plugins = append(plugins, p)
	}
	return plugins, pending, nil
}

func createFromManifest(a *agentManifest, app string, plugins []manifestBinding) (api.CreateAgentRequest, error) {
	req := api.CreateAgentRequest{Key: a.key, Name: defaultName(a.name, a.key), AppKey: app, Status: "disabled"}
	if a.Description != nil {
		req.Description = *a.Description
	}
	if a.Prompt != nil {
		req.Prompt = *a.Prompt
	}
	if a.Status != nil {
		req.Status = *a.Status
	}
	if a.RuntimeKey != nil {
		req.RuntimeKey = *a.RuntimeKey
	}
	if a.Model != nil {
		req.Plugins = append(req.Plugins, api.CreateAgentPlugin{PluginKey: "make_model", Enabled: boolPtr(true), Config: map[string]any{"modelKey": *a.Model}})
	}
	for _, p := range plugins {
		if p.State == "absent" {
			continue
		}
		if p.Config == nil {
			p.Config = map[string]any{} // PluginBindingCreate.config 必填，Patch 则允许省略。
		}
		if p.VersionPolicy == "pinned" && p.PluginVersion == nil {
			return req, fmt.Errorf("new pinned binding %q requires pluginVersion", p.PluginKey)
		}
		req.Plugins = append(req.Plugins, p.CreateAgentPlugin)
	}
	if len(req.Plugins) > 32 {
		return req, fmt.Errorf("AgentCreate supports at most 32 bindings")
	}
	return req, nil
}

func planAgentUpdate(a *agentManifest, current *api.Agent, plugins []manifestBinding) (*agentPlan, error) {
	plan := &agentPlan{}
	req := &plan.update
	req.Key, req.AppKey = current.Key, current.AppKey
	field := func(key string, desired *string, actual string) *string {
		if desired == nil || *desired == actual {
			return nil
		}
		plan.scalars = append(plan.scalars, key)
		return desired
	}
	if a.name != "" {
		req.Name = field("name", &a.name, current.Name)
	}
	req.Description = field("description", a.Description, current.Description)
	req.Prompt = field("prompt", a.Prompt, current.Prompt)
	req.RuntimeKey = field("runtimeKey", a.RuntimeKey, current.RuntimeKey)

	var bindingActions []string
	if a.Model != nil {
		b, err := uniqueBinding(current, "make_model")
		if err != nil {
			return nil, err
		}
		if b.Config == nil {
			return nil, fmt.Errorf("missing make_model config, cannot safely patch model")
		}
		if b.Config["modelKey"] != *a.Model {
			cfg := cleanConfig(b.Config, "", b).(map[string]any)
			cfg["modelKey"] = *a.Model
			if err := rejectSecretConfig(cfg); err != nil {
				return nil, err
			}
			patch := api.BindingPatch{Config: &cfg}
			patch.BindingID = b.ID
			plan.bindings = append(plan.bindings, bindingChange{patch: patch})
			bindingActions = append(bindingActions, "update model")
		}
	}
	for i := range plugins {
		before := len(plan.actions)
		if err := plan.addBinding(current, &plugins[i]); err != nil {
			return nil, err
		}
		if len(plan.actions) > before {
			bindingActions = append(bindingActions, plan.actions[before:]...)
			plan.actions = plan.actions[:before]
		}
	}

	// 停用操作优先随标量先行执行；启用操作若有绑定变更，延后至全部绑定成功后再执行，防止绑定失败留下已启用的旧配置。
	if a.Status != nil && *a.Status != current.Status {
		if *a.Status == "enabled" && len(plan.bindings) > 0 {
			plan.postEnable = a.Status
		} else {
			req.Status = field("status", a.Status, current.Status)
		}
	}
	if len(plan.scalars) > 0 {
		plan.actions = append(plan.actions, "update "+strings.Join(plan.scalars, "/"))
	}
	plan.actions = append(plan.actions, bindingActions...)
	if plan.postEnable != nil {
		plan.actions = append(plan.actions, "update status")
	}
	return plan, nil
}

func (plan *agentPlan) addBinding(a *api.Agent, p *manifestBinding) error {
	var existing *api.AgentPlugin
	for i := range a.Plugins {
		b := &a.Plugins[i]
		if b.PluginKey != p.PluginKey {
			continue
		}
		if existing != nil {
			return fmt.Errorf("ambiguous: multiple bindings for %q", p.PluginKey)
		}
		if b.ID == "" {
			return fmt.Errorf("missing bindingId for %q", p.PluginKey)
		}
		existing = b
	}
	change := bindingChange{remove: p.State == "absent"}
	patch := &change.patch
	action := "update"
	switch {
	case change.remove:
		if existing == nil {
			return nil
		}
		patch.BindingID = existing.ID
		action = "remove"
	case existing == nil:
		action = "add"
		patch.PluginKey = p.PluginKey
		patch.Enabled, patch.VersionPolicy, patch.PluginVersion = p.Enabled, p.VersionPolicy, p.PluginVersion
		if p.Config != nil {
			patch.Config = &p.Config
		}
	default:
		patch.BindingID = existing.ID
		if p.Enabled != nil && *p.Enabled != existing.Enabled {
			patch.Enabled = p.Enabled
		}
		if p.VersionPolicy != "" && p.VersionPolicy != existing.VersionPolicy {
			patch.VersionPolicy = p.VersionPolicy
		}
		if p.PluginVersion != nil && (existing.PluginVersion == nil || *p.PluginVersion != *existing.PluginVersion || existing.VersionPolicy == "latest") {
			patch.PluginVersion = p.PluginVersion
		}
		if p.Config != nil {
			if !jsonDeepEqual(p.Config, cleanConfig(p.Config, "", existing)) {
				return fmt.Errorf("writeOnly fields are not allowed in manifest configuration")
			}
			if !jsonDeepEqual(p.Config, cleanConfig(existing.Config, "", existing)) {
				patch.Config = &p.Config
			}
		}
		if patch.Enabled == nil && patch.Config == nil && patch.VersionPolicy == "" && patch.PluginVersion == nil {
			return nil
		}
	}
	if patch.VersionPolicy == "pinned" && patch.PluginVersion == nil {
		if p.PluginVersion == nil {
			return fmt.Errorf("switching %q to pinned requires pluginVersion", p.PluginKey)
		}
		patch.PluginVersion = p.PluginVersion
	}
	plan.bindings = append(plan.bindings, change)
	plan.actions = append(plan.actions, action+" binding "+p.PluginKey)
	return nil
}

func (plan *agentPlan) execute(c *api.Client, revision string, dryRun bool) error {
	// 每个预检都基于同一个已持久化版本，不能将预检投影当作下一次 CAS 的依据。
	advance := func(saved *api.Agent, err error) error {
		if err != nil {
			return err
		}
		if !dryRun {
			revision = saved.ConfigVersion.ID
		}
		return nil
	}
	req := plan.update
	if len(plan.scalars) != 0 {
		if revision == "" {
			return fmt.Errorf("cannot update without configVersion.id")
		}
		req.ExpectedConfigVersionID, req.RequestID, req.DryRun = revision, agentRequestID(""), dryRun
		if err := advance(c.UpdateAgent(req)); err != nil {
			return err
		}
	}
	for i := range plan.bindings {
		if revision == "" {
			return fmt.Errorf("cannot change binding without configVersion.id")
		}
		p := plan.bindings[i].patch
		p.AppKey, p.AgentKey = req.AppKey, req.Key
		p.ExpectedConfigVersionID, p.RequestID, p.DryRun = revision, agentRequestID(""), dryRun
		var err error
		if plan.bindings[i].remove {
			err = advance(c.DeleteBinding(p.BindingMutation))
		} else {
			err = advance(c.PatchBinding(p))
		}
		if err != nil {
			return err
		}
	}
	if plan.postEnable != nil {
		if revision == "" {
			return fmt.Errorf("cannot enable agent without configVersion.id")
		}
		enableReq := api.UpdateAgentRequest{
			Key:                     req.Key,
			AppKey:                  req.AppKey,
			Status:                  plan.postEnable,
			ExpectedConfigVersionID: revision,
			RequestID:               agentRequestID(""),
			DryRun:                  dryRun,
		}
		if err := advance(c.UpdateAgent(enableReq)); err != nil {
			return err
		}
	}
	return nil
}
