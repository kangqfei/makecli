/**
 * [INPUT]: 依赖 os、sync、sync/atomic、time；依赖 github.com/mattn/go-isatty、internal/build 的 Version、internal/config 的 LoadSettings、internal/update 的 CheckLatest
 * [OUTPUT]: 对外提供 Notifier 类型、Start(cmdName)、(*Notifier).Finish；包内 isStderrTTY 钩子
 * [POS]: 命令启动时读缓存并按需异步刷新，JSON 输出与 Finish 共享一次限时等待，失败保留同通道缓存
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package notifier

import (
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/qfeius/makecli/internal/build"
	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/update"
)

const (
	checkInterval  = 24 * time.Hour
	finishDeadline = time.Second
	envEnable      = "MAKE_CLI_UPDATE_NOTIFIER"
)

// isStderrTTY 检测 stderr 是否为终端；包级变量便于测试替换
var isStderrTTY = func() bool {
	return isatty.IsTerminal(os.Stderr.Fd())
}

// Notifier 协调后台刷新与收尾提示
type Notifier struct {
	done    chan struct{}
	wait    sync.Once
	pending atomic.Pointer[Update]
}

// channelOf 从 Settings 提取通道，未知值回退 stable——notifier 侧 fail-safe
// 不报错（报错属于 update 命令的职责边界，见 cmd resolveChannel）。
func channelOf(s config.Settings) string {
	if s.Channel == config.ChannelBeta {
		return config.ChannelBeta
	}
	return config.ChannelStable
}

// Start 先发布本地结果，缓存过期或切换通道时与主命令并行检查。
func Start(cmdName string) *Notifier {
	n := &Notifier{done: make(chan struct{})}
	defer active.Store(n)
	settings, _ := config.LoadSettings()
	channel := channelOf(settings)
	current := build.Version
	if !notifierEnabled(os.Getenv(envEnable), settings.CheckForUpdates) ||
		!shouldCheck(current, cmdName, os.Getenv("CI"), channel) {
		close(n.done)
		return n
	}

	cache, _ := readCache()
	if cache.Channel != channel {
		cache = cacheData{Channel: channel}
	}
	n.pending.Store(pendingUpdate(current, cache))
	if cache.expired(checkInterval, time.Now()) {
		go n.refresh(current, cache)
	} else {
		close(n.done)
	}
	return n
}

func (n *Notifier) refresh(current string, cache cacheData) {
	defer close(n.done)
	defer func() { _ = recover() }() // 检查失败不影响主命令
	cleanStaleTemps(time.Now())

	// 网络失败时保留上次已知版本，仍记录检查时间以免每次调用都重试。
	release, _, err := update.CheckLatest(current, cache.Channel == config.ChannelBeta)
	if err == nil && release != nil && release.TagName != "" {
		cache.LatestVersion = release.TagName
		cache.HTMLURL = release.HTMLURL
		n.pending.Store(pendingUpdate(current, cache))
	}
	RecordLatest(cache.Channel, cache.LatestVersion, cache.HTMLURL)
}

// result 在首次输出前给后台刷新一次收尾机会，Finish 不重复等待。
func (n *Notifier) result() *Update {
	n.wait.Do(func() {
		select {
		case <-n.done:
		case <-time.After(finishDeadline):
		}
	})
	return n.pending.Load()
}

// Finish 仅在终端渲染文本，非 TTY 的 agent 从 JSON 的 _notice 获取提示。
func (n *Notifier) Finish() {
	if u := n.result(); u != nil && isStderrTTY() {
		renderNotice(os.Stderr, u)
	}
}
