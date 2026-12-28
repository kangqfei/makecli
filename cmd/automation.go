// [INPUT]: 命令参数与服务端脱敏回执。
// [OUTPUT]: 自动化声明回读结果。
// [POS]: 命令行边界，区分标准输出和诊断流。
// [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
// Automation commands configure a rule and inspect its execution history.
package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/qfeius/makecli/internal/api"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func init() { rootCmd.AddCommand(newAutomationCmd()) }

type automationOptions struct {
	requestID                                                                 string
	uncertain                                                                 bool
	app, role, output, file, action, key, status, keyword, schedule, from, to string
	triggers                                                                  []string
	page, size                                                                int
	confirm                                                                   bool
	dataJSON                                                                  string
}

func newAutomationCmd() *cobra.Command {
	var target automationOptions
	const examplePrefix = "  makecli automation "
	const exampleApp = " --app purchasing"
	root := &cobra.Command{
		Use: "automation", Short: "Configure automations and inspect their runs", SilenceUsage: true,
		Args:    groupArgs(true),
		RunE:    func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		Long:    "Manage event-driven and scheduled rules in an application. Validate a definition, create it disabled, then enable it when you want future triggers to execute its actions. Beta is the default and can send real requests and messages. Use --appRole prod for production.",
		Example: examplePrefix + "list" + exampleApp + "\n" + examplePrefix + "validate -f purchase-alert.yaml" + exampleApp,
	}
	p := root.PersistentFlags()
	p.StringVar(&target.app, "app", "", "application key (defaults to apps/dsl/app.yaml in the project)")
	p.StringVar(&target.role, "appRole", api.RoleBeta, "target app environment: beta or prod (production)")
	p.StringVar(&target.output, "output", "json", "output format: json only")
	run := &cobra.Command{Use: "run", Short: "Inspect past automation runs", SilenceUsage: true,
		Args:    groupArgs(true),
		RunE:    func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		Long:    "Look up existing execution records. Use retry to resume a failed run or replay to start a new scheduled run. Both require --confirm and a stable --request-id.",
		Example: examplePrefix + "run list --key purchase_alert" + exampleApp}
	root.AddCommand(run)
	for _, spec := range []struct {
		op, use, short, long, example string
		n                             int
	}{
		{"list", "list", "List automations", "List rule summaries for the selected application. Use get to read the complete definition before editing.", "list --keyword purchase --status enabled", 0},
		{"get", "get <key>", "Read an automation definition", "Read the full JSON definition, including the trigger, steps and current status. Use this output as the starting point for an update.", "get purchase_alert", 1},
		{"validate", "validate", "Check a definition without saving it", "Check a definition for creation, update or activation. Invalid definitions return diagnostics and a nonzero exit code. Validation does not save the rule or execute its actions.", "validate -f purchase-alert.yaml --action create", 0},
		{"create", "create", "Create an automation (disabled by default)", "Create a rule from a complete definition. Use Secret references for HTTP credentials. Use status enabled with --confirm to activate on creation. If the result is uncertain, read the original key with get before retrying.", "create -f purchase-alert.yaml", 0},
		{"update", "update <key>", "Update an existing automation", "Replace the full definition, not just the fields you want to change. Start from get and preserve all other steps. Omit status to preserve the current state. For enabled rules, review the changed paths before using --confirm.", "update purchase_alert -f purchase-alert.json", 1},
		{"enable", "enable <key>", "Enable future triggers", "Allow future matching events or scheduled times to run the rule's actions. This is not a manual run.", "enable purchase_alert --confirm", 1},
		{"disable", "disable <key>", "Stop future triggers", "Stop new triggers without deleting the definition or its execution history.", "disable purchase_alert", 1},
		{"retry", "retry <run-id>", "Resume from the failed step", "Uses the original inputs and destinations with current secrets. Verify the old target before confirming. After a timeout, check the run before resubmitting with the same request ID.", "run retry 10001 --request-id retry-10001 --confirm", 1},
		{"replay", "replay <run-id>", "Start a new run using the current schedule configuration", "Repeats even successful actions. Only failed executions of scheduled tasks are supported. After a timeout, check the run before resubmitting with the same request ID.", "run replay 10001 --request-id replay-10001 --confirm", 1},
		{"runs", "list", "List execution records", "List runs for one automation key. Each runId identifies an execution for use with run get.", "run list --key purchase_alert --status FAILED", 0},
		{"run", "get <run-id>", "Inspect a run and its action results", "Use the runId from run list. If recordReady is false, query the same ID again later; otherwise inspect run.status and run.actionResults for outcomes and failure reasons.", "run get 10001", 1},
	} {
		op := spec.op
		var o automationOptions
		c := &cobra.Command{Use: spec.use, Short: spec.short, Long: spec.long, Example: examplePrefix + spec.example + exampleApp, SilenceUsage: true, Args: cobra.ExactArgs(spec.n), RunE: func(c *cobra.Command, args []string) error {
			o.app, o.role, o.output = target.app, target.role, target.output
			return o.execute(c, op, args)
		}}
		f := c.Flags()
		switch op {
		case "create", "validate", "update":
			f.StringVarP(&o.file, "file", "f", "", "path to a complete JSON or YAML automation definition (instead of --data-json)")
			f.StringVar(&o.dataJSON, "data-json", "", "one complete automation definition as an inline JSON object (instead of --file; not a patch)")
			c.MarkFlagsOneRequired("file", "data-json")
			c.MarkFlagsMutuallyExclusive("file", "data-json")
			c.Example += "\n" + examplePrefix + strings.Replace(spec.use, "<key>", "purchase_alert", 1) + ` --data-json "$RULE_JSON"` + exampleApp
		}
		if op == "validate" {
			f.StringVar(&o.action, "action", "create", "create, update or enable")
		}
		if op == "retry" || op == "replay" {
			f.StringVar(&o.requestID, "request-id", "", "unique ID for this operation; reuse for network retries")
			if op == "retry" {
				f.BoolVar(&o.uncertain, "confirm-uncertain-outcome", false, "confirm the receiver can safely handle duplicates")
			}
		}
		if op == "update" || op == "create" || op == "enable" || op == "retry" || op == "replay" {
			f.BoolVar(&o.confirm, "confirm", false, "confirm activation or execution and its external effects")
		}
		if op == "list" || op == "runs" {
			f.IntVar(&o.page, "page", 1, "page number")
			f.IntVar(&o.size, "size", 20, "results per page (1-100)")
		}
		if op == "list" {
			f.StringVar(&o.status, "status", "", "rule status: enabled or disabled")
			f.StringVar(&o.keyword, "keyword", "", "search task names")
			f.StringSliceVar(&o.triggers, "trigger-type", nil, "filter by trigger type, e.g. Make.Trigger.RecordCreated (repeatable)")
			f.StringVar(&o.schedule, "schedule-mode", "", "filter scheduled rules: once or repeat")
		}
		if op == "runs" {
			f.StringVar(&o.status, "status", "", "run status: RUNNING, SUCCESS, FAILED, SKIPPED or RETRYING")
			f.StringVar(&o.key, "key", "", "automation key (required)")
			_ = c.MarkFlagRequired("key")
			f.StringVar(&o.from, "from", "", "start time, inclusive (ISO 8601 with offset, e.g. 2026-01-01T00:00:00Z)")
			f.StringVar(&o.to, "to", "", "end of start-time range, exclusive (ISO 8601 with offset)")
		}
		if op == "run" || op == "runs" || op == "retry" || op == "replay" {
			run.AddCommand(c)
		} else {
			root.AddCommand(c)
		}
	}
	return root
}

func loadAutomation(file string) (map[string]any, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	return decodeAutomation(raw, false)
}

func decodeAutomation(raw []byte, jsonOnly bool) (map[string]any, error) {
	var def map[string]any
	var dec interface{ Decode(any) error }
	switch {
	case json.Valid(raw):
		j := json.NewDecoder(bytes.NewReader(raw))
		j.UseNumber()
		dec = j
	case jsonOnly:
		return nil, fmt.Errorf("--data-json expects one JSON object containing a complete Make.Automation definition")
	default:
		dec = yaml.NewDecoder(bytes.NewReader(raw))
	}
	if err := dec.Decode(&def); err != nil {
		return nil, fmt.Errorf("invalid automation definition: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("expected a single automation definition")
	}
	if key, ok := def["key"].(string); !ok || strings.TrimSpace(key) == "" || def["type"] != "Make.Automation" || def["properties"] == nil {
		return nil, fmt.Errorf("expected a complete Make.Automation definition with key and properties")
	}
	delete(def, "_notice")
	return def, nil
}

func (o *automationOptions) execute(cmd *cobra.Command, op string, args []string) error {
	if (op == "enable" || op == "retry" || op == "replay") && !o.confirm {
		return fmt.Errorf("review automation %s effects and pass --confirm", op)
	}
	if op == "retry" || op == "replay" {
		id, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != args[0] {
			return fmt.Errorf("provide a positive 64-bit run ID without leading zeros")
		}
		if !regexp.MustCompile("^[A-Za-z0-9_-]{8,80}$").MatchString(o.requestID) {
			return fmt.Errorf("provide --request-id (8-80 letters, digits, _ or -)")
		}
	}
	if o.output != "json" {
		return fmt.Errorf("use --output json")
	}
	if o.role != api.RoleProd && o.role != api.RoleBeta {
		return fmt.Errorf("specify --appRole prod or beta")
	}
	if (op == "list" || op == "runs") && (o.page < 1 || o.size < 1 || o.size > 100) {
		return fmt.Errorf("page must be positive and size must be 1–100")
	}
	appKey, err := appKeyFromFlagOrManifest(o.app)
	if err != nil {
		return err
	}
	client, err := newClientFromProfile(api.WithDebug(false, api.DebugText))
	if err != nil {
		return err
	}
	app, err := client.GetAutomationAppContext(cmd.Context(), appKey)
	if err != nil {
		return err
	}
	env := api.EnvProduction
	if app.Key != appKey {
		return fmt.Errorf("application lookup returned a different key")
	}
	if o.role == api.RoleBeta {
		env = api.EnvBeta
	}
	appKey, err = app.KeyForEnv(env)
	if err != nil && env == api.EnvBeta {
		return fmt.Errorf("%w; for production, specify --appRole prod", err)
	}
	if err != nil {
		return err
	}
	call := func(op string, b map[string]any) (json.RawMessage, error) {
		b["appKey"] = appKey
		return client.AutomationRequest(cmd.Context(), op, appKey, b)
	}
	var key string
	if len(args) > 0 {
		key = args[0]
	}
	resource := func() map[string]any { return map[string]any{"key": key, "type": "Make.Automation"} }
	get := func() (map[string]any, error) {
		raw, e := call("get", resource())
		if e != nil {
			return nil, e
		}
		var d map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if e := dec.Decode(&d); e != nil {
			return nil, e
		}
		if d["key"] != key || d["appKey"] != appKey {
			return nil, fmt.Errorf("definition does not match the requested application and key")
		}
		return d, nil
	}
	printData := func(data any) error { return writeJSONTo(cmd.OutOrStdout(), data) }
	switch op {
	case "retry", "replay":
		raw, e := call("run", map[string]any{"runId": key})
		if e != nil {
			return e
		}
		var detail struct {
			RecordReady bool
			Run         struct{ RunID, AppKey, Key, Status, TriggerSource string }
		}
		if json.Unmarshal(raw, &detail) != nil || !detail.RecordReady || detail.Run.RunID != key || detail.Run.AppKey != appKey || detail.Run.Key == "" {
			return fmt.Errorf("run not ready or outside requested app; inspect automation run get %s", key)
		}
		// The server checks FAILED after deduplication; a lost response may already have changed this run's status.
		b := map[string]any{"runId": key, "retryRequestId": o.requestID, "confirmUncertainOutcome": o.uncertain}
		if op == "replay" {
			switch detail.Run.TriggerSource {
			case "SCHEDULE", "BACKFILL", "MANUAL", "REPLAY":
			default:
				return fmt.Errorf("only scheduled tasks support replay")
			}
			b = map[string]any{"key": detail.Run.Key, "type": "Make.Automation", "triggerSource": "REPLAY", "replayOfRunId": key, "idempotencyKey": o.requestID}
		}
		result, e := call(op, b)
		if e != nil {
			return e
		}
		return printData(result)
	case "get":
		d, e := get()
		if e != nil {
			return e
		}
		return printData(d)
	case "runs", "list", "run":
		b := map[string]any{}
		if op == "run" {
			b["runId"] = key
		} else {
			b["pagination"] = map[string]int{"page": o.page, "size": o.size}
			for k, v := range map[string]string{"status": o.status, "key": o.key, "startedAtFrom": o.from, "startedAtTo": o.to, "keyword": o.keyword, "scheduleMode": o.schedule} {
				if v != "" {
					b[k] = v
				}
			}
			if len(o.triggers) > 0 {
				b["triggerTypes"] = o.triggers
			}
		}
		raw, e := call(op, b)
		if e != nil {
			return e
		}
		return printData(raw)
	}
	var want string
	var previous, submitted map[string]any
	if op == "enable" || op == "disable" {
		want = op + "d"
		b := resource()
		b["status"] = want
		if _, e := call("status", b); e != nil {
			return e
		}
	} else {
		var d map[string]any
		var e error
		if cmd.Flags().Changed("data-json") {
			d, e = decodeAutomation([]byte(o.dataJSON), true)
		} else {
			d, e = loadAutomation(o.file)
		}
		if e != nil {
			return e
		}
		if key != "" && key != d["key"] {
			return fmt.Errorf("definition key differs from requested automation")
		}
		key = d["key"].(string)
		if a, ok := d["appKey"]; ok && a != appKey {
			return fmt.Errorf("definition appKey differs from target application")
		}
		d["appKey"] = appKey
		action := op
		if op == "validate" {
			action = o.action
		}
		if action != "create" && action != "update" && action != "enable" {
			return fmt.Errorf("invalid validation action")
		}
		want = "disabled"
		if action == "update" {
			previous, e = get()
			if e != nil {
				return e
			}
			want, _ = previous["status"].(string)
			if want != "enabled" && want != "disabled" {
				return fmt.Errorf("cannot determine current status")
			}
		}
		if action == "enable" {
			want = "enabled"
		}
		_, explicit := d["status"]
		if explicit && action != "enable" {
			status, ok := d["status"].(string)
			if !ok || (status != "enabled" && status != "disabled") {
				return fmt.Errorf("status must be enabled or disabled")
			}
			want = status
		}
		if op == "create" && want == "enabled" && !o.confirm {
			return fmt.Errorf("pass --confirm to create an enabled automation")
		}
		d["status"] = want
		mode := "SAVE_DRAFT"
		if want == "enabled" {
			mode = "ENABLE_STRICT"
		}
		raw, e := call("validate", map[string]any{"key": key, "action": strings.ToUpper(action), "mode": mode, "automation": d})
		if e != nil {
			return e
		}
		var v struct{ Valid *bool }
		if e = json.Unmarshal(raw, &v); e != nil || v.Valid == nil {
			return fmt.Errorf("missing validation result")
		}
		if op == "validate" || !*v.Valid {
			if e := printData(raw); e != nil {
				return e
			}
			if !*v.Valid {
				return fmt.Errorf("automation validation failed; see diagnostics")
			}
			return nil
		}
		if op == "update" {
			var changed []string
			automationDiff("", previous, d, &changed)
			sort.Strings(changed)
			if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Changed paths:", strings.Join(changed, ", ")); err != nil {
				return err
			}
			if want == "enabled" && !o.confirm {
				return fmt.Errorf("review the definition, then pass --confirm to update the enabled rule")
			}
		}
		if op == "update" && !explicit {
			// The preliminary read is advisory; never write a stale status back.
			delete(d, "status")
		}
		if _, e = call(op, d); e != nil {
			return fmt.Errorf("%w; check automation get %s before retrying", e, key)
		}
		submitted = d
	}
	d, e := get()
	if e != nil {
		return fmt.Errorf("write accepted; read back %s before retrying: %w", key, e)
	}
	if op == "update" && submitted["status"] == nil {
		// An independent status change may have committed since the preliminary read.
		want, _ = d["status"].(string)
		if want != "enabled" && want != "disabled" {
			return fmt.Errorf("write accepted but status unknown; check automation get %s before retrying", key)
		}
	} else if d["status"] != want {
		return fmt.Errorf("write accepted but expected status %s not confirmed", want)
	}
	var defaults []string
	if submitted != nil && !confirmAutomationFields(submitted, d, &defaults) {
		return fmt.Errorf("write accepted but definition changes not confirmed; check automation get %s before retrying", key)
	}
	if len(defaults) > 0 {
		sort.Strings(defaults)
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "已确认生效，服务端自动补齐字段", strings.Join(defaults, ", ")); err != nil {
			return err
		}
	}
	return printData(map[string]any{"key": key, "appKey": appKey, "status": want})
}

// Compare editable fields, not server-owned metadata such as appID and createdAt.
func confirmAutomationFields(want, got map[string]any, defaults *[]string) bool {
	fields := func(d map[string]any) map[string]any {
		out := map[string]any{}
		for _, k := range []string{"name", "properties"} {
			if v, ok := d[k]; ok {
				out[k] = v
			}
		}
		if meta, ok := d["meta"].(map[string]any); ok && meta["version"] != nil {
			out["version"] = meta["version"]
		}
		return out
	}
	return confirmedValue("", fields(want), fields(got), false, defaults)
}

// 只比对显式字段。HTTP body 属于调用方数据，必须完整相等。
func confirmedValue(path string, want, got any, httpProperties bool, defaults *[]string) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return false
		}

		if httpProperties {
			// The HTTP payload belongs to the caller: even a null body differs from no body.
			body, sent := w["body"]
			actual, returned := g["body"]
			if sent != returned || (sent && !sameAutomationJSON(body, actual)) {
				return false
			}
		}
		for k, v := range w {
			if httpProperties && k == "body" {
				continue
			}
			actual, exists := g[k]

			isHTTPProperties := k == "properties" && w["type"] == "Make.Action.HTTP.Request" && strings.HasSuffix(path, "[]")
			if !exists || !confirmedValue(path+"."+k, v, actual, isHTTPProperties, defaults) {
				return false
			}
		}
		// 仅提示安全字段名，不回显服务端新增的任意值或用户定义键。
		for _, k := range []string{"timezone", "version", "updatedAt"} {
			if _, sent := w[k]; !sent && g[k] != nil {
				*defaults = append(*defaults, k)
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(w) != len(g) {
			return false
		}
		for i := range w {
			if !confirmedValue(path+"[]", w[i], g[i], false, defaults) {
				return false
			}
		}
		return true
	default:
		return sameAutomationJSON(want, got)
	}
}

func sameAutomationJSON(want, got any) bool {
	x, err := json.Marshal(want)
	y, err2 := json.Marshal(got)
	return err == nil && err2 == nil && bytes.Equal(x, y)
}

// Report paths, including removals, without printing old or new field values.
func automationDiff(path string, before, after any, changes *[]string) {
	if a, ok := before.(map[string]any); ok {
		if b, ok := after.(map[string]any); ok {
			keys := map[string]bool{}
			for k := range a {
				keys[k] = true
			}
			for k := range b {
				keys[k] = true
			}
			for k := range keys {
				next := k
				if path != "" {
					next = path + "." + k
				}
				x, old := a[k]
				y, newKey := b[k]
				if next == "meta.appID" && !newKey {
					continue
				}
				if old != newKey {
					*changes = append(*changes, next)
				} else {
					automationDiff(next, x, y, changes)
				}
			}
			return
		}
	}
	if a, ok := before.([]any); ok {
		if b, ok := after.([]any); ok && len(a) == len(b) {
			for i := range a {
				automationDiff(fmt.Sprintf("%s[%d]", path, i), a[i], b[i], changes)
			}
			return
		}
	}
	x, _ := json.Marshal(before)
	y, _ := json.Marshal(after)
	if !bytes.Equal(x, y) {
		*changes = append(*changes, path)
	}
}
