// Agent 计划只包含漂移的标量和单绑定操作。先完成整份 Agent 的消歧，再按回执串联版本。
package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/qfeius/makecli/internal/api"
)

type bindingChange struct {
	patch    api.BindingPatch
	remove   bool
	skillKey string
	action   string
}

type agentPlan struct {
	update     api.UpdateAgentRequest
	scalars    []string
	bindings   []bindingChange
	postEnable *string
	actions    []string
}

func reconcileAgent(c *api.Client, lock *skillLock, target *manifestTarget, a *agentManifest, mode manifestMode) (AgentDiff, error) {
	d := AgentDiff{Key: a.key, Status: diffUnchanged}
	plugins, pending, skillKeys, err := resolveManifestBindings(c, a, target)
	if err != nil {
		return d, err
	}
	current, err := c.GetAgent(a.key, target.beta)
	if err != nil {
		// 只允许完整解析且 HTTP/code/reason 一致的真实业务 404 进入二次消歧；
		// 因平台网关/路由/应用解析层同样返回 404/not_found，必须再经 ListAgents 确认路由与应用可用且目标确实不存在。
		var remote *api.AgentError
		if !errors.As(err, &remote) || !remote.IsNotFound() || remote.HTTPStatus != 404 {
			return d, err
		}
		if err := confirmAgentAbsent(c, target.beta, a.key); err != nil {
			return d, err
		}
		req, err := createFromManifest(a, target.beta, plugins, pending)
		if err != nil {
			return d, err
		}
		d.Status, d.Detail = diffAdded, "create"
		if pendingActions := formatPendingBindings(pending); len(pendingActions) > 0 {
			d.Detail += ", " + strings.Join(pendingActions, ", ")
		}
		switch mode {
		case manifestPreview:
			// Wave 1A AgentCreate 禁止 dryRun，调用即真实落库。
			d.Detail += " (local plan only: AgentCreate does not support dryRun)"
		case manifestApply:
			if err := verifyAgentLockMappings(lock, target.scope, skillKeys); err != nil {
				return d, err
			}
			_, err = c.CreateAgent(req)
			return d, err
		}
		return d, nil
	}
	plan, err := planAgentUpdate(a, current, plugins, pending)
	if err != nil {
		return d, err
	}
	if len(plan.actions) == 0 {
		return d, nil
	}
	d.Status, d.Detail = diffChanged, strings.Join(plan.actions, ", ")
	if mode != manifestDiff {
		err = plan.execute(c, lock, target.scope, current.ConfigVersion.ID, mode == manifestPreview)
	}
	return d, err
}

func confirmAgentAbsent(c *api.Client, appKey, agentKey string) error {
	filter := fmt.Sprintf("appKey == %s && key == %s", celString(appKey), celString(agentKey))
	if err := c.ConfirmAgentAbsent(appKey, agentKey, filter); err != nil {
		return fmt.Errorf("cannot confirm agent %q absence in %q before creation: %w", agentKey, appKey, err)
	}
	return nil
}

func verifyAgentLockMappings(lock *skillLock, scope string, skillKeys []string) error {
	if lock == nil || scope == "" {
		return nil
	}
	for _, sk := range skillKeys {
		if sk == "" {
			continue
		}
		if err := lock.checkUnchanged(scope, sk); err != nil {
			return err
		}
	}
	return nil
}

// validatePendingBinding 对尚未分配远端 pluginKey 的同批新 Skill 绑定执行全部可本地判定的约束校验。
func validatePendingBinding(p manifestBinding) error {
	if p.State == "absent" {
		return nil
	}
	if p.VersionPolicy == "pinned" && p.PluginVersion == nil {
		return fmt.Errorf("new pinned binding %q requires pluginVersion", p.SkillKey)
	}
	probe := p.CreateAgentPlugin
	probe.PluginKey = p.SkillKey
	if probe.Config == nil {
		probe.Config = map[string]any{}
	}
	return validatePluginInput(probe)
}

func formatPendingBindings(pending []manifestBinding) []string {
	actions := make([]string, 0, len(pending))
	for _, p := range pending {
		if p.State != "absent" {
			actions = append(actions, "bind "+p.SkillKey+" (local plan only: awaiting Skill publication)")
		}
	}
	return actions
}

// preflightAgentBeforeSkills 在真实发布任何同批 Skill 之前完成全部确定性本地校验
// （skillKey 映射可达性、待发布 Skill 的 pinned/pluginVersion 与配置校验、键冲突与 32 绑定上限），
// 防止非法 Agent 清单导致同批 Skill 先发布并写锁后再失败。
func preflightAgentBeforeSkills(a *agentManifest, plannedSkills map[string]string) error {
	seenPlugin := make(map[string]bool)
	seenSkill := make(map[string]bool)
	activeCount := 0
	if a.Model != nil {
		activeCount++
	}
	for _, p := range a.plugins {
		if p.SkillKey != "" {
			key, ok := plannedSkills[p.SkillKey]
			if !ok {
				return fmt.Errorf("unmapped skillKey %q: supply Make.AgentSkill or the matching scoped lock", p.SkillKey)
			}
			if key == "" {
				if seenSkill[p.SkillKey] {
					return fmt.Errorf("duplicate or conflicting binding for %q", p.SkillKey)
				}
				seenSkill[p.SkillKey] = true
				if err := validatePendingBinding(p); err != nil {
					return err
				}
				if p.State != "absent" {
					activeCount++
				}
				continue
			}
			p.PluginKey = key
		}
		if seenPlugin[p.PluginKey] || a.Model != nil && p.PluginKey == "make_model" {
			return fmt.Errorf("duplicate or conflicting binding for %q", p.PluginKey)
		}
		seenPlugin[p.PluginKey] = true
		if p.State != "absent" {
			activeCount++
		}
	}
	if activeCount > maxAgentPluginBindings {
		return fmt.Errorf("agent supports at most %d bindings", maxAgentPluginBindings)
	}
	return nil
}

// preflightRemoteAgentBeforeSkills 在正式发布任何同批 Skill 之前对每个 Agent 执行只读远端预检
// （获取当前 Agent 状态、计算完整更新/创建计划及执行期峰值绑定容量），避免已有 Agent 满 32 绑定或配置/版本非法时先发布 Skill 并写锁后再失败。
func preflightRemoteAgentBeforeSkills(c *api.Client, target *manifestTarget, a *agentManifest, plannedSkills map[string]string) error {
	view := &manifestTarget{
		beta:           target.beta,
		scope:          target.scope,
		skills:         plannedSkills,
		verifiedSkills: target.verifiedSkills,
	}
	plugins, pending, _, err := resolveManifestBindings(c, a, view)
	if err != nil {
		return err
	}
	current, err := c.GetAgent(a.key, target.beta)
	if err != nil {
		var remote *api.AgentError
		if !errors.As(err, &remote) || !remote.IsNotFound() || remote.HTTPStatus != 404 {
			return err
		}
		if err := confirmAgentAbsent(c, target.beta, a.key); err != nil {
			return err
		}
		_, err = createFromManifest(a, target.beta, plugins, pending)
		return err
	}
	_, err = planAgentUpdate(a, current, plugins, pending)
	return err
}

func resolveManifestBindings(c *api.Client, a *agentManifest, target *manifestTarget) ([]manifestBinding, []manifestBinding, []string, error) {
	var plugins []manifestBinding
	var pending []manifestBinding
	var skillKeys []string
	seen := make(map[string]bool)
	seenPending := make(map[string]bool)
	for _, p := range a.plugins {
		if p.SkillKey != "" {
			key, ok := target.skills[p.SkillKey]
			if !ok {
				return nil, nil, nil, fmt.Errorf("unmapped skillKey %q: supply Make.AgentSkill or the matching scoped lock", p.SkillKey)
			}
			if key == "" {
				// 预检不会分配 pluginKey，不能发送占位键或猜测同名插件，但仍保留结构化声明并执行全部可本地判定的校验。
				if seenPending[p.SkillKey] {
					return nil, nil, nil, fmt.Errorf("duplicate or conflicting binding for %q", p.SkillKey)
				}
				seenPending[p.SkillKey] = true
				if err := validatePendingBinding(p); err != nil {
					return nil, nil, nil, err
				}
				pending = append(pending, p)
				continue
			}
			// 仅从锁文件解析出的 skillKey 必须先核验远端资源类型确实为 skill，防止误绑或误解绑普通/渠道插件。
			if !target.verifiedSkills[p.SkillKey] {
				remote, err := c.GetPlugin(target.beta, key, 0)
				if err != nil {
					return nil, nil, nil, fmt.Errorf("verify skillKey %q mapping %q: %w", p.SkillKey, key, err)
				}
				if remote.Type != "skill" {
					return nil, nil, nil, fmt.Errorf("skillKey %q lock mapping %q points to non-skill plugin type %q", p.SkillKey, key, remote.Type)
				}
				target.verifiedSkills[p.SkillKey] = true
			}
			p.PluginKey = key
			skillKeys = append(skillKeys, p.SkillKey)
		}
		if seen[p.PluginKey] || a.Model != nil && p.PluginKey == "make_model" {
			return nil, nil, nil, fmt.Errorf("duplicate or conflicting binding for %q", p.PluginKey)
		}
		seen[p.PluginKey] = true
		plugins = append(plugins, p)
	}
	return plugins, pending, skillKeys, nil
}

func createFromManifest(a *agentManifest, app string, plugins, pending []manifestBinding) (api.CreateAgentRequest, error) {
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
	pendingActive := 0
	for _, p := range pending {
		if err := validatePendingBinding(p); err != nil {
			return req, err
		}
		if p.State != "absent" {
			pendingActive++
		}
	}
	if len(req.Plugins)+pendingActive > maxAgentPluginBindings {
		return req, fmt.Errorf("AgentCreate supports at most %d bindings", maxAgentPluginBindings)
	}
	for i := range req.Plugins {
		if err := validatePluginInput(req.Plugins[i]); err != nil {
			return req, err
		}
	}
	return req, nil
}

func planAgentUpdate(a *agentManifest, current *api.Agent, plugins, pending []manifestBinding) (*agentPlan, error) {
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
			plan.bindings = append(plan.bindings, bindingChange{patch: patch, action: "update model"})
		}
	}
	for i := range plugins {
		if err := plan.addBinding(current, &plugins[i]); err != nil {
			return nil, err
		}
	}
	pendingActive := 0
	for _, p := range pending {
		if err := validatePendingBinding(p); err != nil {
			return nil, err
		}
		if p.State != "absent" {
			pendingActive++
		}
	}
	// 稳定排序绑定变更：已有绑定更新 -> 删除释放槽位 -> 新增绑定，防止满 32 绑定时先增后删触发瞬时超限。
	if len(plan.bindings) > 1 {
		var updates, removals, additions []bindingChange
		for _, c := range plan.bindings {
			switch {
			case c.remove:
				removals = append(removals, c)
			case c.patch.BindingID == "":
				additions = append(additions, c)
			default:
				updates = append(updates, c)
			}
		}
		plan.bindings = append(append(updates, removals...), additions...)
	}
	// 按真实执行顺序逐步核验峰值绑定容量（包含待发布新 Skill 绑定）。
	runningBindings := len(current.Plugins)
	for i := range plan.bindings {
		switch {
		case plan.bindings[i].remove:
			runningBindings--
		case plan.bindings[i].patch.BindingID == "":
			runningBindings++
			if runningBindings > maxAgentPluginBindings {
				return nil, fmt.Errorf("agent supports at most %d bindings", maxAgentPluginBindings)
			}
		}
	}
	if runningBindings+pendingActive > maxAgentPluginBindings {
		return nil, fmt.Errorf("agent supports at most %d bindings", maxAgentPluginBindings)
	}

	// 停用操作优先随标量先行执行；启用操作若有绑定变更（含待发布 Skill 绑定），延后至全部绑定成功后再执行，防止绑定失败留下已启用的旧配置。
	if a.Status != nil && *a.Status != current.Status {
		if *a.Status == "enabled" && (len(plan.bindings) > 0 || pendingActive > 0) {
			plan.postEnable = a.Status
		} else {
			req.Status = field("status", a.Status, current.Status)
		}
	}
	if len(plan.scalars) > 0 {
		plan.actions = append(plan.actions, "update "+strings.Join(plan.scalars, "/"))
	}
	for i := range plan.bindings {
		plan.actions = append(plan.actions, plan.bindings[i].action)
	}
	plan.actions = append(plan.actions, formatPendingBindings(pending)...)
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
	change := bindingChange{remove: p.State == "absent", skillKey: p.SkillKey}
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
			if !agentConfigDeepEqual(p.Config, cleanConfig(p.Config, "", existing)) {
				return fmt.Errorf("writeOnly fields are not allowed in manifest configuration")
			}
			if !agentConfigDeepEqual(p.Config, cleanConfig(existing.Config, "", existing)) {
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
	change.action = action + " binding " + p.PluginKey
	plan.bindings = append(plan.bindings, change)
	return nil
}

func (plan *agentPlan) execute(c *api.Client, lock *skillLock, scope, revision string, dryRun bool) error {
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
		if !dryRun && plan.bindings[i].skillKey != "" {
			if err := verifyAgentLockMappings(lock, scope, []string{plan.bindings[i].skillKey}); err != nil {
				return err
			}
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
