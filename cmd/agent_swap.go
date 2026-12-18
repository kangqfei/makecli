package cmd

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
)

// swapSkillDirFallbackAt 在已锚定的 parentRoot 句柄上执行可回滚目录替换，全程校验备份与原目录身份：
// - 在新版目录安装成功前绝不删除原目录，确保安装失败时通过 Rename 完整恢复原目录（保留权限/ACL/inode）；
// - 非 --force 路径绝不递归删除旧目录，仅使用原子空目录删除（parentRoot.Remove），发现非空即保留备份并显式报错；
// - --force 路径在删除旧目录前复核备份目录、原目标身份与 CWD/祖先关系，失败时保留备份位置并显式报错。
func swapSkillDirFallbackAt(parentRoot *os.Root, stageName, destName string, force bool, expectedDestInfo os.FileInfo) error {
	backupName := ".skill-old-" + rand.Text()
	if err := parentRoot.Mkdir(backupName, 0700); err != nil {
		return err
	}
	backupInfo, err := parentRoot.Lstat(backupName)
	if err != nil {
		_ = parentRoot.Remove(backupName)
		return err
	}
	oldRel := backupName + "/original"
	if err := parentRoot.Rename(destName, oldRel); err != nil {
		removeEmptyVerifiedDir(parentRoot, backupName, backupInfo)
		return err
	}
	movedInfo, err := parentRoot.Lstat(oldRel)
	if err != nil || (expectedDestInfo != nil && !os.SameFile(expectedDestInfo, movedInfo)) {
		if restore := parentRoot.Rename(oldRel, destName); restore != nil {
			return fmt.Errorf("destination changed during fallback swap, original retained at %s: %v", filepath.Join(parentRoot.Name(), oldRel), restore)
		}
		removeEmptyVerifiedDir(parentRoot, backupName, backupInfo)
		return fmt.Errorf("destination changed during fallback swap")
	}
	blocked, ancErr := isCWDOrAncestorInfo(movedInfo)
	if ancErr != nil || blocked {
		if restore := parentRoot.Rename(oldRel, destName); restore != nil {
			return fmt.Errorf("cannot replace working directory or its ancestors, original retained at %s: %v", filepath.Join(parentRoot.Name(), oldRel), restore)
		}
		removeEmptyVerifiedDir(parentRoot, backupName, backupInfo)
		if ancErr != nil {
			return ancErr
		}
		return fmt.Errorf("cannot replace working directory or its ancestors")
	}
	if !force {
		empty, emptyErr := isRootDirEmpty(parentRoot, oldRel)
		if emptyErr != nil || !empty {
			if restore := parentRoot.Rename(oldRel, destName); restore != nil {
				return fmt.Errorf("destination no longer empty, original retained at %s: %v", filepath.Join(parentRoot.Name(), oldRel), restore)
			}
			removeEmptyVerifiedDir(parentRoot, backupName, backupInfo)
			if emptyErr != nil {
				return fmt.Errorf("destination no longer empty: %w", emptyErr)
			}
			return fmt.Errorf("destination no longer empty")
		}
	}

	// 新版目录替换成功前保持 oldRel 完好无损；若替换失败则原样重命名恢复，不丢失原目录权限/元数据。
	if err := parentRoot.Rename(stageName, destName); err != nil {
		if restore := parentRoot.Rename(oldRel, destName); restore != nil {
			return fmt.Errorf("install failed: %w, original retained at %s: %v", err, filepath.Join(parentRoot.Name(), oldRel), restore)
		}
		removeEmptyVerifiedDir(parentRoot, backupName, backupInfo)
		return err
	}

	curBackup, bErr := parentRoot.Lstat(backupName)
	curOld, oErr := parentRoot.Lstat(oldRel)
	if bErr != nil || oErr != nil || !os.SameFile(backupInfo, curBackup) || (expectedDestInfo != nil && !os.SameFile(expectedDestInfo, curOld)) {
		return fmt.Errorf("installed skill, but backup identity changed; previous directory retained at %s", filepath.Join(parentRoot.Name(), oldRel))
	}
	if blocked, ancErr := isCWDOrAncestorInfo(curOld); ancErr != nil || blocked {
		return fmt.Errorf("installed skill, but previous directory became working directory or ancestor; retained at %s", filepath.Join(parentRoot.Name(), oldRel))
	}
	if !force {
		// 非 --force 路径绝不递归清理旧目录，仅做原子空目录删除；若发现并发新增内容则保留备份并报错，不破坏任何文件。
		if rmErr := parentRoot.Remove(oldRel); rmErr != nil {
			return fmt.Errorf("installed skill, but previous directory became non-empty; retained at %s: %w", filepath.Join(parentRoot.Name(), oldRel), rmErr)
		}
	} else {
		if err := parentRoot.RemoveAll(oldRel); err != nil {
			return fmt.Errorf("installed skill, but failed to clean previous directory at %s: %w", filepath.Join(parentRoot.Name(), oldRel), err)
		}
	}
	if err := parentRoot.Remove(backupName); err != nil {
		return fmt.Errorf("installed skill, but failed to clean backup wrapper %s: %w", filepath.Join(parentRoot.Name(), backupName), err)
	}
	return nil
}

func removeEmptyVerifiedDir(parentRoot *os.Root, name string, expected os.FileInfo) {
	if cur, err := parentRoot.Lstat(name); err == nil && (expected == nil || os.SameFile(expected, cur)) {
		_ = parentRoot.Remove(name)
	}
}

// swapSkillDirFallback 保留给既有单测调用的便捷包装，内部委托给锚定父目录句柄的 swapSkillDirFallbackAt。
func swapSkillDirFallback(tmp, dest string) error {
	parentRoot, err := os.OpenRoot(filepath.Dir(dest))
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	destInfo, err := parentRoot.Lstat(filepath.Base(dest))
	if err != nil {
		return err
	}
	return swapSkillDirFallbackAt(parentRoot, filepath.Base(tmp), filepath.Base(dest), true, destInfo)
}
