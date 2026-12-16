//go:build darwin || linux

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSwapSkillDirExchangeErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		fallback bool
	}{
		{"unsupported syscall", unix.ENOSYS, true},
		{"invalid flag", unix.EINVAL, true},
		{"unsupported volume", unix.ENOTSUP, true},
		{"unsupported operation", unix.EOPNOTSUPP, true},
		{"access denied", unix.EACCES, false},
		{"different devices", unix.EXDEV, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			stage, dest := filepath.Join(parent, "staged"), filepath.Join(parent, "installed")
			for _, dir := range []string{stage, dest} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, skillEntry), []byte(filepath.Base(dir)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := swapSkillDirWithExchange(stage, dest, func(from, to string) error {
				return &os.LinkError{Op: "exchange", Old: from, New: to, Err: tc.err}
			})
			want := "installed"
			if tc.fallback {
				want = "staged"
				if err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(err, tc.err) {
				t.Fatalf("exchange error lost: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dest, skillEntry))
			if err != nil || string(got) != want {
				t.Fatalf("destination = %q, want %q: %v", got, want, err)
			}
			if leftovers, err := filepath.Glob(filepath.Join(parent, ".skill-old-*")); err != nil || len(leftovers) != 0 {
				t.Fatalf("backup not cleaned: %v %v", leftovers, err)
			}
		})
	}
}
