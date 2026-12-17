//go:build !darwin && !linux

package cmd

import "os"

func swapSkillDirAt(parentRoot *os.Root, stageName, destName string, force bool, expectedDestInfo os.FileInfo) (bool, error) {
	return false, swapSkillDirFallbackAt(parentRoot, stageName, destName, force, expectedDestInfo)
}
