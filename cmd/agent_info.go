/**
 * [INPUT]: 依赖 cmd/client、validResourceKey、validAgentAppKey、cmd/output、internal/api、encoding/json、fmt、os、github.com/olekukonko/tablewriter、github.com/spf13/cobra
 * [OUTPUT]: 对外提供 newAgentInfoCmd；包内 runAgentInfo/renderAgentInfo
 * [POS]: cmd/agent 的详情子命令，示例按 info <agentKey> --app <appKey> 只读查询，文本展示基本信息、提示词与插件，JSON 返回完整配置
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/olekukonko/tablewriter"
	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

func newAgentInfoCmd() *cobra.Command {
	var appKey, output string
	cmd := &cobra.Command{
		Use:          "info <agentKey>",
		Short:        "Show agent details on Make app",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Example:      "  makecli agent info poc_agent --app agent_poc\n  makecli agent info poc_agent --app agent_poc --output json",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runAgentInfo(args[0], appKey, output)
		},
	}
	addAgentTargetPrecheck(cmd, &appKey, func(_ *cobra.Command, args []string) error {
		if _, err := resolveOutputFormat(output); err != nil {
			return err
		}
		return validResourceKey(args[0])
	})
	addOutputFlag(cmd, &output)
	return cmd
}

func runAgentInfo(key, appKey, output string) error {
	output, err := resolveOutputFormat(output)
	if err != nil {
		return err
	}
	if err := validResourceKey(key); err != nil {
		return err
	}
	if err := validAgentAppKey(appKey); err != nil {
		return err
	}
	client, err := newClientFromProfile()
	if err != nil {
		return err
	}
	agent, err := client.GetAgent(key, appKey)
	if err != nil {
		return err
	}
	if output == outputJSON {
		return writeJSON(agent)
	}
	return renderAgentInfo(agent)
}

func renderAgentInfo(agent *api.Agent) error {
	for _, field := range [][2]string{
		{"Key:", agent.Key}, {"Name:", agent.Name}, {"Description:", agent.Description},
		{"App:", agent.AppKey}, {"Model:", agent.Model()}, {"Runtime:", agent.RuntimeKey},
		{"Status:", agent.Status}, {"Created At:", agent.Meta.CreatedAt}, {"Updated At:", agent.Meta.UpdatedAt},
		{"Config ID:", agent.ConfigVersion.ID}, {"Version:", fmt.Sprint(agent.ConfigVersion.Version)}, {"Prompt:", agent.Prompt},
	} {
		fmt.Printf("%-13s %s\n", field[0], field[1])
	}
	if len(agent.Plugins) == 0 {
		fmt.Printf("%-13s %s\n", "Plugins:", "-")
		return nil
	}
	rows := make([][]string, len(agent.Plugins))
	for i, plugin := range agent.Plugins {
		config, err := json.Marshal(plugin.Config)
		if err != nil {
			return err
		}
		endpoint := "-"
		state := "-"
		if b := plugin.BindingStatus; b != nil {
			state = b.State
			if b.Endpoint != nil {
				endpoint = b.Endpoint.ServerURL
			}
		}
		rows[i] = []string{plugin.ID, plugin.PluginKey, fmt.Sprint(plugin.Enabled), string(config), state, endpoint}
	}
	fmt.Println()
	table := tablewriter.NewTable(os.Stdout)
	table.Header("ID", "PLUGIN", "ENABLED", "CONFIG", "STATE", "ENDPOINT")
	if err := table.Bulk(rows); err != nil {
		return err
	}
	if err := table.Render(); err != nil {
		return err
	}
	for i := range agent.Plugins {
		switch agent.Plugins[i].PluginKey {
		case "channel_webchat", "channel_feishu":
			return renderChannels(projectChannels(agent.Plugins, ""))
		}
	}
	return nil
}
