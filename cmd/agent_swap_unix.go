//go:build darwin || linux

package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// replaceEmptySkillDirAt 在 Unix 上直接使用具有原子空目录替换语义的 parentRoot.Rename（POSIX renameat），
// 由内核原语在单次系统调用中拒绝非空目标，无需先交换暴露再回滚。
func replaceEmptySkillDirAt(parentRoot *os.Root, stageName, destName string, _ os.FileInfo) error {
	if err := parentRoot.Rename(stageName, destName); err != nil {
		if errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST) {
			return fmt.Errorf("destination no longer empty: %w", err)
		}
		return err
	}
	return nil
}

// swapSkillDirAt 返回 oldAtStage：true 表示经原子交换后旧目标位于 stageName（需由调用方按 force/非 force 规则清理）；
// false 表示已走降级路径并完成旧目录清理。
func swapSkillDirAt(parentRoot *os.Root, stageName, destName string, force bool, expectedDestInfo os.FileInfo) (bool, error) {
	return swapSkillDirAtWithExchange(parentRoot, stageName, destName, force, expectedDestInfo, exchangeSkillDirAt)
}

// exchangeSkillDirFn 默认为底层原子目录交换原语，保留包内变量便于 Unix 测试直接向真实恢复逻辑注入底层错误（如 unix.EOPNOTSUPP）。
var exchangeSkillDirFn = exchangeSkillDirAt

// restoreExchangedSkillDirAt 专用于原子交换后的换回恢复：只调用无破坏性的原子目录交换原语，
// 绝不降级到带有 RemoveAll 的 swapSkillDirFallbackAt，防止删除已对用户可见的目录。
func restoreExchangedSkillDirAt(parentRoot *os.Root, stageName, destName string) error {
	return exchangeSkillDirFn(parentRoot, stageName, destName)
}

func swapSkillDirAtWithExchange(parentRoot *os.Root, stageName, destName string, force bool, expectedDestInfo os.FileInfo, exchange func(*os.Root, string, string) error) (bool, error) {
	err := exchange(parentRoot, stageName, destName)
	if err == nil {
		return true, nil
	}
	// These sibling directories may be on a volume without atomic exchange.
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return false, swapSkillDirFallbackAt(parentRoot, stageName, destName, force, expectedDestInfo)
	}
	return false, err
}

// swapSkillDirWithExchange 保留给既有测试直接注入交换错误。
func swapSkillDirWithExchange(tmp, dest string, exchange func(string, string) error) error {
	parentRoot, err := os.OpenRoot(filepath.Dir(dest))
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	destInfo, err := parentRoot.Lstat(filepath.Base(dest))
	if err != nil {
		return err
	}
	_, err = swapSkillDirAtWithExchange(parentRoot, filepath.Base(tmp), filepath.Base(dest), true, destInfo, func(_ *os.Root, _, _ string) error {
		return exchange(tmp, dest)
	})
	return err
}
