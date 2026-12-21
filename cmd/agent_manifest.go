// diff 和 apply 共享清单校验、Beta 目标解析和变更计划。只处理声明的 Agent/Skill，不枚举远端资源。
package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qfeius/makecli/internal/api"
)

// manifestOptions 由命令实例持有。整个批次通过本地检查后才启动任何网络操作（包括版本检查）。
type manifestOptions struct {
	lockFile        string
	dryRun          bool
	afterValidation func(string)
}

type manifestMode uint8

const (
	manifestDiff manifestMode = iota
	manifestPreview
	manifestApply
)

type AgentDiff struct {
	CandidateDigest string `json:"candidateDigest,omitempty"`
	RemoteDigest    string `json:"remoteDigest,omitempty"`
	RemoteVersion   int    `json:"remoteVersion,omitempty"`
	*SkillFileChanges
	Key    string `json:"key"`
	AppKey string `json:"appKey,omitempty"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type AgentSkillDiff = AgentDiff

type agentBatch struct {
	skills []skillManifest
	agents []agentManifest
	lock   *skillLock
}

func manifestBase(path string) (base, project string, err error) {
	base, err = filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(base)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() {
		base = filepath.Dir(base)
	}
	for dir := base; ; dir = filepath.Dir(dir) {
		if fileExists(filepath.Join(dir, appDSLPath)) {
			return dir, filepath.Join(dir, appDSLPath), nil
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	return base, appDSLPath, nil
}

func prepareAgentBatch(resources []ResourceManifest, path, lockFile string, dryRun bool) ([]ResourceManifest, *agentBatch, error) {
	if dryRun && slices.ContainsFunc(resources, func(m ResourceManifest) bool { return !isAgentManifest(m.Type) }) {
		return nil, nil, fmt.Errorf("--dry-run currently supports only Make.Agent and Make.AgentSkill")
	}
	if !slices.ContainsFunc(resources, func(m ResourceManifest) bool { return isAgentManifest(m.Type) }) {
		return resources, nil, nil
	}
	base, project, err := manifestBase(path)
	if err != nil {
		return nil, nil, err
	}
	if lockFile == "" {
		lockFile = filepath.Join(base, ".make", "agent-skills.lock.json")
	}
	var legacy []ResourceManifest
	var apps []string
	for _, m := range resources {
		if !isAgentManifest(m.Type) {
			legacy = append(legacy, m)
		}
		if m.Type == "Make.App" {
			apps = append(apps, m.Key)
		}
	}
	var batch agentBatch
	seen := map[[3]string]bool{}
	usesLock := false
	for _, m := range resources {
		if !isAgentManifest(m.Type) {
			continue
		}
		if m.AppKey == "" {
			switch len(apps) {
			case 0:
				m.AppKey, err = appKeyFromManifest(project)
				if err != nil {
					return nil, nil, fmt.Errorf("%s %q: specify appKey or supply Make.App: %w", m.Type, m.Key, err)
				}
			case 1:
				m.AppKey = apps[0]
			default:
				return nil, nil, fmt.Errorf("multiple Make.App manifests: specify appKey for %s %q", m.Type, m.Key)
			}
		}
		if err := validAgentAppKey(m.AppKey); err != nil {
			return nil, nil, err
		}
		id := [3]string{m.Type, m.AppKey, m.Key}
		if seen[id] || !validPluginKey(m.Key) {
			return nil, nil, fmt.Errorf("invalid or duplicate %s key %q in %q", m.Type, m.Key, m.AppKey)
		}
		seen[id] = true
		if m.Type == agentSkillType {
			s, err := parseSkillManifest(m, lockFile)
			if err != nil {
				return nil, nil, fmt.Errorf("Make.AgentSkill %q: %w", m.Key, err)
			}
			batch.skills = append(batch.skills, s)
			usesLock = true
		} else {
			a, err := parseAgentManifest(m)
			if err != nil {
				return nil, nil, fmt.Errorf("Make.Agent %q: %w", m.Key, err)
			}
			batch.agents = append(batch.agents, a)
			usesLock = usesLock || slices.ContainsFunc(a.plugins, func(p manifestBinding) bool { return p.SkillKey != "" })
		}
	}
	if usesLock {
		batch.lock, err = loadSkillLock(lockFile)
		if err != nil {
			return nil, nil, err
		}
	}
	return legacy, &batch, nil
}

type manifestTarget struct {
	beta, scope string
	// 空值表示同批新 Skill 尚无远端 key。只允许在 diff 或预检计划中使用。
	skills             map[string]string
	verifiedSkills     map[string]bool
	firstPublishSkills map[string]bool
	pluginTypes        map[string]string
}

func resolveManifestTarget(c *api.Client, endpoint clientEndpoint, app string, lock *skillLock) (*manifestTarget, error) {
	meta, err := c.GetApp(app)
	if err != nil {
		return nil, err
	}
	role, hasRole := meta.Meta["appRole"]
	if meta.Key != app || hasRole && role != api.RoleBeta && role != api.RoleProd {
		return nil, fmt.Errorf("unexpected Meta app or role for %q", app)
	}
	beta, err := meta.KeyForEnv(api.EnvBeta)
	if err != nil {
		return nil, err
	}
	if meta.Role() != api.RoleBeta && beta == app || strings.TrimSpace(beta) != beta || validAgentAppKey(beta) != nil {
		return nil, fmt.Errorf("invalid beta pairing for %q", app)
	}
	target := &manifestTarget{
		beta:               beta,
		skills:             make(map[string]string),
		verifiedSkills:     make(map[string]bool),
		firstPublishSkills: make(map[string]bool),
		pluginTypes:        make(map[string]string),
	}
	if lock != nil {
		scopeMeta := meta
		// 若无租户提示而仅依赖 appID 构造锁作用域，必须统一使用实际 Beta 实例的 appID，
		// 避免主应用（prod）与 Beta 应用在同一批次中因各自 appID 不同而得到不一致的锁作用域。
		if meta.Role() != api.RoleBeta && endpoint.tenant == "" && !hasTenantHint(meta) {
			if appID, ok := meta.Meta["appID"].(string); ok && appID != "" {
				betaMeta, bErr := c.GetApp(beta)
				if bErr != nil {
					return nil, fmt.Errorf("resolve beta app %q scope: %w", beta, bErr)
				}
				if betaMeta.Key != beta || betaMeta.Role() != api.RoleBeta || (betaMeta.PairAppKey() != "" && betaMeta.PairAppKey() != app) {
					return nil, fmt.Errorf("unexpected beta app metadata for %q", beta)
				}
				scopeMeta = betaMeta
			}
		}
		target.scope, err = skillScope(c, endpoint, scopeMeta, beta)
		if err != nil {
			return nil, err
		}
		for k, entry := range lock.Scopes[target.scope] {
			target.skills[k] = entry.PluginKey
		}
	}
	return target, nil
}

func hasTenantHint(meta *api.App) bool {
	if meta == nil {
		return false
	}
	for _, field := range []string{"tenantID", "tenantId"} {
		if value, ok := meta.Meta[field].(string); ok && value != "" {
			return true
		}
	}
	return false
}

// 比较只累加结果，预检仅执行契约支持的 dryRun。真实应用前先完成全部远端目标解析与去重，再依次发布 Skill 并解析绑定。
func (b *agentBatch) reconcile(ctx context.Context, c *api.Client, endpoint clientEndpoint, result *DiffResult, dryRun bool) error {
	mode := manifestApply
	if result != nil {
		mode = manifestDiff
	} else if dryRun {
		mode = manifestPreview
	}
	targetsByApp := make(map[string]*manifestTarget)
	targetsByBeta := make(map[string]*manifestTarget)
	resolve := func(app string) (*manifestTarget, error) {
		if t := targetsByApp[app]; t != nil {
			return t, nil
		}
		t, err := resolveManifestTarget(c, endpoint, app, b.lock)
		if err != nil {
			return nil, err
		}
		if existing := targetsByBeta[t.beta]; existing != nil {
			if existing.scope != t.scope {
				return nil, fmt.Errorf("inconsistent Skill lock scope for beta app %q (%q vs %q)", t.beta, existing.scope, t.scope)
			}
			targetsByApp[app] = existing
			return existing, nil
		}
		targetsByApp[app] = t
		targetsByBeta[t.beta] = t
		return t, nil
	}

	// 写入前完成全部目标 Beta 身份解析，并对实际远端对象统一去重。
	skillTargets := make([]*manifestTarget, len(b.skills))
	seenSkillLogical := make(map[[2]string]bool, len(b.skills))
	seenSkillRemote := make(map[[2]string]string, len(b.skills))
	for i := range b.skills {
		s := &b.skills[i]
		target, err := resolve(s.app)
		if err != nil {
			return err
		}
		skillTargets[i] = target
		logicalID := [2]string{target.beta, s.key}
		if seenSkillLogical[logicalID] {
			return fmt.Errorf("duplicate Make.AgentSkill %q targeting beta app %q", s.key, target.beta)
		}
		seenSkillLogical[logicalID] = true
		if remoteKey := firstNonEmpty(s.pluginKey, target.skills[s.key]); remoteKey != "" {
			remoteID := [2]string{target.beta, remoteKey}
			if prev, exists := seenSkillRemote[remoteID]; exists {
				return fmt.Errorf("duplicate Make.AgentSkill remote target %q in beta app %q (declared by %q and %q)", remoteKey, target.beta, prev, s.key)
			}
			seenSkillRemote[remoteID] = s.key
		}
	}
	agentTargets := make([]*manifestTarget, len(b.agents))
	seenAgentRemote := make(map[[2]string]bool, len(b.agents))
	for i := range b.agents {
		a := &b.agents[i]
		target, err := resolve(a.app)
		if err != nil {
			return err
		}
		agentTargets[i] = target
		remoteID := [2]string{target.beta, a.key}
		if seenAgentRemote[remoteID] {
			return fmt.Errorf("duplicate Make.Agent %q targeting beta app %q", a.key, target.beta)
		}
		seenAgentRemote[remoteID] = true
	}

	// 在正式发布任何 Skill 之前，按当前锁映射与同批待发布 Skill 视图对全部 Agent 完成确定性本地校验，
	// 防止待发布 Skill 绑定缺少 pluginVersion、超绑定上限或存在键冲突时先发布 Skill 并写锁后再失败。
	plannedSkillsByBeta := make(map[string]map[string]string, len(targetsByBeta))
	for beta, t := range targetsByBeta {
		m := make(map[string]string, len(t.skills))
		for k, v := range t.skills {
			m[k] = v
		}
		plannedSkillsByBeta[beta] = m
	}
	for i := range b.skills {
		s := &b.skills[i]
		target := skillTargets[i]
		planned := plannedSkillsByBeta[target.beta]
		resolvedKey := firstNonEmpty(s.pluginKey, planned[s.key])
		planned[s.key] = resolvedKey
		if resolvedKey == "" {
			target.firstPublishSkills[s.key] = true
		}
	}
	for i := range b.agents {
		a := &b.agents[i]
		beta := agentTargets[i].beta
		if err := preflightAgentBeforeSkills(a, plannedSkillsByBeta[beta], agentTargets[i].firstPublishSkills); err != nil {
			return &commandErrorContext{
				ResourceKey: a.key,
				Message:     fmt.Sprintf("Make.Agent %q", a.key),
				Err:         err,
			}
		}
		if mode == manifestApply && len(b.skills) > 0 {
			if err := preflightRemoteAgentBeforeSkills(c, agentTargets[i], a, plannedSkillsByBeta[beta]); err != nil {
				return &commandErrorContext{
					ResourceKey: a.key,
					Message:     fmt.Sprintf("Make.Agent %q", a.key),
					Err:         err,
				}
			}
		}
	}

	for i := range b.skills {
		s := &b.skills[i]
		d, err := reconcileSkill(ctx, c, b.lock, skillTargets[i], s, mode)
		if err != nil {
			return &commandErrorContext{
				ResourceKey: s.key,
				Message:     fmt.Sprintf("Make.AgentSkill %q", s.key),
				Err:         err,
			}
		}
		reportManifest(result, agentSkillType, s.app, d, dryRun)
	}
	for i := range b.agents {
		a := &b.agents[i]
		d, err := reconcileAgent(c, b.lock, agentTargets[i], a, mode)
		if err != nil {
			return &commandErrorContext{
				ResourceKey: a.key,
				Message:     fmt.Sprintf("Make.Agent %q", a.key),
				Err:         err,
			}
		}
		reportManifest(result, agentType, a.app, d, dryRun)
	}
	return nil
}

func reportManifest(result *DiffResult, kind, app string, d AgentDiff, dryRun bool) {
	if result == nil {
		prefix := ""
		if dryRun {
			prefix = "Dry run: "
		}
		fmt.Printf("%s%s '%s' %s\n", prefix, kind, d.Key, strings.TrimSpace(d.Status+" "+d.Detail))
		return
	}
	if result.AppKey == "" {
		result.AppKey = app
	} else if app != result.AppKey {
		d.AppKey = app
	}
	if kind == agentSkillType {
		result.AgentSkills = append(result.AgentSkills, d)
	} else {
		result.Agents = append(result.Agents, d)
	}
	switch d.Status {
	case diffAdded:
		result.Summary.Added++
	case diffChanged:
		result.Summary.Changed++
	case diffRemoved:
		result.Summary.Removed++
	case diffUnchanged:
		result.Summary.Unchanged++
	}
}

func renderAgentDiffs(title string, items []AgentDiff) bool {
	if len(items) == 0 {
		return false
	}
	fmt.Printf("\n%s:\n", title)
	changed := false
	for _, d := range items {
		key := d.Key
		if d.AppKey != "" {
			key = d.AppKey + "/" + key
		}
		fmt.Printf("  %s %s\n", key, strings.TrimSpace(d.Status+" "+d.Detail))
		changed = changed || d.Status != diffUnchanged
	}
	return changed
}
