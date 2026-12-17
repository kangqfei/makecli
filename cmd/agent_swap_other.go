//go:build !darwin && !linux

package cmd

import "os"

func replaceEmptySkillDirAt(parentRoot *os.Root, stageName, destName string, expectedDestInfo os.FileInfo) error {
	return swapSkillDirFallbackAt(parentRoot, stageName, destName, false, expectedDestInfo)
}

func swapSkillDirAt(parentRoot *os.Root, stageName, destName string, force bool, expectedDestInfo os.FileInfo) (bool, error) {
	return false, swapSkillDirFallbackAt(parentRoot, stageName, destName, force, expectedDestInfo)
}
