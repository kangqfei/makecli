/**
 * [INPUT]: 依赖 fmt、io、regexp、strconv、strings；依赖 github.com/Masterminds/semver/v3、internal/config 的通道常量、internal/update 的 BaseVersion、CompareVersions
 * [OUTPUT]: 对外提供（包内）notifierEnabled / shouldCheck / versionInChannel / pendingUpdate / renderNotice 与 skipCommands 表
 * [POS]: internal/notifier 的判定与渲染层，被 notifier.go 的 Start（判定）与 Finish（渲染）编排
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package notifier

import (
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/update"
)

// skipCommands 列出不应触发更新提示的顶级命令
var skipCommands = map[string]bool{
	"version":    true,
	"update":     true,
	"help":       true,
	"completion": true,
}

// notifierEnabled 三态裁决是否启用更新提示：env > config > 默认(true)。
//
//	envVal: MAKE_CLI_UPDATE_NOTIFIER 原始值（先 TrimSpace；空/纯空白 = 未设置；非法值忽略并下沉）
//	cfgVal: config [settings] check-for-updates（nil = 未设置）
func notifierEnabled(envVal string, cfgVal *bool) bool {
	if v := strings.TrimSpace(envVal); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	if cfgVal != nil {
		return *cfgVal
	}
	return true
}

// betaSegRe 只接受正式发布的 beta.N 预发布段。
var betaSegRe = regexp.MustCompile(`^beta\.[0-9]+$`)

// versionInChannel 判定 current 是否为 channel 内的正式发布版本。
// stable：无预发布段；beta：无预发布段或 beta.N。DEV / 非法 semver 恒 false。
// 调用必须先于 CompareVersions（DEV/非法版本在其中恒返回 +1，不加此守卫会让
// 开发构建永远显示更新提示）。
func versionInChannel(current, channel string) bool {
	v, err := semver.NewVersion(strings.TrimPrefix(current, "v"))
	if err != nil {
		return false
	}
	pre := v.Prerelease()
	if pre == "" {
		return true
	}
	return channel == config.ChannelBeta && betaSegRe.MatchString(pre)
}

// shouldCheck 在读取缓存或发起请求之前排除静默场景。
func shouldCheck(current, cmdName, ci, channel string) bool {
	return ci == "" && cmdName != "" && !skipCommands[cmdName] &&
		versionInChannel(update.BaseVersion(current), channel)
}

// pendingUpdate 只接收当前通道的缓存。按标签比较，保留完整构建号供展示。
func pendingUpdate(current string, cache cacheData) *Update {
	if update.CompareVersions(cache.LatestVersion, update.BaseVersion(current)) <= 0 {
		return nil
	}
	return newUpdate(current, cache.LatestVersion, cache.HTMLURL)
}

// renderNotice 将升级提示写入 w（调用方传 os.Stderr）：版本行 + 升级命令，不渲染 URL（URL 仅随 JSON _notice.update 给 agent）
func renderNotice(w io.Writer, u *Update) {
	const line = "─────────────────────────────────────────────"
	_, _ = fmt.Fprintf(w, "\n%s\n", line)
	_, _ = fmt.Fprintf(w, " A new release of makecli is available: %s → %s\n", u.Current, u.Latest)
	_, _ = fmt.Fprintf(w, " To upgrade, run: %s\n", u.Command)
	_, _ = fmt.Fprintf(w, "%s\n", line)
}
