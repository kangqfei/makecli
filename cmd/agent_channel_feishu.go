/**
 * [INPUT]: 依赖 internal/api 飞书注册与绑定协议、internal/secureinput 本机 127.0.0.1 安全输入页、cmd/login 的 openBrowserFunc、cmd/agent_target 与 cmd/agent_channel
 * [OUTPUT]: 包内提供 newAgentChannelFeishuCmd（register / sync / config / credential），覆盖飞书群聊扫码一键注册、发布态同步、群聊策略/可见范围修改与自建应用凭据安全录入
 * [POS]: cmd/agent channel feishu 子命令组，严禁明文凭据进入命令行参数、日志或对话；需录入密值时统一拉起本机 127.0.0.1 一次性安全输入页直达远端接口
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/olekukonko/tablewriter"
	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
	"github.com/spf13/cobra"
)

const (
	defaultFeishuRegisterTimeout = 10 * time.Minute
	maxAvailabilityScopeItems    = 128
	maxFeishuSecretBytes         = 8192
)

var (
	feishuMemberIDPattern     = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
	feishuDepartmentIDPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,18})$`)
	runSecureInputFunc        = secureinput.Run
	feishuSleepFunc           = sleepWithContext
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

// ---------------------------------- 公共校验与构造 ----------------------------------

func buildAvailabilityScope(mode string, members, depts []string, includeSub bool) (*api.ChannelAvailabilityScope, error) {
	switch mode {
	case "all":
		if len(members) > 0 || len(depts) > 0 {
			return nil, fmt.Errorf("--member-ids and --department-ids require --availability partial")
		}
		return &api.ChannelAvailabilityScope{
			Mode:                  "all",
			MemberIDs:             []string{},
			DepartmentIDs:         []string{},
			IncludeSubdepartments: includeSub,
		}, nil
	case "partial":
		cleanMembers, err := cleanIDList("--member-ids", members, feishuMemberIDPattern)
		if err != nil {
			return nil, err
		}
		cleanDepts, err := cleanIDList("--department-ids", depts, feishuDepartmentIDPattern)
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

func cleanIDList(flagName string, raw []string, pattern *regexp.Regexp) ([]string, error) {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		v := strings.TrimSpace(item)
		if v == "" {
			continue
		}
		if !pattern.MatchString(v) {
			return nil, fmt.Errorf("invalid value %q in %s", v, flagName)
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

// ---------------------------------- register ----------------------------------

func newAgentChannelFeishuRegisterCmd() *cobra.Command {
	var s agentScope
	var mode, botName, botDesc, availability, captureMode, invocationMode string
	var replacingAppID, targetAppID, sessionID string
	var memberIDs, departmentIDs []string
	var includeSub, noOpenBrowser, noWait, withAgentToken bool
	var timeout time.Duration

	cmd := &cobra.Command{
		Use:   "register <agentKey>",
		Short: "Register or upgrade a Feishu group chat bot via QR authorization",
		Long: `Start a Feishu QR authorization session to create and auto-configure a Feishu bot (zero manual AppSecret copy),
or upgrade scopes on an existing Feishu app. By default prints the authorization link, opens the browser, and polls until completion.`,
		Example: `  makecli agent channel feishu register assistant --bot-name "订单助手" --availability all --capture-mode trigger_only
  makecli agent channel feishu register assistant --availability partial --department-ids 0 --include-subdepartments --capture-mode continuous
  makecli agent channel feishu register assistant --mode upgrade_scopes --target-app-id cli_xxx
  makecli agent channel feishu register assistant --no-wait --no-open-browser
  makecli agent channel feishu register assistant --session-id <sessionId>`,
		Args: cobra.ExactArgs(1),
	}
	f := cmd.Flags()
	f.StringVar(&mode, "mode", api.FeishuRegistrationModeCreate, "create|upgrade_scopes")
	f.StringVar(&botName, "bot-name", "", "Feishu bot display name (optional)")
	f.StringVar(&botDesc, "bot-desc", "", "Feishu bot description (optional)")
	f.StringVar(&availability, "availability", "all", "all|partial")
	f.StringSliceVar(&memberIDs, "member-ids", nil, "allowed member IDs for partial availability (comma-separated or repeatable)")
	f.StringSliceVar(&departmentIDs, "department-ids", nil, "allowed department IDs for partial availability (comma-separated or repeatable)")
	f.BoolVar(&includeSub, "include-subdepartments", false, "include subdepartments in partial availability")
	f.StringVar(&captureMode, "capture-mode", "trigger_only", "group message capture mode: trigger_only|continuous")
	f.StringVar(&invocationMode, "invocation-mode", "message_requester", "invocation identity: message_requester|fixed_agent_member")
	f.StringVar(&replacingAppID, "replacing-app-id", "", "existing Feishu appId being replaced (optional)")
	f.StringVar(&targetAppID, "target-app-id", "", "target Feishu appId for upgrade_scopes (optional)")
	f.StringVar(&sessionID, "session-id", "", "resume polling an existing registration sessionId")
	f.BoolVar(&withAgentToken, "with-agent-token", false, "collect optional agentToken via local 127.0.0.1 secure input page (fixed_agent_member only)")
	f.DurationVar(&timeout, "timeout", defaultFeishuRegisterTimeout, "authorization wait timeout")
	f.BoolVar(&noOpenBrowser, "no-open-browser", false, "print the Feishu authorization link without opening a browser")
	f.BoolVar(&noWait, "no-wait", false, "return immediately after creating the QR session without polling")

	var preparedScope *api.ChannelAvailabilityScope
	var receiveAll bool

	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if err := validResourceKey(args[0]); err != nil {
			return err
		}
		if timeout <= 0 {
			return fmt.Errorf("--timeout must be positive")
		}
		if sessionID != "" {
			if noWait {
				return fmt.Errorf("--session-id cannot be combined with --no-wait")
			}
			return nil
		}
		if mode != api.FeishuRegistrationModeCreate && mode != api.FeishuRegistrationModeUpgradeScopes {
			return fmt.Errorf("--mode must be create or upgrade_scopes")
		}
		if err := validateInvocationMode(invocationMode); err != nil {
			return err
		}
		if withAgentToken && invocationMode != "fixed_agent_member" {
			return fmt.Errorf("--with-agent-token requires --invocation-mode fixed_agent_member")
		}
		var err error
		receiveAll, err = validateCaptureMode(captureMode)
		if err != nil {
			return err
		}
		preparedScope, err = buildAvailabilityScope(availability, memberIDs, departmentIDs, includeSub)
		if err != nil {
			return err
		}
		if botName != "" {
			if err := rejectSecretText("--bot-name", botName); err != nil {
				return err
			}
		}
		if botDesc != "" {
			if err := rejectSecretText("--bot-desc", botDesc); err != nil {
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
		if sessionID == "" {
			startReq := api.FeishuRegistrationStartRequest{
				AppKey:                  s.app,
				AgentKey:                agentKey,
				Mode:                    mode,
				BotName:                 strings.TrimSpace(botName),
				BotDesc:                 strings.TrimSpace(botDesc),
				InvocationMode:          invocationMode,
				AvailabilityScope:       preparedScope,
				ReceiveAllGroupMessages: &receiveAll,
				ReplacingAppID:          strings.TrimSpace(replacingAppID),
				TargetAppID:             strings.TrimSpace(targetAppID),
			}
			var started *api.FeishuRegistrationStartResponse
			if withAgentToken {
				started, err = startFeishuRegistrationWithSecureToken(ctx, client, ep, startReq, timeout, noOpenBrowser)
				if err != nil {
					return err
				}
			} else {
				started, err = client.StartFeishuRegistration(ctx, startReq)
				if err != nil {
					return err
				}
			}
			sessionID = started.SessionID
			if started.PollInterval > 0 {
				pollInterval = time.Duration(started.PollInterval) * time.Second
			}
			if noWait {
				if s.json() {
					return writeJSON(started)
				}
				return renderFeishuStart(started)
			}
			fmt.Fprintf(os.Stderr, "\n请在飞书/浏览器中打开以下链接并扫码确认授权（会话 %s，有效期 %ds）：\n\n  %s\n", started.SessionID, started.ExpiresIn, started.VerificationURL)
			if started.UserCode != "" {
				fmt.Fprintf(os.Stderr, "  确认码: %s\n", started.UserCode)
			}
			fmt.Fprintln(os.Stderr)
			if !noOpenBrowser {
				if openErr := openBrowserFunc(started.VerificationURL); openErr != nil {
					fmt.Fprintf(os.Stderr, "无法自动打开浏览器（%v），请手动打开上方链接。\n", openErr)
				}
			}
			fmt.Fprintln(os.Stderr, "等待飞书扫码授权与自动配置完成...")
		}

		for {
			res, err := client.PollFeishuRegistration(ctx, api.FeishuRegistrationPollRequest{
				AppKey:    s.app,
				AgentKey:  agentKey,
				SessionID: sessionID,
			})
			if err != nil {
				return err
			}
			switch res.Status {
			case api.FeishuRegistrationStatusWaiting:
				wait := pollInterval
				if res.PollInterval > 0 {
					wait = time.Duration(res.PollInterval) * time.Second
				}
				if err := feishuSleepFunc(ctx, wait); err != nil {
					return fmt.Errorf("feishu registration cancelled or timed out (sessionId=%s): %w", sessionID, err)
				}
			case api.FeishuRegistrationStatusCompleted:
				if s.json() {
					return writeJSON(res)
				}
				return renderFeishuPollResult(res, agentKey, s.app)
			case api.FeishuRegistrationStatusExpired:
				return fmt.Errorf("feishu registration session expired (%s): %s", sessionID, firstNonEmpty(res.Message, "please re-run register"))
			case api.FeishuRegistrationStatusDenied:
				return fmt.Errorf("feishu registration denied by user: %s", firstNonEmpty(res.Message, "authorization rejected"))
			case api.FeishuRegistrationStatusTenantMismatch:
				return fmt.Errorf("feishu tenant mismatch (expected=%s actual=%s): %s", res.ExpectedOrgName, res.ActualOrgName, firstNonEmpty(res.Message, "scan with the matching Feishu organization"))
			default:
				return fmt.Errorf("unexpected feishu registration status %q: %s", res.Status, res.Message)
			}
		}
	}
	return cmd
}

func startFeishuRegistrationWithSecureToken(ctx context.Context, client *api.Client, ep clientEndpoint, req api.FeishuRegistrationStartRequest, timeout time.Duration, noOpenBrowser bool) (*api.FeishuRegistrationStartResponse, error) {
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
			{Name: "agentToken", Label: "Agent Token", Placeholder: "粘贴固定身份 Agent Token", Secret: true, Required: true, MaxBytes: maxFeishuSecretBytes},
		},
		SubmitLabel: "提交并生成飞书扫码会话",
		Timeout:     timeout,
	}
	_, err := runSecureInputFunc(ctx, spec, secureReadyPrinter(noOpenBrowser), func(submitCtx context.Context, values map[string]string) (secureinput.SubmitResult, error) {
		submitReq := req
		submitReq.AgentToken = values["agentToken"]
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
		b, err := uniqueBinding(a, "channel_feishu")
		if err != nil {
			return fmt.Errorf("no channel_feishu binding found; run `makecli agent channel feishu register %s` first", args[0])
		}
		cfg := map[string]any{}
		if b.Config != nil {
			if cleaned, ok := cleanConfig(b.Config, "", b).(map[string]any); ok {
				cfg = cleaned
			}
		}
		if preparedScope != nil {
			cfg["availabilityScope"] = availabilityScopeMap(preparedScope)
		}
		if cmd.Flags().Changed("capture-mode") {
			policy := map[string]any{}
			if existing, ok := cfg["collectionPolicy"].(map[string]any); ok {
				for k, v := range existing {
					policy[k] = v
				}
			}
			policy["captureMode"] = captureMode
			cfg["collectionPolicy"] = policy
		}
		if cmd.Flags().Changed("invocation-mode") {
			cfg["invocationMode"] = invocationMode
		}
		if err := checkConfig(cfg); err != nil {
			return err
		}

		patch := api.BindingPatch{
			BindingMutation: api.BindingMutation{
				BindingTarget:           api.BindingTarget{AppKey: s.app, AgentKey: args[0], BindingID: b.ID},
				ExpectedConfigVersionID: mutation.ExpectedConfigVersionID,
				RequestID:               agentRequestID(mutation.RequestID),
				DryRun:                  mutation.DryRun,
			},
			Config: &cfg,
		}
		if cmd.Flags().Changed("enabled") {
			patch.Enabled = &enabled
		}
		if err := guardRevision(&patch.BindingMutation, a); err != nil {
			return err
		}
		updated, err := c.PatchBinding(patch)
		if err != nil {
			return err
		}
		rows := projectChannels(updated.Plugins, "feishu")
		if s.json() {
			return writeJSON(rows)
		}
		return renderChannels(rows)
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
	f.StringVar(&bindingID, "binding", "", "existing channel_feishu binding ID (optional)")
	f.StringVar(&appID, "app-id", "", "self-built Feishu App ID (for initial manual binding when unbound)")
	f.StringSliceVar(&fields, "fields", nil, "credential fields to display: appSecret,encryptKey,verificationToken,agentToken")
	f.BoolVar(&syncToFeishu, "sync-to-feishu", true, "sync updated credentials/config to Feishu Open Platform")
	f.StringVar(&availability, "availability", "all", "initial manual bind availability: all|partial")
	f.StringSliceVar(&memberIDs, "member-ids", nil, "initial manual bind allowed member IDs")
	f.StringSliceVar(&departmentIDs, "department-ids", nil, "initial manual bind allowed department IDs")
	f.BoolVar(&includeSub, "include-subdepartments", false, "initial manual bind include subdepartments")
	f.StringVar(&captureMode, "capture-mode", "trigger_only", "initial manual bind capture mode: trigger_only|continuous")
	f.StringVar(&invocationMode, "invocation-mode", "message_requester", "initial manual bind invocation mode: message_requester|fixed_agent_member")
	f.BoolVar(&enabled, "enabled", true, "initial manual bind enabled state")
	f.DurationVar(&timeout, "timeout", secureinput.DefaultTimeout, "secure input page timeout")
	f.BoolVar(&noOpenBrowser, "no-open-browser", false, "print the local 127.0.0.1 URL without opening a browser")

	var preparedScope *api.ChannelAvailabilityScope

	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, args []string) error {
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
		if appID != "" {
			if err := rejectSecretConfigValue("--app-id", appID); err != nil {
				return err
			}
			if err := validateInvocationMode(invocationMode); err != nil {
				return err
			}
			if _, err := validateCaptureMode(captureMode); err != nil {
				return err
			}
			var err error
			preparedScope, err = buildAvailabilityScope(availability, memberIDs, departmentIDs, includeSub)
			if err != nil {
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
		agent, err := client.GetAgent(agentKey, s.app)
		if err != nil {
			return err
		}
		existing, bindErr := uniqueBinding(agent, "channel_feishu")
		manualBind := false
		if bindErr != nil {
			if appID == "" {
				return fmt.Errorf("no channel_feishu binding found; use `feishu register %s` for QR setup or pass `--app-id <cli_xxx>` for manual binding", agentKey)
			}
			manualBind = true
		}

		formFields := buildFeishuCredentialFields(fields, manualBind, invocationMode, existing)

		interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		ctx, cancel := context.WithTimeout(interrupted, timeout)
		defer cancel()

		title := "更新飞书应用凭据"
		subtitle := "仅填写需要轮换或补录的密钥字段，留空项保持原值不变；密值不经过 AI 对话。"
		if manualBind {
			title = "首次绑定自建飞书应用凭据"
			subtitle = "填写自建飞书应用密钥并完成渠道绑定；密值经本机直达服务端，不进入对话历史。"
		}

		ctxItems := []secureinput.ContextItem{
			{Label: "后端环境", Value: ep.context, Mono: true},
			{Label: "服务端", Value: ep.server, Mono: true},
			{Label: "物理应用", Value: s.app, Mono: true},
			{Label: "Agent Key", Value: agentKey, Mono: true},
		}
		if manualBind {
			ctxItems = append(ctxItems,
				secureinput.ContextItem{Label: "飞书 App ID", Value: appID, Mono: true},
				secureinput.ContextItem{Label: "可用范围", Value: availability, Mono: true},
				secureinput.ContextItem{Label: "群消息捕获", Value: captureMode, Mono: true},
			)
		} else {
			existingAppID, _ := existing.Config["appId"].(string)
			if existingAppID != "" {
				ctxItems = append(ctxItems, secureinput.ContextItem{Label: "飞书 App ID", Value: existingAppID, Mono: true})
			}
			ctxItems = append(ctxItems, secureinput.ContextItem{Label: "同步飞书后台", Value: fmt.Sprint(syncToFeishu), Mono: true})
		}

		spec := secureinput.SessionSpec{
			Title:       title,
			Subtitle:    subtitle,
			Environment: ep.context,
			ProdWarning: isProdTarget(ep.context, s.app),
			Context:     ctxItems,
			Fields:      formFields,
			SubmitLabel: "安全提交凭据",
			Timeout:     timeout,
			RequireAny:  !manualBind,
		}

		if manualBind {
			var savedAgent *api.Agent
			_, err = runSecureInputFunc(ctx, spec, secureReadyPrinter(noOpenBrowser), func(_ context.Context, values map[string]string) (secureinput.SubmitResult, error) {
				cfg := map[string]any{
					"appId":             strings.TrimSpace(appID),
					"invocationMode":    invocationMode,
					"availabilityScope": availabilityScopeMap(preparedScope),
					"collectionPolicy":  map[string]any{"captureMode": captureMode},
				}
				for _, k := range []string{"appSecret", "encryptKey", "verificationToken", "agentToken"} {
					if v := strings.TrimSpace(values[k]); v != "" {
						cfg[k] = v
					}
				}
				patch := api.BindingPatch{
					BindingMutation: api.BindingMutation{
						BindingTarget:           api.BindingTarget{AppKey: s.app, AgentKey: agentKey, PluginKey: "channel_feishu"},
						ExpectedConfigVersionID: agent.ConfigVersion.ID,
						RequestID:               agentRequestID(""),
					},
					Enabled: &enabled,
					Config:  &cfg,
				}
				updated, callErr := client.PatchBinding(patch)
				if callErr != nil {
					return secureinput.SubmitResult{}, callErr
				}
				savedAgent = updated
				return secureinput.SubmitResult{
					Title: "飞书渠道绑定已保存",
					Summary: []secureinput.ContextItem{
						{Label: "Agent Key", Value: updated.Key, Mono: true},
						{Label: "飞书 App ID", Value: appID, Mono: true},
						{Label: "配置版本", Value: updated.ConfigVersion.ID, Mono: true},
					},
				}, nil
			})
			if err != nil {
				return err
			}
			rows := projectChannels(savedAgent.Plugins, "feishu")
			if s.json() {
				return writeJSON(rows)
			}
			return renderChannels(rows)
		}

		var updRes *api.FeishuCredentialsUpdateResponse
		_, err = runSecureInputFunc(ctx, spec, secureReadyPrinter(noOpenBrowser), func(submitCtx context.Context, values map[string]string) (secureinput.SubmitResult, error) {
			req := api.FeishuCredentialsUpdateRequest{
				AppKey:            s.app,
				AgentKey:          agentKey,
				BindingID:         firstNonEmpty(strings.TrimSpace(bindingID), existing.ID),
				AppSecret:         strings.TrimSpace(values["appSecret"]),
				EncryptKey:        strings.TrimSpace(values["encryptKey"]),
				VerificationToken: strings.TrimSpace(values["verificationToken"]),
				AgentToken:        strings.TrimSpace(values["agentToken"]),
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
			return err
		}
		if s.json() {
			return writeJSON(updRes)
		}
		return renderFeishuCredentialResult(updRes)
	}
	return cmd
}

func buildFeishuCredentialFields(selected []string, manualBind bool, invocationMode string, existing *api.AgentPlugin) []secureinput.FieldSpec {
	if len(selected) == 0 {
		selected = []string{"appSecret", "encryptKey", "verificationToken"}
		effMode := invocationMode
		if !manualBind && existing != nil {
			if m, ok := existing.Config["invocationMode"].(string); ok && m != "" {
				effMode = m
			}
		}
		if effMode == "fixed_agent_member" {
			selected = append(selected, "agentToken")
		}
	}
	meta := map[string]struct{ label, help string }{
		"appSecret":         {"App Secret", "飞书开放平台应用凭证 App Secret"},
		"encryptKey":        {"Encrypt Key", "飞书事件订阅加密密钥（可选）"},
		"verificationToken": {"Verification Token", "飞书事件校验令牌（可选）"},
		"agentToken":        {"Agent Token", "fixed_agent_member 模式专用 Agent Token"},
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
		out = append(out, secureinput.FieldSpec{
			Name:        name,
			Label:       info.label,
			Placeholder: "粘贴 " + info.label,
			HelpText:    info.help,
			Secret:      true,
			Required:    manualBind && name == "appSecret",
			MaxBytes:    maxFeishuSecretBytes,
		})
	}
	return out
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

func renderFeishuStart(r *api.FeishuRegistrationStartResponse) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Session ID", r.SessionID},
		{"Verification URL", r.VerificationURL},
		{"User Code", firstNonEmpty(r.UserCode, "-")},
		{"Expires In (s)", fmt.Sprint(r.ExpiresIn)},
		{"Poll Interval (s)", fmt.Sprint(r.PollInterval)},
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}

func renderFeishuPollResult(r *api.FeishuRegistrationPollResponse, agentKey, appKey string) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Status", r.Status},
		{"Feishu App ID", firstNonEmpty(r.AppID, "-")},
		{"Publish State", firstNonEmpty(r.FeishuPublishState, "-")},
		{"Unaudit Version", firstNonEmpty(r.UnauditVersionID, "-")},
		{"Message", firstNonEmpty(r.Message, "-")},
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
		fmt.Printf("\nNext step: run `makecli agent channel feishu sync %s --app %s` after approval/config readiness.\n", agentKey, appKey)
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
		{"Publish State", firstNonEmpty(r.FeishuPublishState, "-")},
		{"Unaudit Version", firstNonEmpty(r.UnauditVersionID, "-")},
		{"Can Auto Sync", canAuto},
		{"Message", firstNonEmpty(r.Message, "-")},
	}
	if r.BindingStatus != nil {
		rows = append(rows, []string{"Binding State", firstNonEmpty(r.BindingStatus.State, "-")})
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
		if err := table.Append([]string{st.Key, st.Label, st.Status, firstNonEmpty(st.Detail, "-")}); err != nil {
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
		{"Publish State", firstNonEmpty(r.FeishuPublishState, "-")},
		{"Unaudit Version", firstNonEmpty(r.UnauditVersionID, "-")},
		{"Sync Warning", firstNonEmpty(r.SyncWarning, "-")},
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}
