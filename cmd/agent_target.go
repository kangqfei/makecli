// 远端 Agent 命令共享的应用解析和输入约束。显式应用不隐式换环境。
package cmd

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

const (
	maxAgentPluginBindings     = 32
	maxPluginVersionNumber     = 9007199254740991
	maxPluginConfigBytes       = 65536
	maxPluginConfigDepth       = 16
	maxPluginConfigNodes       = 8192
	maxPluginConfigProperties  = 128
	maxPluginConfigArrayItems  = 256
	maxPluginConfigStringChars = 32768
	maxPluginConfigKeyChars    = 128
)

var errSecretConfig = errors.New("credentials are not allowed in CLI configuration")

// agentAfterValidation 由 Execute 注入，在本地预检通过后才启动版本更新检查，
// 避免本地非法参数或含明文凭据的命令提前触发任何网络请求。
var agentAfterValidation func(string)

func notifyAgentValidated() {
	if agentAfterValidation != nil {
		agentAfterValidation("agent")
	}
}

func addAgentTargetPrecheck(cmd *cobra.Command, app *string, precheck func(*cobra.Command, []string) error) {
	f := cmd.Flags()
	f.StringVar(app, "app", "", "actual environment app key (otherwise use apps/dsl/app.yaml)")
	role := f.String("appRole", api.RoleBeta, "project environment beta|prod, or check the explicit --app role")
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if err := cmd.ValidateRequiredFlags(); err != nil {
			return err
		}
		if err := cmd.ValidateFlagGroups(); err != nil {
			return err
		}
		if *role != api.RoleBeta && *role != api.RoleProd {
			return fmt.Errorf("--appRole must be beta or prod")
		}
		for _, name := range []string{"app", "binding", "plugin", "runtime", "model", "name", "expected-version-id", "request-id", "prompt-file", "plugins-json", "channel", "out", "key", "version-policy"} {
			if f.Changed(name) && strings.TrimSpace(f.Lookup(name).Value.String()) == "" {
				return fmt.Errorf("--%s must not be blank", name)
			}
		}
		if f.Changed("request-id") && !requestIDPattern.MatchString(f.Lookup("request-id").Value.String()) {
			return fmt.Errorf("invalid --request-id")
		}
		if f.Changed("output") && cmd.Name() != "export" {
			if _, err := resolveOutputFormat(f.Lookup("output").Value.String()); err != nil {
				return err
			}
		}
		// 纯本地输入/凭据/文件检查必须在任何 Meta 远端应用解析与版本更新检查之前执行，确保违规输入零网络请求。
		if precheck != nil {
			if err := precheck(cmd, args); err != nil {
				return err
			}
		}
		explicit := f.Changed("app")
		if explicit {
			if err := validAgentAppKey(*app); err != nil {
				return err
			}
			notifyAgentValidated()
			if !f.Changed("appRole") {
				return nil
			}
		} else {
			key, err := appKeyFromManifest(appDSLPath)
			if err != nil {
				return fmt.Errorf("specify --app or run from a Make app project: %w", err)
			}
			*app = key
			notifyAgentValidated()
		}
		client, err := newClientFromProfile()
		if err != nil {
			return err
		}
		meta, err := client.GetApp(*app)
		if err != nil {
			return err
		}
		if meta.Key != *app {
			return fmt.Errorf("meta returned a different app")
		}
		if raw, ok := meta.Meta["appRole"]; ok && raw != api.RoleBeta && raw != api.RoleProd {
			return fmt.Errorf("unknown application role")
		}
		if explicit && meta.Role() != *role {
			return fmt.Errorf("--app %s has role %s, conflicts with --appRole %s", *app, meta.Role(), *role)
		}
		env := api.EnvBeta
		if *role == api.RoleProd {
			env = api.EnvProduction
		}
		key, err := meta.KeyForEnv(env)
		if err != nil {
			return err
		}
		if meta.Role() != *role && key == meta.Key {
			return fmt.Errorf("invalid %s pairing", *role)
		}
		*app = key
		return validAgentAppKey(key)
	}
}

func addAgentMutationFlags(cmd *cobra.Command, expected, requestID *string, dryRun *bool) {
	f := cmd.Flags()
	f.StringVar(expected, "expected-version-id", "", "require this configVersion.id")
	f.StringVar(requestID, "request-id", "", "idempotency key")
	f.BoolVar(dryRun, "dry-run", false, "validate without saving")
}

var requestIDPattern = regexp.MustCompile("^[a-zA-Z0-9_-]{1,255}$")

func agentRequestID(id string) string {
	if id == "" {
		return rand.Text()
	}
	return id
}

func boolPtr(b bool) *bool { return &b }

type agentScope struct{ app, output string }

func (s *agentScope) flagsWithPrecheck(cmd *cobra.Command, precheck func(*cobra.Command, []string) error) {
	addAgentTargetPrecheck(cmd, &s.app, precheck)
	addOutputFlag(cmd, &s.output)
}

func (s *agentScope) json() bool {
	format, _ := resolveOutputFormat(s.output)
	return format == outputJSON
}

func (s *agentScope) agent(key string) (*api.Client, *api.Agent, error) {
	if err := validResourceKey(key); err != nil {
		return nil, nil, err
	}
	c, err := newClientFromProfile()
	if err != nil {
		return nil, nil, err
	}
	a, err := c.GetAgent(key, s.app)
	return c, a, err
}

func (s *agentScope) show(a *api.Agent, err error) error {
	if err != nil {
		return err
	}
	if s.json() {
		return writeJSON(a)
	}
	return renderAgentInfo(a)
}

func validatePluginVersionFlag(cmd *cobra.Command, name string, value int) error {
	if cmd.Flags().Changed(name) && (value < 1 || value > maxPluginVersionNumber) {
		return fmt.Errorf("invalid --%s", name)
	}
	return nil
}

func validatePluginInput(p api.CreateAgentPlugin) error {
	if !validPluginKey(p.PluginKey) || p.Config == nil {
		return fmt.Errorf("each plugin requires a valid pluginKey (1-128 chars) and config object")
	}
	if p.VersionPolicy != "" && p.VersionPolicy != "latest" && p.VersionPolicy != "pinned" {
		return fmt.Errorf("invalid versionPolicy")
	}
	if p.VersionPolicy == "pinned" && p.PluginVersion == nil {
		return fmt.Errorf("pinned versionPolicy requires pluginVersion")
	}
	if p.PluginVersion != nil && (*p.PluginVersion < 1 || *p.PluginVersion > maxPluginVersionNumber || p.VersionPolicy == "latest") {
		return fmt.Errorf("invalid pluginVersion")
	}
	return checkConfig(p.Config)
}

var secretName = regexp.MustCompile("(?i)^(password|passwd|token|access[_-]?token|refresh[_-]?token|api[_-]?key|secret|app[_-]?secret|client[_-]?secret|private[_-]?key|authorization|cookie|signing[_-]?secret|verification[_-]?token|encrypt[_-]?key)$")

// checkConfig 同时执行明文凭据拦截与公开 OpenAPI x-make-json-limits 的全部 7 项动态 JSON 结构限制，
// 供命令式、声明式与待发布 Skill 绑定共用；任何报错均不回显动态键名或值。
func checkConfig(v any) error {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("invalid configuration JSON: %w", err)
	}
	if len(raw) > maxPluginConfigBytes {
		return fmt.Errorf("configuration exceeds maxBytes (%d)", maxPluginConfigBytes)
	}
	nodes := 0
	return checkConfigNode(v, 1, &nodes)
}

func checkConfigNode(v any, depth int, nodes *int) error {
	*nodes++
	if *nodes > maxPluginConfigNodes {
		return fmt.Errorf("configuration exceeds maxNodes (%d)", maxPluginConfigNodes)
	}
	switch obj := v.(type) {
	case map[string]any:
		if depth > maxPluginConfigDepth {
			return fmt.Errorf("configuration exceeds maxDepth (%d)", maxPluginConfigDepth)
		}
		if len(obj) > maxPluginConfigProperties {
			return fmt.Errorf("configuration exceeds maxProperties (%d)", maxPluginConfigProperties)
		}
		for k, item := range obj {
			if utf8.RuneCountInString(k) > maxPluginConfigKeyChars {
				return fmt.Errorf("configuration key exceeds maxKeyCharacters (%d)", maxPluginConfigKeyChars)
			}
			trimmed := strings.TrimSpace(k)
			if containsSecretConfigValue(trimmed) || secretName.MatchString(trimmed) || credentialKey.MatchString(trimmed) {
				return errSecretConfig
			}
			if err := checkConfigNode(item, depth+1, nodes); err != nil {
				return err
			}
		}
	case []any:
		if depth > maxPluginConfigDepth {
			return fmt.Errorf("configuration exceeds maxDepth (%d)", maxPluginConfigDepth)
		}
		if len(obj) > maxPluginConfigArrayItems {
			return fmt.Errorf("configuration array exceeds maxArrayItems (%d)", maxPluginConfigArrayItems)
		}
		for _, item := range obj {
			if err := checkConfigNode(item, depth+1, nodes); err != nil {
				return err
			}
		}
	case string:
		if utf8.RuneCountInString(obj) > maxPluginConfigStringChars {
			return fmt.Errorf("configuration string exceeds maxStringCharacters (%d)", maxPluginConfigStringChars)
		}
		if containsSecretConfigValue(obj) {
			return errSecretConfig
		}
	}
	return nil
}
