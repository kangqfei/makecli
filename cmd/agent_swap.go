package cmd

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
)

// swapSkillDirFallbackAt 在已锚定的 parentRoot 句柄上执行可回滚目录替换，避免重新解析绝对路径。
func swapSkillDirFallbackAt(parentRoot *os.Root, stageName, destName string) error {
	backupName := ".skill-old-" + rand.Text()
	if err := parentRoot.Mkdir(backupName, 0700); err != nil {
		return err
	}
	oldRel := backupName + "/original"
	if err := parentRoot.Rename(destName, oldRel); err != nil {
		_ = parentRoot.RemoveAll(backupName)
		return err
	}
	if err := parentRoot.Rename(stageName, destName); err != nil {
		if restore := parentRoot.Rename(oldRel, destName); restore != nil {
			return fmt.Errorf("install failed: %w, original retained at %s: %v", err, filepath.Join(parentRoot.Name(), oldRel), restore)
		}
		_ = parentRoot.RemoveAll(backupName)
		return err
	}
	return parentRoot.RemoveAll(backupName)
}

// swapSkillDirFallback 保留给既有单测调用的便捷包装，内部委托给锚定父目录句柄的 swapSkillDirFallbackAt。
func swapSkillDirFallback(tmp, dest string) error {
	parentRoot, err := os.OpenRoot(filepath.Dir(dest))
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	return swapSkillDirFallbackAt(parentRoot, filepath.Base(tmp), filepath.Base(dest))
}
