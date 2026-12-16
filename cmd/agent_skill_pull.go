// 验证完整清单后下载到同一文件系统的临时目录，再替换目标。
package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

func skillPullCommand() *cobra.Command {
	var app string
	cmd := &cobra.Command{Use: "pull <pluginKey>", Short: "Verify and install a Skill package with rollback on replacement failure", Args: cobra.ExactArgs(1)}
	addAgentTarget(cmd, &app)
	f := cmd.Flags()
	out := f.String("out", "", "destination directory")
	_ = cmd.MarkFlagRequired("out")
	version := f.Int("version", 0, "specific version")
	force := f.Bool("force", false, "replace a nonempty destination directory")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		p, err := c.GetPlugin(app, args[0], *version, "files")
		if err != nil {
			return err
		}
		if p.Type != "skill" || p.Package == nil {
			return fmt.Errorf("missing Skill package")
		}
		return installSkill(*out, *force, p.Package.Files, func(path string) (*api.PluginFile, error) { return c.GetPluginFile(app, p.Key, p.Version, path) })
	}
	return cmd
}

func installSkill(out string, force bool, files []api.FileEntry, fetch func(string) (*api.PluginFile, error)) error {
	var limits packageLimits
	for _, f := range files {
		if err := limits.add(f.Path, f.Size); err != nil {
			return err
		}
		if !digestPattern.MatchString(f.Digest) {
			return fmt.Errorf("invalid SHA-256 for %q", f.Path)
		}
	}
	if !limits.entry {
		return fmt.Errorf("missing root SKILL.md")
	}
	dest, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if dest == filepath.Dir(dest) || cwd == dest || strings.HasPrefix(cwd, dest+string(os.PathSeparator)) || strings.EqualFold(filepath.Base(dest), ".git") {
		return fmt.Errorf("unsafe output directory")
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return err
	}
	dest = filepath.Join(parent, filepath.Base(dest))
	if cwd == dest || strings.HasPrefix(cwd, dest+string(os.PathSeparator)) {
		return fmt.Errorf("cannot replace working directory or its ancestors")
	}
	info, err := os.Lstat(dest)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info != nil {
		if !info.IsDir() {
			return fmt.Errorf("--out must be a directory, symlinks forbidden")
		}
		entries, err := os.ReadDir(dest)
		if err != nil {
			return err
		}
		if len(entries) > 0 && !force {
			return fmt.Errorf("destination not empty, use --force")
		}
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dest), ".skill-stage-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for _, entry := range files {
		file, err := fetch(entry.Path)
		if err != nil {
			return err
		}
		if file.Path != entry.Path || file.Size != entry.Size || file.Digest != entry.Digest {
			return fmt.Errorf("manifest mismatch: %q", entry.Path)
		}
		data, err := decodePluginFile(file)
		if err != nil {
			return err
		}
		path := filepath.Join(tmp, filepath.FromSlash(entry.Path))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := writeNewFile(path, data); err != nil {
			return err
		}
	}
	if info == nil {
		return os.Rename(tmp, dest)
	}
	current, err := os.Lstat(dest)
	if err != nil || !os.SameFile(info, current) {
		return fmt.Errorf("destination changed during download")
	}
	if !force {
		entries, err := os.ReadDir(dest)
		if err != nil || len(entries) > 0 {
			return fmt.Errorf("destination no longer empty")
		}
	}
	return swapSkillDir(tmp, dest)
}
