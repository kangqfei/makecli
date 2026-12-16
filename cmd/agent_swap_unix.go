//go:build darwin || linux

package cmd

import (
	"errors"

	"golang.org/x/sys/unix"
)

func swapSkillDir(tmp, dest string) error {
	return swapSkillDirWithExchange(tmp, dest, exchangeSkillDir)
}

func swapSkillDirWithExchange(tmp, dest string, exchange func(string, string) error) error {
	err := exchange(tmp, dest)
	// These sibling directories may be on a volume without atomic exchange.
	if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) ||
		errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return swapSkillDirFallback(tmp, dest)
	}
	return err
}
