/**
 * [INPUT]: 依赖 cmd/client、cmd/app 的 validResourceKey、cmd/agent 的 validAgentAppKey、cmd/apply 的 defaultName、cmd/jsonflag、cmd/output，internal/api、fmt、os、strings、github.com/spf13/cobra
 * [OUTPUT]: 对外提供 newAgentCreateCmd；包内 runAgentCreate / agentCreateRequest / agentCreateOptions
 * [POS]: cmd/agent 的远端配置创建子命令；--app 指定实际环境 appKey，可选 --runtime，不生成本地工程；--model 编译为 make_model 绑定
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"fmt"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

// agentCreateOptions 只包含用户可配置的创建输入，缺省运行服务由平台确定。
type agentCreateOptions struct {
	appKey, name, modelKey, runtime, description, prompt, promptFile, status, pluginsJSON, output string
}

func newAgentCreateCmd() *cobra.Command {
	var o agentCreateOptions
	cmd := &cobra.Command{
		Use:          "create <agentKey>",
		Short:        "Create an agent on Make app",
		Long:         "Create an agent. The platform selects the default runtime. No local files are created.",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Example: `  makecli agent create expense_agent --app expense_app --model deepseek --name "报销助手"
  makecli agent create expense_agent --app expense_app --model deepseek --prompt-file prompt.txt --plugins-json @plugins.json
  makecli agent create expense_agent --app expense_app --model deepseek --status enabled --output json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAgentCreate(args[0], o)
		},
	}
	addAgentTargetPrecheck(cmd, &o.appKey, func(_ *cobra.Command, args []string) error {
		return validateAgentCreateLocalInput(args[0], o)
	})
	cmd.Flags().StringVar(&o.runtime, "runtime", "", "runtime key (default selected by server)")
	cmd.Flags().StringVar(&o.name, "name", "", "agent display name (defaults to agentKey)")
	cmd.Flags().StringVar(&o.modelKey, "model", "", "model catalog key (required)")
	_ = cmd.MarkFlagRequired("model")
	cmd.Flags().StringVar(&o.description, "description", "", "agent description")
	cmd.Flags().StringVar(&o.prompt, "prompt", "", "agent prompt")
	cmd.Flags().StringVar(&o.promptFile, "prompt-file", "", "read the agent prompt from a UTF-8 file")
	cmd.MarkFlagsMutuallyExclusive("prompt", "prompt-file")
	cmd.Flags().StringVar(&o.status, "status", "disabled", "initial agent status (enabled|disabled)")
	cmd.Flags().StringVar(&o.pluginsJSON, "plugins-json", "", "plugin configurations as a JSON array ("+jsonFlagForms+")")
	addOutputFlag(cmd, &o.output)
	return cmd
}

func runAgentCreate(key string, o agentCreateOptions) error {
	output, err := resolveOutputFormat(o.output)
	if err != nil {
		return err
	}
	req, err := agentCreateRequest(key, o)
	if err != nil {
		return err
	}
	client, err := newClientFromProfile()
	if err != nil {
		return err
	}
	saved, err := client.CreateAgent(req)
	if err != nil {
		return err
	}
	if output == outputJSON {
		return writeJSON(saved)
	}
	fmt.Printf("Agent '%s' created successfully\n", saved.Key)
	fmt.Printf("%-10s %s\n%-10s %s\n%-10s %s\n", "App", saved.AppKey, "Model", saved.Model(), "Status", saved.Status)
	return nil
}

// validateAgentCreateLocalInput 在任何 Meta 应用解析前执行纯本地校验（含提示词/插件明文凭据扫描）。
func validateAgentCreateLocalInput(key string, o agentCreateOptions) error {
	if err := validResourceKey(key); err != nil {
		return err
	}
	if strings.TrimSpace(defaultName(o.name, key)) == "" || strings.TrimSpace(o.modelKey) == "" {
		return fmt.Errorf("--name and --model must not be blank")
	}
	if err := rejectSecretText("--model", o.modelKey); err != nil {
		return err
	}
	if o.status != "enabled" && o.status != "disabled" {
		return fmt.Errorf("--status must be enabled or disabled")
	}
	if o.promptFile != "" {
		if _, err := readPromptFile(o.promptFile); err != nil {
			return fmt.Errorf("--prompt-file: %w", err)
		}
	} else if o.prompt != "" {
		if err := validatePromptText("--prompt", o.prompt); err != nil {
			return err
		}
	}
	if o.pluginsJSON != "" {
		var plugins []api.CreateAgentPlugin
		if err := decodeJSONFlag("plugins-json", o.pluginsJSON, &plugins); err != nil {
			return err
		}
		if plugins == nil {
			return fmt.Errorf("--plugins-json must be a JSON array")
		}
		for i := range plugins {
			if err := validatePluginInput(plugins[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// agentCreateRequest 在请求前读取文件并检查基本形态，插件 Schema 与目录权限交服务端校验。
func agentCreateRequest(key string, o agentCreateOptions) (api.CreateAgentRequest, error) {
	req := api.CreateAgentRequest{
		Key: key, Name: defaultName(o.name, key),
		AppKey: o.appKey, RuntimeKey: o.runtime,
		Description: o.description, Prompt: o.prompt, Status: o.status,
	}
	if err := validResourceKey(key); err != nil {
		return req, err
	}
	if err := validAgentAppKey(req.AppKey); err != nil {
		return req, err
	}
	if strings.TrimSpace(req.Name) == "" || strings.TrimSpace(o.modelKey) == "" {
		return req, fmt.Errorf("--name and --model must not be blank")
	}
	if err := rejectSecretText("--model", o.modelKey); err != nil {
		return req, err
	}
	if o.status != "enabled" && o.status != "disabled" {
		return req, fmt.Errorf("--status must be enabled or disabled")
	}
	if o.promptFile != "" {
		prompt, err := readPromptFile(o.promptFile)
		if err != nil {
			return req, fmt.Errorf("--prompt-file: %w", err)
		}
		req.Prompt = prompt
	} else if o.prompt != "" {
		if err := validatePromptText("--prompt", o.prompt); err != nil {
			return req, err
		}
	}
	if o.pluginsJSON != "" {
		if err := decodeJSONFlag("plugins-json", o.pluginsJSON, &req.Plugins); err != nil {
			return req, err
		}
		if req.Plugins == nil {
			return req, fmt.Errorf("--plugins-json must be a JSON array")
		}
	}
	found := false
	for i := range req.Plugins {
		p := &req.Plugins[i]
		if p.PluginKey != "make_model" {
			continue
		}
		if found || p.Config["modelKey"] != o.modelKey || p.Enabled != nil && !*p.Enabled {
			return req, fmt.Errorf("conflicting make_model binding and --model")
		}
		found = true
		p.Enabled = boolPtr(true)
	}
	if !found {
		req.Plugins = append(req.Plugins, api.CreateAgentPlugin{PluginKey: "make_model", Enabled: boolPtr(true), Config: map[string]any{"modelKey": o.modelKey}})
	}
	// 对最终发送的全部插件配置（包含自动补齐的 make_model）统一执行配置与凭据扫描。
	for i := range req.Plugins {
		if err := validatePluginInput(req.Plugins[i]); err != nil {
			return req, err
		}
	}
	return req, nil
}
