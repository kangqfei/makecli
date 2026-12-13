/**
 * [INPUT]: 依赖 fmt、strings、sync/atomic
 * [OUTPUT]: 对外提供 Update 类型（_notice.update 的 wire 形状）、Pending 读取器、SetPendingForTest 测试钩子；包内 newUpdate 构造器与当前命令的 active 指针
 * [POS]: 更新提示契约层。JSON 输出与终端收尾共用当前命令的限时检查结果
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package notifier

import (
	"fmt"
	"strings"
	"sync/atomic"
)

// Update 是一条待提示的更新，同时是 JSON 输出里 _notice.update 的 wire 形状。
// current/latest 给程序比较，command 给能执行工具的 agent 直接跑，message 给只读一句话的弱 agent：
// 三种消费者一份数据，字段刻意冗余。
type Update struct {
	Current string `json:"current"`
	Latest  string `json:"latest"`
	URL     string `json:"url,omitempty"`
	Command string `json:"command"`
	Message string `json:"message"`
}

const updateCommand = "makecli update"

// newUpdate 由当前版本与缓存中的最新版本构造 Update；版本号统一去掉 v 前缀展示。
func newUpdate(current, latest, url string) *Update {
	cur := strings.TrimPrefix(current, "v")
	lat := strings.TrimPrefix(latest, "v")
	return &Update{
		Current: cur,
		Latest:  lat,
		URL:     url,
		Command: updateCommand,
		Message: fmt.Sprintf("makecli %s available, current %s, run: %s", lat, cur, updateCommand),
	}
}

// active 仅指向当前命令。超时的旧检查仍只会更新自己的 Notifier。
var active atomic.Pointer[Notifier]

// Pending 供 JSON 输出在编码前获取本次命令的更新提示。
func Pending() *Update {
	if n := active.Load(); n != nil {
		return n.result()
	}
	return nil
}

// SetPendingForTest 注入已完成的检查，返回旧提示便于还原。
func SetPendingForTest(u *Update) *Update {
	old := Pending()
	n := &Notifier{done: make(chan struct{})}
	n.pending.Store(u)
	close(n.done)
	active.Store(n)
	return old
}
