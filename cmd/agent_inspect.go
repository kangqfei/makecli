// [INPUT]: 命令参数与服务端脱敏回执。
// [OUTPUT]: 脱敏的助手配置、可供 diff 与 apply 使用的 Make.Agent 清单或连接器引用体检结果。
// [POS]: 命令行边界，区分标准输出和诊断流。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
// 可移植配置导出和无副作用的运行检查。
package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newAgentExportCmd() *cobra.Command {
	var s agentScope
	cmd := &cobra.Command{Use: "export <agentKey>", Short: "Export portable configuration without binding IDs or secrets", Args: cobra.ExactArgs(1)}
	format := cmd.Flags().String("output", "yaml", "yaml|json")
	manifest := cmd.Flags().Bool("manifest", false, "export a Make.Agent manifest with appKey for diff and apply --dry-run")
	addAgentTargetPrecheck(cmd, &s.app, func(_ *cobra.Command, args []string) error {
		if *format != "yaml" && *format != "json" {
			return fmt.Errorf("choose --output yaml or json")
		}
		return validResourceKey(args[0])
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if *format != "yaml" && *format != "json" {
			return fmt.Errorf("choose --output yaml or json")
		}
		_, a, err := s.agent(args[0])
		if err != nil {
			return err
		}
		config, err := exportAgentConfig(a, *manifest)
		if err != nil {
			return err
		}
		if *format == "json" {
			return json.NewEncoder(os.Stdout).Encode(config)
		}
		return yaml.NewEncoder(os.Stdout).Encode(yamlSafeValue(config))
	}
	return cmd
}

// yamlNumber 保留 json.Number 的原始数字文本与精确 YAML 数值标签（!!int / !!float），
// 避免经由 int64/uint64/float64 转换导致超 64 位整数、指数形式或高精度小数被舍入或退化为字符串。
type yamlNumber string

func (n yamlNumber) MarshalYAML() (any, error) {
	s := strings.TrimSpace(string(n))
	if !jsonNumberPattern.MatchString(s) {
		return nil, fmt.Errorf("invalid numeric value %q", s)
	}
	tag := "!!int"
	if strings.ContainsAny(s, ".eE") {
		tag = "!!float"
	}
	return &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   tag,
		Value: s,
	}, nil
}

// yamlQuotedString 对与溢出数字字面量形态相同的普通字符串（如 "1e400"、"-1e400"、"1e-400"）强制加双引号输出，
// 防止 yaml.v3 输出为无引号普通标量并在清单重新加载时发生 string -> number 类型漂移。
type yamlQuotedString string

func (s yamlQuotedString) MarshalYAML() (any, error) {
	return &yaml.Node{
		Kind:  yaml.ScalarNode,
		Style: yaml.DoubleQuotedStyle,
		Tag:   "!!str",
		Value: string(s),
	}, nil
}

// yamlSafeValue 将经 UseNumber 解码得到的 json.Number 包装为 yamlNumber，并对易被重解释为溢出数字的字符串强制加引号，
// 保证 agent export --output yaml 与 loadManifestsFromFile 之间数字和字符串均零漂移往返。
func yamlSafeValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = yamlSafeValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(x))
		for i, item := range x {
			out[i] = yamlSafeValue(item).(map[string]any)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = yamlSafeValue(item)
		}
		return out
	case json.Number:
		return yamlNumber(x.String())
	case string:
		if isYAMLFloatOverflowLiteral(x) {
			return yamlQuotedString(x)
		}
		return x
	}
	return v
}

func exportAgentConfig(a *api.Agent, manifest bool) (map[string]any, error) {
	plugins := make([]any, 0, len(a.Plugins))
	for i := range a.Plugins {
		p := &a.Plugins[i]
		cfg := cleanConfig(p.Config, "", p)
		b := map[string]any{"pluginKey": p.PluginKey, "enabled": p.Enabled, "config": cfg}
		if p.VersionPolicy != "" {
			b["versionPolicy"] = p.VersionPolicy
		}
		if p.PluginVersion != nil && p.VersionPolicy != "latest" {
			b["pluginVersion"] = *p.PluginVersion
		}
		plugins = append(plugins, b)
	}
	props := map[string]any{"description": a.Description, "prompt": a.Prompt, "runtimeKey": a.RuntimeKey, "status": a.Status, "plugins": plugins}
	if !manifest {
		props["key"], props["name"] = a.Key, a.Name
		return props, nil
	}

	// GetAgent 已校验实际应用与请求一致。缺失的可选值不要变成清单里的无效空串。
	if a.RuntimeKey == "" {
		delete(props, "runtimeKey")
	}
	if a.Status == "" {
		delete(props, "status")
	}
	if err := rejectSecretText("name", a.Name); err != nil {
		return nil, err
	}
	if err := rejectSecretText("description", a.Description); err != nil {
		return nil, err
	}
	// 输出前复用 diff/apply 的提示词、绑定与凭据校验，避免写出部分清单。
	m := ResourceManifest{Type: agentType, Key: a.Key, Name: a.Name, AppKey: a.AppKey, Properties: props}
	if _, err := parseAgentManifest(m); err != nil {
		return nil, fmt.Errorf("cannot export Make.Agent: %w", err)
	}
	return map[string]any{"type": m.Type, "appKey": m.AppKey, "key": m.Key, "name": m.Name, "properties": m.Properties}, nil
}

// secretFields uses RFC 6901 pointers, including through arrays.
func cleanConfig(v any, path string, p *api.AgentPlugin) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, value := range x {
			child := path + "/" + strings.ReplaceAll(strings.ReplaceAll(k, "~", "~0"), "/", "~1")
			_, secret := p.SecretFields[child]
			_, scoped := p.SecretFields["/config"+child]
			if !secret && !scoped && !secretName.MatchString(k) {
				out[k] = cleanConfig(value, child, p)
			}
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			child := path + "/" + strconv.Itoa(i)
			_, secret := p.SecretFields[child]
			_, scoped := p.SecretFields["/config"+child]
			if !secret && !scoped {
				out[i] = cleanConfig(item, child, p)
			}
		}
		return out
	}
	return v
}

type agentCheck struct {
	Item   string `json:"item"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

func newAgentDoctorCmd() *cobra.Command {
	var s agentScope
	cmd := &cobra.Command{Use: "doctor <agentKey>", Short: "Check model, runtime, skills, credential references and channels without writes", Args: cobra.ExactArgs(1)}
	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, args []string) error {
		return validResourceKey(args[0])
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, a, err := s.agent(args[0])
		if err != nil {
			return err
		}
		checks, err := inspectAgent(c, a)
		if err != nil {
			return err
		}
		channels := projectChannels(a.Plugins, "")
		if s.json() {
			if err := writeJSON(map[string]any{"checks": checks, "channels": channels}); err != nil {
				return err
			}
			return agentDoctorResult(checks)
		}
		fmt.Printf("%-22s %-16s %s\n", "CHECK", "STATUS", "DETAIL")
		for _, r := range checks {
			fmt.Printf("%-22s %-16s %s\n", r.Item, r.Status, r.Detail)
		}
		if err := renderChannels(channels); err != nil {
			return err
		}
		return agentDoctorResult(checks)
	}
	return cmd
}

func inspectAgent(c *api.Client, a *api.Agent) ([]agentCheck, error) {
	model := agentCheck{"model", "missing", a.Model()}
	if _, err := uniqueBinding(a, "make_model"); err != nil {
		model.Detail = err.Error()
	} else if a.Model() != "" {
		model.Status = "bound"
	}
	runtime := agentCheck{"runtime", "not listed", a.RuntimeKey}
	for page := 1; ; page++ {
		list, total, err := c.ListAgentRuntimes(page, 100)
		if err != nil {
			return nil, err
		}
		for _, r := range list {
			if r.Key == a.RuntimeKey {
				runtime.Status = "offline"
				if r.Meta.Online {
					runtime.Status = "online"
				}
				runtime.Detail += " (listed, compatibility not exposed)"
				break
			}
		}
		if runtime.Status != "not listed" || len(list) == 0 || page*100 >= total {
			break
		}
	}
	checks := append([]agentCheck{model, runtime}, credentialChecks(a.Plugins)...)
	for i := range a.Plugins {
		p := &a.Plugins[i]
		if p.PluginKey == "make_model" || strings.HasPrefix(p.PluginKey, "channel_") {
			continue
		}
		v := 0
		if p.PluginVersion != nil && p.VersionPolicy != "latest" {
			v = *p.PluginVersion
		}
		plugin, err := c.GetPlugin(a.AppKey, p.PluginKey, v)
		if err != nil {
			checks = append(checks, agentCheck{sanitizeTerminalInlineText(p.PluginKey), "unverified", "无法读取插件定义，请核对权限与插件版本"})
			continue
		}
		if plugin.Type != "skill" {
			continue
		}
		status := plugin.Status
		if p.VersionPolicy == "latest" && p.ResolvedPluginVersion > 0 && p.ResolvedPluginVersion != plugin.Version {
			status = "version changed"
		}
		if p.VersionPolicy == "pinned" && v == 0 {
			status = "missing version"
		}
		checks = append(checks, agentCheck{p.PluginKey, status, fmt.Sprintf("%s version=%d resolved=%d enabled=%t", p.VersionPolicy, plugin.Version, p.ResolvedPluginVersion, p.Enabled)})
	}
	return checks, nil
}

// 读取 GetAgent 已按当前应用、助手和权限实时核验的引用，不请求密钥值或扩大保险箱权限。
func credentialChecks(plugins []api.AgentPlugin) []agentCheck {
	const item = "连接器 ↔ 保险箱引用完整性"
	var checks []agentCheck
	for i := range plugins {
		p := &plugins[i]
		id, _ := p.Config["connectionId"].(string)
		if id == "" {
			id, _ = p.Config["connection_id"].(string)
		}
		if id == "" {
			continue
		}
		ref := ""
		var missing []string
		if p.BindingStatus != nil {
			ref = p.BindingStatus.ReferenceStatus
			missing = p.BindingStatus.Missing
		}
		if validateVaultConnectionID(id) != nil {
			id = "（格式异常，已隐藏）"
			ref = "invalid"
		}
		status, detail := "FAIL", "无法核验，请检查保险箱服务及访问权限后重试"
		switch ref {
		case "valid":
			status, detail = "PASS", "引用有效"
		case "invalid":
			detail = "凭据失效、已删除或不在授权范围内，请联系管理员重新绑定有效共享凭据"
			for _, reason := range missing {
				switch reason {
				case "credential_host_mismatch":
					detail = "凭据与目标域名不符，请重新绑定匹配的共享凭据"
				case "credential_scope_mismatch":
					detail = "凭据不在当前应用授权范围内，请重新绑定"
				}
			}
		}
		checks = append(checks, agentCheck{item, status, fmt.Sprintf("%s %s %s", sanitizeTerminalInlineText(p.PluginKey), id, detail)})
	}
	if len(checks) == 0 {
		return []agentCheck{{item, "N/A", "无共享凭据引用"}}
	}
	return checks
}
func agentDoctorResult(checks []agentCheck) error {
	for _, check := range checks {
		if check.Status == "FAIL" {
			return fmt.Errorf("保险箱引用检查未通过，请按诊断结果修复")
		}
	}
	return nil
}
