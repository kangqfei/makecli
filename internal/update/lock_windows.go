/**
 * [INPUT]: 依赖 golang.org/x/sys/windows
 * [OUTPUT]: tryLock、lockBusy
 * [POS]: WithLock 的 Windows 非阻塞文件锁，独占文件首字节
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package update

import "golang.org/x/sys/windows"

const lockBusy = windows.ERROR_LOCK_VIOLATION

func tryLock(fd uintptr) error {
	const flags = windows.LOCKFILE_EXCLUSIVE_LOCK | windows.LOCKFILE_FAIL_IMMEDIATELY
	return windows.LockFileEx(windows.Handle(fd), flags, 0, 1, 0, &windows.Overlapped{})
}
