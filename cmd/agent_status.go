/**
 * [INPUT]: 依赖 cmd/client、validResourceKey、validAgentAppKey、cmd/output、internal/api、fmt、github.com/spf13/cobra
 * [OUTPUT]: 包内 newAgentStatusCmd / runAgentStatus，共用 enable/disable 命令构造和执行
 * [POS]: cmd/agent 的启停子命令，仅更新 status，支持配置版本校验、幂等键和预检
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"fmt"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

func newAgentStatusCmd(action, status string) *cobra.Command {
	var output string
	var req api.UpdateAgentRequest
	cmd := &cobra.Command{
		Use:          action + " <agentKey>",
		Short:        fmt.Sprintf("%s an agent on Make app", map[string]string{"enable": "Enable", "disable": "Disable"}[action]),
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Example:      fmt.Sprintf("  makecli agent %s poc_agent --app agent_poc", action),
		RunE: func(cmd *cobra.Command, args []string) error {
			req.Key, req.Status = args[0], &status
			return runAgentStatus(req, output)
		},
	}
	addAgentTargetPrecheck(cmd, &req.AppKey, func(_ *cobra.Command, args []string) error {
		if _, err := resolveOutputFormat(output); err != nil {
			return err
		}
		return validResourceKey(args[0])
	})
	addAgentMutationFlags(cmd, &req.ExpectedConfigVersionID, &req.RequestID, &req.DryRun)
	addOutputFlag(cmd, &output)
	return cmd
}

func runAgentStatus(req api.UpdateAgentRequest, output string) error {
	output, err := resolveOutputFormat(output)
	if err != nil {
		return err
	}
	if err := validResourceKey(req.Key); err != nil {
		return err
	}
	if err := validAgentAppKey(req.AppKey); err != nil {
		return err
	}
	client, err := newClientFromProfile()
	if err != nil {
		return err
	}
	saved, err := client.UpdateAgent(req)
	if err != nil {
		return err
	}
	if output == outputJSON {
		return writeJSON(saved)
	}
	if req.DryRun {
		fmt.Printf("Dry run: Agent '%s' would be %s in app '%s'\n", saved.Key, saved.Status, saved.AppKey)
		return nil
	}
	fmt.Printf("Agent '%s' %s successfully in app '%s'\n", saved.Key, saved.Status, saved.AppKey)
	return nil
}
