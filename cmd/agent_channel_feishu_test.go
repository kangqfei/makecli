package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
	"github.com/qfeius/makecli/internal/skillcontent"
	"github.com/spf13/cobra"
)

func runAgentWithRootFlags(t *testing.T, reply func(waveRequest) any, args ...string) (string, string, error) {
	t.Helper()
	agentCreateTestRoot(t, "https://example.invalid")
	prev := http.DefaultTransport
	defer func() { http.DefaultTransport = prev }()
	http.DefaultTransport = waveTransport(func(r *http.Request) (*http.Response, error) {
		w := waveRequest{path: strings.TrimPrefix(r.URL.Path, "/api/make/"), action: strings.TrimPrefix(r.Header.Get("X-Make-Target"), "MakeService.")}
		rawBytes, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, fmt.Errorf("read wave request body: %w", err)
		}
		w.raw = string(rawBytes)
		if err := json.Unmarshal(rawBytes, &w.body); err != nil {
			return nil, fmt.Errorf("decode wave request body: %w", err)
		}
		if r.Header.Get("X-Dry-Run") != "" || r.Method != "POST" {
			return nil, fmt.Errorf("wrong protocol: method=%s dryRun=%q", r.Method, r.Header.Get("X-Dry-Run"))
		}
		data := reply(w)
		if resp, ok := data.(*http.Response); ok {
			return resp, nil
		}
		if errVal, ok := data.(error); ok {
			return nil, errVal
		}
		return waveResponse(200, data, true), nil
	})
	root := &cobra.Command{Use: "makecli", SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().StringVar(&Context, "context", "", "test context")
	root.PersistentFlags().StringVar(&Profile, "profile", "default", "test profile")
	root.AddCommand(newAgentCmd())
	root.SetArgs(append([]string{"agent"}, args...))
	var out string
	var err error
	errOut := captureStderr(t, func() {
		out = captureStdout(t, func() { err = root.Execute() })
	})
	return out, errOut, err
}

const (
	unboundFeishuAgent = `{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev1","version":1},"plugins":[{"id":"b","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}]}`
	boundFeishuAgent   = `{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev2","version":2},"plugins":[{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_123","invocationMode":"message_requester","appSecret":"should-be-stripped","availabilityScope":{"mode":"all","memberIds":[],"departmentIds":[],"includeSubdepartments":false},"collectionPolicy":{"captureMode":"trigger_only"}},"bindingStatus":{"state":"active","feishuPublishState":"published"},"secretFields":{"/appSecret":{"configured":true}}}]}`
)

func TestAgentChannelFeishuEnableDisableAndConfig(t *testing.T) {
	// 1. Toggle existing feishu binding (enable/disable) preserves revision guard and never creates blank binding.
	var lastPatch map[string]any
	out, err := runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(waveAgent)
		case "agent/v1/agent/plugin-binding|UpdateResource":
			lastPatch = w.body
			return json.RawMessage(waveAgent)
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "disable", "demo", "--app", "shop", "--channel", "feishu", "--output", "json")
	if err != nil {
		t.Fatalf("channel disable feishu failed: %v", err)
	}
	if lastPatch["bindingId"] != "f" || lastPatch["enabled"] != false || lastPatch["expectedConfigVersionId"] != "rev" {
		t.Fatalf("unexpected disable patch: %+v", lastPatch)
	}
	if !strings.Contains(out, `"channel": "feishu"`) {
		t.Fatalf("unexpected output: %s", out)
	}

	// 2. Enable feishu when unbound must fail cleanly without writing.
	_, err = runWave(t, func(w waveRequest) any {
		if w.action != "GetResource" {
			t.Fatalf("unexpected write on unbound feishu enable: %+v", w)
		}
		return json.RawMessage(unboundFeishuAgent)
	}, "channel", "enable", "demo", "--app", "shop", "--channel", "feishu")
	if err == nil || !strings.Contains(err.Error(), "feishu register") {
		t.Fatalf("expected unbound feishu enable guidance error, got: %v", err)
	}

	// 2b. m-03: Duplicate channel_feishu bindings on enable/disable MUST report duplicate bindings, NOT unbound.
	dupFeishuAgent := `{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev2","version":2},"plugins":[{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_1"}},{"id":"f2","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_2"}}]}`
	_, err = runWave(t, func(w waveRequest) any {
		if w.action != "GetResource" {
			t.Fatalf("unexpected write on duplicate feishu bindings: %+v", w)
		}
		return json.RawMessage(dupFeishuAgent)
	}, "channel", "disable", "demo", "--app", "shop", "--channel", "feishu")
	if err == nil || !strings.Contains(err.Error(), "2 channel_feishu bindings") || strings.Contains(err.Error(), "no channel_feishu binding") {
		t.Fatalf("expected duplicate feishu bindings error, got: %v", err)
	}

	// 3. Config --dry-run returns updated non-secret policy projection without touching secrets (m-06).
	lastPatch = nil
	cfgOut, err := runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(boundFeishuAgent)
		case "agent/v1/agent/plugin-binding|UpdateResource":
			lastPatch = w.body
			return json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev2","version":2},"plugins":[{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_123","invocationMode":"message_requester","availabilityScope":{"mode":"partial","memberIds":["98765"],"departmentIds":["0","12345"],"includeSubdepartments":true},"collectionPolicy":{"captureMode":"continuous"}},"bindingStatus":{"state":"active","feishuPublishState":"published"}}]}`)
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "config", "demo", "--app", "shop",
		"--availability", "partial", "--department-ids", "0,12345", "--member-ids", "98765", "--include-subdepartments",
		"--capture-mode", "continuous", "--invocation-mode", "message_requester", "--dry-run", "--output", "json")
	if err != nil {
		t.Fatalf("feishu config failed: %v", err)
	}
	cfg, _ := lastPatch["config"].(map[string]any)
	if cfg["appId"] != "cli_123" {
		t.Fatalf("lost existing appId: %+v", cfg)
	}
	if _, leaked := cfg["appSecret"]; leaked {
		t.Fatalf("secret field must be stripped before patching: %+v", cfg)
	}
	scopeMap, _ := cfg["availabilityScope"].(map[string]any)
	if scopeMap["mode"] != "partial" || scopeMap["includeSubdepartments"] != true {
		t.Fatalf("unexpected availabilityScope: %+v", scopeMap)
	}
	policyMap, _ := cfg["collectionPolicy"].(map[string]any)
	if policyMap["captureMode"] != "continuous" {
		t.Fatalf("unexpected collectionPolicy: %+v", policyMap)
	}
	for _, want := range []string{`"captureMode": "continuous"`, `"dryRun": true`, `"configVersionId": "rev2"`, `"mode": "partial"`} {
		if !strings.Contains(cfgOut, want) {
			t.Fatalf("feishu config --dry-run JSON missing %s:\n%s", want, cfgOut)
		}
	}

	// 4. m-07: Only changing --enabled MUST omit config in BindingPatch.
	lastPatch = nil
	_, err = runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(boundFeishuAgent)
		case "agent/v1/agent/plugin-binding|UpdateResource":
			lastPatch = w.body
			return json.RawMessage(boundFeishuAgent)
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "config", "demo", "--app", "shop", "--enabled=false", "--output", "json")
	if err != nil {
		t.Fatalf("feishu config --enabled=false failed: %v", err)
	}
	if _, hasConfig := lastPatch["config"]; hasConfig {
		t.Fatalf("only --enabled changed, patch must omit config: %+v", lastPatch)
	}
	if lastPatch["enabled"] != false {
		t.Fatalf("expected enabled=false, got: %+v", lastPatch)
	}
}

func TestAgentChannelFeishuRegisterPollStateMachineAndSync(t *testing.T) {
	origSleep := feishuSleepFunc
	origBrowser := openBrowserFunc
	defer func() {
		feishuSleepFunc = origSleep
		openBrowserFunc = origBrowser
	}()
	feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return nil }

	// 1. Create on unbound agent with precheck URL selection + waiting precheck transitions -> completed.
	var openedURL string
	openBrowserFunc = func(u string) error { openedURL = u; return nil }
	polls := 0
	out, err := runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(unboundFeishuAgent)
		case "agent/v1/feishu-registration|CreateResource":
			if w.body["mode"] != api.FeishuRegistrationModeCreate || w.body["botName"] != "客服机器人" {
				t.Errorf("unexpected start body: %+v", w.body)
			}
			if w.body["receiveAllGroupMessages"] != true {
				t.Errorf("expected receiveAllGroupMessages=true, got %+v", w.body)
			}
			return map[string]any{
				"sessionId": "sess_qr_1", "verificationUrl": "https://open.feishu.cn/qr/direct",
				"qrVerificationUrl": "https://make.example.com/precheck/qr", "precheckEnabled": true,
				"expectedOrgName": "企飞科技", "userCode": "CODE-9", "expiresIn": 300, "pollInterval": 1,
			}
		case "agent/v1/feishu-registration|StatusResource":
			polls++
			switch polls {
			case 1:
				return map[string]any{"status": "waiting", "pollInterval": 1, "expectedOrgName": "企飞科技", "precheckStatus": "mismatch", "precheckMismatchOrg": "个人版", "precheckMismatchCount": 1}
			case 2:
				return map[string]any{"status": "waiting", "pollInterval": 1, "expectedOrgName": "企飞科技", "precheckStatus": "verified"}
			default:
				return map[string]any{
					"status": "completed", "appId": "cli_done_1", "feishuPublishState": "pending_approval",
					"steps": []map[string]any{{"key": "publish", "label": "提交审批", "status": "done"}},
				}
			}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop",
		"--bot-name", "客服机器人", "--availability", "all", "--capture-mode", "continuous", "--output", "json")
	if err != nil {
		t.Fatalf("feishu register failed: %v", err)
	}
	if openedURL != "https://make.example.com/precheck/qr" || polls != 3 {
		t.Fatalf("expected precheck launch URL & 3 polls, got url=%q polls=%d", openedURL, polls)
	}
	if !strings.Contains(out, `"appId": "cli_done_1"`) || !strings.Contains(out, `"feishuPublishState": "pending_approval"`) {
		t.Fatalf("unexpected register output: %s", out)
	}

	// 1b. R8/R9 Minor #3: Non-HTTPS or userinfo launch URL MUST NOT be auto-opened AND MUST NOT echo userinfo in stdout/stderr/table/JSON.
	for _, badLaunch := range []string{"http://open.feishu.cn/qr/insecure", "file:///etc/passwd", "https://user:secretpass99@open.feishu.cn/qr/1"} {
		openedBad := false
		openBrowserFunc = func(string) error { openedBad = true; return nil }
		outNoWait, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(unboundFeishuAgent)
			case "agent/v1/feishu-registration|CreateResource":
				return map[string]any{"sessionId": "sess_badurl", "verificationUrl": badLaunch, "expiresIn": 300, "pollInterval": 1}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "feishu", "register", "demo", "--app", "shop", "--no-wait", "--output", "table")
		if err != nil {
			t.Fatalf("register --no-wait with bad launch URL %q failed unexpectedly: %v", badLaunch, err)
		}
		if strings.Contains(outNoWait, "secretpass99") {
			t.Fatalf("table output leaked userinfo from unsafe launch URL: %s", outNoWait)
		}
		outNoWaitJSON, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(unboundFeishuAgent)
			case "agent/v1/feishu-registration|CreateResource":
				return map[string]any{"sessionId": "sess_badurl", "verificationUrl": badLaunch, "expiresIn": 300, "pollInterval": 1}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "feishu", "register", "demo", "--app", "shop", "--no-wait", "--output", "json")
		if err != nil {
			t.Fatalf("register --no-wait json with bad launch URL %q failed unexpectedly: %v", badLaunch, err)
		}
		if strings.Contains(outNoWaitJSON, "secretpass99") {
			t.Fatalf("json output leaked userinfo from unsafe launch URL: %s", outNoWaitJSON)
		}

		_, err = runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(unboundFeishuAgent)
			case "agent/v1/feishu-registration|CreateResource":
				return map[string]any{"sessionId": "sess_badurl", "verificationUrl": badLaunch, "expiresIn": 300, "pollInterval": 1}
			case "agent/v1/feishu-registration|StatusResource":
				return map[string]any{"status": "completed", "appId": "cli_ok", "feishuPublishState": "published"}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "feishu", "register", "demo", "--app", "shop", "--output", "json")
		if err != nil {
			t.Fatalf("register with bad launch URL %q failed unexpectedly: %v", badLaunch, err)
		}
		if openedBad {
			t.Fatalf("openBrowserFunc must NOT be invoked for unsafe launch URL %q", badLaunch)
		}
	}
	if safe := safeDisplayFeishuURL("https://user:secretpass99@open.feishu.cn/qr/1"); strings.Contains(safe, "secretpass99") {
		t.Fatalf("safeDisplayFeishuURL leaked userinfo: %s", safe)
	}
	openBrowserFunc = func(u string) error { openedURL = u; return nil }

	// 2. --no-wait returns start response with precheck fields without polling.
	noWaitOut, err := runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(unboundFeishuAgent)
		case "agent/v1/feishu-registration|CreateResource":
			return map[string]any{
				"sessionId": "sess_nowait", "verificationUrl": "https://open.feishu.cn/qr/1",
				"qrVerificationUrl": "https://make.example.com/qr/1", "precheckEnabled": true, "expectedOrgName": "企飞科技",
				"expiresIn": 300, "pollInterval": 3,
			}
		default:
			t.Fatalf("unexpected request on --no-wait: %+v", w)
			return nil
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--no-wait", "--no-open-browser", "--output", "json")
	if err != nil || !strings.Contains(noWaitOut, `"qrVerificationUrl": "https://make.example.com/qr/1"`) {
		t.Fatalf("feishu register --no-wait failed: out=%s err=%v", noWaitOut, err)
	}

	// 3. --session-id resumes polling without calling CreateResource or GetResource.
	resumeOut, err := runWave(t, func(w waveRequest) any {
		if w.path != "agent/v1/feishu-registration" || w.action != "StatusResource" {
			t.Fatalf("resume must only call StatusResource, got %+v", w)
		}
		if w.body["sessionId"] != "freg_resume_1" {
			t.Errorf("unexpected sessionId: %+v", w.body)
		}
		return map[string]any{"status": "completed", "appId": "cli_resumed", "feishuPublishState": "published"}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_resume_1", "--output", "json")
	if err != nil || !strings.Contains(resumeOut, `"appId": "cli_resumed"`) {
		t.Fatalf("resume failed: out=%s err=%v", resumeOut, err)
	}

	// 4. M-08 / Major #2 CLI half: Existing binding blocks default create; --replace inherits existing partial/continuous policies when omitted; upgrade_scopes omits policy fields.
	_, err = runWave(t, func(w waveRequest) any {
		if w.action != "GetResource" {
			t.Fatalf("should fail before CreateResource on existing binding: %+v", w)
		}
		return json.RawMessage(boundFeishuAgent)
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--no-wait")
	if err == nil || !strings.Contains(err.Error(), "--replace") {
		t.Fatalf("expected existing binding guard error, got: %v", err)
	}

	partialContinuousAgent := `{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev3","version":3},"plugins":[{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_123","invocationMode":"message_requester","availabilityScope":{"mode":"partial","memberIds":["1001"],"departmentIds":["0"],"includeSubdepartments":true},"collectionPolicy":{"captureMode":"continuous"}},"bindingStatus":{"state":"active"}}]}`
	var replaceReq map[string]any
	_, err = runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(partialContinuousAgent)
		case "agent/v1/feishu-registration|CreateResource":
			replaceReq = w.body
			return map[string]any{"sessionId": "sess_rep", "verificationUrl": "https://open.feishu.cn/qr/rep", "expiresIn": 300, "pollInterval": 2}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--no-wait", "--output", "json")
	if err != nil || replaceReq["replacingAppId"] != "cli_123" || replaceReq["receiveAllGroupMessages"] != true {
		t.Fatalf("expected --replace to inherit partial/continuous policy, got req=%+v err=%v", replaceReq, err)
	}
	if repScope, _ := replaceReq["availabilityScope"].(map[string]any); repScope["mode"] != "partial" {
		t.Fatalf("expected --replace to inherit partial availabilityScope, got %+v", repScope)
	}

	// Explicit --replace --availability partial updates partial scope without leaking into all; explicit --availability all switches to all.
	replaceReq = nil
	_, err = runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(partialContinuousAgent)
		case "agent/v1/feishu-registration|CreateResource":
			replaceReq = w.body
			return map[string]any{"sessionId": "sess_rep_partial", "verificationUrl": "https://open.feishu.cn/qr/rep2", "expiresIn": 300, "pollInterval": 2}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--replace",
		"--availability", "partial", "--member-ids", "2002", "--include-subdepartments=false", "--no-wait", "--output", "json")
	if err != nil {
		t.Fatalf("explicit partial --replace failed: %v", err)
	}
	if repScope, _ := replaceReq["availabilityScope"].(map[string]any); repScope["mode"] != "partial" || repScope["includeSubdepartments"] != false {
		t.Fatalf("expected updated partial scope with includeSubdepartments=false, got %+v", repScope)
	}

	replaceReq = nil
	_, err = runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(partialContinuousAgent)
		case "agent/v1/feishu-registration|CreateResource":
			replaceReq = w.body
			return map[string]any{"sessionId": "sess_rep_all", "verificationUrl": "https://open.feishu.cn/qr/rep3", "expiresIn": 300, "pollInterval": 2}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--availability", "all", "--no-wait", "--output", "json")
	if err != nil {
		t.Fatalf("explicit all --replace failed: %v", err)
	}
	if repScope, _ := replaceReq["availabilityScope"].(map[string]any); repScope["mode"] != "all" || repScope["includeSubdepartments"] != false {
		t.Fatalf("expected explicit all scope, got %+v", repScope)
	}

	// --replace --with-agent-token inherits fixed_agent_member without repeating --invocation-mode, and rejects whitespace-only Agent Token.
	origRun := runSecureInputFunc
	defer func() { runSecureInputFunc = origRun }()
	fixedMemberAgent := `{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev4","version":4},"plugins":[{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_123","invocationMode":"fixed_agent_member","availabilityScope":{"mode":"all","memberIds":[],"departmentIds":[],"includeSubdepartments":false},"collectionPolicy":{"captureMode":"trigger_only"}},"bindingStatus":{"state":"active"},"secretFields":{"/agentToken":{"configured":true}}}]}`
	replaceReq = nil
	runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
		return onSubmit(ctx, map[string]string{"agentToken": "  at-replaced-token  "})
	}
	_, err = runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(fixedMemberAgent)
		case "agent/v1/feishu-registration|CreateResource":
			replaceReq = w.body
			return map[string]any{"sessionId": "sess_rep_tok", "verificationUrl": "https://open.feishu.cn/qr/tok", "expiresIn": 300, "pollInterval": 2}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--with-agent-token", "--no-wait", "--no-open-browser", "--output", "json")
	if err != nil || replaceReq["invocationMode"] != "fixed_agent_member" || replaceReq["agentToken"] != "at-replaced-token" {
		t.Fatalf("expected inherited fixed_agent_member --replace --with-agent-token to succeed, got req=%+v err=%v", replaceReq, err)
	}

	// --replace --with-agent-token on a message_requester binding without --invocation-mode fails cleanly before opening secure input.
	uiOpenedOnWrongMode := false
	runSecureInputFunc = func(context.Context, secureinput.SessionSpec, secureinput.SessionReady, secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
		uiOpenedOnWrongMode = true
		return secureinput.SubmitResult{}, nil
	}
	_, err = runWave(t, func(w waveRequest) any {
		if w.action != "GetResource" {
			t.Fatalf("unexpected write when inherited mode != fixed_agent_member: %+v", w)
		}
		return json.RawMessage(boundFeishuAgent)
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--with-agent-token", "--no-wait")
	if err == nil || !strings.Contains(err.Error(), "fixed_agent_member") || uiOpenedOnWrongMode {
		t.Fatalf("expected inherited mode mismatch error before UI, got uiOpened=%v err=%v", uiOpenedOnWrongMode, err)
	}

	// Whitespace-only Agent Token returns retryable ValidationError without calling CreateResource.
	runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
		return onSubmit(ctx, map[string]string{"agentToken": "   \t  "})
	}
	_, err = runWave(t, func(w waveRequest) any {
		if w.action != "GetResource" {
			t.Fatalf("whitespace-only agentToken must not call CreateResource: %+v", w)
		}
		return json.RawMessage(fixedMemberAgent)
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--with-agent-token", "--no-wait", "--no-open-browser")
	var regValErr *secureinput.ValidationError
	if !errors.As(err, &regValErr) {
		t.Fatalf("expected retryable ValidationError for whitespace-only agentToken, got: %v", err)
	}

	var upgradeReq map[string]any
	_, err = runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(boundFeishuAgent)
		case "agent/v1/feishu-registration|CreateResource":
			upgradeReq = w.body
			return map[string]any{"sessionId": "sess_upg", "verificationUrl": "https://open.feishu.cn/qr/upg", "expiresIn": 300, "pollInterval": 2}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--mode", "upgrade_scopes", "--no-wait", "--output", "json")
	if err != nil || upgradeReq["targetAppId"] != "cli_123" {
		t.Fatalf("upgrade_scopes failed: req=%+v err=%v", upgradeReq, err)
	}
	if _, hasScope := upgradeReq["availabilityScope"]; hasScope {
		t.Fatalf("upgrade_scopes must not send creation policy fields: %+v", upgradeReq)
	}

	// 5. Table-driven terminal error states & app_id_mismatch classification (m-05).
	for _, tc := range []struct {
		name     string
		pollResp map[string]any
		wantText string
	}{
		{"denied", map[string]any{"status": "denied", "message": "user rejected"}, "denied"},
		{"expired", map[string]any{"status": "expired", "message": "qr expired"}, "expired"},
		{"tenant mismatch org", map[string]any{"status": "tenant_mismatch", "expectedOrgName": "A公司", "actualOrgName": "B公司"}, "tenant mismatch"},
		{"app_id_mismatch", map[string]any{"status": "tenant_mismatch", "errorCode": "app_id_mismatch", "appId": "cli_other", "message": "wrong app"}, "feishu app mismatch"},
	} {
		t.Run("poll_"+tc.name, func(t *testing.T) {
			_, err := runWave(t, func(w waveRequest) any {
				return tc.pollResp
			}, "channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_err_1")
			if err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("expected %q, got: %v", tc.wantText, err)
			}
		})
	}

	// 6. m-04 / T-06: Timeout, cancel, HTTP error, and pending_config next-step output with real CLI --context/--profile flags.
	t.Run("poll completed pending_config prints sync next-step with context and profile", func(t *testing.T) {
		out, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
			return map[string]any{
				"status": "completed", "appId": "cli_pc", "feishuPublishState": "pending_config",
				"steps": []map[string]any{{"key": "config", "label": "配置回调", "status": "pending"}},
			}
		}, "channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_pc_1", "--context", "dev", "--profile", "dev-team", "--output", "table")
		if err != nil || !strings.Contains(out, "feishu sync demo --app shop --context dev --profile dev-team") {
			t.Fatalf("expected pending_config sync hint with context/profile, got out=%s err=%v", out, err)
		}
	})

	t.Run("poll transient HTTP error preserves sessionId, context, and profile in commandErrorContext", func(t *testing.T) {
		_, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
			return waveResponse(503, map[string]any{"reason": "service_unavailable"}, false)
		}, "channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_http_503", "--context", "dev", "--profile", "dev-team")
		ctxErr := mergeCommandErrorContext(err)
		wantHint := "makecli agent channel feishu register demo --app shop --session-id freg_http_503 --context dev --profile dev-team"
		if ctxErr == nil || ctxErr.SessionID != "freg_http_503" || ctxErr.RecoveryHint != wantHint {
			t.Fatalf("expected structured sessionId recovery context %q on poll 503, got ctx=%+v err=%v", wantHint, ctxErr, err)
		}
	})

	t.Run("poll timeout preserves sessionId, context, profile and exits 124", func(t *testing.T) {
		feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return context.DeadlineExceeded }
		defer func() { feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return nil } }()
		_, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
			return map[string]any{"status": "waiting", "pollInterval": 1}
		}, "channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_to_1", "--context", "dev", "--profile", "dev-team")
		wantHint := "makecli agent channel feishu register demo --app shop --session-id freg_to_1 --context dev --profile dev-team"
		if err == nil || !strings.Contains(err.Error(), wantHint) || ExitCode(err) != 124 {
			t.Fatalf("expected timeout exit 124 with %q, got err=%v exit=%d", wantHint, err, ExitCode(err))
		}
	})

	t.Run("poll cancel preserves sessionId and exits 130", func(t *testing.T) {
		feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return context.Canceled }
		defer func() { feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return nil } }()
		_, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
			return map[string]any{"status": "waiting", "pollInterval": 1}
		}, "channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_cancel_1", "--context", "dev")
		if err == nil || !strings.Contains(err.Error(), "freg_cancel_1") || !strings.Contains(err.Error(), "--context dev") || ExitCode(err) != 130 {
			t.Fatalf("expected cancel exit 130 with sessionId and context, got err=%v exit=%d", err, ExitCode(err))
		}
	})

	t.Run("feishu register launch tip reminds desktop browser and formal org alignment and strips ansi and control chars", func(t *testing.T) {
		tipWithOrg := formatFeishuLaunchTip("Make\x1b[31m团队\u202e\n")
		if !strings.Contains(tipWithOrg, "手机飞书") || !strings.Contains(tipWithOrg, "open.feishu.cn") || !strings.Contains(tipWithOrg, "正式企业") || !strings.Contains(tipWithOrg, "Make团队") {
			t.Fatalf("unexpected launch tip with org: %q", tipWithOrg)
		}
		if strings.ContainsAny(tipWithOrg, "\x1b\n\r\u202e") || strings.Contains(tipWithOrg, "[31m") {
			t.Fatalf("launch tip leaked ANSI/BiDi/control chars: %q", tipWithOrg)
		}
		tipGeneric := formatFeishuLaunchTip("   ")
		if !strings.Contains(tipGeneric, "手机飞书") || !strings.Contains(tipGeneric, "open.feishu.cn") || !strings.Contains(tipGeneric, "目标正式企业") {
			t.Fatalf("unexpected generic launch tip: %q", tipGeneric)
		}
	})

	// 7. Sync provision test.
	syncOut, err := runWave(t, func(w waveRequest) any {
		if w.path != "agent/v1/feishu-registration/provision" || w.action != "CreateResource" {
			t.Fatalf("unexpected sync request: %+v", w)
		}
		return map[string]any{"feishuPublishState": "published", "message": "已发布"}
	}, "channel", "feishu", "sync", "demo", "--app", "shop", "--output", "json")
	if err != nil || !strings.Contains(syncOut, `"feishuPublishState": "published"`) {
		t.Fatalf("feishu sync failed: out=%s err=%v", syncOut, err)
	}
}

func TestAgentChannelFeishuCredentialBoundAndManualBindMatrix(t *testing.T) {
	origRun := runSecureInputFunc
	defer func() { runSecureInputFunc = origRun }()

	// 1. Existing legacy binding (omits invocationMode) defaults to fixed_agent_member (4 fields incl. agentToken, m-08).
	t.Run("legacy bound update includes agentToken and rejects manual-bind flags", func(t *testing.T) {
		var capturedSpec secureinput.SessionSpec
		runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			capturedSpec = spec
			return onSubmit(ctx, map[string]string{
				"appSecret":  "new-feishu-secret-val",
				"encryptKey": "new-encrypt-key-val",
			})
		}

		var credReq map[string]any
		out, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(waveAgent)
			case "agent/v1/feishu-registration/credential|UpdateResource":
				credReq = w.body
				return map[string]any{"syncedToFeishu": true, "feishuPublishState": "published"}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--no-open-browser", "--output", "json")
		if err != nil {
			t.Fatalf("feishu credential update failed: %v", err)
		}
		if !capturedSpec.RequireAny || len(capturedSpec.Fields) != 4 || capturedSpec.Fields[0].MaxRunes != 512 || capturedSpec.Fields[3].MaxRunes != 2048 {
			t.Fatalf("unexpected legacy secure input spec: %+v", capturedSpec.Fields)
		}
		if credReq["appSecret"] != "new-feishu-secret-val" || credReq["bindingId"] != "f" {
			t.Fatalf("unexpected credential payload: %+v", credReq)
		}
		if strings.Contains(out, "new-feishu-secret-val") || !strings.Contains(out, `"syncedToFeishu": true`) {
			t.Fatalf("unexpected credential output: %s", out)
		}

		// Passing --app-id or --capture-mode on already-bound agent must fail fast before opening form (M-10).
		_, err = runWave(t, func(w waveRequest) any {
			return json.RawMessage(boundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_different")
		if err == nil || !strings.Contains(err.Error(), "--app-id cannot be used") {
			t.Fatalf("expected --app-id rejection on bound agent, got: %v", err)
		}
		_, err = runWave(t, func(w waveRequest) any {
			return json.RawMessage(boundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--capture-mode", "continuous")
		if err == nil || !strings.Contains(err.Error(), "--capture-mode cannot be used") {
			t.Fatalf("expected --capture-mode rejection on bound agent, got: %v", err)
		}
	})

	// 2. Existing message_requester binding displays 3 fields (excludes agentToken).
	t.Run("message_requester bound update shows 3 fields", func(t *testing.T) {
		var capturedSpec secureinput.SessionSpec
		runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			capturedSpec = spec
			return onSubmit(ctx, map[string]string{"appSecret": "rot-secret"})
		}
		_, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(boundFeishuAgent)
			case "agent/v1/feishu-registration/credential|UpdateResource":
				return map[string]any{"syncedToFeishu": true, "feishuPublishState": "published"}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--no-open-browser", "--output", "json")
		if err != nil || len(capturedSpec.Fields) != 3 {
			t.Fatalf("expected 3 fields for message_requester, got len=%d err=%v", len(capturedSpec.Fields), err)
		}
	})

	// 3. T-05: Unbound manual initial binding matrix (M-09, M-10, guardRevision, PatchBindingContext).
	t.Run("unbound manual initial bind enforces Complete() required fields and guardRevision", func(t *testing.T) {
		// 3a. Unbound without --app-id fails with guidance.
		_, err := runWave(t, func(w waveRequest) any {
			return json.RawMessage(unboundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop")
		if err == nil || !strings.Contains(err.Error(), "--app-id") {
			t.Fatalf("expected --app-id guidance error, got: %v", err)
		}

		// 3b. Unbound with --binding rejected before form.
		_, err = runWave(t, func(w waveRequest) any {
			return json.RawMessage(unboundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--binding", "b1", "--app-id", "cli_new")
		if err == nil || !strings.Contains(err.Error(), "--binding cannot be used") {
			t.Fatalf("expected --binding rejection on unbound agent, got: %v", err)
		}

		// 3c. Missing configVersion.id fails guardRevision BEFORE opening form.
		uiOpened := false
		runSecureInputFunc = func(context.Context, secureinput.SessionSpec, secureinput.SessionReady, secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			uiOpened = true
			return secureinput.SubmitResult{}, nil
		}
		_, err = runWave(t, func(w waveRequest) any {
			return json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","plugins":[]}`)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_new")
		if err == nil || !strings.Contains(err.Error(), "configVersion.id") || uiOpened {
			t.Fatalf("expected guardRevision failure before UI, got uiOpened=%v err=%v", uiOpened, err)
		}

		// 3d. Enabled manual bind with --fields omitting required encryptKey/verificationToken fails fast (M-09).
		_, err = runWave(t, func(w waveRequest) any {
			return json.RawMessage(unboundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_new", "--fields", "appSecret")
		if err == nil || !strings.Contains(err.Error(), "encryptKey") || !strings.Contains(err.Error(), "verificationToken") {
			t.Fatalf("expected missing required fields error, got: %v", err)
		}

		// 3e. Enabled fixed_agent_member manual bind requires all 4 fields and sends PatchBindingContext.
		var capturedSpec secureinput.SessionSpec
		var patchBody map[string]any
		runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			capturedSpec = spec
			return onSubmit(ctx, map[string]string{
				"appSecret":         "sec-1",
				"encryptKey":        "enc-1",
				"verificationToken": "vt-1",
				"agentToken":        "at-1",
			})
		}
		out, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(unboundFeishuAgent)
			case "agent/v1/agent/plugin-binding|UpdateResource":
				patchBody = w.body
				return json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev2","version":2},"plugins":[{"id":"f_new","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_new","invocationMode":"fixed_agent_member","availabilityScope":{"mode":"all","memberIds":[],"departmentIds":[],"includeSubdepartments":false},"collectionPolicy":{"captureMode":"trigger_only"}},"bindingStatus":{"state":"active"}}]}`)
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "feishu", "credential", "demo", "--app", "shop",
			"--app-id", "cli_new", "--invocation-mode", "fixed_agent_member", "--no-open-browser", "--output", "json")
		if err != nil {
			t.Fatalf("manual initial bind failed: %v", err)
		}
		if capturedSpec.RequireAny || len(capturedSpec.Fields) != 4 {
			t.Fatalf("expected 4 required fields on fixed_agent_member bind, got: %+v", capturedSpec)
		}
		for _, f := range capturedSpec.Fields {
			if !f.Required {
				t.Errorf("field %q must be Required=true on enabled fixed_agent_member bind", f.Name)
			}
		}
		if patchBody["expectedConfigVersionId"] != "rev1" || patchBody["pluginKey"] != "channel_feishu" || patchBody["enabled"] != true {
			t.Fatalf("unexpected manual bind patch: %+v", patchBody)
		}
		if strings.Contains(out, "sec-1") || !strings.Contains(out, `"appId": "cli_new"`) {
			t.Fatalf("unexpected manual bind output: %s", out)
		}

		// 3f. Draft mode (--enabled=false) allows partial fields and reports missing fields with context/profile flags.
		runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			capturedSpec = spec
			return onSubmit(ctx, map[string]string{"appSecret": "draft-sec"})
		}
		draftOut, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(unboundFeishuAgent)
			case "agent/v1/agent/plugin-binding|UpdateResource":
				return json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev2","version":2},"plugins":[{"id":"f_draft","pluginKey":"channel_feishu","enabled":false,"config":{"appId":"cli_draft"},"bindingStatus":{"state":"incomplete","missing":["encryptKey","verificationToken"]}}]}`)
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_draft", "--enabled=false", "--fields", "appSecret", "--no-open-browser", "--context", "dev", "--profile", "dev-team", "--output", "table")
		if err != nil || !capturedSpec.RequireAny || !strings.Contains(draftOut, "missing fields") || !strings.Contains(draftOut, "feishu credential demo --app shop --context dev --profile dev-team") {
			t.Fatalf("draft manual bind failed: RequireAny=%v out=%s err=%v", capturedSpec.RequireAny, draftOut, err)
		}

		// 3g. Malformed channel_feishu binding (empty id) fails explicitly instead of entering unbound branch (M-10).
		_, err = runWave(t, func(w waveRequest) any {
			return json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev1","version":1},"plugins":[{"id":"","pluginKey":"channel_feishu","enabled":true,"config":{}}]}`)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_new")
		if err == nil || !strings.Contains(err.Error(), "malformed channel_feishu binding") {
			t.Fatalf("expected malformed binding error, got: %v", err)
		}

		// 3h. Major #4: Whitespace-only values on Feishu required / RequireAny fields return retryable ValidationError without writing.
		runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			return onSubmit(ctx, map[string]string{
				"appSecret":         "   ",
				"encryptKey":        "enc-ok",
				"verificationToken": "vt-ok",
			})
		}
		_, err = runWave(t, func(w waveRequest) any {
			if w.action != "GetResource" {
				t.Fatalf("whitespace-only required field must not send PatchBinding: %+v", w)
			}
			return json.RawMessage(unboundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_ws", "--no-open-browser")
		var valErr *secureinput.ValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("expected retryable ValidationError for whitespace-only required field, got: %v", err)
		}

		// Whitespace-only on existing binding credential update must also return retryable ValidationError.
		runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			return onSubmit(ctx, map[string]string{"appSecret": "   \t  "})
		}
		_, err = runWave(t, func(w waveRequest) any {
			if w.action != "GetResource" {
				t.Fatalf("whitespace-only update must not send UpdateFeishuCredentials: %+v", w)
			}
			return json.RawMessage(boundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--no-open-browser")
		if !errors.As(err, &valErr) {
			t.Fatalf("expected retryable ValidationError for whitespace-only bound update, got: %v", err)
		}

		// Whitespace-only on draft manual bind (--enabled=false, RequireAny=true) must also return retryable ValidationError.
		runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			return onSubmit(ctx, map[string]string{"appSecret": "   \t  "})
		}
		_, err = runWave(t, func(w waveRequest) any {
			if w.action != "GetResource" {
				t.Fatalf("whitespace-only draft bind must not send PatchBinding: %+v", w)
			}
			return json.RawMessage(unboundFeishuAgent)
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_draft_ws", "--enabled=false", "--fields", "appSecret", "--no-open-browser")
		if !errors.As(err, &valErr) {
			t.Fatalf("expected retryable ValidationError for whitespace-only draft bind, got: %v", err)
		}
	})
}

func TestAgentChannelFeishuValidationOffline(t *testing.T) {
	bad := [][]string{
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "partial"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "all", "--member-ids", "123"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "all", "--include-subdepartments"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "all", "--include-subdepartments=false"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--member-ids", "123"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--include-subdepartments"},
		// R3 Major #1: --replace with partial-only scope flags MUST NOT fall back to default availability=all!
		{"channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--include-subdepartments"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--include-subdepartments=false"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--member-ids="},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--department-ids="},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--replace", "--member-ids", "1001"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "partial", "--member-ids", "0"},
		// m-01: int64 overflow (> 9223372036854775807) rejected locally!
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "partial", "--member-ids", "9223372036854775808"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "partial", "--department-ids", "9999999999999999999"},
		// m-02: botName > 120 runes, botDesc > 300 runes rejected locally!
		{"channel", "feishu", "register", "demo", "--app", "shop", "--bot-name", strings.Repeat("字", 121)},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--bot-desc", strings.Repeat("述", 301)},
		// m-03: blank --session-id or conflicting create flags rejected locally!
		{"channel", "feishu", "register", "demo", "--app", "shop", "--session-id", ""},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_1", "--bot-name", "conflict"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "freg_1", "--no-wait"},
		// M-08: upgrade_scopes rejects creation-only policy flags!
		{"channel", "feishu", "register", "demo", "--app", "shop", "--mode", "upgrade_scopes", "--bot-name", "bad"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--mode", "upgrade_scopes", "--capture-mode", "continuous"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--capture-mode", "bad"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--with-agent-token"},
		{"channel", "feishu", "config", "demo", "--app", "shop"},
		{"channel", "feishu", "config", "demo", "--app", "shop", "--availability", "all", "--include-subdepartments=false"},
		{"channel", "feishu", "config", "demo", "--app", "shop", "--availability", "all", "--member-ids="},
		{"channel", "feishu", "credential", "demo", "--app", "shop", "--fields", "unknown"},
		{"channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", ""},
		{"channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_1", "--include-subdepartments"},
		{"channel", "feishu", "credential", "demo", "--app", "shop", "--app-id", "cli_1", "--member-ids", "1001"},
	}
	for _, args := range bad {
		hits := 0
		_, err := runWave(t, func(w waveRequest) any {
			hits++
			return map[string]any{}
		}, args...)
		if err == nil {
			t.Errorf("args %v: expected offline validation error", args)
		}
		if hits != 0 {
			t.Errorf("args %v: made %d network requests before failing", args, hits)
		}
	}

	// m-02: config with --include-subdepartments alone directly guides toward explicit --availability partial.
	_, cfgScopeErr := runWave(t, func(w waveRequest) any {
		t.Fatalf("unexpected network call on invalid config scope flags: %+v", w)
		return nil
	}, "channel", "feishu", "config", "demo", "--app", "shop", "--include-subdepartments")
	if cfgScopeErr == nil || !strings.Contains(cfgScopeErr.Error(), "explicit --availability partial") {
		t.Fatalf("expected explicit --availability partial error, got: %v", cfgScopeErr)
	}

	// Verify max int64 (9223372036854775807) is accepted cleanly.
	sc, err := buildAvailabilityScope("partial", []string{"9223372036854775807"}, []string{"0"}, true)
	if err != nil || len(sc.MemberIDs) != 1 || sc.MemberIDs[0] != "9223372036854775807" {
		t.Fatalf("expected max int64 accepted, got sc=%+v err=%v", sc, err)
	}
}

// splitShellExample splits a simple documented CLI example line (handling double-quoted tokens and $REV/$ID placeholders).
func splitShellExample(line string) []string {
	var args []string
	var cur strings.Builder
	inQuote := false
	for _, r := range line {
		switch {
		case r == '"':
			inQuote = !inQuote
		case r == ' ' && !inQuote:
			if cur.Len() > 0 {
				args = append(args, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		args = append(args, cur.String())
	}
	for i := range args {
		switch args[i] {
		case "$REV":
			args[i] = "rev1"
		case "$ID":
			args[i] = "f1"
		case "$CTX":
			args[i] = "dev"
		case "$PROFILE":
			args[i] = "default"
		}
	}
	return args
}

func TestAgentChannelFeishuTerminalSanitization(t *testing.T) {
	origSleep := feishuSleepFunc
	origBrowser := openBrowserFunc
	origRun := runSecureInputFunc
	defer func() {
		feishuSleepFunc = origSleep
		openBrowserFunc = origBrowser
		runSecureInputFunc = origRun
	}()
	feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return nil }
	openBrowserFunc = func(string) error { return nil }

	assertSanitized := func(t *testing.T, label, text string) {
		t.Helper()
		for _, bad := range []string{"\x1b", "[31m", "\u2028", "\u2029", "\u202e", "\x07"} {
			if strings.Contains(text, bad) {
				t.Fatalf("%s leaked unsafe sequence %q in:\n%s", label, bad, text)
			}
		}
	}

	dirty := "企飞\x1b[31m正式\u202e企业\u2028\x1b]8;;https://evil.example\x07链接\x1b]8;;\x07"

	// 1. --no-wait --output table sanitizes ExpectedOrgName, UserCode, SessionID.
	noWaitOut, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(unboundFeishuAgent)
		case "agent/v1/feishu-registration|CreateResource":
			return map[string]any{
				"sessionId":         "sess_\x1b[31m1\u202e",
				"verificationUrl":   "https://open.feishu.cn/qr/1",
				"qrVerificationUrl": "https://make.example.com/precheck/1",
				"precheckEnabled":   true,
				"expectedOrgName":   dirty,
				"userCode":          "CODE\x1b[31m-9\u2028X",
				"expiresIn":         300,
				"pollInterval":      1,
			}
		default:
			return errors.New("unexpected: " + w.path)
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--no-wait", "--no-open-browser", "--context", "dev", "--output", "table")
	if err != nil {
		t.Fatalf("--no-wait table failed: %v", err)
	}
	assertSanitized(t, "--no-wait table", noWaitOut)
	if !strings.Contains(noWaitOut, "企飞正式企业 链接") || !strings.Contains(noWaitOut, "CODE-9 X") {
		t.Fatalf("--no-wait table missing sanitized content:\n%s", noWaitOut)
	}

	// 2. Waiting precheck_mismatch stderr + completed table + steps sanitize all remote fields.
	polls := 0
	compOut, compErrOut, err := runAgentWithRootFlags(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(unboundFeishuAgent)
		case "agent/v1/feishu-registration|CreateResource":
			return map[string]any{
				"sessionId":       "sess_poll_1",
				"verificationUrl": "https://open.feishu.cn/qr/2",
				"precheckEnabled": true,
				"expectedOrgName": dirty,
				"userCode":        "UC\x1b[31m-1",
				"expiresIn":       300,
				"pollInterval":    1,
			}
		case "agent/v1/feishu-registration|StatusResource":
			polls++
			if polls == 1 {
				return map[string]any{
					"status":                "waiting",
					"pollInterval":          1,
					"expectedOrgName":       dirty,
					"precheckStatus":        "mismatch",
					"precheckMismatchOrg":   "错误\x1b[31m租户\u202e\u2029",
					"precheckMismatchCount": 1,
				}
			}
			return map[string]any{
				"status":             "completed",
				"appId":              "cli_\x1b[31mclean",
				"feishuPublishState": "published",
				"message":            "完成" + dirty,
				"steps": []map[string]any{
					{"key": "step\x1b[31m1", "label": "发布\u202e步骤", "status": "done", "detail": "详情" + dirty},
				},
			}
		default:
			return errors.New("unexpected: " + w.path)
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--no-open-browser", "--context", "dev", "--output", "table")
	if err != nil {
		t.Fatalf("register wait->completed failed: %v", err)
	}
	assertSanitized(t, "precheck stderr", compErrOut)
	assertSanitized(t, "completed table", compOut)
	if !strings.Contains(compErrOut, "错误租户") || !strings.Contains(compOut, "发布步骤") {
		t.Fatalf("missing sanitized text: stderr=%q stdout=%q", compErrOut, compOut)
	}

	// 3. Terminal poll errors (expired / denied / tenant_mismatch / app_id_mismatch / unexpected) sanitize remote text.
	for _, tc := range []struct {
		name string
		resp map[string]any
	}{
		{"expired", map[string]any{"status": "expired", "message": dirty}},
		{"denied", map[string]any{"status": "denied", "message": dirty}},
		{"tenant_mismatch", map[string]any{"status": "tenant_mismatch", "expectedOrgName": dirty, "actualOrgName": dirty, "message": dirty}},
		{"app_id_mismatch", map[string]any{"status": "tenant_mismatch", "errorCode": "app_id_mismatch", "appId": "cli\x1b[31m_x", "message": dirty}},
		{"unexpected", map[string]any{"status": "weird\x1b[31m_st", "message": dirty}},
	} {
		t.Run("error_"+tc.name, func(t *testing.T) {
			_, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
				return tc.resp
			}, "channel", "feishu", "register", "demo", "--app", "shop", "--session-id", "sess_\x1b[31merr", "--context", "dev")
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			assertSanitized(t, "error_"+tc.name, err.Error())
		})
	}

	// 4. feishu sync & feishu credential table outputs sanitize remote fields.
	syncOut, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
		return map[string]any{
			"feishuPublishState": "published",
			"message":            "同步" + dirty,
			"bindingStatus":      map[string]any{"state": "active\x1b[31m"},
			"steps":              []map[string]any{{"key": "k1", "label": dirty, "status": "done", "detail": dirty}},
		}
	}, "channel", "feishu", "sync", "demo", "--app", "shop", "--context", "dev", "--output", "table")
	if err != nil {
		t.Fatalf("sync table failed: %v", err)
	}
	assertSanitized(t, "sync table", syncOut)

	runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
		return onSubmit(ctx, map[string]string{"appSecret": "rot-secret"})
	}
	credOut, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(boundFeishuAgent)
		case "agent/v1/feishu-registration/credential|UpdateResource":
			return map[string]any{"syncedToFeishu": true, "feishuPublishState": "published", "syncWarning": dirty}
		default:
			return errors.New("unexpected: " + w.path)
		}
	}, "channel", "feishu", "credential", "demo", "--app", "shop", "--no-open-browser", "--context", "dev", "--output", "table")
	if err != nil {
		t.Fatalf("credential table failed: %v", err)
	}
	assertSanitized(t, "credential table", credOut)

	// 5. feishu config --output table (renderFeishuConfigReport) sanitizes BindingID, AppID, State, Missing, ConfigVersionID, PublishState.
	cfgTableOut, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(boundFeishuAgent)
		case "agent/v1/agent/plugin-binding|UpdateResource":
			return map[string]any{
				"key": "demo", "appKey": "shop", "name": "Demo", "runtimeKey": "run",
				"configVersion": map[string]any{"id": "rev\x1b[31m2\u202e", "version": 2},
				"plugins": []map[string]any{{
					"id": "f1", "pluginKey": "channel_feishu", "enabled": true,
					"config": map[string]any{
						"appId":             "cli_\x1b[31mcfg",
						"invocationMode":    "message_requester\u202e",
						"availabilityScope": map[string]any{"mode": "all\x1b[31m", "memberIds": []string{}, "departmentIds": []string{}, "includeSubdepartments": false},
						"collectionPolicy":  map[string]any{"captureMode": "continuous\x1b[31m"},
					},
					"bindingStatus": map[string]any{
						"state":              "incomplete\x1b[31m",
						"feishuPublishState": "pending\u2028_approval",
						"missing":            []string{"encryptKey\x1b[31m", "token\u202e"},
					},
				}},
			}
		default:
			return errors.New("unexpected: " + w.path)
		}
	}, "channel", "feishu", "config", "demo", "--app", "shop", "--capture-mode", "continuous", "--expected-version-id", "rev2", "--dry-run", "--context", "dev", "--output", "table")
	if err != nil {
		t.Fatalf("feishu config table failed: %v", err)
	}
	assertSanitized(t, "config report table", cfgTableOut)
	if !strings.Contains(cfgTableOut, "cli_cfg") || !strings.Contains(cfgTableOut, "encryptKey, token") {
		t.Fatalf("config report table missing sanitized fields:\n%s", cfgTableOut)
	}

	// 6. StartFeishuRegistration API error sanitized at reportExecuteError default text exit.
	_, _, startErr := runAgentWithRootFlags(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(unboundFeishuAgent)
		case "agent/v1/feishu-registration|CreateResource":
			return waveResponse(400, map[string]any{"reason": "invalid_request", "message": dirty}, false)
		default:
			return errors.New("unexpected: " + w.path)
		}
	}, "channel", "feishu", "register", "demo", "--app", "shop", "--no-wait", "--context", "dev")
	if startErr == nil {
		t.Fatal("expected start API error")
	}
	prevOut := resolvedOutput
	resolvedOutput = outputTable
	var startErrBuf strings.Builder
	reportExecuteError(&startErrBuf, startErr)
	resolvedOutput = prevOut
	assertSanitized(t, "start API text error", startErrBuf.String())
}

// TestAgentManagementGuideExecutableExamples (T-10) extracts EVERY Feishu & Vault CLI example directly from
// internal/skillcontent/agent-management.md and executes each one through the real Cobra command tree.
func TestAgentManagementGuideExecutableExamples(t *testing.T) {
	origRun := runSecureInputFunc
	origSleep := feishuSleepFunc
	origBrowser := openBrowserFunc
	origConfirm := confirmVaultDeleteFunc
	defer func() {
		runSecureInputFunc = origRun
		feishuSleepFunc = origSleep
		openBrowserFunc = origBrowser
		confirmVaultDeleteFunc = origConfirm
	}()
	feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return nil }
	openBrowserFunc = func(string) error { return nil }
	confirmVaultDeleteFunc = func(_, _ string) error { return nil }
	runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
		vals := map[string]string{}
		for _, f := range spec.Fields {
			vals[f.Name] = "fixture-val-" + f.Name
		}
		return onSubmit(ctx, vals)
	}

	r, err := skillcontent.Read(fstest.MapFS{"makecli/SKILL.md": {Data: []byte("# makecli")}}, "makecli/references/agent-management.md")
	if err != nil {
		t.Fatalf("read embedded agent-management.md: %v", err)
	}
	var examples [][]string
	for _, line := range strings.Split(string(r.Content), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "makecli agent channel ") && !strings.HasPrefix(line, "makecli agent vault ") {
			continue
		}
		if !strings.Contains(line, `--context "$CTX"`) || !strings.Contains(line, `--profile "$PROFILE"`) {
			t.Fatalf("remote guide example missing --context/--profile: %s", line)
		}
		tokens := splitShellExample(line)
		if len(tokens) < 3 {
			continue
		}
		// Drop leading "makecli agent" and inject "--app shop_beta_" for commands that take --app (all except my-auth).
		cmdArgs := append([]string{}, tokens[2:]...)
		if cmdArgs[0] != "vault" || len(cmdArgs) < 2 || cmdArgs[1] != "my-auth" {
			cmdArgs = append(cmdArgs, "--app", "shop_beta_")
		}
		examples = append(examples, cmdArgs)
	}
	if len(examples) < 26 {
		t.Fatalf("expected all 26+ channel/vault examples in agent-management.md to be extracted, got %d", len(examples))
	}

	connID := "vc2_0123456789abcdef0123456789abcdef"
	for idx, args := range examples {
		name := strings.Join(args[:min(len(args), 3)], "_")
		t.Run(name, func(t *testing.T) {
			joined := strings.Join(args, " ")
			isFreshCreate := strings.Contains(joined, "feishu register") && !strings.Contains(joined, "--replace") && !strings.Contains(joined, "upgrade_scopes")
			isManualBind := strings.Contains(joined, "feishu credential") && strings.Contains(joined, "--app-id")
			_, _, err := runAgentWithRootFlags(t, func(w waveRequest) any {
				switch w.path + "|" + w.action {
				case "meta/v1/app|GetResource":
					return vaultMetaHandler("shop_beta_")
				case "secret/v1/vault|Vault.ListCredentials", "secret/v1/vault|Vault.ListMyAuthorizations":
					return map[string]any{"items": []map[string]any{}}
				case "secret/v1/vault|Vault.GetCredential":
					return map[string]any{"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED", "lifecycle": "manual", "referenceName": "GitLab", "target": "https://gitlab.example.com", "kind": "secret", "version": 1}
				case "secret/v1/vault|Vault.CreateCredential":
					return map[string]any{"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED", "lifecycle": "manual", "referenceName": "GitLab", "target": "https://gitlab.example.com", "kind": w.body["kind"], "version": 1}
				case "secret/v1/vault|Vault.ReplaceCredential":
					return map[string]any{"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED", "lifecycle": "manual", "referenceName": "GitLab", "target": "https://gitlab.example.com", "kind": "secret", "version": 2}
				case "secret/v1/vault|Vault.DeleteCredential", "secret/v1/vault|Vault.RevokeMyAuthorization":
					return map[string]any{}
				case "agent/v1/agent|GetResource":
					if isFreshCreate || isManualBind {
						return json.RawMessage(`{"key":"assistant","appKey":"shop_beta_","name":"Assistant","runtimeKey":"run","configVersion":{"id":"rev1","version":1},"plugins":[]}`)
					}
					existingApp := "cli_xxx"
					if strings.Contains(joined, "--replacing-app-id cli_old123") {
						existingApp = "cli_old123"
					}
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta_","name":"Assistant","runtimeKey":"run","configVersion":{"id":"rev1","version":1},"plugins":[{"id":"w1","pluginKey":"channel_webchat","enabled":true,"config":{},"bindingStatus":{"state":"active","deploymentReady":true}},{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"` + existingApp + `","invocationMode":"message_requester","availabilityScope":{"mode":"all","memberIds":[],"departmentIds":[],"includeSubdepartments":false},"collectionPolicy":{"captureMode":"trigger_only"}},"bindingStatus":{"state":"active"}}]}`)
				case "agent/v1/agent/plugin-binding|GetResource", "agent/v1/agent/plugin-binding|StatusResource":
					return json.RawMessage(`{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{},"bindingStatus":{"state":"active"}}`)
				case "agent/v1/agent/plugin-binding|UpdateResource":
					return json.RawMessage(`{"key":"assistant","appKey":"shop_beta_","name":"Assistant","runtimeKey":"run","configVersion":{"id":"rev2","version":2},"plugins":[{"id":"w1","pluginKey":"channel_webchat","enabled":true,"config":{},"bindingStatus":{"state":"active","deploymentReady":true}},{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_xxx","invocationMode":"message_requester","availabilityScope":{"mode":"all","memberIds":[],"departmentIds":[],"includeSubdepartments":false},"collectionPolicy":{"captureMode":"continuous"}},"bindingStatus":{"state":"active"}}]}`)
				case "agent/v1/feishu-registration|CreateResource":
					return map[string]any{"sessionId": "freg_ex", "verificationUrl": "https://open.feishu.cn/qr/ex", "expiresIn": 300, "pollInterval": 1}
				case "agent/v1/feishu-registration|StatusResource":
					return map[string]any{"status": "completed", "appId": "cli_ex", "feishuPublishState": "published"}
				case "agent/v1/feishu-registration/provision|CreateResource":
					return map[string]any{"feishuPublishState": "published", "message": "ok"}
				case "agent/v1/feishu-registration/credential|UpdateResource":
					return map[string]any{"syncedToFeishu": true, "feishuPublishState": "published"}
				default:
					return errors.New("unexpected: " + w.path + "|" + w.action)
				}
			}, args...)
			if err != nil {
				t.Fatalf("guide example #%d (%v) failed: %v", idx+1, args, err)
			}
		})
	}
}

func TestAgentChannelFeishuRegisterNoWaitPrintsResumeCommandAndTip(t *testing.T) {
	startReply := func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(unboundFeishuAgent)
		case "agent/v1/feishu-registration|CreateResource":
			return map[string]any{
				"sessionId":         "freg_nowait_1",
				"verificationUrl":   "https://open.feishu.cn/qr/direct",
				"qrVerificationUrl": "https://make.example.com/precheck/qr",
				"precheckEnabled":   true,
				"expectedOrgName":   "企飞科技",
				"userCode":          "NW-1",
				"expiresIn":         600,
				"pollInterval":      3,
			}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}

	outTable, errTable, err := runAgentWithRootFlags(t, startReply,
		"channel", "feishu", "register", "demo", "--app", "shop", "--no-wait", "--no-open-browser", "--context", "test", "--output", "table")
	if err != nil {
		t.Fatalf("register --no-wait table failed: %v", err)
	}
	wantResume := "makecli agent channel feishu register demo --app shop --session-id freg_nowait_1 --context test"
	if !strings.Contains(outTable, "Resume Command") || !strings.Contains(outTable, wantResume) {
		t.Fatalf("table output missing Resume Command %q:\n%s", wantResume, outTable)
	}
	if !strings.Contains(errTable, wantResume) || !strings.Contains(errTable, "仅扫码创建飞书应用不会自动完成回调/加密配置确认") || !strings.Contains(errTable, "企飞科技") {
		t.Fatalf("stderr missing launch tip or resume warning:\n%s", errTable)
	}

	outJSON, _, err := runAgentWithRootFlags(t, startReply,
		"channel", "feishu", "register", "demo", "--app", "shop", "--no-wait", "--no-open-browser", "--context", "test", "--output", "json")
	if err != nil {
		t.Fatalf("register --no-wait json failed: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(outJSON), &parsed); err != nil {
		t.Fatalf("invalid json output: %v\n%s", err, outJSON)
	}
	if parsed["sessionId"] != "freg_nowait_1" || parsed["resumeCommand"] != wantResume {
		t.Fatalf("json output missing expected sessionId/resumeCommand: %+v", parsed)
	}
}
