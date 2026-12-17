// 基于显式 flag 的增量更新。模型变更沿用单绑定接口，避免回写整个 plugins。
package cmd

import (
	"fmt"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

func newAgentUpdateCmd() *cobra.Command {
	var s agentScope
	var req api.UpdateAgentRequest
	cmd := &cobra.Command{Use: "update <agentKey>", Short: "Patch only specified fields of an agent", Args: cobra.ExactArgs(1)}
	f := cmd.Flags()
	name := f.String("name", "", "display name")
	desc := f.String("description", "", "description")
	clearDesc := f.Bool("clear-description", false, "clear description")
	prompt := f.String("prompt", "", "instructions")
	file := f.String("prompt-file", "", "UTF-8 instructions file")
	clearPrompt := f.Bool("clear-prompt", false, "clear instructions")
	runtime := f.String("runtime", "", "runtime key")
	status := f.String("status", "", "enabled|disabled")
	model := f.String("model", "", "change only the existing make_model binding")
	plugins := f.String("plugins-json", "", "replace all bindings ("+jsonFlagForms+")")
	addAgentMutationFlags(cmd, &req.ExpectedConfigVersionID, &req.RequestID, &req.DryRun)
	cmd.MarkFlagsMutuallyExclusive("description", "clear-description")
	cmd.MarkFlagsMutuallyExclusive("prompt", "prompt-file", "clear-prompt")
	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if err := validResourceKey(args[0]); err != nil {
			return err
		}
		changed := cmd.Flags().Changed
		if changed("prompt-file") {
			if _, err := readPromptFile(*file); err != nil {
				return fmt.Errorf("--prompt-file: %w", err)
			}
		} else if changed("prompt") {
			if err := validatePromptText("--prompt", *prompt); err != nil {
				return err
			}
		}
		if changed("model") {
			if err := rejectSecretText("--model", *model); err != nil {
				return err
			}
		}
		if changed("status") && *status != "enabled" && *status != "disabled" {
			return fmt.Errorf("--status must be enabled or disabled")
		}
		if changed("plugins-json") {
			var list []api.PluginBindingWrite
			if err := decodeJSONFlag("plugins-json", *plugins, &list); err != nil {
				return err
			}
			if list == nil {
				return fmt.Errorf("--plugins-json must be an array")
			}
			for i := range list {
				if err := validatePluginInput(list[i].CreateAgentPlugin); err != nil {
					return err
				}
			}
		}
		return nil
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := validResourceKey(args[0]); err != nil {
			return err
		}
		req.AppKey, req.Key = s.app, args[0]
		changed := cmd.Flags().Changed
		if changed("name") {
			req.Name = name
		}
		if changed("description") || *clearDesc {
			req.Description = desc
		}
		if changed("prompt-file") {
			loaded, err := readPromptFile(*file)
			if err != nil {
				return fmt.Errorf("--prompt-file: %w", err)
			}
			*prompt = loaded
		} else if changed("prompt") {
			if err := validatePromptText("--prompt", *prompt); err != nil {
				return err
			}
		}
		if changed("prompt") || *clearPrompt || changed("prompt-file") {
			req.Prompt = prompt
		}
		if changed("runtime") {
			req.RuntimeKey = runtime
		}
		if changed("status") {
			if *status != "enabled" && *status != "disabled" {
				return fmt.Errorf("--status must be enabled or disabled")
			}
			req.Status = status
		}
		if changed("plugins-json") {
			var list []api.PluginBindingWrite
			if err := decodeJSONFlag("plugins-json", *plugins, &list); err != nil {
				return err
			}
			if list == nil {
				return fmt.Errorf("--plugins-json must be an array")
			}
			for i := range list {
				if err := validatePluginInput(list[i].CreateAgentPlugin); err != nil {
					return err
				}
			}
			req.Plugins = &list
		}
		fields := req.Name != nil || req.Description != nil || req.Prompt != nil || req.RuntimeKey != nil || req.Status != nil || req.Plugins != nil
		if changed("model") {
			if fields {
				return fmt.Errorf("use --model alone or agent binding update for make_model")
			}
			c, a, err := s.agent(req.Key)
			if err != nil {
				return err
			}
			b, err := uniqueBinding(a, "make_model")
			if err != nil {
				return err
			}
			if b.Config == nil {
				return fmt.Errorf("missing model config, use binding update")
			}
			cfg := cleanConfig(b.Config, "", b).(map[string]any)
			cfg["modelKey"] = *model
			if err := checkConfig(cfg); err != nil {
				return err
			}
			patch := api.BindingPatch{
				BindingMutation: api.BindingMutation{
					BindingTarget:           api.BindingTarget{AppKey: s.app, AgentKey: req.Key, BindingID: b.ID},
					ExpectedConfigVersionID: req.ExpectedConfigVersionID,
					RequestID:               agentRequestID(req.RequestID), DryRun: req.DryRun,
				},
				Config: &cfg,
			}
			if err := guardRevision(&patch.BindingMutation, a); err != nil {
				return err
			}
			return s.show(c.PatchBinding(patch))
		}
		if !fields {
			return fmt.Errorf("specify at least one field to update")
		}
		client, err := newClientFromProfile()
		if err != nil {
			return err
		}
		return s.show(client.UpdateAgent(req))
	}
	return cmd
}
