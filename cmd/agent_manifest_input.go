// 将 Agent DSL 编译为只含显式字段的本地输入。整批解析、检查文件及凭据后才允许网络请求。
package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/qfeius/makecli/internal/api"
	"gopkg.in/yaml.v3"
)

const (
	agentType      = "Make.Agent"
	agentSkillType = "Make.AgentSkill"
)

func isAgentManifest(kind string) bool { return kind == agentType || kind == agentSkillType }

type manifestIdentity struct{ app, key string }

type skillManifest struct {
	manifestIdentity
	pluginKey string
	source    api.PluginSource
}

type agentManifest struct {
	manifestIdentity
	name        string
	Description *string `json:"description"`
	Prompt      *string `json:"prompt"`
	PromptFile  *string `json:"promptFile"`
	RuntimeKey  *string `json:"runtimeKey"`
	Status      *string `json:"status"`
	Model       *string `json:"model"`
	plugins     []manifestBinding
}

type manifestBinding struct {
	api.CreateAgentPlugin
	SkillKey string `json:"skillKey"`
	State    string `json:"state"`
}

// 只接受精确拼写及相应类型。尤其不能将 null、拼错的字段或空插件对象视为省略。
func decodeManifestObject(fields map[string]any, out any, allowed ...string) error {
	for k, v := range fields {
		if !slices.Contains(allowed, k) || v == nil {
			return fmt.Errorf("unknown or null field %q", k)
		}
	}
	data, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("invalid manifest field type")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("invalid manifest field type")
	}
	return nil
}

// validateAgentManifestTopLevel 对 Make.Agent 和 Make.AgentSkill 的顶层 YAML 键实施严格白名单校验，
// 拒绝未知键、重复键、YAML 别名/锚点、null 以及显式空 appKey（防止误回退到 apps/dsl/app.yaml）。
func validateAgentManifestTopLevel(doc *yaml.Node, kind string) error {
	root := doc
	if root != nil && root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root == nil || root.Kind != yaml.MappingNode || root.Anchor != "" {
		return fmt.Errorf("%s manifest must be a YAML mapping", kind)
	}
	allowed := []string{"type", "key", "name", "appKey", "properties"}
	seen := make(map[string]bool, len(root.Content)/2)
	for i := 0; i+1 < len(root.Content); i += 2 {
		kn := root.Content[i]
		vn := root.Content[i+1]
		if kn.Kind != yaml.ScalarNode || kn.Tag != "!!str" || kn.Anchor != "" {
			return fmt.Errorf("%s: top-level key must be a plain string", kind)
		}
		k := kn.Value
		if !slices.Contains(allowed, k) {
			return fmt.Errorf("%s: unknown top-level field %q", kind, k)
		}
		if seen[k] {
			return fmt.Errorf("%s: duplicate top-level field %q", kind, k)
		}
		seen[k] = true
		if vn.Kind == yaml.AliasNode || vn.Anchor != "" || vn.Tag == "!!null" {
			return fmt.Errorf("%s: top-level field %q must not be null or a YAML alias", kind, k)
		}
		switch k {
		case "type", "key", "name", "appKey":
			if vn.Kind != yaml.ScalarNode || vn.Tag != "!!str" {
				return fmt.Errorf("%s: top-level field %q must be a string", kind, k)
			}
			if (k == "appKey" || k == "key") && strings.TrimSpace(vn.Value) == "" {
				return fmt.Errorf("%s: explicit %s must not be empty", kind, k)
			}
		case "properties":
			if vn.Kind != yaml.MappingNode {
				return fmt.Errorf("%s: properties must be a mapping", kind)
			}
		}
	}
	return nil
}

// 相对路径逐段拒绝符号链接（包括父目录及目录分量），再用 os.Root 约束后续真实读取。
func manifestInput(source, path string) (*os.Root, string, error) {
	if !filepath.IsLocal(path) || strings.ContainsAny(path, "\\:") || slices.Contains(strings.Split(path, "/"), "..") {
		return nil, "", fmt.Errorf("unsafe path: use a relative path below the manifest directory")
	}
	root, _, err := openNoSymlinkDir(filepath.Dir(source), false)
	if err != nil {
		return nil, "", err
	}
	var current string
	for _, part := range strings.Split(filepath.ToSlash(filepath.Clean(path)), "/") {
		current = filepath.Join(current, part)
		info, err := root.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			_ = root.Close()
			if err != nil {
				return nil, "", err
			}
			return nil, "", fmt.Errorf("symlink rejected: %q", current)
		}
	}
	return root, current, nil
}

func parseSkillManifest(m ResourceManifest, lockFile string) (skillManifest, error) {
	var props struct {
		Path      string  `json:"path"`
		PluginKey *string `json:"pluginKey"`
	}
	s := skillManifest{manifestIdentity: manifestIdentity{m.AppKey, m.Key}}
	if err := decodeManifestObject(m.Properties, &props, "path", "pluginKey"); err != nil {
		return s, err
	}
	if props.PluginKey != nil {
		if !validPluginKey(*props.PluginKey) {
			return s, fmt.Errorf("invalid pluginKey")
		}
		s.pluginKey = *props.PluginKey
	}
	if strings.TrimSpace(props.Path) == "" {
		return s, fmt.Errorf("properties.path is required")
	}
	root, path, err := manifestInput(m.SourcePath, props.Path)
	if err != nil {
		return s, err
	}
	defer func() { _ = root.Close() }()
	s.source, _, err = skillSourceAt(root, path, lockFile)
	return s, err
}

func parseAgentManifest(m ResourceManifest) (agentManifest, error) {
	a := agentManifest{manifestIdentity: manifestIdentity{m.AppKey, m.Key}, name: m.Name}
	if err := validResourceKey(m.Key); err != nil {
		return a, err
	}
	if err := decodeManifestObject(m.Properties, &a, "description", "prompt", "promptFile", "runtimeKey", "status", "model", "plugins"); err != nil {
		return a, err
	}
	if a.PromptFile != nil {
		if a.Prompt != nil {
			return a, fmt.Errorf("prompt and promptFile are mutually exclusive")
		}
		root, path, err := manifestInput(m.SourcePath, *a.PromptFile)
		if err != nil {
			return a, err
		}
		defer func() { _ = root.Close() }()
		raw, err := readPackageInput(root, path, 32768*utf8.UTFMax)
		if err != nil {
			return a, err
		}
		if !utf8.Valid(raw) {
			return a, fmt.Errorf("promptFile must be UTF-8")
		}
		prompt := string(raw)
		if err := validatePromptText("promptFile", prompt); err != nil {
			return a, err
		}
		a.Prompt = &prompt
	} else if a.Prompt != nil {
		if err := validatePromptText("prompt", *a.Prompt); err != nil {
			return a, err
		}
	}
	if a.Status != nil && *a.Status != "enabled" && *a.Status != "disabled" {
		return a, fmt.Errorf("status must be enabled or disabled")
	}
	if a.name != "" && strings.TrimSpace(a.name) == "" || utf8.RuneCountInString(a.name) > 255 ||
		a.Description != nil && utf8.RuneCountInString(*a.Description) > 4096 ||
		a.Prompt != nil && utf8.RuneCountInString(*a.Prompt) > 32768 ||
		a.RuntimeKey != nil && !validPluginKey(*a.RuntimeKey) || a.Model != nil && strings.TrimSpace(*a.Model) == "" {
		return a, fmt.Errorf("invalid name, description, prompt, runtimeKey or model")
	}
	if a.Model != nil {
		if err := rejectSecretConfigValue("model", *a.Model); err != nil {
			return a, err
		}
	}
	raw, exists := m.Properties["plugins"]
	if !exists {
		return a, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return a, fmt.Errorf("plugins must be an array")
	}
	seen := map[[2]string]bool{}
	for i, item := range list {
		entry, _ := item.(map[string]any)
		p, err := parseManifestBinding(entry)
		if err != nil {
			return a, fmt.Errorf("plugins[%d]: %w", i, err)
		}
		if a.Model != nil && p.PluginKey == "make_model" {
			return a, fmt.Errorf("model conflicts with make_model in plugins")
		}
		key := [2]string{p.PluginKey, p.SkillKey}
		if seen[key] {
			return a, fmt.Errorf("duplicate plugin or skill at plugins[%d]", i)
		}
		seen[key] = true
		a.plugins = append(a.plugins, p)
	}
	return a, nil
}

func validPluginKey(key string) bool {
	return strings.TrimSpace(key) != "" && strings.TrimSpace(key) == key && utf8.RuneCountInString(key) <= 128
}

func parseManifestBinding(entry map[string]any) (manifestBinding, error) {
	var p manifestBinding
	if err := decodeManifestObject(entry, &p, "pluginKey", "skillKey", "state", "enabled", "versionPolicy", "pluginVersion", "config"); err != nil {
		return p, err
	}
	if err := rejectSecretConfig(p.Config); err != nil {
		return p, err
	}
	_, plugin := entry["pluginKey"]
	_, skill := entry["skillKey"]
	if plugin == skill || !validPluginKey(firstNonEmpty(p.PluginKey, p.SkillKey)) {
		return p, fmt.Errorf("specify exactly one pluginKey or skillKey")
	}
	if _, ok := entry["state"]; ok && p.State != "present" && p.State != "absent" {
		return p, fmt.Errorf("state must be present or absent")
	}
	if p.State == "absent" && len(entry) != 2 {
		return p, fmt.Errorf("state: absent only accepts a pluginKey or skillKey")
	}
	if _, ok := entry["versionPolicy"]; ok && p.VersionPolicy != "latest" && p.VersionPolicy != "pinned" {
		return p, fmt.Errorf("invalid versionPolicy")
	}
	if p.PluginVersion != nil && (*p.PluginVersion < 1 || *p.PluginVersion > maxPluginVersionNumber || p.VersionPolicy == "latest") {
		return p, fmt.Errorf("invalid pluginVersion")
	}
	return p, nil
}

var credentialKey = regexp.MustCompile(`(?i)(?:^|[_-])(?:api[_-]?secret|secret[_-]?key|auth[_-]?token|api[_-]?token|access[_-]?key[_-]?secret|bearer[_-]?token|webhook[_-]?secret|passphrase|session[_-]?token|password|token|secret)$`)

func rejectSecretConfig(cfg map[string]any) error {
	if err := checkConfig(cfg); err != nil {
		return fmt.Errorf("credentials are not allowed in manifest configuration")
	}
	return nil
}
