//go:build !unix && !windows

package cmd

import (
	"os"
	"time"
)

func lockSkillFile(_ *os.File, _ time.Duration) (func() error, error) {
	return func() error { return nil }, nil
}
