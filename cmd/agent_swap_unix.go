//go:build darwin || linux

package cmd

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func swapSkillDirAt(parentRoot *os.Root, stageName, destName string) error {
	return swapSkillDirAtWithExchange(parentRoot, stageName, destName, exchangeSkillDirAt)
}

func swapSkillDirAtWithExchange(parentRoot *os.Root, stageName, destName string, exchange func(*os.Root, string, string) error) error {
	err := exchange(parentRoot, stageName, destName)
	// These sibling directories may be on a volume without atomic exchange.
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return swapSkillDirFallbackAt(parentRoot, stageName, destName)
	}
	return err
}

// swapSkillDirWithExchange 保留给既有测试直接注入交换错误。
func swapSkillDirWithExchange(tmp, dest string, exchange func(string, string) error) error {
	parentRoot, err := os.OpenRoot(filepath.Dir(dest))
	if err != nil {
		return err
	}
	defer func() { _ = parentRoot.Close() }()
	return swapSkillDirAtWithExchange(parentRoot, filepath.Base(tmp), filepath.Base(dest), func(_ *os.Root, _, _ string) error {
		return exchange(tmp, dest)
	})
}
