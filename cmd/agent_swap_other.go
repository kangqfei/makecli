//go:build !darwin && !linux

package cmd

import (
	"fmt"
	"os"
)

func replaceEmptySkillDirAt(parentRoot *os.Root, stageName, destName string, expectedDestInfo os.FileInfo) error {
	return swapSkillDirFallbackAt(parentRoot, stageName, destName, false, expectedDestInfo)
}

func swapSkillDirAt(parentRoot *os.Root, stageName, destName string, force bool, expectedDestInfo os.FileInfo) (bool, error) {
	return false, swapSkillDirFallbackAt(parentRoot, stageName, destName, force, expectedDestInfo)
}

func restoreExchangedSkillDirAt(_ *os.Root, _, _ string) error {
	return fmt.Errorf("atomic directory exchange unsupported on this platform")
}
