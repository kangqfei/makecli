//go:build darwin || linux

/**
 * [INPUT]: 临时目录、目录替换函数和模拟交换错误
 * [OUTPUT]: 验证路径限制及交换失败时的降级条件
 * [POS]: cmd 模块中 Skill 拉取的 Unix 目录操作测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestFinalizeExchangedSkillDirRestorePrimitiveErrorNeverFallsBackToRemoveAll(t *testing.T) {
	for _, errno := range []unix.Errno{unix.EOPNOTSUPP, unix.ENOSYS, unix.EINVAL, unix.ENOTSUP} {
		t.Run(errno.Error(), func(t *testing.T) {
			parent := t.TempDir()
			stageName, destName := ".skill-stage-old", "dest-live"
			stage := filepath.Join(parent, stageName)
			work := filepath.Join(stage, "work")
			dest := filepath.Join(parent, destName)
			if err := os.MkdirAll(work, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dest, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "old.txt"), []byte("keep-old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dest, "keep-new.txt"), []byte("keep-new"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Chdir(work)

			pr, err := os.OpenRoot(parent)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pr.Close() }()
			oldInfo, err := pr.Lstat(stageName)
			if err != nil {
				t.Fatal(err)
			}

			// 仅向底层交换原语注入真实 Unix 错误码，调用真实的 restoreExchangedSkillDirAt 验证绝不退回破坏性 fallback。
			prev := exchangeSkillDirFn
			exchangeSkillDirFn = func(_ *os.Root, from, to string) error {
				return &os.LinkError{Op: "exchange", Old: from, New: to, Err: errno}
			}
			t.Cleanup(func() { exchangeSkillDirFn = prev })

			err = finalizeExchangedSkillDir(pr, parent, stageName, destName, oldInfo)
			if err == nil {
				t.Fatal("expected restore failure error")
			}
			if !errors.Is(err, errno) {
				t.Fatalf("expected wrapped errno %v, got %v", errno, err)
			}
			if !strings.Contains(err.Error(), stage) || !strings.Contains(err.Error(), dest) {
				t.Fatalf("error must report both retained directories (%s and %s), got: %v", stage, dest, err)
			}
			if got, rerr := os.ReadFile(filepath.Join(dest, "keep-new.txt")); rerr != nil || string(got) != "keep-new" {
				t.Fatalf("installed directory file lost on restore failure: %q %v", got, rerr)
			}
			if got, rerr := os.ReadFile(filepath.Join(work, "old.txt")); rerr != nil || string(got) != "keep-old" {
				t.Fatalf("original CWD directory file lost on restore failure: %q %v", got, rerr)
			}
		})
	}
}

func TestReplaceEmptySkillDirAtRequiresSiblingNames(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	for _, name := range []string{"", ".", "..", "../outside", "/absolute", "nested/dir"} {
		if err := replaceEmptySkillDirAt(root, "stage", name, nil); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("destination %q: %v", name, err)
		}
		if err := replaceEmptySkillDirAt(root, name, "dest", nil); !errors.Is(err, os.ErrInvalid) {
			t.Errorf("source %q: %v", name, err)
		}
	}
}
