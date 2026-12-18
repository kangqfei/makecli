package cmd

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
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
		return json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev","version":1},"plugins":[{"id":"b","pluginKey":"make_model","enabled":true,"config":{"modelKey":"small"}}]}`)
	}, "channel", "enable", "demo", "--app", "shop", "--channel", "feishu")
	if err == nil || !strings.Contains(err.Error(), "feishu register") {
		t.Fatalf("expected unbound feishu enable guidance error, got: %v", err)
	}

	// 3. Config updates non-secret group chat settings (partial availability + continuous capture) without touching secrets.
	lastPatch = nil
	_, err = runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/agent|GetResource":
			return json.RawMessage(`{"key":"demo","appKey":"shop","name":"Demo","runtimeKey":"run","configVersion":{"id":"rev2","version":2},"plugins":[{"id":"f1","pluginKey":"channel_feishu","enabled":true,"config":{"appId":"cli_123","appSecret":"should-be-stripped","availabilityScope":{"mode":"all","memberIds":[],"departmentIds":[],"includeSubdepartments":false},"collectionPolicy":{"captureMode":"trigger_only"}},"secretFields":{"/appSecret":{"configured":true}}}]}`)
		case "agent/v1/agent/plugin-binding|UpdateResource":
			lastPatch = w.body
			return json.RawMessage(waveAgent)
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}, "channel", "feishu", "config", "demo", "--app", "shop",
		"--availability", "partial", "--department-ids", "0,12345", "--member-ids", "98765", "--include-subdepartments",
		"--capture-mode", "continuous", "--invocation-mode", "message_requester", "--output", "json")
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
}

func TestAgentChannelFeishuRegisterPollAndSync(t *testing.T) {
	origSleep := feishuSleepFunc
	origBrowser := openBrowserFunc
	defer func() {
		feishuSleepFunc = origSleep
		openBrowserFunc = origBrowser
	}()
	feishuSleepFunc = func(_ context.Context, _ time.Duration) error { return nil }
	var openedURL string
	openBrowserFunc = func(u string) error { openedURL = u; return nil }

	polls := 0
	out, err := runWave(t, func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "agent/v1/feishu-registration|CreateResource":
			if w.body["mode"] != api.FeishuRegistrationModeCreate || w.body["botName"] != "客服机器人" {
				t.Errorf("unexpected start body: %+v", w.body)
			}
			if w.body["receiveAllGroupMessages"] != true {
				t.Errorf("expected receiveAllGroupMessages=true for continuous mode, got %+v", w.body)
			}
			return map[string]any{
				"sessionId": "sess_qr_1", "verificationUrl": "https://open.feishu.cn/qr/test",
				"userCode": "CODE-9", "expiresIn": 300, "pollInterval": 1,
			}
		case "agent/v1/feishu-registration|StatusResource":
			polls++
			if polls == 1 {
				return map[string]any{"status": "waiting", "pollInterval": 1}
			}
			return map[string]any{
				"status": "completed", "appId": "cli_done_1", "feishuPublishState": "published",
				"steps": []map[string]any{{"key": "publish", "label": "发布应用", "status": "done"}},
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
	if openedURL != "https://open.feishu.cn/qr/test" || polls != 2 {
		t.Fatalf("expected browser open & 2 polls, got url=%q polls=%d", openedURL, polls)
	}
	if !strings.Contains(out, `"appId": "cli_done_1"`) || !strings.Contains(out, `"feishuPublishState": "published"`) {
		t.Fatalf("unexpected register output: %s", out)
	}

	// Sync provision test.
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

func TestAgentChannelFeishuCredentialViaSecureInputPage(t *testing.T) {
	origRun := runSecureInputFunc
	defer func() { runSecureInputFunc = origRun }()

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
	if !capturedSpec.RequireAny || len(capturedSpec.Fields) != 3 {
		t.Fatalf("unexpected secure input spec: %+v", capturedSpec)
	}
	if credReq["appSecret"] != "new-feishu-secret-val" || credReq["encryptKey"] != "new-encrypt-key-val" || credReq["bindingId"] != "f" {
		t.Fatalf("unexpected credential payload: %+v", credReq)
	}
	if strings.Contains(out, "new-feishu-secret-val") || !strings.Contains(out, `"syncedToFeishu": true`) {
		t.Fatalf("unexpected credential output: %s", out)
	}
}

func TestAgentChannelFeishuValidationOffline(t *testing.T) {
	bad := [][]string{
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "partial"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "all", "--member-ids", "123"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--availability", "partial", "--member-ids", "0"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--capture-mode", "bad"},
		{"channel", "feishu", "register", "demo", "--app", "shop", "--with-agent-token"},
		{"channel", "feishu", "config", "demo", "--app", "shop"},
		{"channel", "feishu", "credential", "demo", "--app", "shop", "--fields", "unknown"},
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
}
