/**
 * [INPUT]: 依赖 internal/api 飞书注册与绑定协议、internal/secureinput 本机 127.0.0.1 安全输入页、cmd/login 的 openBrowserFunc、cmd/agent_target、cmd/agent_binding 与 cmd/agent_channel
 * [OUTPUT]: 包内提供 newAgentChannelFeishuCmd（register / sync / config / credential），覆盖飞书群聊扫码一键注册（含企业归属预检与显式替换）、发布态同步、群聊策略/可见范围修改与自建应用凭据安全录入
 * [POS]: cmd/agent channel feishu 子命令组，严禁明文凭据进入命令行参数、日志或对话；需录入密值时统一拉起本机 127.0.0.1 一次性安全输入页直达远端接口，且在打开表单前完成操作意图、必填项与版本前置校验
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/olekukonko/tablewriter"
	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
	"github.com/spf13/cobra"
)

const (
	defaultFeishuRegisterTimeout = 10 * time.Minute
	maxAvailabilityScopeItems    = 128
	maxFeishuBotNameRunes        = 120
	maxFeishuBotDescRunes        = 300
	maxFeishuAppIDRunes          = 255
	maxFeishuSecretRunes         = 512
	maxFeishuAgentTokenRunes     = 2048
)

var (
	runSecureInputFunc = secureinput.Run
	feishuSleepFunc    = sleepWithContext
)

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func newAgentChannelFeishuCmd() *cobra.Command {
	group := &cobra.Command{
		Use:   "feishu",
		Short: "Configure Feishu group chat via QR registration, provision sync, policy updates, or secure credential input",
	}
	group.AddCommand(
		newAgentChannelFeishuRegisterCmd(),
		newAgentChannelFeishuSyncCmd(),
		newAgentChannelFeishuConfigCmd(),
		newAgentChannelFeishuCredentialCmd(),
	)
	return group
}

// ---------------------------------- 公共校验与绑定解析 ----------------------------------

func validateAndNormalizeFeishuURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return "", fmt.Errorf("expected an HTTPS authorization URL without userinfo")
	}
	return u.String(), nil
}

func safeDisplayFeishuURL(raw string) string {
	if normalized, err := validateAndNormalizeFeishuURL(raw); err == nil {
		return normalized
	}
	return api.SanitizeURLString(raw)
}

func safeStartForOutput(r *api.FeishuRegistrationStartResponse) *api.FeishuRegistrationStartResponse {
	cp := *r
	if cp.VerificationURL != "" {
		cp.VerificationURL = safeDisplayFeishuURL(cp.VerificationURL)
	}
	if cp.QrVerificationURL != "" {
		cp.QrVerificationURL = safeDisplayFeishuURL(cp.QrVerificationURL)
	}
	return &cp
}

func validateExplicitScopeFlags(cmd *cobra.Command, availability string) error {
	f := cmd.Flags()
	if f.Changed("member-ids") || f.Changed("department-ids") || f.Changed("include-subdepartments") {
		if !f.Changed("availability") || availability != "partial" {
			return fmt.Errorf("--member-ids, --department-ids, and --include-subdepartments require explicit --availability partial")
		}
	}
	return nil
}

func buildAvailabilityScope(mode string, members, depts []string, includeSub bool) (*api.ChannelAvailabilityScope, error) {
	switch mode {
	case "all":
		if len(members) > 0 || len(depts) > 0 || includeSub {
			return nil, fmt.Errorf("--member-ids, --department-ids, and --include-subdepartments require --availability partial")
		}
		return &api.ChannelAvailabilityScope{
			Mode:                  "all",
			MemberIDs:             []string{},
			DepartmentIDs:         []string{},
			IncludeSubdepartments: false,
		}, nil
	case "partial":
		cleanMembers, err := cleanInt64IDList("--member-ids", members, false)
		if err != nil {
			return nil, err
		}
		cleanDepts, err := cleanInt64IDList("--department-ids", depts, true)
		if err != nil {
			return nil, err
		}
		if len(cleanMembers) == 0 && len(cleanDepts) == 0 {
			return nil, fmt.Errorf("--availability partial requires at least one --member-ids or --department-ids value")
		}
		return &api.ChannelAvailabilityScope{
			Mode:                  "partial",
			MemberIDs:             cleanMembers,
			DepartmentIDs:         cleanDepts,
			IncludeSubdepartments: includeSub,
		}, nil
	default:
		return nil, fmt.Errorf("--availability must be all or partial")
	}
}

func cleanInt64IDList(flagName string, raw []string, allowZero bool) ([]string, error) {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || (!allowZero && n <= 0) || (allowZero && n < 0) || strconv.FormatInt(n, 10) != v {
			return nil, fmt.Errorf("invalid value %q in %s (expected canonical int64)", v, flagName)
		}
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
		if len(out) > maxAvailabilityScopeItems {
			return nil, fmt.Errorf("%s supports at most %d unique items", flagName, maxAvailabilityScopeItems)
		}
	}
	return out, nil
}

func validateMaxRunes(flagName, value string, maxRunes int) error {
	if utf8.RuneCountInString(value) > maxRunes {
		return fmt.Errorf("%s exceeds maximum %d characters", flagName, maxRunes)
	}
	return nil
}

func rejectChangedFlags(cmd *cobra.Command, reason string, names ...string) error {
	f := cmd.Flags()
	for _, name := range names {
		if f.Changed(name) {
			return fmt.Errorf("--%s cannot be used %s", name, reason)
		}
	}
	return nil
}

func validateCaptureMode(mode string) (bool, error) {
	switch mode {
	case "trigger_only":
		return false, nil
	case "continuous":
		return true, nil
	default:
		return false, fmt.Errorf("--capture-mode must be trigger_only or continuous")
	}
}

func validateInvocationMode(mode string) error {
	if mode != "message_requester" && mode != "fixed_agent_member" {
		return fmt.Errorf("--invocation-mode must be message_requester or fixed_agent_member")
	}
	return nil
}

func availabilityScopeMap(s *api.ChannelAvailabilityScope) map[string]any {
	members := s.MemberIDs
	if members == nil {
		members = []string{}
	}
	depts := s.DepartmentIDs
	if depts == nil {
		depts = []string{}
	}
	return map[string]any{
		"mode":                  s.Mode,
		"memberIds":             members,
		"departmentIds":         depts,
		"includeSubdepartments": s.IncludeSubdepartments,
	}
}

func inspectFeishuBindings(a *api.Agent) ([]*api.AgentPlugin, error) {
	if a == nil {
		return nil, fmt.Errorf("agent definition is unavailable")
	}
	var found []*api.AgentPlugin
	for i := range a.Plugins {
		if a.Plugins[i].PluginKey != "channel_feishu" {
			continue
		}
		if strings.TrimSpace(a.Plugins[i].ID) == "" {
			return nil, fmt.Errorf("malformed channel_feishu binding: missing binding ID")
		}
		found = append(found, &a.Plugins[i])
	}
	return found, nil
}

func feishuBindingAppID(b *api.AgentPlugin) string {
	if b == nil || b.Config == nil {
		return ""
	}
	appID, _ := b.Config["appId"].(string)
	return strings.TrimSpace(appID)
}

// effectiveFeishuInvocationMode 对齐后端 FeishuConfiguration.EffectiveInvocationMode：
// 存量绑定缺少 invocationMode 时默认回退为 fixed_agent_member。
func effectiveFeishuInvocationMode(b *api.AgentPlugin) string {
	if b != nil && b.Config != nil {
		if m, ok := b.Config["invocationMode"].(string); ok && m == "message_requester" {
			return "message_requester"
		}
	}
	return "fixed_agent_member"
}

func wrapFeishuWriteOutcomeError(stage, agentKey, appKey, epContext string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, secureinput.ErrSubmitOutcomeUnknown) || secureinput.IsAmbiguousSubmitError(err) {
		wrapped := err
		if !errors.Is(wrapped, secureinput.ErrSubmitOutcomeUnknown) {
			wrapped = fmt.Errorf("%w: %w", secureinput.ErrSubmitOutcomeUnknown, err)
		}
		cmdHint := fmt.Sprintf("makecli agent channel status %s --app %s --channel feishu%s", shellQuoteArg(agentKey), shellQuoteArg(appKey), recoveryGlobalFlags(epContext))
		return &commandErrorContext{
			Stage:        stage,
			ResourceKey:  agentKey,
			RecoveryHint: fmt.Sprintf("远端飞书渠道写入结果未知，请勿盲目重试；先运行 %#q 核对当前绑定状态后再决定是否重试。", cmdHint),
			Err:          wrapped,
		}
	}
	return err
}

func feishuRegisterResumeCommand(agentKey, appKey, sessionID, epContext string) string {
	return fmt.Sprintf("makecli agent channel feishu register %s --app %s --session-id %s%s", shellQuoteArg(agentKey), shellQuoteArg(appKey), shellQuoteArg(sessionID), recoveryGlobalFlags(epContext))
}

func wrapFeishuPollError(agentKey, appKey, sessionID, epContext string, err error) error {
	cleanSession := sanitizeTerminalInlineText(sessionID)
	resume := feishuRegisterResumeCommand(agentKey, appKey, sessionID, epContext)
	var cause error
	var msg string
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		cause = fmt.Errorf("%w: %w", errWaitTimeout, err)
		msg = fmt.Sprintf("feishu registration timed out (sessionId=%s; resume with: %s)", cleanSession, resume)
	case errors.Is(err, context.Canceled):
		cause = fmt.Errorf("%w: %w", errLogsInterrupted, err)
		msg = fmt.Sprintf("feishu registration interrupted (sessionId=%s; resume with: %s)", cleanSession, resume)
	default:
		cause = err
		msg = fmt.Sprintf("feishu registration poll failed (sessionId=%s; resume with: %s)", cleanSession, resume)
	}
	return &commandErrorContext{
		Stage:        "feishu_registration_poll",
		ResourceKey:  agentKey,
		SessionID:    sessionID,
		RecoveryHint: resume,
		Message:      msg,
		Err:          cause,
	}
}

func formatFeishuLaunchTip(expectedOrgName string) string {
	if org := sanitizeTerminalInlineText(expectedOrgName); org != "" {
		return fmt.Sprintf("  提示: 建议直接用手机飞书（已切换到「%s」）扫码；若在电脑浏览器打开，请确认浏览器中的 open.feishu.cn 与桌面飞书客户端均已切换到同一正式企业，避免在错误企业误建应用。", org)
	}
	return "  提示: 建议直接用手机飞书扫码；若在电脑浏览器打开，请确认浏览器中的 open.feishu.cn 与桌面飞书客户端均已切换到目标正式企业，避免在错误企业误建应用。"
}

func inheritFeishuReplacePolicies(cmd *cobra.Command, existing *api.AgentPlugin, invocationMode string, scope *api.ChannelAvailabilityScope, receiveAll bool) (string, *api.ChannelAvailabilityScope, bool) {
	if existing == nil || existing.Config == nil {
		return invocationMode, scope, receiveAll
	}
	f := cmd.Flags()
	effInv := invocationMode
	if !f.Changed("invocation-mode") {
		effInv = effectiveFeishuInvocationMode(existing)
	}
	effScope := scope
	if !f.Changed("availability") && !f.Changed("member-ids") && !f.Changed("department-ids") && !f.Changed("include-subdepartments") {
		if rawScope, ok := existing.Config["availabilityScope"].(map[string]any); ok {
			if extracted := extractAvailabilityScope(rawScope); extracted != nil {
				effScope = extracted
			}
		}
	}
	effReceiveAll := receiveAll
	if !f.Changed("capture-mode") {
		if policy, ok := existing.Config["collectionPolicy"].(map[string]any); ok {
			if cm, ok := policy["captureMode"].(string); ok {
				effReceiveAll = cm == "continuous"
			}
		}
	}
	return effInv, effScope, effReceiveAll
}

func validateFeishuNormalizedValues(values map[string]string, requiredFields []string, requireAny bool) (map[string]string, error) {
	labels := map[string]string{
		"appSecret":         "App Secret",
		"encryptKey":        "Encrypt Key",
		"verificationToken": "Verification Token",
		"agentToken":        "Agent Token",
	}
	normalized := make(map[string]string, len(values))
	nonEmpty := 0
	for k, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			normalized[k] = trimmed
			nonEmpty++
		}
	}
	for _, req := range requiredFields {
		if normalized[req] == "" {
			label := firstNonEmpty(labels[req], req)
			return nil, &secureinput.ValidationError{Message: fmt.Sprintf("请填写有效的「%s」（不能仅为空白字符）", label)}
		}
	}
	if requireAny && nonEmpty == 0 {
		return nil, &secureinput.ValidationError{Message: "请至少填写一个非空白的凭据字段"}
	}
	return normalized, nil
}

// ---------------------------------- register ----------------------------------

func newAgentChannelFeishuRegisterCmd() *cobra.Command {
	var s agentScope
	var mode, botName, botDesc, availability, captureMode, invocationMode string
	var replacingAppID, targetAppID, sessionID string
	var memberIDs, departmentIDs []string
	var includeSub, replaceExisting, noOpenBrowser, noWait, withAgentToken bool
	var timeout time.Duration

	cmd := &cobra.Command{
		Use:   "register <agentKey>",
		Short: "Register, replace, or upgrade scopes on a Feishu group chat bot via QR authorization",
		Long: `Start a Feishu QR authorization session to create and auto-configure a Feishu bot (zero manual AppSecret copy),
explicitly replace an existing Feishu app (--replace / --replacing-app-id), or upgrade scopes on an existing Feishu app (--mode upgrade_scopes).
By default prints the authorization link, opens the browser, and polls until completion.`,
		Example: `  makecli agent channel feishu register assistant --bot-name "订单助手" --availability all --capture-mode trigger_only
  makecli agent channel feishu register assistant --availability partial --department-ids 0 --include-subdepartments --capture-mode continuous
  makecli agent channel feishu register assistant --replace --replacing-app-id cli_old123 --bot-name "新助手"
  makecli agent channel feishu register assistant --mode upgrade_scopes --target-app-id cli_xxx
  makecli agent channel feishu register assistant --no-wait --no-open-browser
  makecli agent channel feishu register assistant --session-id <sessionId>`,
		Args: cobra.ExactArgs(1),
	}
	f := cmd.Flags()
	f.StringVar(&mode, "mode", api.FeishuRegistrationModeCreate, "create|upgrade_scopes")
	f.StringVar(&botName, "bot-name", "", "Feishu bot display name (max 120 chars, create mode only)")
	f.StringVar(&botDesc, "bot-desc", "", "Feishu bot description (max 300 chars, create mode only)")
	f.StringVar(&availability, "availability", "all", "all|partial (create mode only)")
	f.StringSliceVar(&memberIDs, "member-ids", nil, "allowed member IDs for partial availability (comma-separated or repeatable)")
	f.StringSliceVar(&departmentIDs, "department-ids", nil, "allowed department IDs for partial availability (comma-separated or repeatable)")
	f.BoolVar(&includeSub, "include-subdepartments", false, "include subdepartments in partial availability")
	f.StringVar(&captureMode, "capture-mode", "trigger_only", "group message capture mode: trigger_only|continuous (create mode only)")
	f.StringVar(&invocationMode, "invocation-mode", "message_requester", "invocation identity: message_requester|fixed_agent_member (create mode only)")
	f.BoolVar(&replaceExisting, "replace", false, "explicitly replace an existing channel_feishu binding in create mode")
	f.StringVar(&replacingAppID, "replacing-app-id", "", "existing Feishu appId being replaced (implies --replace)")
	f.StringVar(&targetAppID, "target-app-id", "", "target Feishu appId for upgrade_scopes (optional; inferred from existing binding)")
	f.StringVar(&sessionID, "session-id", "", "resume polling an existing registration sessionId")
	f.BoolVar(&withAgentToken, "with-agent-token", false, "collect Agent Token via local 127.0.0.1 secure input page (fixed_agent_member only)")
	f.DurationVar(&timeout, "timeout", defaultFeishuRegisterTimeout, "authorization wait timeout")
	f.BoolVar(&noOpenBrowser, "no-open-browser", false, "print the Feishu authorization link without opening a browser")
	f.BoolVar(&noWait, "no-wait", false, "return immediately after creating the QR session without polling")

	var preparedScope *api.ChannelAvailabilityScope
	var receiveAll bool
	var resumeMode bool

	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if err := validResourceKey(args[0]); err != nil {
			return err
		}
		if timeout <= 0 {
			return fmt.Errorf("--timeout must be positive")
		}
		if cmd.Flags().Changed("session-id") {
			sessionID = strings.TrimSpace(sessionID)
			if sessionID == "" {
				return fmt.Errorf("--session-id must not be blank")
			}
			if noWait {
				return fmt.Errorf("--session-id cannot be combined with --no-wait")
			}
			if err := rejectChangedFlags(cmd, "when resuming with --session-id",
				"mode", "bot-name", "bot-desc", "availability", "member-ids", "department-ids",
				"include-subdepartments", "capture-mode", "invocation-mode", "replace",
				"replacing-app-id", "target-app-id", "with-agent-token"); err != nil {
				return err
			}
			resumeMode = true
			return nil
		}
		if mode != api.FeishuRegistrationModeCreate && mode != api.FeishuRegistrationModeUpgradeScopes {
			return fmt.Errorf("--mode must be create or upgrade_scopes")
		}
		if mode == api.FeishuRegistrationModeUpgradeScopes {
			if err := rejectChangedFlags(cmd, "with --mode upgrade_scopes",
				"bot-name", "bot-desc", "availability", "member-ids", "department-ids",
				"include-subdepartments", "capture-mode", "invocation-mode", "replace",
				"replacing-app-id", "with-agent-token"); err != nil {
				return err
			}
			trimmedTarget := strings.TrimSpace(targetAppID)
			if cmd.Flags().Changed("target-app-id") && trimmedTarget == "" {
				return fmt.Errorf("--target-app-id must not be blank")
			}
			if trimmedTarget != "" {
				if err := validateMaxRunes("--target-app-id", trimmedTarget, maxFeishuAppIDRunes); err != nil {
					return err
				}
				if err := rejectSecretConfigValue("--target-app-id", trimmedTarget); err != nil {
					return err
				}
			}
			return nil
		}
		// create / replace 模式
		if err := rejectChangedFlags(cmd, "with --mode create (use --replacing-app-id instead)", "target-app-id"); err != nil {
			return err
		}
		if err := validateInvocationMode(invocationMode); err != nil {
			return err
		}
		isReplacing := replaceExisting || strings.TrimSpace(replacingAppID) != ""
		if withAgentToken && invocationMode != "fixed_agent_member" && (!isReplacing || cmd.Flags().Changed("invocation-mode")) {
			return fmt.Errorf("--with-agent-token requires --invocation-mode fixed_agent_member")
		}
		var err error
		receiveAll, err = validateCaptureMode(captureMode)
		if err != nil {
			return err
		}
		if err := validateExplicitScopeFlags(cmd, availability); err != nil {
			return err
		}
		preparedScope, err = buildAvailabilityScope(availability, memberIDs, departmentIDs, includeSub)
		if err != nil {
			return err
		}
		trimmedBotName := strings.TrimSpace(botName)
		if trimmedBotName != "" {
			if err := validateMaxRunes("--bot-name", trimmedBotName, maxFeishuBotNameRunes); err != nil {
				return err
			}
			if err := rejectSecretText("--bot-name", trimmedBotName); err != nil {
				return err
			}
		}
		trimmedBotDesc := strings.TrimSpace(botDesc)
		if trimmedBotDesc != "" {
			if err := validateMaxRunes("--bot-desc", trimmedBotDesc, maxFeishuBotDescRunes); err != nil {
				return err
			}
			if err := rejectSecretText("--bot-desc", trimmedBotDesc); err != nil {
				return err
			}
		}
		trimmedReplacing := strings.TrimSpace(replacingAppID)
		if cmd.Flags().Changed("replacing-app-id") && trimmedReplacing == "" {
			return fmt.Errorf("--replacing-app-id must not be blank")
		}
		if trimmedReplacing != "" {
			if err := validateMaxRunes("--replacing-app-id", trimmedReplacing, maxFeishuAppIDRunes); err != nil {
				return err
			}
			if err := rejectSecretConfigValue("--replacing-app-id", trimmedReplacing); err != nil {
				return err
			}
		}
		return nil
	})

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		agentKey := args[0]
		client, ep, err := profileClient()
		if err != nil {
			return err
		}

		interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		ctx, cancel := context.WithTimeout(interrupted, timeout)
		defer cancel()

		pollInterval := 3 * time.Second
		if !resumeMode {
			agent, err := client.GetAgent(agentKey, s.app)
			if err != nil {
				return err
			}
			bindings, err := inspectFeishuBindings(agent)
			if err != nil {
				return err
			}
			if len(bindings) > 1 {
				return fmt.Errorf("agent %q has %d channel_feishu bindings; clean up duplicate bindings before registration", agentKey, len(bindings))
			}
			var existing *api.AgentPlugin
			if len(bindings) == 1 {
				existing = bindings[0]
			}
			existingAppID := feishuBindingAppID(existing)

			var startReq api.FeishuRegistrationStartRequest
			if mode == api.FeishuRegistrationModeUpgradeScopes {
				if existing == nil {
					return fmt.Errorf("no channel_feishu binding found for %q; run `makecli agent channel feishu register %s` in create mode first", agentKey, agentKey)
				}
				resolvedTarget := strings.TrimSpace(targetAppID)
				if resolvedTarget != "" && existingAppID != "" && resolvedTarget != existingAppID {
					return fmt.Errorf("--target-app-id %q does not match existing channel_feishu appId %q", resolvedTarget, existingAppID)
				}
				if resolvedTarget == "" {
					resolvedTarget = existingAppID
				}
				startReq = api.FeishuRegistrationStartRequest{
					AppKey:      s.app,
					AgentKey:    agentKey,
					Mode:        api.FeishuRegistrationModeUpgradeScopes,
					TargetAppID: resolvedTarget,
				}
			} else {
				resolvedReplacing := strings.TrimSpace(replacingAppID)
				effInvocation := invocationMode
				effScope := preparedScope
				effReceiveAll := receiveAll
				if existing != nil {
					if !replaceExisting && resolvedReplacing == "" {
						hintApp := firstNonEmpty(existingAppID, "<existingAppId>")
						return fmt.Errorf("agent %q already has a channel_feishu binding (appId=%s); use `--mode upgrade_scopes` to add permissions, `feishu config` to update policies, `feishu credential` to rotate secrets, or pass `--replace --replacing-app-id %s` to explicitly replace it", agentKey, hintApp, hintApp)
					}
					if resolvedReplacing != "" && existingAppID != "" && resolvedReplacing != existingAppID {
						return fmt.Errorf("--replacing-app-id %q does not match existing channel_feishu appId %q", resolvedReplacing, existingAppID)
					}
					if resolvedReplacing == "" {
						resolvedReplacing = existingAppID
					}
					// 未显式传入的策略参数默认继承原绑定配置，避免 --replace 意外把 partial 扩成 all 或覆盖捕获模式。
					effInvocation, effScope, effReceiveAll = inheritFeishuReplacePolicies(cmd, existing, effInvocation, effScope, effReceiveAll)
					effCapture := "trigger_only"
					if effReceiveAll {
						effCapture = "continuous"
					}
					effAvail := "all"
					if effScope != nil && effScope.Mode != "" {
						effAvail = effScope.Mode
					}
					fmt.Fprintf(os.Stderr, "即将替换已有飞书应用绑定（appId=%s，binding=%s），生效策略：invocation=%s, availability=%s, capture=%s。\n",
						firstNonEmpty(resolvedReplacing, "-"), existing.ID, effInvocation, effAvail, effCapture)
				} else if replaceExisting || resolvedReplacing != "" {
					return fmt.Errorf("--replace / --replacing-app-id requires an existing channel_feishu binding")
				}
				if withAgentToken && effInvocation != "fixed_agent_member" {
					return fmt.Errorf("--with-agent-token requires fixed_agent_member invocation mode (effective mode is %s)", effInvocation)
				}
				if effInvocation == "fixed_agent_member" && !withAgentToken {
					hasExistingToken := existing != nil && existing.SecretFields["/agentToken"].Configured
					if !hasExistingToken {
						return fmt.Errorf("--invocation-mode fixed_agent_member requires --with-agent-token to collect Agent Token via the secure input page")
					}
				}
				startReq = api.FeishuRegistrationStartRequest{
					AppKey:                  s.app,
					AgentKey:                agentKey,
					Mode:                    api.FeishuRegistrationModeCreate,
					BotName:                 strings.TrimSpace(botName),
					BotDesc:                 strings.TrimSpace(botDesc),
					InvocationMode:          effInvocation,
					AvailabilityScope:       effScope,
					ReceiveAllGroupMessages: &effReceiveAll,
					ReplacingAppID:          resolvedReplacing,
				}
			}

			var started *api.FeishuRegistrationStartResponse
			if withAgentToken {
				remTimeout := timeout
				if dl, ok := ctx.Deadline(); ok {
					remTimeout = max(time.Until(dl), time.Second)
				}
				started, err = startFeishuRegistrationWithSecureToken(ctx, client, ep, startReq, remTimeout, noOpenBrowser)
				if err != nil {
					return wrapFeishuWriteOutcomeError("feishu_registration_start", agentKey, s.app, ep.context, err)
				}
			} else {
				started, err = client.StartFeishuRegistration(ctx, startReq)
				if err != nil {
					return wrapFeishuWriteOutcomeError("feishu_registration_start", agentKey, s.app, ep.context, err)
				}
			}
			sessionID = started.SessionID
			if started.PollInterval > 0 {
				pollInterval = time.Duration(started.PollInterval) * time.Second
			}
			if noWait {
				safe := safeStartForOutput(started)
				resumeCmd := feishuRegisterResumeCommand(agentKey, s.app, safe.SessionID, ep.context)
				if s.json() {
					return writeJSON(feishuStartNoWaitOutput{
						FeishuRegistrationStartResponse: safe,
						ResumeCommand:                   resumeCmd,
					})
				}
				return renderFeishuStart(safe, resumeCmd)
			}
			rawLaunchURL := started.LaunchURL()
			normalizedLaunchURL, launchURLErr := validateAndNormalizeFeishuURL(rawLaunchURL)
			displayLaunchURL := normalizedLaunchURL
			if launchURLErr != nil {
				displayLaunchURL = safeDisplayFeishuURL(rawLaunchURL)
			}
			fmt.Fprintf(os.Stderr, "\n请在飞书/浏览器中打开以下链接并扫码确认授权（会话 %s，有效期 %ds）：\n\n  %s\n", sanitizeTerminalInlineText(started.SessionID), started.ExpiresIn, sanitizeTerminalInlineText(displayLaunchURL))
			if started.PrecheckEnabled && started.ExpectedOrgName != "" {
				fmt.Fprintf(os.Stderr, "  期望企业（预检已启用）: %s\n", sanitizeTerminalInlineText(started.ExpectedOrgName))
			}
			if started.UserCode != "" {
				fmt.Fprintf(os.Stderr, "  确认码: %s\n", sanitizeTerminalInlineText(started.UserCode))
			}
			fmt.Fprintln(os.Stderr, formatFeishuLaunchTip(started.ExpectedOrgName))
			fmt.Fprintln(os.Stderr)
			if !noOpenBrowser {
				if launchURLErr != nil {
					fmt.Fprintf(os.Stderr, "已阻止自动打开异常授权链接（%v），请核对服务端返回的链接后再决定是否手动打开。\n", launchURLErr)
				} else if openErr := openBrowserFunc(normalizedLaunchURL); openErr != nil {
					fmt.Fprintf(os.Stderr, "无法自动打开浏览器（%v），请手动打开上方链接。\n", openErr)
				}
			}
			fmt.Fprintln(os.Stderr, "等待飞书扫码授权与自动配置完成...")
		}

		lastPrecheckStatus := ""
		lastMismatchCount := 0
		lastMismatchOrg := ""
		for {
			res, err := client.PollFeishuRegistration(ctx, api.FeishuRegistrationPollRequest{
				AppKey:    s.app,
				AgentKey:  agentKey,
				SessionID: sessionID,
			})
			if err != nil {
				return wrapFeishuPollError(agentKey, s.app, sessionID, ep.context, err)
			}
			switch res.Status {
			case api.FeishuRegistrationStatusWaiting:
				if res.PrecheckStatus != lastPrecheckStatus || res.PrecheckMismatchCount != lastMismatchCount || res.PrecheckMismatchOrg != lastMismatchOrg {
					switch res.PrecheckStatus {
					case api.FeishuPrecheckStatusMismatch:
						fmt.Fprintf(os.Stderr, "企业归属预检不匹配（当前扫码组织：%s，期望组织：%s，累计不匹配 %d 次），请切换飞书账号到目标企业后重新扫码...\n",
							firstNonEmpty(sanitizeTerminalInlineText(res.PrecheckMismatchOrg), "-"), firstNonEmpty(sanitizeTerminalInlineText(res.ExpectedOrgName), "-"), max(res.PrecheckMismatchCount, 1))
					case api.FeishuPrecheckStatusVerified:
						fmt.Fprintln(os.Stderr, "企业归属预检已通过，请在飞书中确认授权...")
					}
					lastPrecheckStatus = res.PrecheckStatus
					lastMismatchCount = res.PrecheckMismatchCount
					lastMismatchOrg = res.PrecheckMismatchOrg
				}
				wait := pollInterval
				if res.PollInterval > 0 {
					wait = time.Duration(res.PollInterval) * time.Second
				}
				if err := feishuSleepFunc(ctx, wait); err != nil {
					return wrapFeishuPollError(agentKey, s.app, sessionID, ep.context, err)
				}
			case api.FeishuRegistrationStatusCompleted:
				if s.json() {
					return writeJSON(res)
				}
				return renderFeishuPollResult(res, agentKey, s.app, ep.context)
			case api.FeishuRegistrationStatusExpired:
				return fmt.Errorf("feishu registration session expired (%s): %s", sanitizeTerminalInlineText(sessionID), firstNonEmpty(sanitizeTerminalInlineText(res.Message), "please re-run register"))
			case api.FeishuRegistrationStatusDenied:
				return fmt.Errorf("feishu registration denied by user: %s", firstNonEmpty(sanitizeTerminalInlineText(res.Message), "authorization rejected"))
			case api.FeishuRegistrationStatusTenantMismatch:
				if res.ErrorCode == "app_id_mismatch" {
					return fmt.Errorf("feishu app mismatch during upgrade_scopes (appId=%s): %s",
						firstNonEmpty(sanitizeTerminalInlineText(res.AppID), "-"), firstNonEmpty(sanitizeTerminalInlineText(res.Message), "authorized Feishu app does not match the target binding"))
				}
				return fmt.Errorf("feishu tenant mismatch (expected=%s actual=%s): %s",
					sanitizeTerminalInlineText(res.ExpectedOrgName), sanitizeTerminalInlineText(res.ActualOrgName), firstNonEmpty(sanitizeTerminalInlineText(res.Message), "scan with the matching Feishu organization"))
			default:
				return fmt.Errorf("unexpected feishu registration status %q: %s", sanitizeTerminalInlineText(res.Status), sanitizeTerminalInlineText(res.Message))
			}
		}
	}
	return cmd
}

func startFeishuRegistrationWithSecureToken(parentCtx context.Context, client *api.Client, ep clientEndpoint, req api.FeishuRegistrationStartRequest, timeout time.Duration, noOpenBrowser bool) (*api.FeishuRegistrationStartResponse, error) {
	var started *api.FeishuRegistrationStartResponse
	spec := secureinput.SessionSpec{
		Title:       "录入飞书固定身份 Agent Token",
		Subtitle:    "仅用于 fixed_agent_member 模式发起飞书注册，密值直达后端、不经过 AI 对话。",
		Environment: ep.context,
		ProdWarning: isProdTarget(ep.context, req.AppKey),
		Context: []secureinput.ContextItem{
			{Label: "后端环境", Value: ep.context, Mono: true},
			{Label: "服务端", Value: ep.server, Mono: true},
			{Label: "物理应用", Value: req.AppKey, Mono: true},
			{Label: "Agent Key", Value: req.AgentKey, Mono: true},
		},
		Fields: []secureinput.FieldSpec{
			{Name: "agentToken", Label: "Agent Token", Placeholder: "粘贴固定身份 Agent Token", HelpText: "最多 2048 字符", Secret: true, Required: true, MaxRunes: maxFeishuAgentTokenRunes},
		},
		SubmitLabel: "提交并生成飞书扫码会话",
		Timeout:     timeout,
	}
	_, err := runSecureInputFunc(parentCtx, spec, secureReadyPrinter(noOpenBrowser), func(submitCtx context.Context, values map[string]string) (secureinput.SubmitResult, error) {
		norm, valErr := validateFeishuNormalizedValues(values, []string{"agentToken"}, false)
		if valErr != nil {
			return secureinput.SubmitResult{}, valErr
		}
		submitReq := req
		submitReq.AgentToken = norm["agentToken"]
		res, callErr := client.StartFeishuRegistration(submitCtx, submitReq)
		if callErr != nil {
			return secureinput.SubmitResult{}, callErr
		}
		started = res
		return secureinput.SubmitResult{
			Title:   "已生成飞书扫码授权会话",
			Message: "请返回终端完成飞书扫码确认，可以关闭此安全录入页。",
			Summary: []secureinput.ContextItem{
				{Label: "Session ID", Value: res.SessionID, Mono: true},
				{Label: "Agent Key", Value: req.AgentKey, Mono: true},
			},
		}, nil
	})
	if err != nil {
		return nil, err
	}
	return started, nil
}

// ---------------------------------- sync ----------------------------------

func newAgentChannelFeishuSyncCmd() *cobra.Command {
	var s agentScope
	var bindingID string
	cmd := &cobra.Command{
		Use:   "sync <agentKey>",
		Short: "Refresh Feishu publish approval status or resume pending automatic configuration",
		Args:  cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&bindingID, "binding", "", "channel_feishu binding ID (optional)")
	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, args []string) error {
		return validResourceKey(args[0])
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		res, err := c.SyncFeishuProvision(context.Background(), api.FeishuProvisionSyncRequest{
			AppKey:    s.app,
			AgentKey:  args[0],
			BindingID: strings.TrimSpace(bindingID),
		})
		if err != nil {
			return err
		}
		if s.json() {
			return writeJSON(res)
		}
		return renderFeishuSyncResult(res)
	}
	return cmd
}

// ---------------------------------- config ----------------------------------

// feishuConfigReport 是不含任何密钥的非敏感飞书策略投影，确保 --dry-run 与正式更新均可见生效配置。
type feishuConfigReport struct {
	Channel           string                        `json:"channel"`
	BindingID         string                        `json:"bindingId,omitempty"`
	AppID             string                        `json:"appId,omitempty"`
	Enabled           bool                          `json:"enabled"`
	State             string                        `json:"state"`
	ConfigVersionID   string                        `json:"configVersionId,omitempty"`
	DryRun            bool                          `json:"dryRun,omitempty"`
	InvocationMode    string                        `json:"invocationMode,omitempty"`
	CaptureMode       string                        `json:"captureMode,omitempty"`
	AvailabilityScope *api.ChannelAvailabilityScope `json:"availabilityScope,omitempty"`
	PublishState      string                        `json:"feishuPublishState,omitempty"`
	Missing           []string                      `json:"missing,omitempty"`
}

func projectFeishuConfigReport(a *api.Agent, bindingID string, dryRun bool) feishuConfigReport {
	rep := feishuConfigReport{
		Channel:         "feishu",
		ConfigVersionID: a.ConfigVersion.ID,
		DryRun:          dryRun,
		State:           "unbound",
	}
	var target *api.AgentPlugin
	for i := range a.Plugins {
		p := &a.Plugins[i]
		if p.PluginKey != "channel_feishu" {
			continue
		}
		if bindingID == "" || p.ID == bindingID {
			target = p
			break
		}
	}
	if target == nil {
		return rep
	}
	rep.BindingID = target.ID
	rep.AppID = feishuBindingAppID(target)
	rep.Enabled = target.Enabled
	rep.InvocationMode = effectiveFeishuInvocationMode(target)
	rep.State = "unknown"
	if target.BindingStatus != nil {
		rep.State = firstNonEmpty(target.BindingStatus.State, "unknown")
		rep.PublishState = target.BindingStatus.FeishuPublishState
		rep.Missing = target.BindingStatus.Missing
	}
	if target.Config != nil {
		if policy, ok := target.Config["collectionPolicy"].(map[string]any); ok {
			if cm, ok := policy["captureMode"].(string); ok {
				rep.CaptureMode = cm
			}
		}
		if rawScope, ok := target.Config["availabilityScope"].(map[string]any); ok {
			rep.AvailabilityScope = extractAvailabilityScope(rawScope)
		}
	}
	return rep
}

func extractAvailabilityScope(raw map[string]any) *api.ChannelAvailabilityScope {
	mode, _ := raw["mode"].(string)
	if mode == "" {
		return nil
	}
	sc := &api.ChannelAvailabilityScope{
		Mode:          mode,
		MemberIDs:     toStringSlice(raw["memberIds"]),
		DepartmentIDs: toStringSlice(raw["departmentIds"]),
	}
	sc.IncludeSubdepartments, _ = raw["includeSubdepartments"].(bool)
	return sc
}

func toStringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func renderFeishuConfigReport(r feishuConfigReport) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	availStr := "-"
	if r.AvailabilityScope != nil {
		availStr = sanitizeTerminalInlineText(r.AvailabilityScope.Mode)
		if r.AvailabilityScope.Mode == "partial" {
			availStr = fmt.Sprintf("partial (members=%d, depts=%d, sub=%v)",
				len(r.AvailabilityScope.MemberIDs), len(r.AvailabilityScope.DepartmentIDs), r.AvailabilityScope.IncludeSubdepartments)
		}
	}
	rows := [][]string{
		{"Channel", sanitizeTerminalInlineText(r.Channel)},
		{"Binding ID", firstNonEmpty(sanitizeTerminalInlineText(r.BindingID), "-")},
		{"Feishu App ID", firstNonEmpty(sanitizeTerminalInlineText(r.AppID), "-")},
		{"Enabled", fmt.Sprint(r.Enabled)},
		{"State", firstNonEmpty(sanitizeTerminalInlineText(r.State), "-")},
		{"Invocation Mode", firstNonEmpty(sanitizeTerminalInlineText(r.InvocationMode), "-")},
		{"Capture Mode", firstNonEmpty(sanitizeTerminalInlineText(r.CaptureMode), "-")},
		{"Availability", firstNonEmpty(availStr, "-")},
		{"Publish State", firstNonEmpty(sanitizeTerminalInlineText(r.PublishState), "-")},
		{"Missing", firstNonEmpty(sanitizeTerminalInlineText(strings.Join(r.Missing, ", ")), "-")},
		{"Config Version", firstNonEmpty(sanitizeTerminalInlineText(r.ConfigVersionID), "-")},
	}
	if r.DryRun {
		rows = append(rows, []string{"Dry Run", "true (validated only, not saved)"})
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}

func newAgentChannelFeishuConfigCmd() *cobra.Command {
	var s agentScope
	var availability, captureMode, invocationMode string
	var memberIDs, departmentIDs []string
	var includeSub, enabled bool
	var mutation api.BindingMutation

	cmd := &cobra.Command{
		Use:   "config <agentKey>",
		Short: "Update non-secret Feishu group chat settings (availability, capture mode, invocation mode, enabled)",
		Example: `  makecli agent channel feishu config assistant --capture-mode continuous --dry-run
  makecli agent channel feishu config assistant --availability partial --department-ids 0 --include-subdepartments
  makecli agent channel feishu config assistant --availability all --invocation-mode message_requester --enabled=true`,
		Args: cobra.ExactArgs(1),
	}
	f := cmd.Flags()
	f.StringVar(&availability, "availability", "", "all|partial")
	f.StringSliceVar(&memberIDs, "member-ids", nil, "allowed member IDs for partial availability")
	f.StringSliceVar(&departmentIDs, "department-ids", nil, "allowed department IDs for partial availability")
	f.BoolVar(&includeSub, "include-subdepartments", false, "include subdepartments in partial availability")
	f.StringVar(&captureMode, "capture-mode", "", "trigger_only|continuous")
	f.StringVar(&invocationMode, "invocation-mode", "", "message_requester|fixed_agent_member")
	f.BoolVar(&enabled, "enabled", true, "enable or disable the Feishu channel binding")
	addAgentMutationFlags(cmd, &mutation.ExpectedConfigVersionID, &mutation.RequestID, &mutation.DryRun)

	var preparedScope *api.ChannelAvailabilityScope

	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if err := validResourceKey(args[0]); err != nil {
			return err
		}
		changed := cmd.Flags().Changed
		hasScopeChange := changed("availability") || changed("member-ids") || changed("department-ids") || changed("include-subdepartments")
		if !hasScopeChange && !changed("capture-mode") && !changed("invocation-mode") && !changed("enabled") {
			return fmt.Errorf("specify at least one setting to update (--availability, --capture-mode, --invocation-mode, or --enabled)")
		}
		if hasScopeChange {
			if err := validateExplicitScopeFlags(cmd, availability); err != nil {
				return err
			}
			if !changed("availability") {
				return fmt.Errorf("specify --availability all|partial when changing availability scope")
			}
			var err error
			preparedScope, err = buildAvailabilityScope(availability, memberIDs, departmentIDs, includeSub)
			if err != nil {
				return err
			}
		}
		if changed("capture-mode") {
			if _, err := validateCaptureMode(captureMode); err != nil {
				return err
			}
		}
		if changed("invocation-mode") {
			if err := validateInvocationMode(invocationMode); err != nil {
				return err
			}
		}
		return nil
	})

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, a, err := s.agent(args[0])
		if err != nil {
			return err
		}
		bindings, err := inspectFeishuBindings(a)
		if err != nil {
			return err
		}
		if len(bindings) == 0 {
			return fmt.Errorf("no channel_feishu binding found; run `makecli agent channel feishu register %s` first", args[0])
		}
		if len(bindings) > 1 {
			return fmt.Errorf("multiple channel_feishu bindings found for %q; manage individually via `makecli agent binding`", args[0])
		}
		b := bindings[0]

		changed := cmd.Flags().Changed
		hasPolicyChange := preparedScope != nil || changed("capture-mode") || changed("invocation-mode")

		patch := api.BindingPatch{
			BindingMutation: api.BindingMutation{
				BindingTarget:           api.BindingTarget{AppKey: s.app, AgentKey: args[0], BindingID: b.ID},
				ExpectedConfigVersionID: mutation.ExpectedConfigVersionID,
				RequestID:               agentRequestID(mutation.RequestID),
				DryRun:                  mutation.DryRun,
			},
		}
		if hasPolicyChange {
			cfg := map[string]any{}
			if b.Config != nil {
				if cleaned, ok := cleanConfig(b.Config, "", b).(map[string]any); ok {
					cfg = cleaned
				}
			}
			if preparedScope != nil {
				cfg["availabilityScope"] = availabilityScopeMap(preparedScope)
			}
			if changed("capture-mode") {
				policy := map[string]any{}
				if existing, ok := cfg["collectionPolicy"].(map[string]any); ok {
					for k, v := range existing {
						policy[k] = v
					}
				}
				policy["captureMode"] = captureMode
				cfg["collectionPolicy"] = policy
			}
			if changed("invocation-mode") {
				cfg["invocationMode"] = invocationMode
			}
			if err := checkConfig(cfg); err != nil {
				return err
			}
			patch.Config = &cfg
		}
		if changed("enabled") {
			patch.Enabled = &enabled
		}
		if err := guardRevision(&patch.BindingMutation, a); err != nil {
			return err
		}
		updated, err := c.PatchBinding(patch)
		if err != nil {
			return err
		}
		rep := projectFeishuConfigReport(updated, b.ID, mutation.DryRun)
		if s.json() {
			return writeJSON(rep)
		}
		return renderFeishuConfigReport(rep)
	}
	return cmd
}

// ---------------------------------- credential (127.0.0.1 安全输入页) ----------------------------------

func newAgentChannelFeishuCredentialCmd() *cobra.Command {
	var s agentScope
	var bindingID, appID, availability, captureMode, invocationMode string
	var memberIDs, departmentIDs, fields []string
	var includeSub, syncToFeishu, noOpenBrowser, enabled bool
	var timeout time.Duration

	cmd := &cobra.Command{
		Use:   "credential <agentKey>",
		Short: "Securely set or rotate self-built Feishu app credentials via a local 127.0.0.1 one-shot page",
		Long: `Open a one-shot local 127.0.0.1 secure input page to submit Feishu credentials (appSecret, encryptKey, verificationToken, agentToken)
directly to Make without passing plaintext secrets through CLI arguments or AI chat.
For an already bound Feishu channel, updates credentials via /feishu-registration/credential.
When --app-id is supplied for an unbound agent, creates the initial channel_feishu binding with the submitted credentials.`,
		Example: `  makecli agent channel feishu credential assistant
  makecli agent channel feishu credential assistant --fields appSecret,encryptKey --sync-to-feishu=true
  makecli agent channel feishu credential assistant --app-id cli_a1b2c3 --availability all --capture-mode trigger_only`,
		Args: cobra.ExactArgs(1),
	}
	f := cmd.Flags()
	f.StringVar(&bindingID, "binding", "", "existing channel_feishu binding ID (existing binding update only)")
	f.StringVar(&appID, "app-id", "", "self-built Feishu App ID (initial manual binding when unbound only)")
	f.StringSliceVar(&fields, "fields", nil, "credential fields to display: appSecret,encryptKey,verificationToken,agentToken")
	f.BoolVar(&syncToFeishu, "sync-to-feishu", true, "sync updated credentials/config to Feishu Open Platform (existing binding update only)")
	f.StringVar(&availability, "availability", "all", "initial manual bind availability: all|partial")
	f.StringSliceVar(&memberIDs, "member-ids", nil, "initial manual bind allowed member IDs")
	f.StringSliceVar(&departmentIDs, "department-ids", nil, "initial manual bind allowed department IDs")
	f.BoolVar(&includeSub, "include-subdepartments", false, "initial manual bind include subdepartments")
	f.StringVar(&captureMode, "capture-mode", "trigger_only", "initial manual bind capture mode: trigger_only|continuous")
	f.StringVar(&invocationMode, "invocation-mode", "message_requester", "initial manual bind invocation mode: message_requester|fixed_agent_member")
	f.BoolVar(&enabled, "enabled", true, "initial manual bind enabled state (false saves draft)")
	f.DurationVar(&timeout, "timeout", secureinput.DefaultTimeout, "secure input page timeout")
	f.BoolVar(&noOpenBrowser, "no-open-browser", false, "print the local 127.0.0.1 URL without opening a browser")

	var preparedScope *api.ChannelAvailabilityScope

	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if err := validResourceKey(args[0]); err != nil {
			return err
		}
		if timeout <= 0 {
			return fmt.Errorf("--timeout must be positive")
		}
		for _, fn := range fields {
			if !slices.Contains([]string{"appSecret", "encryptKey", "verificationToken", "agentToken"}, strings.TrimSpace(fn)) {
				return fmt.Errorf("unsupported credential field %q", fn)
			}
		}
		if cmd.Flags().Changed("app-id") {
			appID = strings.TrimSpace(appID)
			if appID == "" {
				return fmt.Errorf("--app-id must not be blank")
			}
			if err := validateMaxRunes("--app-id", appID, maxFeishuAppIDRunes); err != nil {
				return err
			}
			if err := rejectSecretConfigValue("--app-id", appID); err != nil {
				return err
			}
		}
		if err := validateInvocationMode(invocationMode); err != nil {
			return err
		}
		if _, err := validateCaptureMode(captureMode); err != nil {
			return err
		}
		if err := validateExplicitScopeFlags(cmd, availability); err != nil {
			return err
		}
		var err error
		preparedScope, err = buildAvailabilityScope(availability, memberIDs, departmentIDs, includeSub)
		if err != nil {
			return err
		}
		return nil
	})

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		agentKey := args[0]
		client, ep, err := profileClient()
		if err != nil {
			return err
		}
		agent, err := client.GetAgent(agentKey, s.app)
		if err != nil {
			return err
		}
		bindings, err := inspectFeishuBindings(agent)
		if err != nil {
			return err
		}

		if len(bindings) == 0 {
			// 模式 1：首次手动绑定（未绑定状态）
			if err := rejectChangedFlags(cmd, "when agent has no existing channel_feishu binding", "binding", "sync-to-feishu"); err != nil {
				return err
			}
			if appID == "" {
				return fmt.Errorf("no channel_feishu binding found; use `feishu register %s` for QR setup or pass `--app-id <cli_xxx>` for manual binding", agentKey)
			}
			baseMutation := api.BindingMutation{
				BindingTarget: api.BindingTarget{AppKey: s.app, AgentKey: agentKey, PluginKey: "channel_feishu"},
			}
			if err := guardRevision(&baseMutation, agent); err != nil {
				return err
			}
			formFields, err := buildFeishuCredentialFields(fields, true, enabled, invocationMode, nil)
			if err != nil {
				return err
			}
			subtitle := "填写自建飞书应用完整密钥并启用渠道绑定；密值经本机直达服务端，不进入对话历史。"
			if !enabled {
				subtitle = "以草稿模式（enabled=false）保存自建飞书应用凭据；后续启用前需补齐 App Secret、Encrypt Key、Verification Token（固定身份还需 Agent Token）。"
			}
			spec := secureinput.SessionSpec{
				Title:       "首次绑定自建飞书应用凭据",
				Subtitle:    subtitle,
				Environment: ep.context,
				ProdWarning: isProdTarget(ep.context, s.app),
				Context: []secureinput.ContextItem{
					{Label: "后端环境", Value: ep.context, Mono: true},
					{Label: "服务端", Value: ep.server, Mono: true},
					{Label: "物理应用", Value: s.app, Mono: true},
					{Label: "Agent Key", Value: agentKey, Mono: true},
					{Label: "飞书 App ID", Value: appID, Mono: true},
					{Label: "调用身份", Value: invocationMode, Mono: true},
					{Label: "可用范围", Value: availability, Mono: true},
					{Label: "群消息捕获", Value: captureMode, Mono: true},
					{Label: "立即启用", Value: fmt.Sprint(enabled), Mono: true},
				},
				Fields:      formFields,
				SubmitLabel: "安全提交凭据",
				Timeout:     timeout,
				RequireAny:  !enabled,
			}
			var savedAgent *api.Agent
			requiredBindFields := feishuRequiredBindFields(enabled, invocationMode)
			_, err = runLocalSecureInput(spec, noOpenBrowser, func(submitCtx context.Context, values map[string]string) (secureinput.SubmitResult, error) {
				norm, valErr := validateFeishuNormalizedValues(values, requiredBindFields, !enabled)
				if valErr != nil {
					return secureinput.SubmitResult{}, valErr
				}
				cfg := map[string]any{
					"appId":             appID,
					"invocationMode":    invocationMode,
					"availabilityScope": availabilityScopeMap(preparedScope),
					"collectionPolicy":  map[string]any{"captureMode": captureMode},
				}
				for _, k := range []string{"appSecret", "encryptKey", "verificationToken", "agentToken"} {
					if v := norm[k]; v != "" {
						cfg[k] = v
					}
				}
				m := baseMutation
				m.RequestID = agentRequestID("")
				patch := api.BindingPatch{
					BindingMutation: m,
					Enabled:         &enabled,
					Config:          &cfg,
				}
				updated, callErr := client.PatchBindingContext(submitCtx, patch)
				if callErr != nil {
					return secureinput.SubmitResult{}, callErr
				}
				savedAgent = updated
				return secureinput.SubmitResult{
					Title: "飞书渠道绑定已保存",
					Summary: []secureinput.ContextItem{
						{Label: "Agent Key", Value: updated.Key, Mono: true},
						{Label: "飞书 App ID", Value: appID, Mono: true},
						{Label: "立即启用", Value: fmt.Sprint(enabled), Mono: true},
						{Label: "配置版本", Value: updated.ConfigVersion.ID, Mono: true},
					},
				}, nil
			})
			if err != nil {
				return wrapFeishuWriteOutcomeError("feishu_manual_bind", agentKey, s.app, ep.context, err)
			}
			rep := projectFeishuConfigReport(savedAgent, "", false)
			if s.json() {
				return writeJSON(rep)
			}
			if err := renderFeishuConfigReport(rep); err != nil {
				return err
			}
			if rep.State != "active" && len(rep.Missing) > 0 {
				fmt.Printf("\nBinding saved with missing fields (%s). Complete credentials via `makecli agent channel feishu credential %s --app %s%s` before enabling.\n",
					sanitizeTerminalInlineText(strings.Join(rep.Missing, ", ")), shellQuoteArg(agentKey), shellQuoteArg(s.app), recoveryGlobalFlags(ep.context))
			}
			return nil
		}

		// 模式 2：已有绑定凭据更新
		if err := rejectChangedFlags(cmd, "when updating an existing channel_feishu binding (use `feishu config` for policy changes or `feishu register --replace` to switch apps)",
			"app-id", "availability", "member-ids", "department-ids", "include-subdepartments", "capture-mode", "invocation-mode", "enabled"); err != nil {
			return err
		}
		var existing *api.AgentPlugin
		trimmedBindingID := strings.TrimSpace(bindingID)
		if trimmedBindingID != "" {
			for _, b := range bindings {
				if b.ID == trimmedBindingID {
					existing = b
					break
				}
			}
			if existing == nil {
				return fmt.Errorf("channel_feishu binding %q not found on agent %q", trimmedBindingID, agentKey)
			}
		} else {
			if len(bindings) > 1 {
				return fmt.Errorf("multiple channel_feishu bindings found for %q; specify --binding", agentKey)
			}
			existing = bindings[0]
		}

		effMode := effectiveFeishuInvocationMode(existing)
		formFields, err := buildFeishuCredentialFields(fields, false, false, effMode, existing)
		if err != nil {
			return err
		}

		ctxItems := []secureinput.ContextItem{
			{Label: "后端环境", Value: ep.context, Mono: true},
			{Label: "服务端", Value: ep.server, Mono: true},
			{Label: "物理应用", Value: s.app, Mono: true},
			{Label: "Agent Key", Value: agentKey, Mono: true},
			{Label: "Binding ID", Value: existing.ID, Mono: true},
		}
		if existingAppID := feishuBindingAppID(existing); existingAppID != "" {
			ctxItems = append(ctxItems, secureinput.ContextItem{Label: "飞书 App ID", Value: existingAppID, Mono: true})
		}
		ctxItems = append(ctxItems,
			secureinput.ContextItem{Label: "调用身份", Value: effMode, Mono: true},
			secureinput.ContextItem{Label: "同步飞书后台", Value: fmt.Sprint(syncToFeishu), Mono: true},
		)

		spec := secureinput.SessionSpec{
			Title:       "更新飞书应用凭据",
			Subtitle:    "仅填写需要轮换或补录的密钥字段，留空项保持原值不变；密值不经过 AI 对话。",
			Environment: ep.context,
			ProdWarning: isProdTarget(ep.context, s.app),
			Context:     ctxItems,
			Fields:      formFields,
			SubmitLabel: "安全提交凭据",
			Timeout:     timeout,
			RequireAny:  true,
		}

		var updRes *api.FeishuCredentialsUpdateResponse
		_, err = runLocalSecureInput(spec, noOpenBrowser, func(submitCtx context.Context, values map[string]string) (secureinput.SubmitResult, error) {
			norm, valErr := validateFeishuNormalizedValues(values, nil, true)
			if valErr != nil {
				return secureinput.SubmitResult{}, valErr
			}
			req := api.FeishuCredentialsUpdateRequest{
				AppKey:            s.app,
				AgentKey:          agentKey,
				BindingID:         existing.ID,
				AppSecret:         norm["appSecret"],
				EncryptKey:        norm["encryptKey"],
				VerificationToken: norm["verificationToken"],
				AgentToken:        norm["agentToken"],
				SyncToFeishu:      &syncToFeishu,
			}
			res, callErr := client.UpdateFeishuCredentials(submitCtx, req)
			if callErr != nil {
				return secureinput.SubmitResult{}, callErr
			}
			updRes = res
			return secureinput.SubmitResult{
				Title: "飞书应用凭据已更新",
				Summary: []secureinput.ContextItem{
					{Label: "Agent Key", Value: agentKey, Mono: true},
					{Label: "已同步飞书后台", Value: fmt.Sprint(res.SyncedToFeishu), Mono: true},
					{Label: "发布状态", Value: firstNonEmpty(res.FeishuPublishState, "-"), Mono: true},
				},
			}, nil
		})
		if err != nil {
			return wrapFeishuWriteOutcomeError("feishu_credential_update", agentKey, s.app, ep.context, err)
		}
		if s.json() {
			return writeJSON(updRes)
		}
		return renderFeishuCredentialResult(updRes)
	}
	return cmd
}

func feishuRequiredBindFields(enabled bool, invocationMode string) []string {
	if !enabled {
		return nil
	}
	req := []string{"appSecret", "encryptKey", "verificationToken"}
	if invocationMode == "fixed_agent_member" {
		req = append(req, "agentToken")
	}
	return req
}

func buildFeishuCredentialFields(selected []string, manualBind, enabled bool, invocationMode string, existing *api.AgentPlugin) ([]secureinput.FieldSpec, error) {
	requiredSet := map[string]bool{}
	var requiredList []string
	if manualBind {
		requiredList = feishuRequiredBindFields(enabled, invocationMode)
		for _, r := range requiredList {
			requiredSet[r] = true
		}
	}

	if len(selected) == 0 {
		selected = []string{"appSecret", "encryptKey", "verificationToken"}
		effMode := invocationMode
		if !manualBind && existing != nil {
			effMode = effectiveFeishuInvocationMode(existing)
		}
		if effMode == "fixed_agent_member" {
			selected = append(selected, "agentToken")
		}
	} else if manualBind && len(requiredList) > 0 {
		chosen := map[string]bool{}
		for _, raw := range selected {
			chosen[strings.TrimSpace(raw)] = true
		}
		var missing []string
		for _, req := range requiredList {
			if !chosen[req] {
				missing = append(missing, req)
			}
		}
		if len(missing) > 0 {
			return nil, fmt.Errorf("--fields omits required field(s) for enabled manual Feishu binding: %s (pass --enabled=false to save an incomplete draft)", strings.Join(missing, ", "))
		}
	}

	meta := map[string]struct {
		label    string
		help     string
		maxRunes int
	}{
		"appSecret":         {"App Secret", "飞书开放平台应用凭证 App Secret（最多 512 字符）", maxFeishuSecretRunes},
		"encryptKey":        {"Encrypt Key", "飞书事件订阅加密密钥 Encrypt Key（最多 512 字符）", maxFeishuSecretRunes},
		"verificationToken": {"Verification Token", "飞书事件校验令牌 Verification Token（最多 512 字符）", maxFeishuSecretRunes},
		"agentToken":        {"Agent Token", "fixed_agent_member 模式专用 Agent Token（最多 2048 字符）", maxFeishuAgentTokenRunes},
	}
	out := make([]secureinput.FieldSpec, 0, len(selected))
	seen := map[string]bool{}
	for _, raw := range selected {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		info := meta[name]
		help := info.help
		if !manualBind {
			help += "；留空则保持原值不变"
		} else if !requiredSet[name] {
			help += "；草稿模式选填，启用前需补齐"
		}
		out = append(out, secureinput.FieldSpec{
			Name:        name,
			Label:       info.label,
			Placeholder: "粘贴 " + info.label,
			HelpText:    help,
			Secret:      true,
			Required:    requiredSet[name],
			MaxRunes:    info.maxRunes,
		})
	}
	return out, nil
}

// ---------------------------------- 渲染与通用辅助 ----------------------------------

func isProdTarget(ctxName, appKey string) bool {
	return ctxName == "production" || (appKey != "" && !strings.HasSuffix(appKey, "_beta_"))
}

func secureReadyPrinter(noOpenBrowser bool) secureinput.SessionReady {
	return func(info secureinput.SessionInfo) {
		fmt.Fprintf(os.Stderr, "\n已启动本机一次性安全输入页（核对码: %s，有效期至 %s）：\n\n  %s\n\n",
			info.VerificationCode, info.ExpiresAt.Format("15:04:05"), info.URL)
		if !noOpenBrowser {
			if err := openBrowserFunc(info.URL); err != nil {
				fmt.Fprintf(os.Stderr, "无法自动打开浏览器（%v），请手动打开上方 127.0.0.1 链接完成安全录入。\n", err)
			}
		}
		fmt.Fprintln(os.Stderr, "等待本机安全输入页提交（密值直达服务端，不进入终端或 AI 对话）...")
	}
}

type feishuStartNoWaitOutput struct {
	*api.FeishuRegistrationStartResponse
	ResumeCommand string `json:"resumeCommand,omitempty"`
}

func renderFeishuStart(r *api.FeishuRegistrationStartResponse, resumeCmd string) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	safe := safeStartForOutput(r)
	rows := [][]string{
		{"Session ID", sanitizeTerminalInlineText(safe.SessionID)},
		{"Launch URL", sanitizeTerminalInlineText(safe.LaunchURL())},
		{"Verification URL", sanitizeTerminalInlineText(safe.VerificationURL)},
	}
	if safe.QrVerificationURL != "" {
		rows = append(rows, []string{"QR Verification URL", sanitizeTerminalInlineText(safe.QrVerificationURL)})
	}
	if r.PrecheckEnabled {
		rows = append(rows, []string{"Precheck Enabled", "true"})
	}
	if org := sanitizeTerminalInlineText(r.ExpectedOrgName); org != "" {
		rows = append(rows, []string{"Expected Org", org})
	}
	rows = append(rows,
		[]string{"User Code", firstNonEmpty(sanitizeTerminalInlineText(r.UserCode), "-")},
		[]string{"Expires In (s)", fmt.Sprint(r.ExpiresIn)},
		[]string{"Poll Interval (s)", fmt.Sprint(r.PollInterval)},
	)
	if strings.TrimSpace(resumeCmd) != "" {
		rows = append(rows, []string{"Resume Command", sanitizeTerminalInlineText(resumeCmd)})
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	if err := table.Render(); err != nil {
		return err
	}
	fmt.Fprintln(os.Stderr, formatFeishuLaunchTip(r.ExpectedOrgName))
	if strings.TrimSpace(resumeCmd) != "" {
		fmt.Fprintf(os.Stderr, "  重要: 仅扫码创建飞书应用不会自动完成回调/加密配置确认；用户完成扫码后请运行下方命令核验结果：\n  %s\n", sanitizeTerminalInlineText(resumeCmd))
	}
	return nil
}

func renderFeishuPollResult(r *api.FeishuRegistrationPollResponse, agentKey, appKey, epContext string) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Status", sanitizeTerminalInlineText(r.Status)},
		{"Feishu App ID", firstNonEmpty(sanitizeTerminalInlineText(r.AppID), "-")},
		{"Publish State", firstNonEmpty(sanitizeTerminalInlineText(r.FeishuPublishState), "-")},
		{"Unaudit Version", firstNonEmpty(sanitizeTerminalInlineText(r.UnauditVersionID), "-")},
		{"Message", firstNonEmpty(sanitizeTerminalInlineText(r.Message), "-")},
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	if err := table.Render(); err != nil {
		return err
	}
	if err := renderFeishuSteps(r.Steps); err != nil {
		return err
	}
	if r.FeishuPublishState == "pending_approval" || r.FeishuPublishState == "pending_config" {
		fmt.Printf("\nNext step: run `makecli agent channel feishu sync %s --app %s%s` after approval/config readiness.\n", shellQuoteArg(agentKey), shellQuoteArg(appKey), recoveryGlobalFlags(epContext))
	}
	return nil
}

func renderFeishuSyncResult(r *api.FeishuProvisionSyncResponse) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	canAuto := "-"
	if r.CanAutoSyncConfig != nil {
		canAuto = fmt.Sprint(*r.CanAutoSyncConfig)
	}
	rows := [][]string{
		{"Publish State", firstNonEmpty(sanitizeTerminalInlineText(r.FeishuPublishState), "-")},
		{"Unaudit Version", firstNonEmpty(sanitizeTerminalInlineText(r.UnauditVersionID), "-")},
		{"Can Auto Sync", canAuto},
		{"Message", firstNonEmpty(sanitizeTerminalInlineText(r.Message), "-")},
	}
	if r.BindingStatus != nil {
		rows = append(rows, []string{"Binding State", firstNonEmpty(sanitizeTerminalInlineText(r.BindingStatus.State), "-")})
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	if err := table.Render(); err != nil {
		return err
	}
	return renderFeishuSteps(r.Steps)
}

func renderFeishuSteps(steps []api.FeishuProvisionStep) error {
	if len(steps) == 0 {
		return nil
	}
	fmt.Println()
	table := tablewriter.NewTable(os.Stdout)
	table.Header("STEP", "LABEL", "STATUS", "DETAIL")
	for _, st := range steps {
		if err := table.Append([]string{
			sanitizeTerminalInlineText(st.Key),
			sanitizeTerminalInlineText(st.Label),
			sanitizeTerminalInlineText(st.Status),
			firstNonEmpty(sanitizeTerminalInlineText(st.Detail), "-"),
		}); err != nil {
			return err
		}
	}
	return table.Render()
}

func renderFeishuCredentialResult(r *api.FeishuCredentialsUpdateResponse) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Synced To Feishu", fmt.Sprint(r.SyncedToFeishu)},
		{"Publish State", firstNonEmpty(sanitizeTerminalInlineText(r.FeishuPublishState), "-")},
		{"Unaudit Version", firstNonEmpty(sanitizeTerminalInlineText(r.UnauditVersionID), "-")},
		{"Sync Warning", firstNonEmpty(sanitizeTerminalInlineText(r.SyncWarning), "-")},
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}
