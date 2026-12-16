//go:build !darwin && !linux

package cmd

func swapSkillDir(tmp, dest string) error {
	return swapSkillDirFallback(tmp, dest)
}
