// 验证完整包清单摘要与逐文件哈希后，全程锚定在无符号链接父目录 *os.Root 句柄上暂存并原子替换目标。
package cmd

import (
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
)

// restoreSkillExchangeFn 专用于原子交换恢复；仅调用非破坏性交换原语（绝不进入带 RemoveAll 的降级路径），
// 保留包内变量便于测试注入恢复失败。
var restoreSkillExchangeFn = restoreExchangedSkillDirAt

func skillPullCommand() *cobra.Command {
	var app string
	cmd := &cobra.Command{Use: "pull <pluginKey>", Short: "Verify and install a Skill package with rollback on replacement failure", Args: cobra.ExactArgs(1)}
	f := cmd.Flags()
	out := f.String("out", "", "destination directory")
	_ = cmd.MarkFlagRequired("out")
	version := f.Int("version", 0, "specific version")
	force := f.Bool("force", false, "replace a nonempty destination directory")
	addAgentTargetPrecheck(cmd, &app, func(cmd *cobra.Command, args []string) error {
		if !validPluginKey(args[0]) {
			return fmt.Errorf("invalid pluginKey %q", args[0])
		}
		if err := validatePluginVersionFlag(cmd, "version", *version); err != nil {
			return err
		}
		return validatePullOutputPrecheck(*out, *force)
	})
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

// validatePullOutputPath 标准化输出目录路径并逐级拒绝卷根及任意名为 .git（大小写不敏感）的路径分量，
// 同时保护 .git 自身及其内部子目录（如 .git/objects、.git/refs、.GIT/hooks）。
func validatePullOutputPath(out string) (string, error) {
	if strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("unsafe output directory")
	}
	rawDest, err := filepath.Abs(out)
	if err != nil {
		return "", err
	}
	clean := filepath.Clean(rawDest)
	if clean == filepath.Dir(clean) {
		return "", fmt.Errorf("unsafe output directory")
	}
	vol := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, vol)
	for _, part := range strings.FieldsFunc(rest, func(r rune) bool {
		return r == os.PathSeparator || r == '/'
	}) {
		if isDotGitPathPart(part) {
			return "", fmt.Errorf("unsafe output directory")
		}
	}
	return clean, nil
}

// validatePullOutputPrecheck 在发起 Meta/GetPlugin 网络请求前做无副作用的本地输出目录校验（不创建任何目录），
// 提前拦截根目录、.git 及任意 .git 子目录/别名、工作目录及其祖先、已存在父路径符号链接以及非空目录缺 --force。
func validatePullOutputPrecheck(out string, force bool) error {
	rawDest, err := validatePullOutputPath(out)
	if err != nil {
		return err
	}
	if blocked, err := isCWDOrAncestor(rawDest); err != nil {
		return err
	} else if blocked {
		return fmt.Errorf("cannot replace working directory or its ancestors")
	}
	parentRoot, baseName, _, err := openNoSymlinkParentRejectingDotGit(rawDest, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	info, err := parentRoot.Lstat(baseName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if isDotGit, gErr := sameAsSiblingDotGit(parentRoot, info); gErr != nil {
		return gErr
	} else if isDotGit {
		return fmt.Errorf("unsafe output directory")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("--out must be a directory, symlinks forbidden")
	}
	if blocked, err := isCWDOrAncestorInfo(info); err != nil {
		return err
	} else if blocked {
		return fmt.Errorf("cannot replace working directory or its ancestors")
	}
	if !force {
		empty, err := isRootDirEmpty(parentRoot, baseName)
		if err != nil {
			return err
		}
		if !empty {
			return fmt.Errorf("destination not empty, use --force")
		}
	}
	return nil
}

func checkSkillManifest(pkg *api.PluginPackage) error {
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

	return nil
}

func installSkill(out string, force bool, pkg *api.PluginPackage, fetch func(string) (*api.PluginFile, error)) (retErr error) {
	if err := checkSkillManifest(pkg); err != nil {
		return err
	}
	rawDest, err := validatePullOutputPath(out)
	if err != nil {
		return err
	}
	// 逐级检查父路径拒绝符号链接与 .git 别名，并在固定父目录句柄上创建缺失的中间目录。
	parentRoot, baseName, resolvedParent, err := openNoSymlinkParentRejectingDotGit(rawDest, true)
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
		if isDotGit, gErr := sameAsSiblingDotGit(parentRoot, info); gErr != nil {
			return gErr
		} else if isDotGit {
			return fmt.Errorf("unsafe output directory")
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("--out must be a directory, symlinks forbidden")
		}
		blocked, err := isCWDOrAncestorInfo(info)
		if err != nil {
			return err
		}
		if blocked {
			return fmt.Errorf("cannot replace working directory or its ancestors")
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
		_ = parentRoot.Remove(stageName)
		return err
	}
	cleanupStage := true
	defer func() {
		if !cleanupStage {
			return
		}
		cleanupStagingDir(parentRoot, resolvedParent, stageName, stageInfo, &retErr)
	}()

	if err := stageSkillFiles(parentRoot, stageName, stageInfo, pkg, fetch); err != nil {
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
	// 下载期间当前工作目录可能被移入目标目录；提交前基于已锚定的 FileInfo 再次复核祖先关系。
	if blocked, ancErr := isCWDOrAncestorInfo(current); ancErr != nil {
		return ancErr
	} else if blocked {
		return fmt.Errorf("cannot replace working directory or its ancestors")
	}
	if !force {
		empty, err := isRootDirEmpty(parentRoot, baseName)
		if err != nil || !empty {
			return fmt.Errorf("destination no longer empty")
		}
		// 非 --force 路径在 Unix 上直接经 POSIX renameat 原子替换空目录（内核拒绝非空目标），
		// 避免先交换暴露再回滚引发的任何误删风险。
		if err := replaceEmptySkillDirAt(parentRoot, stageName, baseName, info); err != nil {
			return err
		}
		cleanupStage = false
		return nil
	}
	oldAtStage, err := swapSkillDirAt(parentRoot, stageName, baseName, true, info)
	if err != nil {
		return err
	}
	cleanupStage = false
	if !oldAtStage {
		return nil
	}
	return finalizeExchangedSkillDir(parentRoot, resolvedParent, stageName, baseName, info)
}

func finalizeExchangedSkillDir(parentRoot *os.Root, resolvedParent, stageName, baseName string, expectedOldInfo os.FileInfo) error {
	// 原子目录交换成功后，原旧目录位于 stageName；清理前复核对象身份与 CWD/祖先关系。
	swappedOld, statErr := parentRoot.Lstat(stageName)
	if statErr != nil || !os.SameFile(expectedOldInfo, swappedOld) {
		return fmt.Errorf("installed skill, but previous directory identity changed; retained at %s", filepath.Join(resolvedParent, stageName))
	}
	if blocked, ancErr := isCWDOrAncestorInfo(swappedOld); ancErr != nil || blocked {
		// 若原目录在交换窗口内变为当前工作目录或其祖先，仅尝试无破坏性的原子交换恢复（禁止进入带 RemoveAll 的降级路径），
		// 恢复成功或失败均不删除任何已对用户可见的目录，明确报告实际保留路径。
		if restoreErr := restoreSkillExchangeFn(parentRoot, stageName, baseName); restoreErr != nil {
			return fmt.Errorf("previous directory became working directory or ancestor; original retained at %s and installed directory retained at %s (restore failed: %w)",
				filepath.Join(resolvedParent, stageName), filepath.Join(resolvedParent, baseName), restoreErr)
		}
		if ancErr != nil {
			return fmt.Errorf("cannot replace working directory or its ancestors (%w); staging directory retained at %s", ancErr, filepath.Join(resolvedParent, stageName))
		}
		return fmt.Errorf("cannot replace working directory or its ancestors; staging directory retained at %s", filepath.Join(resolvedParent, stageName))
	}
	if rmErr := parentRoot.RemoveAll(stageName); rmErr != nil {
		return fmt.Errorf("installed skill, but failed to clean previous directory at %s: %w", filepath.Join(resolvedParent, stageName), rmErr)
	}
	return nil
}

func cleanupStagingDir(parentRoot *os.Root, resolvedParent, stageName string, stageInfo os.FileInfo, retErr *error) {
	cur, statErr := parentRoot.Lstat(stageName)
	if errors.Is(statErr, os.ErrNotExist) {
		return
	}
	if statErr != nil {
		if *retErr == nil {
			*retErr = fmt.Errorf("failed to inspect staging directory %s for cleanup: %w", filepath.Join(resolvedParent, stageName), statErr)
		} else {
			*retErr = fmt.Errorf("%w (failed to inspect staging directory %s for cleanup: %v)", *retErr, filepath.Join(resolvedParent, stageName), statErr)
		}
		return
	}
	if !os.SameFile(stageInfo, cur) {
		return
	}
	// 任何递归清理前均必须复核 CWD/祖先关系，并传播清理异常而不吞掉错误。
	if blocked, ancErr := isCWDOrAncestorInfo(cur); ancErr != nil || blocked {
		msg := fmt.Sprintf("staging directory retained at %s because it became working directory or ancestor", filepath.Join(resolvedParent, stageName))
		if *retErr == nil {
			*retErr = errors.New(msg)
		} else {
			*retErr = fmt.Errorf("%w (%s)", *retErr, msg)
		}
		return
	}
	if rmErr := parentRoot.RemoveAll(stageName); rmErr != nil {
		if *retErr == nil {
			*retErr = fmt.Errorf("failed to clean staging directory %s: %w", filepath.Join(resolvedParent, stageName), rmErr)
		} else {
			*retErr = fmt.Errorf("%w (failed to clean staging directory %s: %v)", *retErr, filepath.Join(resolvedParent, stageName), rmErr)
		}
	}
}

// stageSkillFiles 在独立作用域打开并显式关闭 stageRoot，确保 Windows 上重命名/交换暂存目录时无未释放句柄冲突；
// 关闭前从磁盘实际回读并核验完整文件集合、类型、大小与 SHA-256 摘要，防止下载期间暂存目录内容被篡改。
func stageSkillFiles(parentRoot *os.Root, stageName string, expectedStageInfo os.FileInfo, pkg *api.PluginPackage, fetch func(string) (*api.PluginFile, error)) (retErr error) {
	stageRoot, err := parentRoot.OpenRoot(stageName)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := stageRoot.Close(); retErr == nil && closeErr != nil {
			retErr = closeErr
		}
	}()
	dot, err := stageRoot.Open(".")
	if err != nil {
		return err
	}
	dotInfo, statErr := dot.Stat()
	_ = dot.Close()
	if statErr != nil || !os.SameFile(expectedStageInfo, dotInfo) {
		return fmt.Errorf("staging directory identity mismatch")
	}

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
	}
	return verifyStagedDirContents(stageRoot, pkg)
}

// verifyStagedDirContents 在关闭 stageRoot 前重新遍历暂存目录句柄，核对实际落盘文件集合、类型、大小、SHA-256 与整包摘要。
func verifyStagedDirContents(stageRoot *os.Root, pkg *api.PluginPackage) error {
	expected := make(map[string]api.FileEntry, len(pkg.Files))
	for _, f := range pkg.Files {
		expected[f.Path] = f
	}
	found := make(map[string]bool, len(pkg.Files))
	reverified := make([]api.FileEntry, 0, len(pkg.Files))

	var walk func(cur *os.Root, prefix string) error
	walk = func(cur *os.Root, prefix string) error {
		d, err := cur.Open(".")
		if err != nil {
			return err
		}
		entries, readErr := d.ReadDir(-1)
		_ = d.Close()
		if readErr != nil {
			return readErr
		}
		for _, e := range entries {
			name := e.Name()
			rel := name
			if prefix != "" {
				rel = prefix + "/" + name
			}
			st, err := cur.Lstat(name)
			if err != nil {
				return err
			}
			if st.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("unexpected symlink %q in staging directory", rel)
			}
			if st.IsDir() {
				sub, err := cur.OpenRoot(name)
				if err != nil {
					return err
				}
				walkErr := walk(sub, rel)
				closeErr := sub.Close()
				if walkErr != nil {
					return walkErr
				}
				if closeErr != nil {
					return closeErr
				}
				continue
			}
			if !st.Mode().IsRegular() {
				return fmt.Errorf("unexpected non-regular file %q in staging directory", rel)
			}
			want, ok := expected[rel]
			if !ok {
				return fmt.Errorf("unexpected extra file %q in staging directory", rel)
			}
			data, err := readPackageInput(cur, name, maxPackageFile)
			if err != nil {
				return fmt.Errorf("re-read staged file %q: %w", rel, err)
			}
			gotDigest := fmt.Sprintf("%x", sha256.Sum256(data))
			if len(data) != want.Size || gotDigest != want.Digest {
				return fmt.Errorf("staged file %q modified during download", rel)
			}
			if rel == pkg.EntryPath {
				if err := validateMarkdownStructure(data); err != nil {
					return fmt.Errorf("staged %s failed validation: %w", pkg.EntryPath, err)
				}
			}
			found[rel] = true
			reverified = append(reverified, api.FileEntry{
				Path:      rel,
				MediaType: want.MediaType,
				Size:      len(data),
				Digest:    gotDigest,
			})
		}
		return nil
	}

	if err := walk(stageRoot, ""); err != nil {
		return err
	}
	if len(found) != len(expected) {
		return fmt.Errorf("staged Skill files incomplete: found %d of %d", len(found), len(expected))
	}
	if computeManifestDigest(reverified) != pkg.ManifestDigest {
		return fmt.Errorf("staged Skill manifest digest mismatch")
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
