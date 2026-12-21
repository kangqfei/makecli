// 将 Agent DSL 编译为只含显式字段的本地输入。整批解析、检查文件及凭据后才允许网络请求。
package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
	SkillKey  string `json:"skillKey"`
	State     string `json:"state"`
	declOrder int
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

// peekAgentManifestType 在不触发 yaml.Node 通用类型转换（node.Decode）的前提下从 AST 识别 Agent/Skill 清单，
// 防止 properties 中合法的显式数值标签（如 agent export 输出的 !!int 18446744073709551617 / !!float 1e400）被通用解码器提前拒绝。
func peekAgentManifestType(doc *yaml.Node) (string, bool) {
	root := doc
	if root != nil && root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root == nil || root.Kind != yaml.MappingNode {
		return "", false
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		kn, vn := root.Content[i], root.Content[i+1]
		if kn.Kind == yaml.ScalarNode && kn.ShortTag() == "!!str" && kn.Value == "type" &&
			vn.Kind == yaml.ScalarNode && vn.ShortTag() == "!!str" && isAgentManifest(vn.Value) {
			return vn.Value, true
		}
	}
	return "", false
}

// decodeAgentResourceManifest 直接从 YAML AST 解码 Make.Agent / Make.AgentSkill 顶层字段与 properties，
// 跳过通用 node.Decode(&ResourceManifest)，保持原始数字精度同时执行严格顶层字段校验。
func decodeAgentResourceManifest(doc *yaml.Node, kind string) (ResourceManifest, error) {
	var m ResourceManifest
	if err := validateAgentManifestTopLevel(doc, kind); err != nil {
		return m, err
	}
	root := doc
	if root != nil && root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i].Value
		vn := root.Content[i+1]
		switch k {
		case "type":
			m.Type = vn.Value
		case "key":
			m.Key = vn.Value
		case "name":
			m.Name = vn.Value
		case "appKey":
			m.AppKey = vn.Value
		}
	}
	if m.Key == "" {
		return m, fmt.Errorf("%s requires key", m.Type)
	}
	props, err := decodeAgentYAMLProperties(doc)
	if err != nil {
		return m, fmt.Errorf("%s %q: %w", m.Type, m.Key, err)
	}
	m.Properties = props
	return m, nil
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
		if kn.Kind != yaml.ScalarNode || kn.ShortTag() != "!!str" || kn.Anchor != "" {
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
		if vn.Kind == yaml.AliasNode || vn.Anchor != "" || vn.ShortTag() == "!!null" {
			return fmt.Errorf("%s: top-level field %q must not be null or a YAML alias", kind, k)
		}
		switch k {
		case "type", "key", "name", "appKey":
			if vn.Kind != yaml.ScalarNode || vn.ShortTag() != "!!str" {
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

var (
	jsonNumberPattern        = regexp.MustCompile(`^-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?$`)
	yamlStyleFloatPattern    = regexp.MustCompile(`^[-+]?(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)(?:[eE][-+]?[0-9]+)?$`)
	unsignedYAMLFloatPattern = regexp.MustCompile(`^(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)(?:[eE][+-]?[0-9]+)?$`)
)

// isYAMLFloatOverflowLiteral 判断字符串若作为无引号普通标量输出，是否会因超出 float64 范围而被 yaml.v3 退化为 !!str
// 并在 Agent AST 解码阶段恢复为数字；YAML 导出器与清单加载器共享同一判定，确保字符串与数字往返类型一致。
func isYAMLFloatOverflowLiteral(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || strings.HasPrefix(trimmed, "_") || strings.HasSuffix(trimmed, "_") {
		return false
	}
	plain := strings.ReplaceAll(trimmed, "_", "")
	if !yamlStyleFloatPattern.MatchString(plain) {
		return false
	}
	_, err := strconv.ParseFloat(plain, 64)
	return errors.Is(err, strconv.ErrRange)
}

// decodeAgentYAMLProperties 直接从 yaml.Node 节点树解码 Make.Agent / Make.AgentSkill 的 properties，
// 在进入 JSON/结构体映射前保留原始数字字面量（含超 64 位整数、指数形式与高精度小数），
// 拒绝 YAML 别名/锚点、嵌套重复键与非有限数字（.inf/.nan）。
func decodeAgentYAMLProperties(doc *yaml.Node) (map[string]any, error) {
	root := doc
	if root != nil && root.Kind == yaml.DocumentNode && len(root.Content) == 1 {
		root = root.Content[0]
	}
	if root == nil || root.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value != "properties" {
			continue
		}
		val, err := decodeAgentYAMLNode(root.Content[i+1])
		if err != nil {
			return nil, err
		}
		if val == nil {
			return nil, nil
		}
		m, ok := val.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("properties must be a mapping")
		}
		return m, nil
	}
	return nil, nil
}

func decodeAgentYAMLNode(n *yaml.Node) (any, error) {
	if n == nil {
		return nil, nil
	}
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		return nil, fmt.Errorf("YAML aliases and anchors are not allowed in Agent manifests")
	}
	switch n.Kind {
	case yaml.MappingNode:
		out := make(map[string]any, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn, vn := n.Content[i], n.Content[i+1]
			if kn.Kind != yaml.ScalarNode || kn.ShortTag() != "!!str" || kn.Anchor != "" {
				return nil, fmt.Errorf("mapping keys must be plain strings")
			}
			if _, dup := out[kn.Value]; dup {
				return nil, fmt.Errorf("duplicate key %q", kn.Value)
			}
			v, err := decodeAgentYAMLNode(vn)
			if err != nil {
				return nil, err
			}
			out[kn.Value] = v
		}
		return out, nil
	case yaml.SequenceNode:
		out := make([]any, 0, len(n.Content))
		for _, item := range n.Content {
			v, err := decodeAgentYAMLNode(item)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.ScalarNode:
		tag := n.ShortTag()
		switch tag {
		case "!!null":
			switch n.Value {
			case "", "~", "null", "Null", "NULL":
				return nil, nil
			default:
				return nil, fmt.Errorf("invalid null scalar %q", n.Value)
			}
		case "!!bool":
			var b bool
			if err := n.Decode(&b); err != nil {
				return nil, fmt.Errorf("invalid boolean scalar %q", n.Value)
			}
			return b, nil
		case "!!str":
			// yaml.v3 对超出 float64 范围的未加引号数字（如 1e400、-1e400、1e-400）会退化为 !!str；
			// 仅对未显式加引号/块风格/显式 !!str 标签的纯数字字面量恢复数值语义，显式引号或 !!str 保持字符串。
			if n.Style&(yaml.TaggedStyle|yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) == 0 &&
				isYAMLFloatOverflowLiteral(n.Value) {
				return parseYAMLJSONNumber(n.Value, "!!float")
			}
			return n.Value, nil
		case "!!int", "!!float":
			return parseYAMLJSONNumber(n.Value, tag)
		default:
			return nil, fmt.Errorf("unsupported YAML scalar tag %q", tag)
		}
	default:
		return nil, fmt.Errorf("unsupported YAML node kind")
	}
}

func allDigitsInBase(s string, base int) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch base {
		case 2:
			if c != '0' && c != '1' {
				return false
			}
		case 8:
			if c < '0' || c > '7' {
				return false
			}
		case 10:
			if c < '0' || c > '9' {
				return false
			}
		case 16:
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func parseYAMLJSONNumber(raw, tag string) (json.Number, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty numeric scalar for %s", tag)
	}
	lower := strings.ToLower(s)
	if lower == ".inf" || lower == "+.inf" || lower == "-.inf" || lower == ".nan" {
		return "", fmt.Errorf("non-finite number %q is not valid JSON", raw)
	}
	if strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") {
		return "", fmt.Errorf("invalid numeric scalar %q", raw)
	}
	neg := false
	switch {
	case strings.HasPrefix(s, "-"):
		neg = true
		s = s[1:]
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	}
	if s == "" || s[0] == '+' || s[0] == '-' || s[0] == '_' {
		return "", fmt.Errorf("invalid numeric scalar %q", raw)
	}
	// YAML 1.1 允许数字下划线分隔符，先校验基础语法再规范化，禁止非法符号/进制混合与无数字标量。
	clean := strings.ReplaceAll(s, "_", "")
	if tag == "!!int" {
		if base, rest, ok := parsePrefixedInt(clean); ok {
			if !allDigitsInBase(rest, base) {
				return "", fmt.Errorf("invalid integer scalar %q", raw)
			}
			bi, ok := new(big.Int).SetString(rest, base)
			if !ok {
				return "", fmt.Errorf("invalid integer scalar %q", raw)
			}
			if neg {
				bi.Neg(bi)
			}
			return json.Number(bi.String()), nil
		}
		if !allDigitsInBase(clean, 10) {
			return "", fmt.Errorf("invalid integer scalar %q", raw)
		}
		// 规范化前导零的八进制整数（仅接受 0..7 数字，拒绝 08/09）。
		if len(clean) > 1 && clean[0] == '0' {
			if !allDigitsInBase(clean, 8) {
				return "", fmt.Errorf("invalid integer scalar %q", raw)
			}
			bi, ok := new(big.Int).SetString(clean, 8)
			if !ok {
				return "", fmt.Errorf("invalid integer scalar %q", raw)
			}
			if neg {
				bi.Neg(bi)
			}
			return json.Number(bi.String()), nil
		}
		if neg {
			clean = "-" + clean
		}
		return json.Number(clean), nil
	}
	// !!float 必须先满足完整无符号 YAML 浮点语法（至少包含 1 位数字），拒绝 !!float . 或 !!float .e5。
	if !unsignedYAMLFloatPattern.MatchString(clean) {
		return "", fmt.Errorf("invalid float scalar %q", raw)
	}
	// 规范化 YAML 合法但 JSON 非法的简写小数（.5 -> 0.5, 1. -> 1.0, 1.e5 -> 1.0e5）。
	if strings.HasPrefix(clean, ".") {
		clean = "0" + clean
	}
	if dot := strings.IndexByte(clean, '.'); dot >= 0 {
		if dot+1 == len(clean) {
			clean += "0"
		} else if clean[dot+1] == 'e' || clean[dot+1] == 'E' {
			clean = clean[:dot+1] + "0" + clean[dot+1:]
		}
	}
	if neg {
		clean = "-" + clean
	}
	if !jsonNumberPattern.MatchString(clean) {
		return "", fmt.Errorf("unsupported numeric scalar %q", raw)
	}
	return json.Number(clean), nil
}

func parsePrefixedInt(s string) (base int, rest string, ok bool) {
	if len(s) < 3 || s[0] != '0' {
		return 0, "", false
	}
	switch s[1] {
	case 'x', 'X':
		return 16, s[2:], true
	case 'o', 'O':
		return 8, s[2:], true
	case 'b', 'B':
		return 2, s[2:], true
	default:
		return 0, "", false
	}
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
		URL       string  `json:"url"`
		Pin       string  `json:"expectedManifestDigest"`
		PluginKey *string `json:"pluginKey"`
	}
	s := skillManifest{manifestIdentity: manifestIdentity{m.AppKey, m.Key}}
	if err := decodeManifestObject(m.Properties, &props, "path", "url", "expectedManifestDigest", "pluginKey"); err != nil {
		return s, err
	}
	if props.PluginKey != nil {
		if !validPluginKey(*props.PluginKey) {
			return s, fmt.Errorf("invalid pluginKey")
		}
		s.pluginKey = *props.PluginKey
	}
	_, pathSet := m.Properties["path"]
	_, urlSet := m.Properties["url"]
	if pathSet == urlSet || pathSet && strings.TrimSpace(props.Path) == "" || urlSet && strings.TrimSpace(props.URL) == "" {
		return s, fmt.Errorf("provide exactly one non-empty properties.path or properties.url")
	}
	if _, ok := m.Properties["expectedManifestDigest"]; ok && !digestPattern.MatchString(props.Pin) {
		return s, fmt.Errorf("invalid properties.expectedManifestDigest")
	}
	if urlSet {
		src, err := resolveSkillInput(props.URL, "github")
		if err != nil {
			return s, err
		}
		s.source = api.PluginSource{Kind: "github", URL: src.URL, ExpectedManifestDigest: props.Pin}
		return s, nil
	}
	root, path, err := manifestInput(m.SourcePath, props.Path)
	if err != nil {
		return s, err
	}
	defer func() { _ = root.Close() }()
	s.source, _, err = skillSourceAt(root, path, lockFile)
	s.source.ExpectedManifestDigest = props.Pin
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
	err := checkConfig(cfg)
	if errors.Is(err, errSecretConfig) {
		return fmt.Errorf("credentials are not allowed in manifest configuration")
	}
	return err
}
