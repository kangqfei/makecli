// 单绑定命令。按插件定位已有项时先消除歧义，避免把 update 意外变成新增。
package cmd

import (
	"fmt"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

func newAgentBindingCmd() *cobra.Command {
	group := &cobra.Command{Use: "binding", Short: "Manage individual agent plugin bindings"}
	for _, verb := range []string{"list", "info", "add", "update", "enable", "disable", "remove", "verify"} {
		group.AddCommand(bindingCommand(verb))
	}
	return group
}

func uniqueBinding(a *api.Agent, key string) (*api.AgentPlugin, error) {
	var b *api.AgentPlugin
	for i := range a.Plugins {
		if a.Plugins[i].PluginKey != key {
			continue
		}
		if b != nil {
			return nil, fmt.Errorf("multiple bindings for %s, specify --binding", key)
		}
		b = &a.Plugins[i]
	}
	if b == nil || b.ID == "" {
		return nil, fmt.Errorf("no binding for %s, use binding add", key)
	}
	return b, nil
}

func guardRevision(m *api.BindingMutation, a *api.Agent) error {
	if m.ExpectedConfigVersionID == "" {
		m.ExpectedConfigVersionID = a.ConfigVersion.ID
	}
	if m.ExpectedConfigVersionID == "" {
		return fmt.Errorf("cannot safely modify binding without configVersion.id")
	}
	return nil
}

func bindingCommand(verb string) *cobra.Command {
	var s agentScope
	var p api.BindingPatch
	var config string
	var enabled bool
	var version int
	cmd := &cobra.Command{Use: verb + " <agentKey>", Short: verb + " agent plugin binding", Args: cobra.ExactArgs(1)}
	f := cmd.Flags()
	read := verb == "info" || verb == "verify"
	if verb != "list" && verb != "add" {
		f.StringVar(&p.BindingID, "binding", "", "binding ID")
	}
	if read {
		_ = cmd.MarkFlagRequired("binding")
	}
	if !read && verb != "list" {
		f.StringVar(&p.PluginKey, "plugin", "", "plugin key")
		if verb == "add" {
			_ = cmd.MarkFlagRequired("plugin")
		} else {
			cmd.MarkFlagsOneRequired("binding", "plugin")
			cmd.MarkFlagsMutuallyExclusive("binding", "plugin")
		}
		addAgentMutationFlags(cmd, &p.ExpectedConfigVersionID, &p.RequestID, &p.DryRun)
	}
	if verb == "add" || verb == "update" {
		f.StringVar(&p.VersionPolicy, "version-policy", "", "pinned|latest")
		f.IntVar(&version, "version", 0, "pinned plugin version")
		f.BoolVar(&enabled, "enabled", true, "enable binding")
		f.StringVar(&config, "config-json", "", "replace non-secret configuration ("+jsonFlagForms+")")
	}
	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if err := validResourceKey(args[0]); err != nil {
			return err
		}
		if f.Changed("config-json") {
			var cfg map[string]any
			if err := decodeJSONFlag("config-json", config, &cfg); err != nil {
				return err
			}
			if cfg == nil {
				return fmt.Errorf("--config-json requires an object")
			}
			if err := checkConfig(cfg); err != nil {
				return err
			}
		}
		return nil
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		p.AppKey, p.AgentKey = s.app, args[0]
		if err := validResourceKey(p.AgentKey); err != nil {
			return err
		}
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		if verb == "list" {
			a, err := c.GetAgent(p.AgentKey, s.app)
			if err != nil {
				return err
			}
			return writeJSON(a.Plugins)
		}
		if read {
			b, err := c.ReadBinding(p.BindingTarget, verb == "verify")
			if err != nil {
				return err
			}
			return writeJSON(b)
		}
		p.RequestID = agentRequestID(p.RequestID)
		if verb == "remove" {
			return s.show(c.DeleteBinding(p.BindingMutation))
		}
		if f.Changed("config-json") {
			var cfg map[string]any
			if err := decodeJSONFlag("config-json", config, &cfg); err != nil {
				return err
			}
			if cfg == nil {
				return fmt.Errorf("--config-json requires an object")
			}
			if err := checkConfig(cfg); err != nil {
				return err
			}
			p.Config = &cfg
		}
		if f.Changed("enabled") {
			p.Enabled = &enabled
		}
		if verb == "enable" || verb == "disable" {
			p.Enabled = boolPtr(verb == "enable")
		}
		if version != 0 {
			p.PluginVersion = &version
		}
		if p.VersionPolicy != "" && p.VersionPolicy != "pinned" && p.VersionPolicy != "latest" || p.VersionPolicy == "latest" && version != 0 {
			return fmt.Errorf("use pinned with --version, or latest without --version")
		}
		if verb == "update" && p.VersionPolicy == "" && p.Enabled == nil && p.Config == nil && p.PluginVersion == nil {
			return fmt.Errorf("no binding changes supplied")
		}
		if p.PluginKey != "" {
			a, err := c.GetAgent(p.AgentKey, s.app)
			if err != nil {
				return err
			}
			if verb == "add" {
				for i := range a.Plugins {
					if a.Plugins[i].PluginKey == p.PluginKey {
						return fmt.Errorf("binding exists, use binding update --binding %s", a.Plugins[i].ID)
					}
				}
			} else {
				b, err := uniqueBinding(a, p.PluginKey)
				if err != nil {
					return err
				}
				p.BindingID, p.PluginKey = b.ID, ""
			}
			if err := guardRevision(&p.BindingMutation, a); err != nil {
				return err
			}
		}
		return s.show(c.PatchBinding(p))
	}
	return cmd
}
