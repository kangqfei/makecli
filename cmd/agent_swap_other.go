//go:build !darwin && !linux

package cmd

import "os"

func swapSkillDirAt(parentRoot *os.Root, stageName, destName string) error {
	return swapSkillDirFallbackAt(parentRoot, stageName, destName)
}
