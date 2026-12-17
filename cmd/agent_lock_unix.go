//go:build unix

// [INPUT]: 已打开的锁文件句柄与等待超时。
// [OUTPUT]: 基于内核 flock 的排他文件锁（进程异常退出由内核自动释放，无残留目录锁）。
// [POS]: cmd 模块声明式 Skill 锁文件的 Unix 并发写入序列化原语。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
package cmd

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func lockSkillFile(f *os.File, timeout time.Duration) (func() error, error) {
	deadline := time.Now().Add(timeout)
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() error {
				return unix.Flock(int(f.Fd()), unix.LOCK_UN)
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			return nil, fmt.Errorf("acquire Skill lock file: %w", err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("acquire Skill lock file timed out: %w", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
