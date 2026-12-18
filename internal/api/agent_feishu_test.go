package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFeishuRegistrationFlowAndRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "" {
			t.Errorf("unexpected query params on agent feishu endpoint: %q", r.URL.RawQuery)
		}
		if r.Header.Get("X-Make-Source") != "cli" {
			t.Errorf("missing X-Make-Source=cli")
		}
		if r.Header.Get("X-Dry-Run") != "" {
			t.Errorf("unexpected X-Dry-Run header on agent feishu endpoint")
		}
		if r.Header.Get("X-Make-App-Key") != "demo_beta_" {
			t.Errorf("unexpected X-Make-App-Key: %q", r.Header.Get("X-Make-App-Key"))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path + "|" + r.Header.Get("X-Make-Target") {
		case "/agent/v1/feishu-registration|MakeService.CreateResource":
			var req FeishuRegistrationStartRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode start req: %v", err)
			}
			if req.Mode != FeishuRegistrationModeCreate || req.AgentKey != "bot1" {
				t.Errorf("unexpected start req: %+v", req)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{
					"sessionId": "sess_1", "verificationUrl": "https://open.feishu.cn/qr/1",
					"userCode": "ABCD-1234", "expiresIn": 300, "pollInterval": 3,
				},
			})
		case "/agent/v1/feishu-registration|MakeService.StatusResource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{
					"status": "completed", "appId": "cli_abc", "feishuPublishState": "published",
					"steps": []map[string]any{{"key": "bind", "label": "绑定渠道", "status": "done"}},
				},
			})
		case "/agent/v1/feishu-registration/provision|MakeService.CreateResource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{
					"feishuPublishState": "published", "message": "已发布",
				},
			})
		case "/agent/v1/feishu-registration/credential|MakeService.UpdateResource":
			var req FeishuCredentialsUpdateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.AppSecret == "trigger-echo-error-secret" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 400, "msg": "invalid secret " + req.AppSecret,
					"data": map[string]any{"reason": "invalid_credential"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{"syncedToFeishu": true, "feishuPublishState": "published"},
			})
		default:
			t.Errorf("unexpected route/target: %s | %s", r.URL.Path, r.Header.Get("X-Make-Target"))
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok", WithAppRole(RoleBeta), WithDryRun(true))
	ctx := context.Background()

	start, err := c.StartFeishuRegistration(ctx, FeishuRegistrationStartRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", Mode: FeishuRegistrationModeCreate,
		AvailabilityScope: &ChannelAvailabilityScope{Mode: "all", MemberIDs: []string{}, DepartmentIDs: []string{}},
	})
	if err != nil || start.SessionID != "sess_1" || start.VerificationURL != "https://open.feishu.cn/qr/1" {
		t.Fatalf("StartFeishuRegistration failed: res=%+v err=%v", start, err)
	}

	poll, err := c.PollFeishuRegistration(ctx, FeishuRegistrationPollRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", SessionID: "sess_1",
	})
	if err != nil || poll.Status != FeishuRegistrationStatusCompleted || poll.AppID != "cli_abc" {
		t.Fatalf("PollFeishuRegistration failed: res=%+v err=%v", poll, err)
	}

	prov, err := c.SyncFeishuProvision(ctx, FeishuProvisionSyncRequest{AppKey: "demo_beta_", AgentKey: "bot1"})
	if err != nil || prov.FeishuPublishState != "published" {
		t.Fatalf("SyncFeishuProvision failed: res=%+v err=%v", prov, err)
	}

	// Secret redaction check on error.
	_, err = c.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "trigger-echo-error-secret",
	})
	if err == nil {
		t.Fatalf("expected error on bad credential")
	}
	if strings.Contains(err.Error(), "trigger-echo-error-secret") {
		t.Fatalf("secret leaked in error message: %v", err)
	}

	// Successful credential update.
	syncTrue := true
	upd, err := c.UpdateFeishuCredentials(ctx, FeishuCredentialsUpdateRequest{
		AppKey: "demo_beta_", AgentKey: "bot1", AppSecret: "fresh-secret-ok", SyncToFeishu: &syncTrue,
	})
	if err != nil || !upd.SyncedToFeishu {
		t.Fatalf("UpdateFeishuCredentials failed: res=%+v err=%v", upd, err)
	}
}
