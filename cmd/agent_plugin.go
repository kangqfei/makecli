// 应用级 Plugin/Skill 目录和按版本读取的文件。
package cmd

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/olekukonko/tablewriter"
	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

func newAgentPluginCmd() *cobra.Command {
	group := &cobra.Command{Use: "plugin", Short: "Browse agent plugins"}
	group.AddCommand(pluginListCommand(false), pluginInfoCommand(false, false), pluginInfoCommand(false, true), pluginFileCommand())
	return group
}

func checkExpand(expand []string) error {
	seen := map[string]bool{}
	for _, key := range expand {
		if seen[key] || key != "usage" && key != "files" {
			return fmt.Errorf("--expand accepts usage,files without duplicates")
		}
		seen[key] = true
	}
	return nil
}

func pluginListCommand(skill bool) *cobra.Command {
	var s agentScope
	cmd := &cobra.Command{Use: "list", Short: "List available plugins in an app", Args: cobra.NoArgs}
	f := cmd.Flags()
	page := f.Int("page", 1, "page number")
	size := f.Int("size", 20, "page size (1–100)")
	typ := "skill"
	if !skill {
		f.StringVar(&typ, "type", "", "plugin type")
	}
	owner := f.String("owner-scope", "", "platform|app")
	expand := f.StringSlice("expand", nil, "usage,files")
	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, _ []string) error {
		if *owner != "" && *owner != "app" && *owner != "platform" {
			return fmt.Errorf("--owner-scope must be platform or app")
		}
		if *page < 1 || *size < 1 || *size > 100 {
			return fmt.Errorf("invalid --page or --size")
		}
		return checkExpand(*expand)
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if *owner != "" && *owner != "app" && *owner != "platform" {
			return fmt.Errorf("--owner-scope must be platform or app")
		}
		var filters []string
		if typ != "" {
			filters = append(filters, "type == "+celString(typ))
		}
		if *owner != "" {
			filters = append(filters, "ownerScope == "+celString(*owner))
		}
		return runAgentPluginList(s.app, *page, *size, s.output, strings.Join(filters, " && "), *expand)
	}
	return cmd
}

func runAgentPluginList(app string, page, size int, output, filter string, expand []string) error {
	if page < 1 || size < 1 || size > 100 {
		return fmt.Errorf("invalid --page or --size")
	}
	if err := checkExpand(expand); err != nil {
		return err
	}
	c, err := newClientFromProfile()
	if err != nil {
		return err
	}
	list, total, err := c.ListAgentPlugins(app, page, size, filter, expand)
	if err != nil {
		return err
	}
	format, err := resolveOutputFormat(output)
	if err != nil {
		return err
	}
	if format == outputJSON {
		return writeJSON(map[string]any{"data": list, "pagination": map[string]int{"count": len(list), "page": page, "size": size, "total": total}})
	}
	if len(list) == 0 {
		fmt.Println("No agent plugins found.")
		return nil
	}
	table := tablewriter.NewTable(os.Stdout)
	table.Header("KEY", "NAME", "DESCRIPTION", "TYPE", "VERSION", "OWNER", "STATUS", "USAGE", "FILES")
	for i := range list {
		p := &list[i]
		usage, files := "-", "-"
		if p.Usage != nil {
			usage = fmt.Sprint(p.Usage.Count)
		}
		if p.Package != nil && p.Package.Files != nil {
			files = fmt.Sprint(len(p.Package.Files))
		}
		if err := table.Append([]string{p.Key, p.Name, p.Description, p.Type, fmt.Sprint(p.Version), p.OwnerScope, p.Status, usage, files}); err != nil {
			return err
		}
	}
	if err := table.Render(); err != nil {
		return err
	}
	fmt.Printf("\nShowing %d of %d plugins\n", len(list), total)
	return nil
}

func pluginInfoCommand(skill, usage bool) *cobra.Command {
	var s agentScope
	verb := "info"
	if usage {
		verb = "usage"
	}
	cmd := &cobra.Command{Use: verb + " <pluginKey>", Short: "Read plugin " + verb + " at an optional version", Args: cobra.ExactArgs(1)}
	version := cmd.Flags().Int("version", 0, "specific version")
	expand := []string{"usage"}
	if !usage {
		cmd.Flags().StringSliceVar(&expand, "expand", nil, "usage,files")
	}
	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if !validPluginKey(args[0]) {
			return fmt.Errorf("invalid pluginKey %q", args[0])
		}
		if err := validatePluginVersionFlag(cmd, "version", *version); err != nil {
			return err
		}
		return checkExpand(expand)
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := checkExpand(expand); err != nil {
			return err
		}
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		p, err := c.GetPlugin(s.app, args[0], *version, expand...)
		if err != nil {
			return err
		}
		if skill && p.Type != "skill" {
			return fmt.Errorf("plugin is not a skill")
		}
		if usage {
			if p.Usage == nil {
				return fmt.Errorf("plugin usage unavailable")
			}
			if s.json() {
				return writeJSON(p.Usage)
			}
			return renderPluginUsage(p.Key, p.Usage)
		}
		if s.json() {
			return writeJSON(p)
		}
		return renderPluginInfo(p)
	}
	return cmd
}

func renderPluginInfo(p *api.AgentPluginDefinition) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Key", p.Key},
		{"Name", p.Name},
		{"Type", p.Type},
		{"Version", fmt.Sprint(p.Version)},
		{"Owner Scope", firstNonEmpty(p.OwnerScope, "-")},
		{"Status", firstNonEmpty(p.Status, "-")},
		{"Description", firstNonEmpty(p.Description, "-")},
	}
	if p.Package != nil {
		rows = append(rows,
			[]string{"Entry Path", firstNonEmpty(p.Package.EntryPath, "-")},
			[]string{"Source Type", firstNonEmpty(p.Package.SourceType, "-")},
			[]string{"Manifest Digest", firstNonEmpty(p.Package.ManifestDigest, "-")},
		)
		if p.Package.Files != nil {
			rows = append(rows, []string{"Files", fmt.Sprint(len(p.Package.Files))})
		}
	}
	if p.Usage != nil {
		rows = append(rows,
			[]string{"Usage Count", fmt.Sprint(p.Usage.Count)},
			[]string{"Impact Digest", firstNonEmpty(p.Usage.ImpactDigest, "-")},
		)
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}

func renderPluginUsage(key string, u *api.PluginUsage) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Plugin Key", key},
		{"Usage Count", fmt.Sprint(u.Count)},
		{"Impact Digest", firstNonEmpty(u.ImpactDigest, "-")},
		{"Bound Agents", fmt.Sprint(len(u.Agents))},
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}

func pluginFileCommand() *cobra.Command {
	var app string
	cmd := &cobra.Command{Use: "file <pluginKey> <path>", Short: "Download and verify a plugin file", Args: cobra.ExactArgs(2)}
	var version *int
	addAgentTargetPrecheck(cmd, &app, func(cmd *cobra.Command, args []string) error {
		if !validPluginKey(args[0]) {
			return fmt.Errorf("invalid pluginKey %q", args[0])
		}
		if err := validatePluginVersionFlag(cmd, "version", *version); err != nil {
			return err
		}
		return safePackagePath(args[1])
	})
	version = cmd.Flags().Int("version", 0, "specific version")
	out := cmd.Flags().String("out", "", "write to a new file instead of stdout")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := safePackagePath(args[1]); err != nil {
			return err
		}
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		if *version == 0 {
			p, err := c.GetPlugin(app, args[0], 0)
			if err != nil {
				return err
			}
			*version = p.Version
		}
		file, err := c.GetPluginFile(app, args[0], *version, args[1])
		if err != nil {
			return err
		}
		data, err := decodePluginFile(file)
		if err != nil {
			return err
		}
		if *out != "" {
			return writeNewFile(*out, data)
		}
		_, err = os.Stdout.Write(data)
		return err
	}
	return cmd
}

func decodePluginFile(file *api.PluginFile) ([]byte, error) {
	var data []byte
	switch file.Encoding {
	case "utf8":
		if !utf8.ValidString(file.Content) {
			return nil, fmt.Errorf("invalid UTF-8")
		}
		data = []byte(file.Content)
	case "base64":
		var err error
		data, err = base64.StdEncoding.Strict().DecodeString(file.Content)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unsupported file encoding")
	}
	if len(data) > maxPackageFile || len(data) != file.Size || fmt.Sprintf("%x", sha256.Sum256(data)) != file.Digest {
		return nil, fmt.Errorf("size or SHA-256 mismatch for %q", file.Path)
	}
	return data, nil
}
