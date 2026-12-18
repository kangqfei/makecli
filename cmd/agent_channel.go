// 渠道只投影状态，不输出 config、secretFields、回调地址或核验凭据。
package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/olekukonko/tablewriter"
	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

type channelReport struct {
	Channel         string   `json:"channel"`
	BindingID       string   `json:"bindingId,omitempty"`
	Enabled         bool     `json:"enabled"`
	State           string   `json:"state"`
	DeploymentReady *bool    `json:"deploymentReady,omitempty"`
	Component       string   `json:"agentComponentState,omitempty"`
	Publish         string   `json:"feishuPublishState,omitempty"`
	Missing         []string `json:"missing,omitempty"`
}

func projectChannels(plugins []api.AgentPlugin, filter string) []channelReport {
	rows := []channelReport{}
	for _, name := range []string{"webchat", "feishu"} {
		if filter != "" && name != filter {
			continue
		}
		found := false
		for i := range plugins {
			p := &plugins[i]
			if p.PluginKey != "channel_"+name {
				continue
			}
			found = true
			r := channelReport{Channel: name, BindingID: p.ID, Enabled: p.Enabled, State: "unknown"}
			if b := p.BindingStatus; b != nil {
				r.State = b.State
				r.DeploymentReady = b.DeploymentReady
				r.Component = b.AgentComponentState
				r.Publish = b.FeishuPublishState
				r.Missing = b.Missing
			}
			rows = append(rows, r)
		}
		if !found {
			rows = append(rows, channelReport{Channel: name, State: "unbound"})
		}
	}
	return rows
}

func renderChannels(rows []channelReport) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("CHANNEL", "BINDING", "ENABLED", "STATE", "DEPLOYED", "COMPONENT", "PUBLISH", "MISSING")
	for _, r := range rows {
		deployed := "-"
		if r.DeploymentReady != nil {
			deployed = fmt.Sprint(*r.DeploymentReady)
		}
		if err := table.Append([]string{
			r.Channel,
			firstNonEmpty(r.BindingID, "-"),
			fmt.Sprint(r.Enabled),
			firstNonEmpty(r.State, "-"),
			deployed,
			firstNonEmpty(r.Component, "-"),
			firstNonEmpty(r.Publish, "-"),
			firstNonEmpty(strings.Join(r.Missing, ", "), "-"),
		}); err != nil {
			return err
		}
	}
	return table.Render()
}

func newAgentChannelCmd() *cobra.Command {
	group := &cobra.Command{Use: "channel", Short: "Inspect channels, toggle WebChat/Feishu, configure Feishu group chat, or verify a binding"}
	for _, verb := range []string{"list", "status", "enable", "disable", "verify"} {
		var s agentScope
		var name, id string
		cmd := &cobra.Command{Use: verb + " <agentKey>", Short: verb + " agent channel", Args: cobra.ExactArgs(1)}
		if verb != "list" {
			cmd.Flags().StringVar(&name, "channel", "", "webchat|feishu")
		}
		if verb == "verify" {
			cmd.Flags().StringVar(&id, "binding", "", "channel binding ID")
			cmd.MarkFlagsOneRequired("binding", "channel")
			cmd.MarkFlagsMutuallyExclusive("binding", "channel")
		}
		var mutation api.BindingMutation
		toggle := verb == "enable" || verb == "disable"
		if toggle {
			_ = cmd.MarkFlagRequired("channel")
			addAgentMutationFlags(cmd, &mutation.ExpectedConfigVersionID, &mutation.RequestID, &mutation.DryRun)
		}
		s.flagsWithPrecheck(cmd, func(_ *cobra.Command, args []string) error {
			if name != "" && name != "webchat" && name != "feishu" {
				return fmt.Errorf("unsupported --channel for %s", verb)
			}
			if toggle && name != "webchat" && name != "feishu" {
				return fmt.Errorf("unsupported --channel for %s", verb)
			}
			return validResourceKey(args[0])
		})
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if name != "" && name != "webchat" && name != "feishu" {
				return fmt.Errorf("unsupported --channel for %s", verb)
			}
			if toggle && name != "webchat" && name != "feishu" {
				return fmt.Errorf("unsupported --channel for %s", verb)
			}
			if err := validResourceKey(args[0]); err != nil {
				return err
			}
			c, err := newClientFromProfile()
			if err != nil {
				return err
			}
			t := api.BindingTarget{AppKey: s.app, AgentKey: args[0], BindingID: id}
			var list []api.AgentPlugin
			switch {
			case toggle:
				if verb == "disable" || name == "feishu" {
					// 按 pluginKey 的 Patch 会新增空绑定；停用任意渠道或启用飞书渠道均只允许命中已有绑定 ID。
					current, err := c.GetAgent(args[0], s.app)
					if err != nil {
						return err
					}
					var b *api.AgentPlugin
					if name == "feishu" {
						bindings, bErr := inspectFeishuBindings(current)
						if bErr != nil {
							return bErr
						}
						if len(bindings) == 0 {
							return fmt.Errorf("no channel_feishu binding found; run `makecli agent channel feishu register %s` first", args[0])
						}
						if len(bindings) > 1 {
							return fmt.Errorf("agent %q has %d channel_feishu bindings; clean up duplicate bindings before toggling", args[0], len(bindings))
						}
						b = bindings[0]
					} else {
						var bErr error
						b, bErr = uniqueBinding(current, "channel_"+name)
						if bErr != nil {
							return bErr
						}
					}
					t.BindingID = b.ID
					if err := guardRevision(&mutation, current); err != nil {
						return err
					}
				} else {
					t.PluginKey = "channel_webchat"
				}
				mutation.BindingTarget = t
				mutation.RequestID = agentRequestID(mutation.RequestID)
				a, err := c.PatchBinding(api.BindingPatch{BindingMutation: mutation, Enabled: boolPtr(verb == "enable")})
				if err != nil {
					return err
				}
				list = a.Plugins
			case verb == "verify":
				if id == "" {
					a, err := c.GetAgent(args[0], s.app)
					if err != nil {
						return err
					}
					b, err := uniqueBinding(a, "channel_"+name)
					if err != nil {
						return err
					}
					t.BindingID = b.ID
				} else {
					// 按绑定 ID 核验前先只读确认确为支持的渠道插件，避免对普通插件误触发 StatusResource 实时核验。
					existing, err := c.ReadBinding(t, false)
					if err != nil {
						return err
					}
					if existing.PluginKey != "channel_feishu" && existing.PluginKey != "channel_webchat" {
						return fmt.Errorf("not a supported channel binding: %q", existing.PluginKey)
					}
				}
				b, err := c.ReadBinding(t, true)
				if err != nil {
					return err
				}
				if b.PluginKey != "channel_feishu" && b.PluginKey != "channel_webchat" {
					return fmt.Errorf("not a supported channel binding: %q", b.PluginKey)
				}
				name = strings.TrimPrefix(b.PluginKey, "channel_")
				list = []api.AgentPlugin{*b}
			default:
				a, err := c.GetAgent(args[0], s.app)
				if err != nil {
					return err
				}
				list = a.Plugins
			}
			rows := projectChannels(list, name)
			if s.json() {
				return writeJSON(rows)
			}
			return renderChannels(rows)
		}
		group.AddCommand(cmd)
	}
	group.AddCommand(newAgentChannelFeishuCmd())
	return group
}
