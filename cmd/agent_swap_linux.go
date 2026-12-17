package cmd

import (
	"os"

	"golang.org/x/sys/unix"
)

func exchangeSkillDirAt(parentRoot *os.Root, stageName, destName string) error {
	dirFile, err := parentRoot.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dirFile.Close() }()
	fd := int(dirFile.Fd())
	return unix.Renameat2(fd, stageName, fd, destName, unix.RENAME_EXCHANGE)
}
