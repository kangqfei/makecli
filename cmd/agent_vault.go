/**
 * [INPUT]: 依赖 internal/api 保险箱协议、internal/secureinput 本机 127.0.0.1 安全输入页、cmd/delete_confirm、cmd/agent_target 与 cmd/client
 * [OUTPUT]: 包内提供 newAgentVaultCmd（list / get / create / replace / delete / my-auth[list|revoke]），完整覆盖 Agent 保险箱元数据管理与无明文进对话的凭据创建/轮换
 * [POS]: cmd/agent vault 子命令组；物理 appId/appKey/appRole 通过 Meta GetApp 精确解析（Beta 使用真实 Beta appID）；默认通过本机 127.0.0.1 一次性安全输入页录入密值，另提供 --input stdin 供脚本管道使用，严禁提供明文命令行 flag 或明文回看（Reveal）命令
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"github.com/olekukonko/tablewriter"
	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
	"github.com/spf13/cobra"
)

const (
	vaultMaxReferenceChars = 128
	vaultMaxTargetChars    = 512
	vaultMaxSecretBytes    = 8192
	vaultMaxUsernameBytes  = 1024
	vaultMaxPageSize       = 100
)

var vaultConnectionIDPattern = regexp.MustCompile(`^vc2_[a-f0-9]{32}$`)

var confirmVaultDeleteFunc = confirmDeletionByTypingKey

var isInteractiveTerminalFunc = func(f *os.File) bool {
	return isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd())
}

func newAgentVaultCmd() *cobra.Command {
	group := &cobra.Command{
		Use:   "vault",
		Short: "Manage Agent Vault credentials (metadata, one-shot local secure input, rotation, and deletion)",
		Long: `Manage Agent Vault connections (shared or personal) for a Make app environment, or manage your own personal authorizations.
Secret values are never accepted as CLI flags and are never read back in plaintext.
By default, create and replace launch a one-shot local 127.0.0.1 secure input page so secrets go directly to Make without entering AI chat.`,
	}
	group.AddCommand(
		newAgentVaultListCmd(),
		newAgentVaultGetCmd(),
		newAgentVaultCreateCmd(),
		newAgentVaultReplaceCmd(),
		newAgentVaultDeleteCmd(),
		newAgentVaultMyAuthCmd(),
	)
	return group
}

// ---------------------------------- 作用域与校验 ----------------------------------

func resolveVaultScope(c *api.Client, resolvedAppKey string) (api.VaultScope, error) {
	meta, err := c.GetApp(resolvedAppKey)
	if err != nil {
		return api.VaultScope{}, err
	}
	if meta.Key != resolvedAppKey {
		return api.VaultScope{}, fmt.Errorf("meta returned a different app")
	}
	appID, _ := meta.Meta["appID"].(string)
	appID = strings.TrimSpace(appID)
	if appID == "" {
		return api.VaultScope{}, fmt.Errorf("app %q metadata missing appID required for Vault", resolvedAppKey)
	}
	if raw, ok := meta.Meta["appRole"]; ok && raw != api.RoleBeta && raw != api.RoleProd {
		return api.VaultScope{}, fmt.Errorf("app %q has unsupported appRole %q", resolvedAppKey, raw)
	}
	role := meta.Role()
	if role != api.RoleBeta && role != api.RoleProd {
		return api.VaultScope{}, fmt.Errorf("app %q has unsupported appRole %q", resolvedAppKey, role)
	}
	if (role == api.RoleBeta) != strings.HasSuffix(resolvedAppKey, "_beta_") {
		return api.VaultScope{}, fmt.Errorf("app %q does not match physical role %q", resolvedAppKey, role)
	}
	return api.VaultScope{AppID: appID, AppKey: resolvedAppKey, AppRole: role}, nil
}

func checkVaultReplaceable(meta *api.VaultCredentialMetadata) error {
	if meta == nil {
		return fmt.Errorf("vault credential metadata is required")
	}
	lifecycle := strings.TrimSpace(meta.Lifecycle)
	if lifecycle == api.VaultLifecycleConnectorBound || strings.EqualFold(strings.TrimSpace(meta.ProviderID), "mcp_oauth") {
		return fmt.Errorf("credential %s is managed by a connector (lifecycle=%s, provider=%s); ordinary vault replace would overwrite structured authorization state — re-authorize through the corresponding connector instead",
			meta.ConnectionID, firstNonEmpty(lifecycle, api.VaultLifecycleConnectorBound), firstNonEmpty(meta.ProviderID, "-"))
	}
	if strings.HasPrefix(strings.TrimSpace(meta.TargetKey), "slot:") {
		return fmt.Errorf("credential %s is a workload-managed record (targetKey=%s); ordinary vault replace would detach the workload binding — rotate it via the owning workload instead",
			meta.ConnectionID, meta.TargetKey)
	}
	if lifecycle != "" && lifecycle != api.VaultLifecycleManual {
		return fmt.Errorf("credential %s has non-manual lifecycle %q and cannot be rotated with ordinary vault replace", meta.ConnectionID, lifecycle)
	}
	return nil
}

func runLocalSecureInput(spec secureinput.SessionSpec, noOpenBrowser bool, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
	interrupted, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runSecureInputFunc(interrupted, spec, secureReadyPrinter(noOpenBrowser), onSubmit)
}

func validateVaultCategory(category string) error {
	if category != api.VaultCategoryShared && category != api.VaultCategoryPersonal {
		return fmt.Errorf("--category must be shared or personal")
	}
	return nil
}

func validateVaultScopeType(category, scopeType string) error {
	if scopeType == "" {
		return nil
	}
	switch scopeType {
	case api.VaultScopeTypeAppShared, api.VaultScopeTypeTenantShared:
		if category != api.VaultCategoryShared {
			return fmt.Errorf("--scope-type %s requires --category shared", scopeType)
		}
	case api.VaultScopeTypeUserPersonal:
		if category != api.VaultCategoryPersonal {
			return fmt.Errorf("--scope-type %s requires --category personal", scopeType)
		}
	default:
		return fmt.Errorf("--scope-type must be APP_SHARED, TENANT_SHARED, or USER_PERSONAL")
	}
	return nil
}

func validateVaultKind(kind string) error {
	if kind != api.VaultKindSecret && kind != api.VaultKindAccountPassword {
		return fmt.Errorf("--kind must be secret or account_password")
	}
	return nil
}

func validateVaultConnectionID(id string) error {
	if !vaultConnectionIDPattern.MatchString(id) {
		return fmt.Errorf("invalid connectionId %q (expected vc2_<32 hex chars>)", id)
	}
	return nil
}

func validateVaultMetadataText(flagName, value string, maxRunes int) error {
	if value == "" || !utf8.ValidString(value) || utf8.RuneCountInString(value) > maxRunes ||
		strings.TrimSpace(value) != value || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return fmt.Errorf("%s must be 1–%d non-control characters without leading/trailing whitespace", flagName, maxRunes)
	}
	if err := rejectSecretText(flagName, value); err != nil {
		return err
	}
	return nil
}

func vaultRecoveryCommand(appKey, category, connID, epContext string) string {
	cat := strings.TrimSpace(category)
	if cat == "" {
		cat = api.VaultCategoryShared
	}
	suffix := recoveryGlobalFlags(epContext)
	if strings.TrimSpace(connID) != "" {
		return fmt.Sprintf("makecli agent vault get %s --app %s --category %s%s", shellQuoteArg(connID), shellQuoteArg(appKey), shellQuoteArg(cat), suffix)
	}
	return fmt.Sprintf("makecli agent vault list --app %s --category %s --all%s", shellQuoteArg(appKey), shellQuoteArg(cat), suffix)
}

func wrapVaultWriteOutcomeError(stage, appKey, category, connID, epContext string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, secureinput.ErrSubmitOutcomeUnknown) || secureinput.IsAmbiguousSubmitError(err) {
		wrapped := err
		if !errors.Is(wrapped, secureinput.ErrSubmitOutcomeUnknown) {
			wrapped = fmt.Errorf("%w: %w", secureinput.ErrSubmitOutcomeUnknown, err)
		}
		cmdHint := vaultRecoveryCommand(appKey, category, connID, epContext)
		return &commandErrorContext{
			Stage:        stage,
			ResourceKey:  appKey,
			RecoveryHint: fmt.Sprintf("远端保险箱写入结果未知，请勿盲目重试；先运行 %#q 核对当前凭据与版本后再决定是否重试。", cmdHint),
			Err:          wrapped,
		}
	}
	return err
}

func rejectInteractiveStdin(r io.Reader) error {
	if f, ok := r.(*os.File); ok && isInteractiveTerminalFunc(f) {
		return fmt.Errorf("refusing to read secret from an interactive terminal with echo enabled; pipe or redirect stdin (e.g. `cat secret.txt | makecli agent vault ... --input stdin`) or omit `--input stdin` to use the local 127.0.0.1 secure input page")
	}
	return nil
}

func readBoundedSecretStdin(r io.Reader, maxBytes int) (string, error) {
	if err := rejectInteractiveStdin(r); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(r, int64(maxBytes)+3))
	if err != nil {
		return "", fmt.Errorf("read secret from stdin: %w", err)
	}
	val := strings.TrimSuffix(string(raw), "\n")
	if len(val) != len(raw) {
		val = strings.TrimSuffix(val, "\r")
	}
	if val == "" || !utf8.ValidString(val) || strings.ContainsRune(val, 0) {
		return "", fmt.Errorf("secret value from stdin must be nonempty valid UTF-8 without NUL bytes")
	}
	if len(val) > maxBytes {
		return "", fmt.Errorf("secret value exceeds maximum %d UTF-8 bytes", maxBytes)
	}
	return val, nil
}

// ---------------------------------- list ----------------------------------

func newAgentVaultListCmd() *cobra.Command {
	var s agentScope
	var category, scopeType, providerID, after string
	var limit int
	var all bool

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List Vault credential metadata for an app environment",
		Args:    cobra.NoArgs,
	}
	f := cmd.Flags()
	f.StringVar(&category, "category", api.VaultCategoryShared, "shared|personal")
	f.StringVar(&scopeType, "scope-type", "", "filter by APP_SHARED|TENANT_SHARED|USER_PERSONAL")
	f.StringVar(&providerID, "provider", "", "filter by providerId")
	f.IntVar(&limit, "limit", vaultMaxPageSize, "page size (1–100)")
	f.StringVar(&after, "after", "", "cursor connectionId from previous page")
	f.BoolVar(&all, "all", false, "fetch all pages automatically")

	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, _ []string) error {
		if err := validateVaultCategory(category); err != nil {
			return err
		}
		if err := validateVaultScopeType(category, scopeType); err != nil {
			return err
		}
		if limit < 1 || limit > vaultMaxPageSize {
			return fmt.Errorf("--limit must be between 1 and %d", vaultMaxPageSize)
		}
		if after != "" {
			if err := validateVaultConnectionID(after); err != nil {
				return err
			}
		}
		return nil
	})

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		scope, err := resolveVaultScope(c, s.app)
		if err != nil {
			return err
		}
		ctx := context.Background()
		curAfter := after
		var items []api.VaultCredentialMetadata
		var nextAfter string
		for {
			pageLimit := limit
			res, err := c.ListVaultCredentials(ctx, api.VaultListRequest{
				VaultScope: scope,
				Category:   category,
				ScopeType:  scopeType,
				ProviderID: strings.ToLower(strings.TrimSpace(providerID)),
				Limit:      &pageLimit,
				After:      curAfter,
			})
			if err != nil {
				return err
			}
			items = append(items, res.Items...)
			nextAfter = res.NextAfter
			if !all || nextAfter == "" {
				break
			}
			if nextAfter == curAfter {
				return fmt.Errorf("vault list pagination cursor did not advance (%s)", nextAfter)
			}
			curAfter = nextAfter
		}
		if items == nil {
			items = []api.VaultCredentialMetadata{}
		}
		if s.json() {
			return writeJSON(&api.VaultListResult{Items: items, NextAfter: nextAfter})
		}
		return renderVaultList(items, nextAfter)
	}
	return cmd
}

// ---------------------------------- get ----------------------------------

func newAgentVaultGetCmd() *cobra.Command {
	var s agentScope
	var category string

	cmd := &cobra.Command{
		Use:   "get <connectionId>",
		Short: "Inspect metadata of a Vault credential (never displays secret values)",
		Args:  cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&category, "category", api.VaultCategoryShared, "shared|personal")
	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, args []string) error {
		if err := validateVaultCategory(category); err != nil {
			return err
		}
		return validateVaultConnectionID(args[0])
	})
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		scope, err := resolveVaultScope(c, s.app)
		if err != nil {
			return err
		}
		meta, err := c.GetVaultCredential(context.Background(), scope, category, args[0])
		if err != nil {
			return err
		}
		if s.json() {
			return writeJSON(meta)
		}
		return renderVaultDetail(meta)
	}
	return cmd
}

// ---------------------------------- create ----------------------------------

func newAgentVaultCreateCmd() *cobra.Command {
	var s agentScope
	var category, scopeType, kind, refName, target, providerID, targetKey, inputMode, stdinUsername string
	var timeout time.Duration
	var noOpenBrowser bool

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a Vault credential via a local 127.0.0.1 one-shot secure input page",
		Example: `  makecli agent vault create --name "GitLab Prod" --target "https://git.qtech.cn" --kind secret
  makecli agent vault create --name "DB Account" --target "https://db.internal" --kind account_password --category shared
  printf '%s' "$MY_TOKEN" | makecli agent vault create --name "GitLab" --target "https://git.qtech.cn" --input stdin`,
		Args: cobra.NoArgs,
	}
	f := cmd.Flags()
	f.StringVar(&category, "category", api.VaultCategoryShared, "shared|personal")
	f.StringVar(&scopeType, "scope-type", "", "APP_SHARED|TENANT_SHARED|USER_PERSONAL (optional)")
	f.StringVar(&kind, "kind", api.VaultKindSecret, "secret|account_password")
	f.StringVar(&refName, "name", "", "human-readable reference name (1–128 chars, required)")
	f.StringVar(&target, "target", "", "target HTTPS origin or service identifier (1–512 chars, required)")
	f.StringVar(&providerID, "provider", "", "providerId (optional)")
	f.StringVar(&targetKey, "target-key", "", "targetKey (optional)")
	f.StringVar(&inputMode, "input", "web", "secret collection channel: web|stdin")
	f.StringVar(&stdinUsername, "username", "", "account username when using --input stdin with --kind account_password")
	f.DurationVar(&timeout, "timeout", secureinput.DefaultTimeout, "secure input page timeout")
	f.BoolVar(&noOpenBrowser, "no-open-browser", false, "print the 127.0.0.1 URL without opening a browser")
	_ = cmd.MarkFlagRequired("name")
	_ = cmd.MarkFlagRequired("target")

	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, _ []string) error {
		if err := validateVaultCategory(category); err != nil {
			return err
		}
		if err := validateVaultScopeType(category, scopeType); err != nil {
			return err
		}
		if err := validateVaultKind(kind); err != nil {
			return err
		}
		if err := validateVaultMetadataText("--name", refName, vaultMaxReferenceChars); err != nil {
			return err
		}
		if err := validateVaultMetadataText("--target", target, vaultMaxTargetChars); err != nil {
			return err
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(targetKey)), "slot:") {
			return fmt.Errorf("--target-key must not start with reserved prefix \"slot:\"")
		}
		if inputMode != "web" && inputMode != "stdin" {
			return fmt.Errorf("--input must be web or stdin")
		}
		if inputMode == "stdin" && kind == api.VaultKindAccountPassword && strings.TrimSpace(stdinUsername) == "" {
			return fmt.Errorf("--kind account_password with --input stdin requires --username (password is read from stdin)")
		}
		if stdinUsername != "" && inputMode != "stdin" {
			return fmt.Errorf("--username is only used with --input stdin; web mode collects username on the secure page")
		}
		if stdinUsername != "" && kind != api.VaultKindAccountPassword {
			return fmt.Errorf("--username is only valid with --kind account_password")
		}
		if timeout <= 0 {
			return fmt.Errorf("--timeout must be positive")
		}
		if inputMode == "stdin" {
			if err := rejectInteractiveStdin(cmd.InOrStdin()); err != nil {
				return err
			}
		}
		return nil
	})

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		c, ep, err := profileClient()
		if err != nil {
			return err
		}
		scope, err := resolveVaultScope(c, s.app)
		if err != nil {
			return err
		}
		normProvider := strings.ToLower(strings.TrimSpace(providerID))
		baseReq := api.VaultCreateRequest{
			VaultScope:    scope,
			Category:      category,
			ScopeType:     scopeType,
			ProviderID:    normProvider,
			TargetKey:     strings.TrimSpace(targetKey),
			ReferenceName: refName,
			Target:        target,
			Kind:          kind,
		}

		if inputMode == "stdin" {
			cred, err := collectVaultCredStdin(cmd.InOrStdin(), kind, stdinUsername)
			if err != nil {
				return err
			}
			baseReq.Credential = cred
			created, err := c.CreateVaultCredential(context.Background(), baseReq)
			if err != nil {
				return wrapVaultWriteOutcomeError("Vault.CreateCredential", s.app, category, "", ep.context, err)
			}
			if s.json() {
				return writeJSON(created)
			}
			return renderVaultDetail(created)
		}

		ctxItems := []secureinput.ContextItem{
			{Label: "引用名", Value: refName},
			{Label: "使用目标", Value: target, Mono: true},
			{Label: "分类 / 类型", Value: fmt.Sprintf("%s · %s", vaultCategoryLabel(category), vaultKindLabel(kind))},
			{Label: "凭据作用域", Value: vaultCreateScopeDisplay(scopeType, category, scope)},
			{Label: "定位应用", Value: fmt.Sprintf("%s (%s · #%s)", scope.AppKey, scope.AppRole, scope.AppID), Mono: true},
		}
		if normProvider != "" {
			ctxItems = append(ctxItems, secureinput.ContextItem{Label: "Provider ID", Value: normProvider, Mono: true})
		}
		if notice := vaultCrossAppImpactNote(scopeType, category); notice != "" {
			ctxItems = append(ctxItems, secureinput.ContextItem{Label: "影响范围", Value: notice})
		}
		ctxItems = append(ctxItems, secureinput.ContextItem{Label: "服务端", Value: ep.server, Mono: true})

		var created *api.VaultCredentialMetadata
		spec := secureinput.SessionSpec{
			Title:       "新增保险箱凭据",
			Subtitle:    "在当前设备安全填写凭据内容，提交后直接加密写入 Make 保险箱。",
			Environment: ep.context,
			ProdWarning: ep.context == "production" || scope.AppRole == api.RoleProd,
			Context:     ctxItems,
			Fields:      vaultSecureFields(kind),
			SubmitLabel: "保存至保险箱",
			Timeout:     timeout,
		}
		_, err = runLocalSecureInput(spec, noOpenBrowser, func(submitCtx context.Context, values map[string]string) (secureinput.SubmitResult, error) {
			req := baseReq
			req.Credential = vaultCredFromValues(kind, values)
			meta, callErr := c.CreateVaultCredential(submitCtx, req)
			if callErr != nil {
				return secureinput.SubmitResult{}, callErr
			}
			created = meta
			return secureinput.SubmitResult{
				Title: "保险箱凭据已安全创建",
				Summary: []secureinput.ContextItem{
					{Label: "Connection ID", Value: meta.ConnectionID, Mono: true},
					{Label: "引用名称", Value: meta.ReferenceName},
					{Label: "实际作用域", Value: firstNonEmpty(meta.ScopeType, "-"), Mono: true},
					{Label: "Provider ID", Value: firstNonEmpty(meta.ProviderID, "-"), Mono: true},
					{Label: "目标地址", Value: meta.Target, Mono: true},
					{Label: "版本", Value: fmt.Sprint(meta.Version), Mono: true},
				},
			}, nil
		})
		if err != nil {
			return wrapVaultWriteOutcomeError("Vault.CreateCredential", s.app, category, "", ep.context, err)
		}
		if s.json() {
			return writeJSON(created)
		}
		return renderVaultDetail(created)
	}
	return cmd
}

// ---------------------------------- replace ----------------------------------

func newAgentVaultReplaceCmd() *cobra.Command {
	var s agentScope
	var category, inputMode, stdinUsername string
	var version int64
	var timeout time.Duration
	var noOpenBrowser bool

	cmd := &cobra.Command{
		Use:   "replace <connectionId>",
		Short: "Rotate a Vault credential value using optimistic version locking via a local 127.0.0.1 secure input page",
		Example: `  makecli agent vault replace vc2_0123456789abcdef0123456789abcdef
  makecli agent vault replace vc2_0123456789abcdef0123456789abcdef --version 1`,
		Args: cobra.ExactArgs(1),
	}
	f := cmd.Flags()
	f.StringVar(&category, "category", api.VaultCategoryShared, "shared|personal")
	f.Int64Var(&version, "version", 0, "expected current version (optional; auto-fetched if omitted)")
	f.StringVar(&inputMode, "input", "web", "secret collection channel: web|stdin")
	f.StringVar(&stdinUsername, "username", "", "account username when using --input stdin with account_password")
	f.DurationVar(&timeout, "timeout", secureinput.DefaultTimeout, "secure input page timeout")
	f.BoolVar(&noOpenBrowser, "no-open-browser", false, "print the 127.0.0.1 URL without opening a browser")

	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if err := validateVaultCategory(category); err != nil {
			return err
		}
		if err := validateVaultConnectionID(args[0]); err != nil {
			return err
		}
		if cmd.Flags().Changed("version") && version < 1 {
			return fmt.Errorf("--version must be a positive integer")
		}
		if inputMode != "web" && inputMode != "stdin" {
			return fmt.Errorf("--input must be web or stdin")
		}
		if stdinUsername != "" && inputMode != "stdin" {
			return fmt.Errorf("--username is only used with --input stdin")
		}
		if timeout <= 0 {
			return fmt.Errorf("--timeout must be positive")
		}
		if inputMode == "stdin" {
			if err := rejectInteractiveStdin(cmd.InOrStdin()); err != nil {
				return err
			}
		}
		return nil
	})

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		connID := args[0]
		c, ep, err := profileClient()
		if err != nil {
			return err
		}
		scope, err := resolveVaultScope(c, s.app)
		if err != nil {
			return err
		}
		current, err := c.GetVaultCredential(context.Background(), scope, category, connID)
		if err != nil {
			return err
		}
		if err := checkVaultReplaceable(current); err != nil {
			return err
		}
		expectedVer := version
		if expectedVer == 0 {
			expectedVer = current.Version
		} else if expectedVer != current.Version {
			return &api.VaultError{
				Code:    409,
				Target:  "Vault.ReplaceCredential",
				Message: fmt.Sprintf("expected version %d does not match current version %d for %s", expectedVer, current.Version, connID),
			}
		}
		if inputMode == "stdin" {
			if current.Kind == api.VaultKindSecret && stdinUsername != "" {
				return fmt.Errorf("credential %s is kind secret; --username is only valid for account_password", connID)
			}
			if current.Kind == api.VaultKindAccountPassword && strings.TrimSpace(stdinUsername) == "" {
				return fmt.Errorf("credential %s is account_password; pass --username with --input stdin", connID)
			}
			cred, err := collectVaultCredStdin(cmd.InOrStdin(), current.Kind, stdinUsername)
			if err != nil {
				return err
			}
			updated, err := c.ReplaceVaultCredential(context.Background(), api.VaultReplaceRequest{
				VaultScope:   scope,
				Category:     category,
				ConnectionID: connID,
				Version:      expectedVer,
				Credential:   cred,
			})
			if err != nil {
				return wrapVaultWriteOutcomeError("Vault.ReplaceCredential", s.app, category, connID, ep.context, err)
			}
			if s.json() {
				return writeJSON(updated)
			}
			return renderVaultDetail(updated)
		}

		ctxItems := []secureinput.ContextItem{
			{Label: "引用名", Value: current.ReferenceName},
			{Label: "使用目标", Value: current.Target, Mono: true},
			{Label: "类型 / 当前版本", Value: fmt.Sprintf("%s · v%d", vaultKindLabel(current.Kind), expectedVer)},
			{Label: "实际作用域", Value: vaultExistingScopeDisplay(current.ScopeType, current.Category, scope)},
			{Label: "管理方式 / Provider", Value: fmt.Sprintf("%s · %s", firstNonEmpty(current.Lifecycle, api.VaultLifecycleManual), firstNonEmpty(current.ProviderID, "-")), Mono: true},
			{Label: "Connection ID", Value: current.ConnectionID, Mono: true},
			{Label: "定位应用", Value: fmt.Sprintf("%s (%s · #%s)", scope.AppKey, scope.AppRole, scope.AppID), Mono: true},
		}
		if notice := vaultCrossAppImpactNote(current.ScopeType, current.Category); notice != "" {
			ctxItems = append(ctxItems, secureinput.ContextItem{Label: "影响范围", Value: notice})
		}
		ctxItems = append(ctxItems, secureinput.ContextItem{Label: "服务端", Value: ep.server, Mono: true})

		var replaced *api.VaultCredentialMetadata
		spec := secureinput.SessionSpec{
			Title:       "轮换保险箱凭据",
			Subtitle:    "基于当前版本号乐观锁替换为新密值并保留既有 Connection ID（仅适用于手动管理凭据）。",
			Environment: ep.context,
			ProdWarning: ep.context == "production" || scope.AppRole == api.RoleProd,
			Context:     ctxItems,
			Fields:      vaultSecureFields(current.Kind),
			SubmitLabel: "确认轮换密值",
			Timeout:     timeout,
		}
		_, err = runLocalSecureInput(spec, noOpenBrowser, func(submitCtx context.Context, values map[string]string) (secureinput.SubmitResult, error) {
			meta, callErr := c.ReplaceVaultCredential(submitCtx, api.VaultReplaceRequest{
				VaultScope:   scope,
				Category:     category,
				ConnectionID: connID,
				Version:      expectedVer,
				Credential:   vaultCredFromValues(current.Kind, values),
			})
			if callErr != nil {
				return secureinput.SubmitResult{}, callErr
			}
			replaced = meta
			return secureinput.SubmitResult{
				Title: "保险箱凭据已安全轮换",
				Summary: []secureinput.ContextItem{
					{Label: "Connection ID", Value: meta.ConnectionID, Mono: true},
					{Label: "引用名称", Value: meta.ReferenceName},
					{Label: "实际作用域", Value: firstNonEmpty(meta.ScopeType, "-"), Mono: true},
					{Label: "新版本", Value: fmt.Sprint(meta.Version), Mono: true},
				},
			}, nil
		})
		if err != nil {
			return wrapVaultWriteOutcomeError("Vault.ReplaceCredential", s.app, category, connID, ep.context, err)
		}
		if s.json() {
			return writeJSON(replaced)
		}
		return renderVaultDetail(replaced)
	}
	return cmd
}

// ---------------------------------- delete ----------------------------------

func newAgentVaultDeleteCmd() *cobra.Command {
	var s agentScope
	var category string
	var yes bool

	cmd := &cobra.Command{
		Use:   "delete <connectionId>",
		Short: "Delete and revoke a Vault credential",
		Args:  cobra.ExactArgs(1),
	}
	cmd.Flags().StringVar(&category, "category", api.VaultCategoryShared, "shared|personal")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip deletion confirmation")

	s.flagsWithPrecheck(cmd, func(_ *cobra.Command, args []string) error {
		if err := validateVaultCategory(category); err != nil {
			return err
		}
		return validateVaultConnectionID(args[0])
	})

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		connID := args[0]
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		scope, err := resolveVaultScope(c, s.app)
		if err != nil {
			return err
		}
		var meta *api.VaultCredentialMetadata
		if !yes {
			var getErr error
			meta, getErr = c.GetVaultCredential(context.Background(), scope, category, connID)
			if getErr != nil && !errors.Is(getErr, api.ErrNotFound) {
				return getErr
			}
			var desc string
			if meta != nil {
				desc = fmt.Sprintf("vault %s credential %q (%s, scope=%s, provider=%s, lifecycle=%s) via app %q",
					category, meta.ReferenceName, connID,
					firstNonEmpty(meta.ScopeType, "-"), firstNonEmpty(meta.ProviderID, "-"), firstNonEmpty(meta.Lifecycle, api.VaultLifecycleManual),
					scope.AppKey)
				if notice := vaultCrossAppImpactNote(meta.ScopeType, meta.Category); notice != "" {
					desc += " [" + notice + "]"
				}
			} else {
				// 后端删除会先下线记录再清理存储；若上次清理返回 503，活动 GET 返回 404，需允许按 ID 重试清理。
				desc = fmt.Sprintf("vault %s credential %s (not in active records; may retry pending cleanup) via app %q", category, connID, scope.AppKey)
			}
			if err := confirmVaultDeleteFunc(connID, desc); err != nil {
				return err
			}
		}
		if err := c.DeleteVaultCredential(context.Background(), scope, category, connID); err != nil {
			return err
		}
		if s.json() {
			out := map[string]any{"connectionId": connID, "appKey": scope.AppKey, "category": category, "deleted": true}
			if meta != nil && meta.ScopeType != "" {
				out["scopeType"] = meta.ScopeType
			}
			return writeJSON(out)
		}
		if meta != nil {
			fmt.Printf("Vault credential '%s' (%s, scope=%s) deleted successfully (via app '%s')\n",
				connID, meta.ReferenceName, firstNonEmpty(meta.ScopeType, "-"), scope.AppKey)
			return nil
		}
		fmt.Printf("Vault credential '%s' deleted successfully (via app '%s')\n", connID, scope.AppKey)
		return nil
	}
	return cmd
}

// ---------------------------------- my-auth ----------------------------------

func newAgentVaultMyAuthCmd() *cobra.Command {
	group := &cobra.Command{
		Use:   "my-auth",
		Short: "Manage your own personal authorizations across apps (no app admin permission required)",
	}

	var listOutput, providerID, after string
	var limit int
	listCmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List your personal Vault authorizations",
		Args:    cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			format, err := resolveOutputFormat(listOutput)
			if err != nil {
				return err
			}
			if limit < 1 || limit > vaultMaxPageSize {
				return fmt.Errorf("--limit must be between 1 and %d", vaultMaxPageSize)
			}
			if after != "" {
				if err := validateVaultConnectionID(after); err != nil {
					return err
				}
			}
			notifyAgentValidated()
			c, err := newClientFromProfile()
			if err != nil {
				return err
			}
			pageLimit := limit
			res, err := c.ListMyVaultAuthorizations(context.Background(), strings.ToLower(strings.TrimSpace(providerID)), &pageLimit, after)
			if err != nil {
				return err
			}
			if format == outputJSON {
				return writeJSON(res)
			}
			return renderVaultList(res.Items, res.NextAfter)
		},
	}
	listCmd.Flags().StringVar(&providerID, "provider", "", "filter by providerId")
	listCmd.Flags().IntVar(&limit, "limit", vaultMaxPageSize, "page size (1–100)")
	listCmd.Flags().StringVar(&after, "after", "", "cursor connectionId from previous page")
	addOutputFlag(listCmd, &listOutput)

	var revokeOutput string
	var revokeYes bool
	revokeCmd := &cobra.Command{
		Use:   "revoke <connectionId>",
		Short: "Revoke one of your personal Vault authorizations",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			format, err := resolveOutputFormat(revokeOutput)
			if err != nil {
				return err
			}
			connID := args[0]
			if err := validateVaultConnectionID(connID); err != nil {
				return err
			}
			notifyAgentValidated()
			if !revokeYes {
				if err := confirmVaultDeleteFunc(connID, fmt.Sprintf("personal authorization %q", connID)); err != nil {
					return err
				}
			}
			c, err := newClientFromProfile()
			if err != nil {
				return err
			}
			if err := c.RevokeMyVaultAuthorization(context.Background(), connID); err != nil {
				return err
			}
			if format == outputJSON {
				return writeJSON(map[string]any{"connectionId": connID, "revoked": true})
			}
			fmt.Printf("Personal authorization '%s' revoked successfully\n", connID)
			return nil
		},
	}
	revokeCmd.Flags().BoolVarP(&revokeYes, "yes", "y", false, "skip revocation confirmation")
	addOutputFlag(revokeCmd, &revokeOutput)

	group.AddCommand(listCmd, revokeCmd)
	return group
}

// ---------------------------------- 表单/stdin 构造与渲染 ----------------------------------

func vaultCategoryLabel(category string) string {
	if category == api.VaultCategoryPersonal {
		return "个人账号授权"
	}
	return "共享凭据"
}

func vaultKindLabel(kind string) string {
	if kind == api.VaultKindAccountPassword {
		return "账号与密码"
	}
	return "API 密钥 / Token"
}

func vaultCreateScopeDisplay(scopeType, category string, appScope api.VaultScope) string {
	switch scopeType {
	case api.VaultScopeTypeAppShared:
		return fmt.Sprintf("APP_SHARED（当前应用族 %s 环境）", appScope.AppRole)
	case api.VaultScopeTypeTenantShared:
		return "TENANT_SHARED（租户级共享，跨应用/环境生效）"
	case api.VaultScopeTypeUserPersonal:
		return "USER_PERSONAL（当前用户租户内个人授权）"
	default:
		if category == api.VaultCategoryPersonal {
			return "USER_PERSONAL（服务端默认：当前用户租户内个人授权）"
		}
		return "由服务端推导（默认 APP_SHARED，特定隧道/provider 可能推导为 TENANT_SHARED）"
	}
}

func vaultExistingScopeDisplay(scopeType, category string, appScope api.VaultScope) string {
	switch scopeType {
	case api.VaultScopeTypeAppShared:
		return fmt.Sprintf("APP_SHARED（当前应用族 %s 环境）", appScope.AppRole)
	case api.VaultScopeTypeTenantShared:
		return "TENANT_SHARED（租户级共享，跨应用与 Beta/Prod 生效）"
	case api.VaultScopeTypeUserPersonal:
		return "USER_PERSONAL（当前用户租户内跨应用个人授权）"
	default:
		if category == api.VaultCategoryPersonal {
			return "USER_PERSONAL"
		}
		return firstNonEmpty(scopeType, "APP_SHARED")
	}
}

func vaultCrossAppImpactNote(scopeType, category string) string {
	switch {
	case scopeType == api.VaultScopeTypeTenantShared:
		return "跨应用与跨 Beta/Prod 环境共享，变更会影响整个租户内的引用方"
	case scopeType == api.VaultScopeTypeUserPersonal || category == api.VaultCategoryPersonal:
		return "属于当前用户在整个租户内的个人授权，跨应用生效"
	default:
		return ""
	}
}

func vaultSecureFields(kind string) []secureinput.FieldSpec {
	if kind == api.VaultKindAccountPassword {
		return []secureinput.FieldSpec{
			{Name: "username", Label: "账号", Placeholder: "输入服务账号名", HelpText: "最多 1024 字节，保留原样字符", Secret: false, Required: true, MaxBytes: vaultMaxUsernameBytes},
			{Name: "password", Label: "密码", Placeholder: "粘贴或输入服务密码", HelpText: "最多 8192 UTF-8 字节，支持保留原样空格与多行内容", Secret: true, Required: true, MaxBytes: vaultMaxSecretBytes},
		}
	}
	return []secureinput.FieldSpec{
		{Name: "value", Label: "密钥内容", Placeholder: "粘贴 API Key、Personal Access Token 或证书私钥", HelpText: "最多 8192 UTF-8 字节，支持保留原样空格与多行密钥", Secret: true, Required: true, MaxBytes: vaultMaxSecretBytes},
	}
}

func vaultCredFromValues(kind string, values map[string]string) *api.VaultCredentialInput {
	if kind == api.VaultKindAccountPassword {
		u := values["username"]
		p := values["password"]
		return &api.VaultCredentialInput{Username: &u, Password: &p}
	}
	v := values["value"]
	return &api.VaultCredentialInput{Value: &v}
}

func collectVaultCredStdin(r io.Reader, kind, username string) (*api.VaultCredentialInput, error) {
	if kind == api.VaultKindAccountPassword {
		if len(username) > vaultMaxUsernameBytes || !utf8.ValidString(username) || strings.ContainsRune(username, 0) {
			return nil, fmt.Errorf("invalid --username")
		}
		pw, err := readBoundedSecretStdin(r, vaultMaxSecretBytes)
		if err != nil {
			return nil, err
		}
		u := username
		return &api.VaultCredentialInput{Username: &u, Password: &pw}, nil
	}
	val, err := readBoundedSecretStdin(r, vaultMaxSecretBytes)
	if err != nil {
		return nil, err
	}
	return &api.VaultCredentialInput{Value: &val}, nil
}

func renderVaultList(items []api.VaultCredentialMetadata, nextAfter string) error {
	if len(items) == 0 {
		fmt.Println("No Vault credentials found.")
		return nil
	}
	table := tablewriter.NewTable(os.Stdout)
	table.Header("CONNECTION ID", "CATEGORY", "SCOPE", "PROVIDER", "KIND", "REFERENCE", "TARGET", "VERSION", "STATUS")
	for i := range items {
		it := &items[i]
		if err := table.Append([]string{
			it.ConnectionID,
			it.Category,
			firstNonEmpty(it.ScopeType, "-"),
			firstNonEmpty(it.ProviderID, "-"),
			it.Kind,
			it.ReferenceName,
			it.Target,
			fmt.Sprint(it.Version),
			firstNonEmpty(it.Status, "-"),
		}); err != nil {
			return err
		}
	}
	if err := table.Render(); err != nil {
		return err
	}
	if nextAfter != "" {
		fmt.Printf("\nMore items available. Re-run with --after %s\n", nextAfter)
	}
	return nil
}

func renderVaultDetail(m *api.VaultCredentialMetadata) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Connection ID", m.ConnectionID},
		{"Category", m.Category},
		{"Scope Type", firstNonEmpty(m.ScopeType, "-")},
		{"Provider ID", firstNonEmpty(m.ProviderID, "-")},
		{"Target Key", firstNonEmpty(m.TargetKey, "-")},
		{"Kind", m.Kind},
		{"Reference Name", m.ReferenceName},
		{"Target", m.Target},
		{"Version", fmt.Sprint(m.Version)},
		{"Status", firstNonEmpty(m.Status, "-")},
		{"Lifecycle", firstNonEmpty(m.Lifecycle, "-")},
		{"Delivery Mode", firstNonEmpty(m.DeliveryMode, "-")},
		{"Created By", firstNonEmpty(m.CreatedBy, "-")},
	}
	if len(m.AllowedHosts) > 0 {
		rows = append(rows, []string{"Allowed Hosts", strings.Join(m.AllowedHosts, ", ")})
	}
	if !m.CreatedAt.IsZero() {
		rows = append(rows, []string{"Created At", m.CreatedAt.UTC().Format(time.RFC3339)})
	}
	if !m.UpdatedAt.IsZero() {
		rows = append(rows, []string{"Updated At", m.UpdatedAt.UTC().Format(time.RFC3339)})
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}
