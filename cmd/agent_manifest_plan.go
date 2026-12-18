// Agent 计划只包含漂移的标量和单绑定操作。先完成整份 Agent 的消歧，再按回执串联版本。
package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/qfeius/makecli/internal/api"
)

type bindingChange struct {
	patch            api.BindingPatch
	remove           bool
	skillKey         string
	action           string
	declOrder        int
	dependsOnRemoval bool
}

type plannedBindingOp struct {
	declOrder int
	isPending bool
	isAdd     bool
	isRemove  bool
	action    string
	change    bindingChange
}

type agentPlan struct {
	update         api.UpdateAgentRequest
	scalars        []string
	bindings       []bindingChange
	postEnable     *string
	actions        []string
	previewActions []string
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
		req, err := createFromManifest(c, target, a, plugins, pending)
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
	plan, err := planAgentUpdate(a, current, plugins, pending, target.firstPublishSkills)
	if err != nil {
		return d, err
	}
	if len(plan.actions) == 0 {
		return d, nil
	}
	detailActions := plan.actions
	if mode == manifestPreview {
		detailActions = plan.previewActions
	}
	d.Status, d.Detail = diffChanged, strings.Join(detailActions, ", ")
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

// validConfigVersionID 校验远端配置版本 ID 满足公开契约对 expectedConfigVersionId 的长度与非空白约束（1..128 字符，^\S+$）。
func validConfigVersionID(id string) bool {
	n := utf8.RuneCountInString(id)
	if n < 1 || n > 128 {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// resolveRemotePluginType 查询并缓存远端插件的真实类型（如 model/toolset/channel/skill），供新建 Agent 校验启用模型数量。
func resolveRemotePluginType(c *api.Client, target *manifestTarget, pluginKey string, version *int) (string, error) {
	ver := 0
	if version != nil {
		ver = *version
	}
	cacheKey := fmt.Sprintf("%s@%d", pluginKey, ver)
	if target != nil && target.pluginTypes != nil {
		if t, ok := target.pluginTypes[cacheKey]; ok {
			return t, nil
		}
	}
	remote, err := c.GetPlugin(target.beta, pluginKey, ver)
	if err != nil {
		return "", err
	}
	if target != nil {
		if target.pluginTypes == nil {
			target.pluginTypes = make(map[string]string)
		}
		target.pluginTypes[cacheKey] = remote.Type
	}
	return remote.Type, nil
}

// validatePendingBinding 对尚未分配远端 pluginKey 的同批新 Skill 绑定执行全部可本地判定的约束校验。
// 首次发布（无远端 pluginKey 与锁映射）的 Skill 初始版本恒为 1，无论显式或隐式指定版本均拒绝非 1 版本，
// 且标准 Skill 包采用 additionalProperties:false 的空配置 Schema，拒绝非空 config 对象。
func validatePendingBinding(p manifestBinding, firstPublish bool) error {
	if p.State == "absent" {
		return nil
	}
	if p.VersionPolicy == "pinned" && p.PluginVersion == nil {
		return fmt.Errorf("new pinned binding %q requires pluginVersion", p.SkillKey)
	}
	if firstPublish && p.PluginVersion != nil && *p.PluginVersion != 1 {
		return fmt.Errorf("first-time skill %q starts at version 1 and cannot be pinned to version %d", p.SkillKey, *p.PluginVersion)
	}
	probe := p.CreateAgentPlugin
	probe.PluginKey = p.SkillKey
	if probe.Config == nil {
		probe.Config = map[string]any{}
	}
	if err := validatePluginInput(probe); err != nil {
		return err
	}
	if firstPublish && len(p.Config) > 0 {
		return fmt.Errorf("first-time skill %q accepts only an empty config object", p.SkillKey)
	}
	return nil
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
func preflightAgentBeforeSkills(a *agentManifest, plannedSkills map[string]string, firstPublish map[string]bool) error {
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
				if err := validatePendingBinding(p, firstPublish[p.SkillKey]); err != nil {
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
// （获取当前 Agent 状态、校验配置版本前置条件与完整更新/创建计划及执行期峰值绑定容量），
// 避免已有 Agent 缺少 configVersion.id、满 32 绑定或创建条件/版本非法时先发布 Skill 并写锁后再失败。
func preflightRemoteAgentBeforeSkills(c *api.Client, target *manifestTarget, a *agentManifest, plannedSkills map[string]string) error {
	view := &manifestTarget{
		beta:               target.beta,
		scope:              target.scope,
		skills:             plannedSkills,
		verifiedSkills:     target.verifiedSkills,
		firstPublishSkills: target.firstPublishSkills,
		pluginTypes:        target.pluginTypes,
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
		_, err = createFromManifest(c, view, a, plugins, pending)
		return err
	}
	plan, err := planAgentUpdate(a, current, plugins, pending, view.firstPublishSkills)
	if err != nil {
		return err
	}
	if len(plan.actions) > 0 && !validConfigVersionID(current.ConfigVersion.ID) {
		return fmt.Errorf("cannot update agent %q without valid configVersion.id", current.Key)
	}
	return nil
}

func resolveManifestBindings(c *api.Client, a *agentManifest, target *manifestTarget) ([]manifestBinding, []manifestBinding, []string, error) {
	var plugins []manifestBinding
	var pending []manifestBinding
	var skillKeys []string
	seen := make(map[string]bool)
	seenPending := make(map[string]bool)
	for i, p := range a.plugins {
		p.declOrder = i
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
				if err := validatePendingBinding(p, target.firstPublishSkills[p.SkillKey]); err != nil {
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

func createFromManifest(c *api.Client, target *manifestTarget, a *agentManifest, plugins, pending []manifestBinding) (api.CreateAgentRequest, error) {
	app := ""
	var firstPublish map[string]bool
	if target != nil {
		app = target.beta
		firstPublish = target.firstPublishSkills
	}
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
	modelsEnabled := 0
	if a.Model != nil {
		modelsEnabled++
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
		if err := validatePluginInput(p.CreateAgentPlugin); err != nil {
			return req, err
		}
		if p.SkillKey == "" && (p.Enabled == nil || *p.Enabled) {
			if p.PluginKey == "make_model" {
				modelsEnabled++
			} else if c != nil && target != nil {
				pluginType, err := resolveRemotePluginType(c, target, p.PluginKey, p.PluginVersion)
				if err != nil {
					return req, fmt.Errorf("verify plugin %q type before creating agent %q: %w", p.PluginKey, a.key, err)
				}
				if pluginType == "model" {
					modelsEnabled++
				}
			}
		}
		req.Plugins = append(req.Plugins, p.CreateAgentPlugin)
	}
	pendingActive := 0
	for _, p := range pending {
		if err := validatePendingBinding(p, firstPublish[p.SkillKey]); err != nil {
			return req, err
		}
		if p.State != "absent" {
			pendingActive++
		}
	}
	if len(req.Plugins)+pendingActive > maxAgentPluginBindings {
		return req, fmt.Errorf("AgentCreate supports at most %d bindings", maxAgentPluginBindings)
	}
	if modelsEnabled != 1 {
		return req, fmt.Errorf("new agent %q requires exactly one enabled model plugin (found %d)", a.key, modelsEnabled)
	}
	for i := range req.Plugins {
		if err := validatePluginInput(req.Plugins[i]); err != nil {
			return req, err
		}
	}
	return req, nil
}

func planAgentUpdate(a *agentManifest, current *api.Agent, plugins, pending []manifestBinding, firstPublish map[string]bool) (*agentPlan, error) {
	if current.Plugins == nil && (a.Model != nil || len(plugins) > 0 || len(pending) > 0) {
		return nil, fmt.Errorf("cannot plan binding changes for agent %q: remote plugins list is missing", current.Key)
	}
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

	var ops []plannedBindingOp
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
			change := bindingChange{patch: patch, action: "update model", declOrder: -1}
			ops = append(ops, plannedBindingOp{declOrder: -1, action: change.action, change: change})
		}
	}
	for i := range plugins {
		change, changed, err := planBindingChange(current, &plugins[i])
		if err != nil {
			return nil, err
		}
		if !changed {
			continue
		}
		ops = append(ops, plannedBindingOp{
			declOrder: change.declOrder,
			isAdd:     !change.remove && change.patch.BindingID == "",
			isRemove:  change.remove,
			action:    change.action,
			change:    change,
		})
	}
	for _, p := range pending {
		if err := validatePendingBinding(p, firstPublish[p.SkillKey]); err != nil {
			return nil, err
		}
		if p.State != "absent" {
			ops = append(ops, plannedBindingOp{
				declOrder: p.declOrder,
				isPending: true,
				isAdd:     true,
				action:    "bind " + p.SkillKey + " (local plan only: awaiting Skill publication)",
			})
		}
	}
	// 先按清单原始声明顺序排列（使 pending Skill 与普通新增绑定在 diff/dry-run/apply 中顺序完全一致），
	// 再仅在实际容量不足（running + 1 > 32）时按最小必要原则提前后续最早的删除，避免容量充足时新增失败误删旧绑定。
	slices.SortStableFunc(ops, func(x, y plannedBindingOp) int {
		return cmp.Compare(x.declOrder, y.declOrder)
	})
	running := len(current.Plugins)
	used := make([]bool, len(ops))
	ordered := make([]plannedBindingOp, 0, len(ops))
	for i := 0; i < len(ops); i++ {
		if used[i] {
			continue
		}
		op := ops[i]
		if op.isAdd {
			for running+1 > maxAgentPluginBindings {
				remIdx := -1
				for j := i + 1; j < len(ops); j++ {
					if !used[j] && ops[j].isRemove {
						remIdx = j
						break
					}
				}
				if remIdx < 0 {
					return nil, fmt.Errorf("agent supports at most %d bindings", maxAgentPluginBindings)
				}
				used[remIdx] = true
				ordered = append(ordered, ops[remIdx])
				running--
			}
			running++
		} else if op.isRemove {
			running--
		}
		used[i] = true
		ordered = append(ordered, op)
	}

	// 停用操作优先随标量先行执行；启用操作若有绑定变更（含待发布 Skill 绑定），延后至全部绑定成功后再执行，防止绑定失败留下已启用的旧配置。
	if a.Status != nil && *a.Status != current.Status {
		if *a.Status == "enabled" && len(ordered) > 0 {
			plan.postEnable = a.Status
		} else {
			req.Status = field("status", a.Status, current.Status)
		}
	}
	if len(plan.scalars) > 0 {
		scalarAction := "update " + strings.Join(plan.scalars, "/")
		plan.actions = append(plan.actions, scalarAction)
		plan.previewActions = append(plan.previewActions, scalarAction)
	}
	persistedFull := len(current.Plugins) >= maxAgentPluginBindings
	for _, op := range ordered {
		if !op.isPending {
			if op.isAdd && persistedFull {
				op.change.dependsOnRemoval = true
			}
			plan.bindings = append(plan.bindings, op.change)
			plan.actions = append(plan.actions, op.action)
			if op.change.dependsOnRemoval {
				plan.previewActions = append(plan.previewActions, op.action+" (local plan only: depends on prior binding removal)")
			} else {
				plan.previewActions = append(plan.previewActions, op.action)
			}
			continue
		}
		plan.actions = append(plan.actions, op.action)
		plan.previewActions = append(plan.previewActions, op.action)
	}
	if plan.postEnable != nil {
		plan.actions = append(plan.actions, "update status")
		plan.previewActions = append(plan.previewActions, "update status")
	}
	return plan, nil
}

func planBindingChange(a *api.Agent, p *manifestBinding) (bindingChange, bool, error) {
	var existing *api.AgentPlugin
	for i := range a.Plugins {
		b := &a.Plugins[i]
		if b.PluginKey != p.PluginKey {
			continue
		}
		if existing != nil {
			return bindingChange{}, false, fmt.Errorf("ambiguous: multiple bindings for %q", p.PluginKey)
		}
		if b.ID == "" {
			return bindingChange{}, false, fmt.Errorf("missing bindingId for %q", p.PluginKey)
		}
		existing = b
	}
	change := bindingChange{remove: p.State == "absent", skillKey: p.SkillKey, declOrder: p.declOrder}
	patch := &change.patch
	action := "update"
	switch {
	case change.remove:
		if existing == nil {
			return bindingChange{}, false, nil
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
				return bindingChange{}, false, fmt.Errorf("writeOnly fields are not allowed in manifest configuration")
			}
			if !agentConfigDeepEqual(p.Config, cleanConfig(existing.Config, "", existing)) {
				patch.Config = &p.Config
			}
		}
		if patch.Enabled == nil && patch.Config == nil && patch.VersionPolicy == "" && patch.PluginVersion == nil {
			return bindingChange{}, false, nil
		}
	}
	if patch.VersionPolicy == "pinned" && patch.PluginVersion == nil {
		if p.PluginVersion == nil {
			return bindingChange{}, false, fmt.Errorf("switching %q to pinned requires pluginVersion", p.PluginKey)
		}
		patch.PluginVersion = p.PluginVersion
	}
	change.action = action + " binding " + p.PluginKey
	return change, true, nil
}

func (plan *agentPlan) execute(c *api.Client, lock *skillLock, scope, revision string, dryRun bool) error {
	req := plan.update
	if len(plan.actions) > 0 && !validConfigVersionID(revision) {
		return fmt.Errorf("cannot update agent %q without valid configVersion.id", req.Key)
	}
	// 每个预检都基于同一个已持久化版本，不能将预检投影当作下一次 CAS 的依据。
	advance := func(saved *api.Agent, err error) error {
		if err != nil {
			return err
		}
		if !dryRun {
			if !validConfigVersionID(saved.ConfigVersion.ID) {
				return fmt.Errorf("agent %q response has invalid or missing configVersion.id", req.Key)
			}
			revision = saved.ConfigVersion.ID
		}
		return nil
	}
	if len(plan.scalars) != 0 {
		if !validConfigVersionID(revision) {
			return fmt.Errorf("cannot update without valid configVersion.id")
		}
		req.ExpectedConfigVersionID, req.RequestID, req.DryRun = revision, agentRequestID(""), dryRun
		if err := advance(c.UpdateAgent(req)); err != nil {
			return err
		}
	}
	for i := range plan.bindings {
		// 远端已满 32 条绑定时，新增依赖同批先执行的删除释放槽位；
		// dry-run 删除不改变服务端持久化状态，跳过该依赖性新增的独立远端预检调用，保留正式 apply 的真实执行。
		if dryRun && plan.bindings[i].dependsOnRemoval {
			continue
		}
		if !validConfigVersionID(revision) {
			return fmt.Errorf("cannot change binding without valid configVersion.id")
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
		if !validConfigVersionID(revision) {
			return fmt.Errorf("cannot enable agent without valid configVersion.id")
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
