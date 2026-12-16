//go:build !windows

/**
 * [INPUT]: 依赖 golang.org/x/sys/unix
 * [OUTPUT]: tryLock、lockBusy
 * [POS]: WithLock 的 Unix 非阻塞文件锁
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package update

import "golang.org/x/sys/unix"

const lockBusy = unix.EWOULDBLOCK

func tryLock(fd uintptr) error {
	return unix.Flock(int(fd), unix.LOCK_EX|unix.LOCK_NB)
}
