// 单绑定命令。按插件定位已有项时先消除歧义，避免把 update 意外变成新增。
package cmd

import (
	"fmt"
	"os"
	"strings"

	"github.com/olekukonko/tablewriter"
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
		if p.PluginKey != "" && !validPluginKey(p.PluginKey) {
			return fmt.Errorf("invalid --plugin %q", p.PluginKey)
		}
		if verb == "list" || read || verb == "remove" {
			return nil
		}
		if err := validatePluginVersionFlag(cmd, "version", version); err != nil {
			return err
		}
		if version != 0 {
			p.PluginVersion = &version
		}
		if p.VersionPolicy != "" && p.VersionPolicy != "pinned" && p.VersionPolicy != "latest" || p.VersionPolicy == "latest" && version != 0 || verb == "add" && p.VersionPolicy == "pinned" && version == 0 {
			return fmt.Errorf("use pinned with --version, or latest without --version")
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
		if verb == "update" && p.VersionPolicy == "" && p.Enabled == nil && p.Config == nil && p.PluginVersion == nil {
			return fmt.Errorf("no binding changes supplied")
		}
		return nil
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		p.AppKey, p.AgentKey = s.app, args[0]
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		if verb == "list" {
			a, err := c.GetAgent(p.AgentKey, s.app)
			if err != nil {
				return err
			}
			if s.json() {
				return writeJSON(a.Plugins)
			}
			return renderBindingList(a.Plugins)
		}
		if read {
			b, err := c.ReadBinding(p.BindingTarget, verb == "verify")
			if err != nil {
				return err
			}
			if s.json() {
				return writeJSON(b)
			}
			return renderBindingInfo(b)
		}
		p.RequestID = agentRequestID(p.RequestID)
		if verb == "remove" {
			return s.show(c.DeleteBinding(p.BindingMutation))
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

func renderBindingList(plugins []api.AgentPlugin) error {
	if len(plugins) == 0 {
		fmt.Println("No agent plugin bindings found.")
		return nil
	}
	table := tablewriter.NewTable(os.Stdout)
	table.Header("BINDING ID", "PLUGIN KEY", "ENABLED", "POLICY", "VERSION", "STATE")
	for i := range plugins {
		b := &plugins[i]
		policy := firstNonEmpty(b.VersionPolicy, "-")
		ver := "-"
		switch {
		case b.PluginVersion != nil:
			ver = fmt.Sprint(*b.PluginVersion)
		case b.ResolvedPluginVersion > 0:
			ver = fmt.Sprint(b.ResolvedPluginVersion)
		}
		state := "-"
		if b.BindingStatus != nil && b.BindingStatus.State != "" {
			state = b.BindingStatus.State
		}
		if err := table.Append([]string{b.ID, b.PluginKey, fmt.Sprint(b.Enabled), policy, ver, state}); err != nil {
			return err
		}
	}
	return table.Render()
}

func renderBindingInfo(b *api.AgentPlugin) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	ver := "-"
	if b.PluginVersion != nil {
		ver = fmt.Sprint(*b.PluginVersion)
	}
	resolved := "-"
	if b.ResolvedPluginVersion > 0 {
		resolved = fmt.Sprint(b.ResolvedPluginVersion)
	}
	rows := [][]string{
		{"Binding ID", b.ID},
		{"Plugin Key", b.PluginKey},
		{"Enabled", fmt.Sprint(b.Enabled)},
		{"Version Policy", firstNonEmpty(b.VersionPolicy, "-")},
		{"Plugin Version", ver},
		{"Resolved Version", resolved},
	}
	if b.BindingStatus != nil {
		rows = append(rows, []string{"State", firstNonEmpty(b.BindingStatus.State, "-")})
		if b.BindingStatus.ReferenceStatus != "" {
			rows = append(rows, []string{"Reference Status", b.BindingStatus.ReferenceStatus})
		}
		if b.BindingStatus.Connectivity != "" {
			rows = append(rows, []string{"Connectivity", b.BindingStatus.Connectivity})
		}
		if b.BindingStatus.CheckedAt != "" {
			rows = append(rows, []string{"Checked At", b.BindingStatus.CheckedAt})
		}
		if len(b.BindingStatus.Missing) > 0 {
			rows = append(rows, []string{"Missing", strings.Join(b.BindingStatus.Missing, ", ")})
		}
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}
