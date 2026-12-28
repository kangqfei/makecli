// [INPUT]: 应用级 Skill 参数、包来源与 API 回执。
// [OUTPUT]: JSON 模式下仅最终结果写入命令输出流，发布与删除过程提示走错误流。
// [POS]: 应用级 Skill 生命周期，独立于顶层 skills 安装命令。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"charm.land/huh/v2"
	"github.com/mattn/go-isatty"
	"github.com/olekukonko/tablewriter"
	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/skillgithub"
	"github.com/spf13/cobra"
)

func newAgentSkillCmd() *cobra.Command {
	group := &cobra.Command{Use: "skill", Short: "Manage Skill packages in a Make app"}
	group.AddCommand(pluginListCommand(true), pluginInfoCommand(true, false), skillPushCommand(), skillPullCommand(), skillDeleteCommand())
	group.AddCommand(&cobra.Command{Use: "init <dir>", Short: "Create a SKILL.md template", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		dir, err := filepath.Abs(args[0])
		if err != nil {
			return err
		}
		name := strings.ToLower(filepath.Base(dir))
		if !packageNamePattern.MatchString(name) || len(name) > 64 {
			name = "my-skill"
		}
		root, _, err := openNoSymlinkDir(dir, true)
		if err != nil {
			return err
		}
		defer func() { _ = root.Close() }()
		if err := writeNewFileAt(root, skillEntry, []byte(fmt.Sprintf("---\nname: %s\ndescription: Describe when to use this skill.\n---\n\n# %s\n\nDescribe the steps and expected result.\n", name, name))); err != nil {
			return err
		}
		notifyAgentValidated()
		return nil
	}})
	group.AddCommand(skillValidateCommand(skillgithub.Fetch))
	var s agentScope
	status := &cobra.Command{Use: "status <requestId>", Short: "Read a published Skill receipt", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		r, err := c.SkillStatus(s.app, args[0])
		if err != nil {
			return err
		}
		if s.json() {
			return writeJSON(r)
		}
		return renderSkillWriteResult(r)
	}}
	s.flagsWithPrecheck(status, func(_ *cobra.Command, args []string) error {
		if !requestIDPattern.MatchString(args[0]) {
			return fmt.Errorf("invalid requestId")
		}
		return nil
	})
	group.AddCommand(status)
	return group
}

type skillPush struct {
	agentScope
	key, id   string
	version   int
	dry, yes  bool
	mode, pin string
	source    api.PluginSource
}

func skillPushCommand() *cobra.Command {
	var o skillPush
	cmd := &cobra.Command{Use: "push <path|url>", Short: "Preview or publish a local Skill or public GitHub directory",
		Long: "GitHub tree, blob and raw SKILL.md links replace the entire package, including attachments. A local .md only replaces SKILL.md. Validate a URL first for a pinnedUrl, or preview directly on Make.",
		Example: `  makecli agent skill validate "$URL"
  makecli agent skill push "$PINNED_URL" --app "$APP" --dry-run --output json
  # Review candidate.package.manifestDigest, file changes and warnings first.
  makecli agent skill push "$PINNED_URL" --app "$APP" --expected-manifest-digest "$DIGEST" --yes
  makecli agent skill status "$REQUEST_ID" --app "$APP"`,
		Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return o.run(cmd) }}
	o.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if o.key != "" && !validPluginKey(o.key) {
			return fmt.Errorf("invalid --key %q", o.key)
		}
		if err := validatePluginVersionFlag(cmd, "expected-version", o.version); err != nil {
			return err
		}
		if cmd.Flags().Changed("expected-manifest-digest") && !digestPattern.MatchString(o.pin) {
			return fmt.Errorf("--expected-manifest-digest requires 64 lowercase hexadecimal characters")
		}
		src, err := resolveSkillInput(args[0], o.mode)
		if err != nil {
			return err
		}
		if src.URL != "" {
			o.source = api.PluginSource{Kind: "github", URL: src.URL}
		} else {
			o.source, _, err = localSkillInput(args[0], o.mode)
			if err != nil {
				return err
			}
		}
		o.source.ExpectedManifestDigest = o.pin
		return nil
	})
	f := cmd.Flags()
	f.StringVar(&o.mode, "source", "auto", skillSourceHelp)
	f.StringVar(&o.pin, "expected-manifest-digest", "", "require the reviewed candidate.package.manifestDigest")
	f.StringVar(&o.key, "key", "", "update this Skill instead of creating one")
	f.IntVar(&o.version, "expected-version", 0, "required current version for updates")
	cmd.MarkFlagsRequiredTogether("key", "expected-version")
	f.BoolVar(&o.dry, "dry-run", false, "preview only")
	f.StringVar(&o.id, "request-id", "", "publication idempotency key (preview ID with --dry-run)")
	f.BoolVarP(&o.yes, "yes", "y", false, "confirm publication after preview")
	return cmd
}

var digestPattern = regexp.MustCompile("^[0-9a-f]{64}$")

func (o *skillPush) run(cmd *cobra.Command) error {
	ctx := cmd.Context()
	source := o.source
	if source.Kind == "markdown_upload" {
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Markdown upload replaces only SKILL.md. Other package files are preserved."); err != nil {
			return err
		}
	}
	c, err := newClientFromProfile()
	if err != nil {
		return err
	}
	req := api.PluginWrite{AppKey: o.app, Key: o.key, ExpectedVersion: o.version, RequestID: agentRequestID(""), Source: source, DryRun: true}
	if o.dry && o.id != "" {
		req.RequestID = o.id
	}
	preview, err := previewSkill(ctx, c, req)
	if err != nil {
		return err
	}
	review := skillReview{PluginWriteResult: preview, ReplaceAllFiles: source.Kind != "markdown_upload"}
	if !skillConflict(preview) && o.key != "" {
		old, err := c.GetPlugin(o.app, o.key, o.version, "files")
		if err != nil {
			return err
		}
		if !old.Accepts(api.PluginPackageV1) || old.Type != "skill" {
			return fmt.Errorf("missing current Skill file manifest or plugin-package-v1")
		}
		if err := checkSkillManifest(old.Package); err != nil {
			return fmt.Errorf("invalid current Skill file manifest: %w", err)
		}
		if err := checkSkillManifest(&preview.Candidate.Package); err != nil {
			return fmt.Errorf("invalid candidate Skill file manifest: %w", err)
		}
		review.SkillFileChanges = packageChanges(old.Package.Files, preview.Candidate.Package.Files)
	}
	switch {
	case !o.dry:
		if err := json.NewEncoder(cmd.ErrOrStderr()).Encode(review); err != nil {
			return err
		}
	case o.json():
		if err := writeJSONTo(cmd.OutOrStdout(), review); err != nil {
			return err
		}
	default:
		if err := renderSkillWriteResult(preview); err != nil {
			return err
		}
		fmt.Printf("Replace all files: %t\n", review.ReplaceAllFiles)
		if review.SkillFileChanges != nil {
			fmt.Printf("Added: %q\nModified: %q\nRemoved: %q\n", review.AddedFiles, review.ModifiedFiles, review.RemovedFiles)
		}
	}
	if skillConflict(preview) {
		return fmt.Errorf("skill conflict: inspect existingKey and existingVersion, use --key and --expected-version for an intentional update")
	}
	if o.dry {
		return nil
	}
	if !o.yes {
		if !isatty.IsTerminal(os.Stdin.Fd()) {
			return fmt.Errorf("review preview and re-run with --yes to publish")
		}
		var yes bool
		if err := huh.NewConfirm().Title(fmt.Sprintf("Publish Skill to app %q?", o.app)).Value(&yes).Run(); err != nil {
			return err
		}
		if !yes {
			return fmt.Errorf("publication cancelled")
		}
	}
	req.Source.ExpectedManifestDigest = preview.Candidate.Package.ManifestDigest
	// 在向 stderr 打印发布 requestId 之前先确认当前客户端令牌未本地过期，
	// 避免预览与确认等待期间跨过到期时刻时提前输出从未提交的发布 ID。
	if err := c.CheckTokenExpired(); err != nil {
		return &commandErrorContext{
			Stage:          "skill_publish",
			ResourceKey:    req.Key,
			ManifestDigest: req.Source.ExpectedManifestDigest,
			Message:        "skill publication not sent",
			Err:            &api.PreSendError{Err: err},
		}
	}
	req.RequestID = agentRequestID(o.id)
	req.DryRun = false
	if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Publishing requestId=%s\n", req.RequestID); err != nil {
		return err
	}
	receipt, err := publishSkill(ctx, c, req)
	if err != nil {
		return err
	}
	if o.json() {
		review.PluginWriteResult = receipt
		return writeJSONTo(cmd.OutOrStdout(), review)
	}
	return renderSkillWriteResult(receipt)
}

func skillConflict(preview *api.PluginWriteResult) bool {
	return preview.Status == "conflict" || len(preview.Conflict) > 0 && string(preview.Conflict) != "null"
}

func previewSkill(ctx context.Context, c *api.Client, req api.PluginWrite) (*api.PluginWriteResult, error) {
	preview, err := c.WriteSkillContext(ctx, req)
	if err != nil {
		var remote *api.AgentError
		if req.Source.Kind == "github" && errors.As(err, &remote) && remote.Data.Reason == "github_skill_subdir_required" {
			const hint = "run makecli agent skill validate <url> and select one candidates[].pinnedUrl"
			return nil, &commandErrorContext{Stage: "skill_preview", Message: hint, RecoveryHint: hint, Err: err}
		}
		return nil, err
	}
	if !preview.Accepts(api.PluginPackageV1) {
		return nil, fmt.Errorf("server did not acknowledge plugin-package-v1, publication stopped")
	}
	if !preview.DryRun || preview.RequestID != req.RequestID || preview.SourceKind != req.Source.Kind {
		return nil, fmt.Errorf("invalid Skill preview receipt")
	}
	if !skillConflict(preview) {
		if preview.Status != "ready" || preview.Candidate == nil || !digestPattern.MatchString(preview.Candidate.Package.ManifestDigest) {
			return nil, fmt.Errorf("missing ready candidate or invalid manifest digest")
		}
		if pin := req.Source.ExpectedManifestDigest; pin != "" && pin != preview.Candidate.Package.ManifestDigest {
			return nil, fmt.Errorf("skill_preview_changed: reviewed manifest digest differs; preview and review the Skill again")
		}
	}
	return preview, nil
}

func publishSkill(ctx context.Context, c *api.Client, req api.PluginWrite) (*api.PluginWriteResult, error) {
	saved, err := c.WriteSkillContext(ctx, req)
	if err != nil {
		// 仅在确定发包前因本地鉴权/过期拦停时请求从未送达远端，才省略 requestId 与 status 核对提示；
		// 重定向拒绝（303/307）等首跳 POST 已抵达服务端的错误仍保留 requestId 与核对指引，防止诱导重复发布。
		var preSend *api.PreSendError
		if errors.As(err, &preSend) && errors.Is(err, api.ErrAuthFailed) {
			return nil, &commandErrorContext{
				Stage:          "skill_publish",
				ResourceKey:    req.Key,
				ManifestDigest: req.Source.ExpectedManifestDigest,
				Message:        "skill publication not sent",
				Err:            err,
			}
		}
		return nil, &commandErrorContext{
			Stage:          "skill_publish",
			ResourceKey:    req.Key,
			RequestID:      req.RequestID,
			ManifestDigest: req.Source.ExpectedManifestDigest,
			Message:        fmt.Sprintf("publication requestId=%s", req.RequestID),
			RecoveryHint:   fmt.Sprintf("check makecli agent skill status %s --app %s before retrying", req.RequestID, req.AppKey),
			Err:            err,
		}
	}
	if !saved.Accepts(api.PluginPackageV1) || !publishedSkill(saved, &req) {
		return nil, &commandErrorContext{
			Stage:          "skill_publish",
			ResourceKey:    req.Key,
			RequestID:      req.RequestID,
			ManifestDigest: req.Source.ExpectedManifestDigest,
			Message:        fmt.Sprintf("unexpected publication receipt, check skill status %s", req.RequestID),
		}
	}
	receipt, err := c.SkillStatus(req.AppKey, req.RequestID)
	if err != nil {
		return nil, &commandErrorContext{
			Stage:          "skill_readback",
			ResourceKey:    req.Key,
			RequestID:      req.RequestID,
			PluginKey:      saved.Plugin.Key,
			Version:        saved.Plugin.Version,
			ManifestDigest: req.Source.ExpectedManifestDigest,
			Message:        fmt.Sprintf("publication submitted (pluginKey=%s version=%d manifestDigest=%s requestId=%s), check skill status %s", saved.Plugin.Key, saved.Plugin.Version, req.Source.ExpectedManifestDigest, req.RequestID, req.RequestID),
			Err:            err,
		}
	}
	if !receipt.Accepts(api.PluginPackageV1) || !publishedSkill(receipt, &req) || receipt.Plugin.Key != saved.Plugin.Key || receipt.Plugin.Version != saved.Plugin.Version {
		return nil, &commandErrorContext{
			Stage:          "skill_readback",
			ResourceKey:    req.Key,
			RequestID:      req.RequestID,
			PluginKey:      saved.Plugin.Key,
			Version:        saved.Plugin.Version,
			ManifestDigest: req.Source.ExpectedManifestDigest,
			Message:        fmt.Sprintf("skill readback mismatch (pluginKey=%s version=%d manifestDigest=%s requestId=%s), check skill status %s", saved.Plugin.Key, saved.Plugin.Version, req.Source.ExpectedManifestDigest, req.RequestID, req.RequestID),
		}
	}
	return receipt, nil
}

func publishedSkill(r *api.PluginWriteResult, req *api.PluginWrite) bool {
	p := r.Plugin
	// 内容和元数据均未变化时，服务端沿用原版本。
	return !r.DryRun && r.RequestID == req.RequestID && r.Status == "published" &&
		p != nil && p.Key != "" && p.Type == "skill" && (req.Key == "" || p.Key == req.Key) &&
		req.ExpectedVersion >= 0 && p.Version >= max(1, req.ExpectedVersion) &&
		p.Package != nil && p.Package.ManifestDigest == req.Source.ExpectedManifestDigest
}

type skillReview struct {
	*api.PluginWriteResult
	ReplaceAllFiles bool `json:"replaceAllFiles"`
	*SkillFileChanges
}

type SkillFileChanges struct {
	AddedFiles    []string `json:"addedFiles"`
	ModifiedFiles []string `json:"modifiedFiles"`
	RemovedFiles  []string `json:"removedFiles"`
}

func packageChanges(old, files []api.FileEntry) *SkillFileChanges {
	existing := map[string]api.FileEntry{}
	for _, f := range old {
		existing[f.Path] = f
	}
	changes := &SkillFileChanges{[]string{}, []string{}, []string{}}
	for _, f := range files {
		if prev, ok := existing[f.Path]; !ok {
			changes.AddedFiles = append(changes.AddedFiles, f.Path)
		} else if prev != f {
			changes.ModifiedFiles = append(changes.ModifiedFiles, f.Path)
		}
		delete(existing, f.Path)
	}
	for name := range existing {
		changes.RemovedFiles = append(changes.RemovedFiles, name)
	}
	slices.Sort(changes.AddedFiles)
	slices.Sort(changes.ModifiedFiles)
	slices.Sort(changes.RemovedFiles)
	return changes
}

func skillDeleteCommand() *cobra.Command {
	var s agentScope
	cmd := &cobra.Command{Use: "delete <pluginKey>", Short: "Review usage before deleting an app Skill", Args: cobra.ExactArgs(1)}
	var version *int
	s.flagsWithPrecheck(cmd, func(cmd *cobra.Command, args []string) error {
		if !validPluginKey(args[0]) {
			return fmt.Errorf("invalid pluginKey %q", args[0])
		}
		return validatePluginVersionFlag(cmd, "expected-version", *version)
	})
	version = cmd.Flags().Int("expected-version", 0, "current version")
	_ = cmd.MarkFlagRequired("expected-version")
	yes := cmd.Flags().BoolP("yes", "y", false, "confirm after usage check")
	id := cmd.Flags().String("request-id", "", "idempotency key")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		c, err := newClientFromProfile()
		if err != nil {
			return err
		}
		p, err := c.GetPlugin(s.app, args[0], 0, "usage")
		if err != nil {
			return err
		}
		if p.Type != "skill" || p.Version != *version || p.Usage == nil || !digestPattern.MatchString(p.Usage.ImpactDigest) {
			return fmt.Errorf("expected Skill version or impact digest unavailable")
		}
		if err := json.NewEncoder(cmd.ErrOrStderr()).Encode(p.Usage); err != nil {
			return err
		}
		if !*yes {
			if err := confirmDeletionByTypingKey(p.Key, fmt.Sprintf("skill %q in app %q", p.Key, s.app)); err != nil {
				return err
			}
		}
		result, err := c.DeleteSkill(s.app, p.Key, agentRequestID(*id), *version, p.Usage.ImpactDigest)
		if err != nil {
			return err
		}
		if result.Key != p.Key || result.DeletedVersion != *version {
			return fmt.Errorf("skill deletion receipt mismatch")
		}
		if s.json() {
			return writeJSONTo(cmd.OutOrStdout(), result)
		}
		return renderSkillDeleteResult(result)
	}
	return cmd
}

func renderSkillWriteResult(r *api.PluginWriteResult) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	rows := [][]string{
		{"Request ID", r.RequestID},
		{"Status", r.Status},
		{"Dry Run", fmt.Sprint(r.DryRun)},
		{"Source Kind", firstNonEmpty(r.SourceKind, "-")},
	}
	if r.Plugin != nil {
		rows = append(rows,
			[]string{"Plugin Key", r.Plugin.Key},
			[]string{"Version", fmt.Sprint(r.Plugin.Version)},
		)
		if r.Plugin.Package != nil {
			rows = append(rows, []string{"Manifest Digest", firstNonEmpty(r.Plugin.Package.ManifestDigest, "-")})
		}
	} else if r.Candidate != nil {
		rows = append(rows,
			[]string{"Candidate Name", firstNonEmpty(r.Candidate.Name, "-")},
			[]string{"Manifest Digest", firstNonEmpty(r.Candidate.Package.ManifestDigest, "-")},
			[]string{"Package Size", fmt.Sprint(r.Candidate.Size)},
		)
	}
	rows = append(rows, []string{"Warnings", formatSkillWarnings(r.Warnings)})
	if skillConflict(r) {
		rows = append(rows, formatSkillConflictRows(r.Conflict)...)
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}

func formatSkillWarnings(warnings []json.RawMessage) string {
	if len(warnings) == 0 {
		return "0"
	}
	codes := make([]string, 0, len(warnings))
	for _, raw := range warnings {
		var w struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &w) == nil && strings.TrimSpace(w.Code) != "" {
			codes = append(codes, strings.TrimSpace(w.Code))
		}
	}
	if len(codes) == 0 {
		return fmt.Sprint(len(warnings))
	}
	return fmt.Sprintf("%d (%s)", len(warnings), strings.Join(codes, ", "))
}

func formatSkillConflictRows(raw json.RawMessage) [][]string {
	var c struct {
		Reason             string `json:"reason"`
		ExistingKey        string `json:"existingKey"`
		ExistingName       string `json:"existingName"`
		ExistingVersion    *int   `json:"existingVersion"`
		ExistingOwnerScope string `json:"existingOwnerScope"`
		CanReplace         *bool  `json:"canReplace"`
		UsageCount         *int   `json:"usageCount"`
	}
	if len(raw) == 0 || string(raw) == "null" || json.Unmarshal(raw, &c) != nil {
		return [][]string{{"Conflict", "yes"}}
	}
	rows := [][]string{}
	if c.Reason != "" {
		rows = append(rows, []string{"Conflict Reason", c.Reason})
	}
	if c.ExistingKey != "" {
		rows = append(rows, []string{"Existing Key", c.ExistingKey})
	}
	if c.ExistingName != "" {
		rows = append(rows, []string{"Existing Name", c.ExistingName})
	}
	if c.ExistingVersion != nil {
		rows = append(rows, []string{"Existing Version", fmt.Sprint(*c.ExistingVersion)})
	}
	if c.ExistingOwnerScope != "" {
		rows = append(rows, []string{"Existing Owner Scope", c.ExistingOwnerScope})
	}
	if c.CanReplace != nil {
		rows = append(rows, []string{"Can Replace", fmt.Sprint(*c.CanReplace)})
	}
	if c.UsageCount != nil {
		rows = append(rows, []string{"Usage Count", fmt.Sprint(*c.UsageCount)})
	}
	if len(rows) == 0 {
		return [][]string{{"Conflict", "yes"}}
	}
	return rows
}

func renderSkillDeleteResult(r *api.PluginDeleteResult) error {
	table := tablewriter.NewTable(os.Stdout)
	table.Header("FIELD", "VALUE")
	unbound := "-"
	if len(r.UnboundAgentKeys) > 0 {
		unbound = strings.Join(r.UnboundAgentKeys, ", ")
	}
	rows := [][]string{
		{"Plugin Key", r.Key},
		{"Deleted Version", fmt.Sprint(r.DeletedVersion)},
		{"Unbound Agents", fmt.Sprint(r.UnboundAgentCount)},
		{"Unbound Keys", unbound},
	}
	if err := table.Bulk(rows); err != nil {
		return err
	}
	return table.Render()
}
