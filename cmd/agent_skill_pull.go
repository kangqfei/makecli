// 验证完整包清单摘要与逐文件哈希后，在同文件系统无符号链接父目录下暂存并原子替换目标。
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
		return installSkill(*out, *force, p.Package, func(path string) (*api.PluginFile, error) { return c.GetPluginFile(app, p.Key, p.Version, path) })
	}
	return cmd
}

func installSkill(out string, force bool, pkg *api.PluginPackage, fetch func(string) (*api.PluginFile, error)) error {
	if pkg == nil || !digestPattern.MatchString(pkg.ManifestDigest) {
		return fmt.Errorf("missing or invalid Skill package manifest digest")
	}
	entryPath := pkg.EntryPath
	if entryPath == "" {
		entryPath = skillEntry
	}
	if entryPath != skillEntry {
		return fmt.Errorf("unsupported Skill entryPath %q", entryPath)
	}
	var limits packageLimits
	for _, f := range pkg.Files {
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
	if got := computeManifestDigest(pkg.Files); got != pkg.ManifestDigest {
		return fmt.Errorf("skill manifest digest mismatch (expected %s, computed %s)", pkg.ManifestDigest, got)
	}

	rawDest, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if rawDest == filepath.Dir(rawDest) || strings.EqualFold(filepath.Base(rawDest), ".git") {
		return fmt.Errorf("unsafe output directory")
	}
	// 逐级检查父路径拒绝符号链接，并在固定父目录句柄上创建缺失的中间目录。
	parentRoot, baseName, resolvedParent, err := openNoSymlinkParent(rawDest, true)
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	dest := filepath.Join(resolvedParent, baseName)

	blocked, err := isCWDOrAncestor(dest)
	if err != nil {
		return err
	}
	if blocked {
		return fmt.Errorf("cannot replace working directory or its ancestors")
	}

	info, err := parentRoot.Lstat(baseName)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if info != nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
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

	tmp, err := os.MkdirTemp(resolvedParent, ".skill-stage-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	stageRoot, err := os.OpenRoot(tmp)
	if err != nil {
		return err
	}
	defer func() { _ = stageRoot.Close() }()

	verified := make([]api.FileEntry, 0, len(pkg.Files))
	for _, entry := range pkg.Files {
		file, err := fetch(entry.Path)
		if err != nil {
			return err
		}
		if file.Path != entry.Path || file.Size != entry.Size || file.Digest != entry.Digest {
			return fmt.Errorf("manifest mismatch: %q", entry.Path)
		}
		if entry.MediaType != "" && file.MediaType != "" && file.MediaType != entry.MediaType {
			return fmt.Errorf("mediaType mismatch: %q", entry.Path)
		}
		data, err := decodePluginFile(file)
		if err != nil {
			return err
		}
		if entry.Path == entryPath {
			if err := validateMarkdownStructure(data); err != nil {
				return fmt.Errorf("downloaded %s failed validation: %w", entryPath, err)
			}
		}
		if err := writeStagedFile(stageRoot, entry.Path, data); err != nil {
			return err
		}
		verified = append(verified, entry)
	}
	if computeManifestDigest(verified) != pkg.ManifestDigest {
		return fmt.Errorf("downloaded Skill manifest digest mismatch")
	}

	if info == nil {
		return os.Rename(tmp, dest)
	}
	current, err := parentRoot.Lstat(baseName)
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

func writeStagedFile(stageRoot *os.Root, slashPath string, data []byte) error {
	parts := strings.Split(slashPath, "/")
	cur := stageRoot
	var opened []*os.Root
	defer func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}()
	for _, dirPart := range parts[:len(parts)-1] {
		if err := cur.Mkdir(dirPart, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		next, err := cur.OpenRoot(dirPart)
		if err != nil {
			return err
		}
		opened = append(opened, next)
		cur = next
	}
	return writeNewFileAt(cur, parts[len(parts)-1], data)
}
