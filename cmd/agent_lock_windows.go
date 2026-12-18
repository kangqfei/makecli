//go:build windows

// [INPUT]: 已打开的锁文件句柄与等待超时。
// [OUTPUT]: 基于 Windows LockFileEx 的排他文件锁（进程异常退出由内核自动释放）。
// [POS]: cmd 模块声明式 Skill 锁文件的 Windows 并发写入序列化原语。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package cmd

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func lockSkillFile(f *os.File, timeout time.Duration) (func() error, error) {
	deadline := time.Now().Add(timeout)
	handle := windows.Handle(f.Fd())
	var ol windows.Overlapped
	for {
		err := windows.LockFileEx(handle, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &ol)
		if err == nil {
			return func() error {
				var uol windows.Overlapped
				return windows.UnlockFileEx(handle, 0, 1, 0, &uol)
			}, nil
		}
		if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, fmt.Errorf("acquire Skill lock file: %w", err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("acquire Skill lock file timed out: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
