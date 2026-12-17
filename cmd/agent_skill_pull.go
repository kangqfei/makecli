// 验证完整包清单摘要与逐文件哈希后，全程锚定在无符号链接父目录 *os.Root 句柄上暂存并原子替换目标。
package cmd

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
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
	// 严格对齐公开契约：entryPath 必填且必须为 SKILL.md，不静默补齐。
	if pkg.EntryPath != skillEntry {
		return fmt.Errorf("missing or unsupported Skill entryPath %q", pkg.EntryPath)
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
		empty, err := isRootDirEmpty(parentRoot, baseName)
		if err != nil {
			return err
		}
		if !empty && !force {
			return fmt.Errorf("destination not empty, use --force")
		}
	}

	// 暂存目录直接创建在已锚定的 parentRoot 下，全程记录并校验其文件身份。
	stageName := ".skill-stage-" + rand.Text()
	if err := parentRoot.Mkdir(stageName, 0700); err != nil {
		return err
	}
	stageInfo, err := parentRoot.Lstat(stageName)
	if err != nil {
		_ = parentRoot.RemoveAll(stageName)
		return err
	}
	cleanupStage := true
	defer func() {
		if !cleanupStage {
			return
		}
		if cur, statErr := parentRoot.Lstat(stageName); statErr == nil && os.SameFile(stageInfo, cur) {
			_ = parentRoot.RemoveAll(stageName)
		}
	}()

	if err := stageSkillFiles(parentRoot, stageName, pkg, fetch); err != nil {
		return err
	}

	// 在 Windows/Unix 替换前，stageRoot 已显式关闭并检查过关闭错误；再次确认暂存目录身份未被篡改。
	curStage, err := parentRoot.Lstat(stageName)
	if err != nil || !os.SameFile(stageInfo, curStage) {
		return fmt.Errorf("staging directory changed during download")
	}

	if info == nil {
		if _, statErr := parentRoot.Lstat(baseName); !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("destination created concurrently during download")
		}
		if err := parentRoot.Rename(stageName, baseName); err != nil {
			return err
		}
		cleanupStage = false
		return nil
	}
	current, err := parentRoot.Lstat(baseName)
	if err != nil || !os.SameFile(info, current) {
		return fmt.Errorf("destination changed during download")
	}
	if !force {
		empty, err := isRootDirEmpty(parentRoot, baseName)
		if err != nil || !empty {
			return fmt.Errorf("destination no longer empty")
		}
	}
	if err := swapSkillDirAt(parentRoot, stageName, baseName); err != nil {
		return err
	}
	// 目录交换成功后，原旧目录位于 stageName；仅核验身份确为原目标目录后才经本句柄清理。
	cleanupStage = false
	if swappedOld, statErr := parentRoot.Lstat(stageName); statErr == nil && os.SameFile(info, swappedOld) {
		_ = parentRoot.RemoveAll(stageName)
	}
	return nil
}

// stageSkillFiles 在独立作用域打开并显式关闭 stageRoot，确保 Windows 上重命名/交换暂存目录时无未释放句柄冲突。
func stageSkillFiles(parentRoot *os.Root, stageName string, pkg *api.PluginPackage, fetch func(string) (*api.PluginFile, error)) (retErr error) {
	stageRoot, err := parentRoot.OpenRoot(stageName)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := stageRoot.Close(); retErr == nil && closeErr != nil {
			retErr = closeErr
		}
	}()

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
		if entry.Path == pkg.EntryPath {
			if err := validateMarkdownStructure(data); err != nil {
				return fmt.Errorf("downloaded %s failed validation: %w", pkg.EntryPath, err)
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
	return nil
}

func isRootDirEmpty(parentRoot *os.Root, name string) (bool, error) {
	f, err := parentRoot.Open(name)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return len(entries) == 0, nil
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
