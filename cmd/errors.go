/**
 * [INPUT]: 依赖 errors、fmt、io，依赖 internal/api 的 ErrAuthFailed；读取全局 Profile 与 contextName() / accessTokenSource()
 * [OUTPUT]: reportExecuteError、commandOutputError 输出归属标记、authFailedHint、ExitCode（0/2/124/130/1）
 * [POS]: cmd 模块错误呈现的单一出口，被 root.go Execute 调用；收口原 diff/preflight 各自 SilenceErrors+自打印的特例；ExitCode 被 main 消费，语义化退出码让 CI/agent 免解析文本
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/secureinput"
)

// commandOutputError assigns diagnostic output to the command's process worker.
// Root must not write it again, including when cancellation ends a blocked write.
type commandOutputError struct{ error }

func (err *commandOutputError) Unwrap() error { return err.error }

// commandErrorContext 保留安全的结构化上下文（操作阶段、资源键、发布 requestId、插件版本），
// 确保 --output json 在解包 AgentError 时不丢失用于恢复排查的本地元数据。
type commandErrorContext struct {
	Stage          string
	ResourceKey    string
	RequestID      string
	SessionID      string
	RecoveryHint   string
	PluginKey      string
	Version        int
	ManifestDigest string
	Message        string
	Err            error
}

func (e *commandErrorContext) Error() string {
	switch {
	case e.Message != "" && e.Err != nil:
		return e.Message + ": " + e.Err.Error()
	case e.Message != "":
		return e.Message
	case e.Err != nil:
		return e.Err.Error()
	default:
		return "command failed"
	}
}

func (e *commandErrorContext) Unwrap() error { return e.Err }

func mergeCommandErrorContext(err error) *commandErrorContext {
	var merged commandErrorContext
	found := false
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		ctx, ok := cur.(*commandErrorContext)
		if !ok {
			continue
		}
		found = true
		if merged.Stage == "" {
			merged.Stage = ctx.Stage
		}
		if merged.ResourceKey == "" {
			merged.ResourceKey = ctx.ResourceKey
		}
		if merged.RequestID == "" {
			merged.RequestID = ctx.RequestID
		}
		if merged.SessionID == "" {
			merged.SessionID = ctx.SessionID
		}
		if merged.RecoveryHint == "" {
			merged.RecoveryHint = ctx.RecoveryHint
		}
		if merged.PluginKey == "" {
			merged.PluginKey = ctx.PluginKey
		}
		if merged.Version == 0 {
			merged.Version = ctx.Version
		}
		if merged.ManifestDigest == "" {
			merged.ManifestDigest = ctx.ManifestDigest
		}
		if merged.Message == "" {
			merged.Message = ctx.Message
		}
	}
	if !found {
		return nil
	}
	return &merged
}

type jsonAgentError struct {
	HTTPStatus     int    `json:"httpStatus,omitempty"`
	Code           int    `json:"code,omitempty"`
	Message        string `json:"msg"`
	Outcome        string `json:"outcome,omitempty"`
	Data           any    `json:"data,omitempty"`
	Stage          string `json:"stage,omitempty"`
	ResourceKey    string `json:"resourceKey,omitempty"`
	RequestID      string `json:"requestId,omitempty"`
	SessionID      string `json:"sessionId,omitempty"`
	RecoveryHint   string `json:"recoveryHint,omitempty"`
	PluginKey      string `json:"pluginKey,omitempty"`
	Version        int    `json:"version,omitempty"`
	ManifestDigest string `json:"manifestDigest,omitempty"`
}

const defaultUnknownOutcomeHint = "远端写入结果未知，请先核对目标环境当前状态后再决定是否重试。"

var ansiEscapePattern = regexp.MustCompile(`\x1b(?:\[[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[\x40-\x5a\x5c\x5e\x5f])|\x{009b}[\x30-\x3f]*[\x20-\x2f]*[\x40-\x7e]`)

func stripANSIEscapes(s string) string {
	if strings.IndexByte(s, 0x1b) < 0 && !strings.Contains(s, "\u009b") {
		return s
	}
	return ansiEscapePattern.ReplaceAllString(s, "")
}

func needsMultilineSanitize(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || c == 0x7f || (c < 0x20 && c != '\n') {
			return true
		}
	}
	return false
}

// sanitizeTerminalInlineText 移除远端文本中的 ANSI 转义序列、控制字符、Unicode 行分隔符与双向文本控制符，
// 防止终端控制序列注入或视觉欺骗；保留正常中文与可见字符。
func sanitizeTerminalInlineText(s string) string {
	stripped := stripANSIEscapes(s)
	var b strings.Builder
	b.Grow(len(stripped))
	lastSpace := false
	for _, r := range strings.TrimSpace(stripped) {
		if unicode.In(r, unicode.Cf) {
			continue
		}
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = unicode.IsSpace(r)
	}
	return strings.TrimSpace(b.String())
}

// sanitizeTerminalMultilineText 清理面向终端的多行文本中的 ANSI 序列、控制字符、行/段分隔符与双向格式符，
// 仅保留正常换行与可见文本，防止服务端错误消息向终端注入转义序列。
func sanitizeTerminalMultilineText(s string) string {
	if !needsMultilineSanitize(s) {
		return s
	}
	stripped := strings.ReplaceAll(stripANSIEscapes(s), "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(stripped))
	for _, r := range stripped {
		if r == '\n' {
			b.WriteRune('\n')
			continue
		}
		if unicode.In(r, unicode.Cf) {
			continue
		}
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isShellSafeRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
		r == '.' || r == '_' || r == ':' || r == '@' || r == '/' || r == '-'
}

// shellQuoteArg 对恢复核对命令中的参数做 POSIX 安全引用；常规安全标识符原样输出，含空格或特殊字符时用单引号包裹。
func shellQuoteArg(s string) string {
	clean := sanitizeTerminalInlineText(s)
	if clean == "" {
		return "''"
	}
	safe := true
	for _, r := range clean {
		if !isShellSafeRune(r) {
			safe = false
			break
		}
	}
	if safe {
		return clean
	}
	return "'" + strings.ReplaceAll(clean, "'", `'\''`) + "'"
}

// recoveryGlobalFlags 为恢复核对命令补齐目标 --context / --profile 定位参数，严禁拼入 token 或凭据。
func recoveryGlobalFlags(epContext string) string {
	var flags []string
	ctxName := strings.TrimSpace(firstNonEmpty(Context, os.Getenv(EnvContext)))
	if ctxName == "" {
		if resolved := strings.TrimSpace(epContext); resolved != "" && resolved != config.DefaultContext {
			ctxName = resolved
		}
	}
	if ctxName != "" {
		flags = append(flags, "--context "+shellQuoteArg(ctxName))
	}
	if prof := strings.TrimSpace(Profile); prof != "" && prof != "default" {
		flags = append(flags, "--profile "+shellQuoteArg(prof))
	}
	if len(flags) == 0 {
		return ""
	}
	return " " + strings.Join(flags, " ")
}

// reportExecuteError 是 CLI 错误呈现的单一出口（rootCmd 开 SilenceErrors 后由 Execute 调用）：
//   - nil：无事发生
//   - commandOutputError：输出由命令 worker 负责，根出口不重复写入
//   - errDiffFound / errPreflightFailed / errDoctorFailed：纯退出码哨兵（CI 门禁信号），真实输出已由命令自身打印，此处静默
//   - api.ErrAuthFailed：升级为带 next-step 的鉴权引导（提示 makecli login + 回显 profile/context）
//   - 其余：复刻 cobra 默认的 `error: <msg>` 行
func reportExecuteError(w io.Writer, err error) {
	var owned *commandOutputError
	var remote *api.AgentError
	var vaultErr *api.VaultError
	var ambigErr *api.AmbiguousResponseError
	if errors.As(err, &owned) {
		return
	}
	ctxErr := mergeCommandErrorContext(err)
	outcomeUnknown := errors.Is(err, secureinput.ErrSubmitOutcomeUnknown)
	ambigHTTPStatus := 0
	if errors.As(err, &ambigErr) && ambigErr != nil {
		ambigHTTPStatus = ambigErr.HTTPStatus
	}
	applyOutcome := func(out *jsonAgentError) {
		if out.HTTPStatus == 0 && ambigHTTPStatus != 0 {
			out.HTTPStatus = ambigHTTPStatus
		}
		if !outcomeUnknown {
			return
		}
		out.Outcome = "unknown"
		if out.RecoveryHint == "" {
			out.RecoveryHint = defaultUnknownOutcomeHint
		}
	}
	// 鉴权恢复提示优先于普通上下文续查提示（如飞书轮询 --session-id 或已发包的 skill status），
	// 但绝不覆盖或掺入真实结果未知（outcomeUnknown / AmbiguousResponseError）的核对提示。
	mergeAuthRecoveryHint := func(out *jsonAgentError) {
		if outcomeUnknown || ambigErr != nil || !errors.Is(err, api.ErrAuthFailed) {
			return
		}
		authHint := authRecoveryHint()
		switch {
		case out.RecoveryHint == "":
			out.RecoveryHint = authHint
		case strings.Contains(out.RecoveryHint, authHint):
		default:
			out.RecoveryHint = authHint + " Next: " + out.RecoveryHint
		}
	}
	switch {
	case err == nil:
		return
	case errors.Is(err, errDiffFound), errors.Is(err, errPreflightFailed), errors.Is(err, errDoctorFailed):
		return
	case resolvedOutput == outputJSON && errors.As(err, &remote):
		msg := remote.Message
		if msg == "" {
			msg = err.Error()
		}
		out := jsonAgentError{
			HTTPStatus: remote.HTTPStatus,
			Code:       remote.Code,
			Message:    msg,
			Data:       remote.Data,
			RequestID:  remote.Data.RequestID,
		}
		if ctxErr != nil {
			out.Stage = ctxErr.Stage
			out.ResourceKey = ctxErr.ResourceKey
			if ctxErr.RequestID != "" {
				out.RequestID = ctxErr.RequestID
			}
			out.SessionID = ctxErr.SessionID
			out.RecoveryHint = ctxErr.RecoveryHint
			out.PluginKey = ctxErr.PluginKey
			out.Version = ctxErr.Version
			out.ManifestDigest = ctxErr.ManifestDigest
		}
		mergeAuthRecoveryHint(&out)
		applyOutcome(&out)
		_ = json.NewEncoder(w).Encode(out)
	case resolvedOutput == outputJSON && errors.As(err, &vaultErr):
		msg := vaultErr.Message
		if msg == "" {
			msg = err.Error()
		}
		out := jsonAgentError{
			HTTPStatus: vaultErr.HTTPStatus,
			Code:       vaultErr.Code,
			Message:    msg,
			Stage:      vaultErr.Target,
		}
		if ctxErr != nil {
			if ctxErr.Stage != "" {
				out.Stage = ctxErr.Stage
			}
			out.ResourceKey = ctxErr.ResourceKey
			out.RequestID = ctxErr.RequestID
			out.RecoveryHint = ctxErr.RecoveryHint
		}
		mergeAuthRecoveryHint(&out)
		applyOutcome(&out)
		_ = json.NewEncoder(w).Encode(out)
	case resolvedOutput == outputJSON && errors.Is(err, api.ErrAuthFailed) && !outcomeUnknown && ambigErr == nil:
		out := jsonAgentError{
			Message: err.Error(),
			Stage:   "auth",
		}
		if ctxErr != nil {
			if ctxErr.Stage != "" {
				out.Stage = ctxErr.Stage
			}
			out.ResourceKey = ctxErr.ResourceKey
			out.RequestID = ctxErr.RequestID
			out.SessionID = ctxErr.SessionID
			out.RecoveryHint = ctxErr.RecoveryHint
			out.PluginKey = ctxErr.PluginKey
			out.Version = ctxErr.Version
			out.ManifestDigest = ctxErr.ManifestDigest
		}
		mergeAuthRecoveryHint(&out)
		applyOutcome(&out)
		_ = json.NewEncoder(w).Encode(out)
	case resolvedOutput == outputJSON && (ctxErr != nil || outcomeUnknown):
		out := jsonAgentError{
			Message: err.Error(),
		}
		if ctxErr != nil {
			out.Stage = ctxErr.Stage
			out.ResourceKey = ctxErr.ResourceKey
			out.RequestID = ctxErr.RequestID
			out.SessionID = ctxErr.SessionID
			out.RecoveryHint = ctxErr.RecoveryHint
			out.PluginKey = ctxErr.PluginKey
			out.Version = ctxErr.Version
			out.ManifestDigest = ctxErr.ManifestDigest
		}
		applyOutcome(&out)
		_ = json.NewEncoder(w).Encode(out)
	case errors.Is(err, api.ErrAuthFailed) && !outcomeUnknown && ambigErr == nil:
		_, _ = fmt.Fprintln(w, "error:", sanitizeTerminalMultilineText(authFailedHint(err)))
	default:
		_, _ = fmt.Fprintln(w, "error:", sanitizeTerminalMultilineText(err.Error()))
		if outcomeUnknown {
			hint := defaultUnknownOutcomeHint
			if ctxErr != nil && ctxErr.RecoveryHint != "" {
				hint = ctxErr.RecoveryHint
			}
			_, _ = fmt.Fprintln(w, "hint:", sanitizeTerminalMultilineText(hint))
		}
	}
}

// ExitCode 把 Execute 返回的错误翻译成进程退出码（main 的唯一消费点）：
// 0 成功；2 构建、发布或 App 删除未成功；124 等待超时（沿用 GNU timeout 惯例）；
// 日志读取被中断返回 130，其余一律 1。CI 与 agent 靠退出码判定结果。
func ExitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errBuildFailed), errors.Is(err, errPromoteFailed), errors.Is(err, errAppDeleteFailed):
		return 2
	case errors.Is(err, errWaitTimeout), errors.Is(err, secureinput.ErrTimedOut):
		return 124
	case errors.Is(err, errLogsInterrupted), errors.Is(err, secureinput.ErrCancelled):
		return 130
	default:
		return 1
	}
}

// loginCommandHint 生成带显式/非默认 --context 与当前 --profile 的登录命令示例，
// 供 JSON recoveryHint、configure verify 与 doctor 统一复用。
func loginCommandHint() string {
	var args []string
	ctx := strings.TrimSpace(firstNonEmpty(Context, os.Getenv(EnvContext)))
	if ctx == "" {
		if resolved := contextName(); resolved != "" && resolved != "unknown" && resolved != config.DefaultContext {
			ctx = resolved
		}
	}
	if ctx != "" {
		args = append(args, "--context "+shellQuoteArg(ctx))
	}
	if prof := strings.TrimSpace(Profile); prof != "" {
		args = append(args, "--profile "+shellQuoteArg(prof))
	}
	if len(args) == 0 {
		return "makecli login"
	}
	return "makecli login " + strings.Join(args, " ")
}

// loginCommandHintForText 用于多行文本鉴权引导：默认 context 且默认 profile 时保持简洁的 `makecli login`，
// 存在显式/非默认 --context 或非默认 --profile 时附带完整定位参数，避免重登到错误后端或 profile。
func loginCommandHintForText() string {
	ctx := strings.TrimSpace(firstNonEmpty(Context, os.Getenv(EnvContext)))
	if ctx == "" {
		if resolved := contextName(); resolved != "" && resolved != "unknown" && resolved != config.DefaultContext {
			ctx = resolved
		}
	}
	prof := strings.TrimSpace(Profile)
	if ctx == "" && (prof == "" || prof == "default") {
		return "makecli login"
	}
	return loginCommandHint()
}

// authRecoveryHintForSource 按 token 来源生成统一的续凭证指引：
// 来自 flag/env 时提醒更换或撤掉覆盖值；来自 credentials 时给出带 --context/--profile 的 makecli login 示例。
func authRecoveryHintForSource(source string) string {
	switch source {
	case tokenSourceFlag:
		return "Token came from --access-token; pass a valid one or drop the flag to fall back to credentials."
	case tokenSourceEnv:
		return fmt.Sprintf("Token came from $%s; export a valid one or unset it to fall back to credentials.", EnvAccessToken)
	default:
		return fmt.Sprintf("Run %q to renew token.", loginCommandHint())
	}
}

// authRecoveryHint 为 --output json 模式的鉴权失败生成可执行的恢复提示。
func authRecoveryHint() string {
	return authRecoveryHintForSource(accessTokenSource())
}

// authFailedHint 把鉴权失败错误渲染成多行引导文案。首行复用 err 本身
// （= "鉴权失败 [990300403]: token验证失败"），由 reportExecuteError 贴上 "error:" 前缀；
// 其后回显当前 profile/context（帮助识别后端串号）并给出 makecli login 等 next-step。
func authFailedHint(err error) string {
	return fmt.Sprintf(`%s
当前 profile: %s | context: %s | token 来源: %s

凭证无效或已过期,请重新登陆:
    %s

若已登陆仍报此错,请确认 --context 与 token 颁发的后端一致,
可用 makecli configure verify 自检当前凭证。
token 来自 --access-token / $%s 时 login 不会覆盖它,请更换或撤掉该覆盖值。`, err, Profile, contextName(), accessTokenSource(), loginCommandHintForText(), EnvAccessToken)
}
