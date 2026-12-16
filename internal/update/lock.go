/**
 * [INPUT]: 依赖 os、path/filepath 与同包平台实现 tryLock
 * [OUTPUT]: WithLock 在同一用户的 CLI 和全局 Skills 更新期间独占写入
 * [POS]: cmd/update 与 cmd/skills 写命令共用的跨进程互斥入口
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WithLock 覆盖版本判断、安装与 Skills 同步。进程启动时已加载旧版本，
// 等待另一进程结束再继续会用过期的版本号做升级或降级判断，因此竞争时立即返回。
func WithLock(run func() error) error {
	// 切换 profile 或 MAKE_CLI_CONFIG_DIR 仍会写同一份程序和全局 Skills。
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("locate makecli update lock: %w", err)
	}
	dir := filepath.Join(home, ".make")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create makecli update lock directory: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "update.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return fmt.Errorf("open makecli update lock: %w", err)
	}
	// 关闭句柄即释放锁。保留文件，避免其他进程打开旧文件后又有人创建新锁。
	defer func() { _ = f.Close() }()
	if err := tryLock(f.Fd()); err != nil {
		if errors.Is(err, lockBusy) {
			return errors.New("another makecli update or skills operation is already in progress. Retry after it finishes")
		}
		return fmt.Errorf("lock makecli updates: %w", err)
	}
	return run()
}
