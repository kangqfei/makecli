package cmd

import (
	"fmt"
	"os"
	"path/filepath"
)

// Keep the previous directory until the staged rename succeeds.
func swapSkillDirFallback(tmp, dest string) error {
	backup, err := os.MkdirTemp(filepath.Dir(dest), ".skill-old-*")
	if err != nil {
		return err
	}
	old := filepath.Join(backup, "original")
	if err := os.Rename(dest, old); err != nil {
		_ = os.Remove(backup)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		if restore := os.Rename(old, dest); restore != nil {
			return fmt.Errorf("install failed: %w, original retained at %s: %v", err, old, restore)
		}
		_ = os.Remove(backup)
		return err
	}
	return os.RemoveAll(backup)
}
