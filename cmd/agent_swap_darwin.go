package cmd

import "golang.org/x/sys/unix"

func exchangeSkillDir(tmp, dest string) error { return unix.RenamexNp(tmp, dest, unix.RENAME_SWAP) }
