/**
 * [INPUT]: 依赖 bytes、errors、fmt、strings、testing，依赖 internal/api 的 ErrAuthFailed；用 setProfile/setContextFlag 隔离全局态
 * [OUTPUT]: 覆盖根错误呈现、worker 输出归属、authFailedHint 与 ExitCode/错误链保持
 * [POS]: cmd 模块错误呈现单一出口的测试，守护退出码哨兵静默、真实错误打印、鉴权引导升级三态与退出码契约
 * [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
 */

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
)

// TestReportExecuteError 锁定错误呈现单一出口的契约：
// 退出码哨兵（errDiffFound/errPreflightFailed）静默、真实错误打印 error: 前缀、鉴权失败升级为引导。
func TestReportExecuteError(t *testing.T) {
	authErr := fmt.Errorf("%w [990300403]: token验证失败", api.ErrAuthFailed)

	tests := []struct {
		name      string
		err       error
		wantPrint bool
		wantParts []string // 若打印，输出须包含的片段
	}{
		{"nil silent", nil, false, nil},
		{"diff sentinel silent", errDiffFound, false, nil},
		{"preflight sentinel silent", errPreflightFailed, false, nil},
		{"real error prints", errors.New("connection refused"), true, []string{"error:", "connection refused"}},
		{"auth failed upgrades", authErr, true, []string{
			"error: 鉴权失败 [990300403]: token验证失败",
			"makecli login",
			"makecli configure verify",
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			reportExecuteError(&buf, tt.err)
			if (buf.Len() > 0) != tt.wantPrint {
				t.Fatalf("printed=%v (%q), want printed=%v", buf.Len() > 0, buf.String(), tt.wantPrint)
			}
			for _, part := range tt.wantParts {
				if !strings.Contains(buf.String(), part) {
					t.Errorf("output missing %q\ngot:\n%s", part, buf.String())
				}
			}
		})
	}
}

// TestAuthFailedHintShowsContext 守护鉴权引导回显当前 profile / context（用于识别后端串号）。
func TestAuthFailedHintShowsContext(t *testing.T) {
	setProfile(t, "work")
	setContextFlag(t, "production")

	hint := authFailedHint(fmt.Errorf("%w [990300403]: token验证失败", api.ErrAuthFailed))

	for _, want := range []string{
		"鉴权失败 [990300403]: token验证失败",
		"当前 profile: work | context: production | token 来源: credentials",
		"    makecli login",
	} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint missing %q\ngot:\n%s", want, hint)
		}
	}
}

// TestExitCode 锁定退出码契约：0 成功、2 任务失败、124 等待超时（GNU timeout 惯例）、其余 1。
// CI 与 agent 靠退出码区分「任务失败」与「超时未完成」，不必解析文本。
func TestExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil is success", nil, 0},
		{"build failed maps to 2", fmt.Errorf("%w（status: FAILED）", errBuildFailed), 2},
		{"app deletion failed maps to 2", fmt.Errorf("%w: ARCHIVE_DATA", errAppDeleteFailed), 2},
		{"wait timeout maps to 124", fmt.Errorf("%w（5m0s）", errWaitTimeout), 124},
		{"secure input timeout maps to 124", secureinput.ErrTimedOut, 124},
		{"secure input cancel maps to 130", secureinput.ErrCancelled, 130},
		{"generic error maps to 1", errors.New("boom"), 1},
		{"diff sentinel keeps 1", errDiffFound, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ExitCode(c.err); got != c.want {
				t.Errorf("ExitCode(%v) = %d, want %d", c.err, got, c.want)
			}
		})
	}
}

func TestCommandOutputErrorPreservesCauseWithoutReportingAgain(t *testing.T) {
	for _, cause := range []error{errWaitTimeout, errLogsInterrupted, fmt.Errorf("%w: invalid token", api.ErrAuthFailed)} {
		err := fmt.Errorf("command: %w", &commandOutputError{cause})
		if !errors.Is(err, cause) {
			t.Fatalf("cause lost: %v", err)
		}
		if ExitCode(err) != ExitCode(cause) {
			t.Fatalf("exit code changed: %v", err)
		}
		var output bytes.Buffer
		reportExecuteError(&output, err)
		if output.Len() != 0 {
			t.Fatalf("root repeated worker diagnostic: %s", output.String())
		}
	}
}

func TestReportExecuteErrorJSONPreservesCommandContext(t *testing.T) {
	oldOut := resolvedOutput
	resolvedOutput = outputJSON
	t.Cleanup(func() { resolvedOutput = oldOut })

	t.Run("wrapped AgentError retains stage, resourceKey and local requestId", func(t *testing.T) {
		remote := &api.AgentError{
			HTTPStatus: 503,
			Code:       503,
			Message:    "upstream unavailable",
		}
		remote.Data.Reason = "service_unavailable"
		err := &commandErrorContext{
			ResourceKey: "refund_guide",
			Message:     `Make.AgentSkill "refund_guide"`,
			Err: &commandErrorContext{
				Stage:     "skill_readback",
				RequestID: "req-recover-12345",
				PluginKey: "skill_remote",
				Version:   2,
				Message:   "publication submitted, check skill status req-recover-12345",
				Err:       remote,
			},
		}
		var buf bytes.Buffer
		reportExecuteError(&buf, err)
		var decoded map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON error output: %v\n%s", uerr, buf.String())
		}
		if decoded["requestId"] != "req-recover-12345" || decoded["stage"] != "skill_readback" || decoded["resourceKey"] != "refund_guide" || decoded["pluginKey"] != "skill_remote" || decoded["version"] != float64(2) || decoded["httpStatus"] != float64(503) {
			t.Fatalf("missing recovery metadata in JSON error: %+v", decoded)
		}
	})

	t.Run("non-AgentError commandErrorContext emits structured JSON with recovery fields", func(t *testing.T) {
		err := &commandErrorContext{
			ResourceKey: "refund_guide",
			Err: &commandErrorContext{
				Stage:          "skill_lock_save",
				RequestID:      "req-lock-999",
				PluginKey:      "skill_remote",
				Version:        3,
				ManifestDigest: strings.Repeat("b", 64),
				Message:        "could not save Skill lock",
				Err:            errors.New("permission denied"),
			},
		}
		var buf bytes.Buffer
		reportExecuteError(&buf, err)
		var decoded map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON error output: %v\n%s", uerr, buf.String())
		}
		if decoded["stage"] != "skill_lock_save" || decoded["requestId"] != "req-lock-999" || decoded["pluginKey"] != "skill_remote" || decoded["version"] != float64(3) || decoded["manifestDigest"] != strings.Repeat("b", 64) {
			t.Fatalf("missing lock recovery metadata: %+v", decoded)
		}
	})

	t.Run("VaultError emits structured JSON with numeric code and target stage", func(t *testing.T) {
		err := &api.VaultError{
			Code:    409,
			Target:  "Vault.ReplaceCredential",
			Message: "version conflict",
		}
		var buf bytes.Buffer
		reportExecuteError(&buf, err)
		var decoded map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON error output: %v\n%s", uerr, buf.String())
		}
		if decoded["code"] != float64(409) || decoded["stage"] != "Vault.ReplaceCredential" || decoded["msg"] != "version conflict" {
			t.Fatalf("unexpected VaultError JSON payload: %+v", decoded)
		}
	})

	t.Run("Feishu secret-bearing AgentError redacts canary in BOTH text and JSON stderr outputs across all 3 write APIs", func(t *testing.T) {
		canary := "feishu-json-canary-secret-777"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"code":400,"msg":"bad secret ` + canary + `","data":{"reason":"invalid_credential","details":{"field":"appSecret","code":"` + canary + `"}}}`))
		}))
		defer srv.Close()

		c := api.New(srv.URL, "tok")
		cases := []struct {
			name string
			call func() error
		}{
			{"UpdateFeishuCredentials", func() error {
				_, err := c.UpdateFeishuCredentials(t.Context(), api.FeishuCredentialsUpdateRequest{
					AppKey: "shop", AgentKey: "demo", AppSecret: canary,
				})
				return err
			}},
			{"StartFeishuRegistration", func() error {
				_, err := c.StartFeishuRegistration(t.Context(), api.FeishuRegistrationStartRequest{
					AppKey: "shop", AgentKey: "demo", Mode: api.FeishuRegistrationModeCreate, AgentToken: canary,
				})
				return err
			}},
			{"PatchBindingContext", func() error {
				cfg := map[string]any{"appSecret": canary}
				_, err := c.PatchBindingContext(t.Context(), api.BindingPatch{
					BindingMutation: api.BindingMutation{BindingTarget: api.BindingTarget{AppKey: "shop", AgentKey: "demo", PluginKey: "channel_feishu"}},
					Config:          &cfg,
				})
				return err
			}},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := tc.call()
				if err == nil {
					t.Fatalf("expected error from %s", tc.name)
				}
				var jsonBuf bytes.Buffer
				reportExecuteError(&jsonBuf, err)
				if strings.Contains(jsonBuf.String(), canary) {
					t.Fatalf("%s JSON error output leaked secret canary: %s", tc.name, jsonBuf.String())
				}
				var decoded map[string]any
				if uerr := json.Unmarshal(jsonBuf.Bytes(), &decoded); uerr != nil {
					t.Fatalf("%s invalid JSON error output: %v\n%s", tc.name, uerr, jsonBuf.String())
				}
				if decoded["code"] != float64(400) {
					t.Fatalf("%s lost structured code in JSON error: %+v", tc.name, decoded)
				}
				resolvedOutput = outputTable
				var textBuf bytes.Buffer
				reportExecuteError(&textBuf, err)
				resolvedOutput = outputJSON
				if strings.Contains(textBuf.String(), canary) {
					t.Fatalf("%s text error output leaked secret canary: %s", tc.name, textBuf.String())
				}
			})
		}
	})

	t.Run("Feishu poll AgentError preserves sessionId and recoveryHint in JSON output", func(t *testing.T) {
		remote := &api.AgentError{HTTPStatus: 503, Code: 503, Message: "upstream busy"}
		remote.Data.Reason = "service_unavailable"
		wrapped := wrapFeishuPollError("demo", "shop", "freg_abc123", remote)
		var buf bytes.Buffer
		reportExecuteError(&buf, wrapped)
		var decoded map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", uerr, buf.String())
		}
		if decoded["sessionId"] != "freg_abc123" || !strings.Contains(fmt.Sprint(decoded["recoveryHint"]), "--session-id freg_abc123") || decoded["code"] != float64(503) {
			t.Fatalf("missing poll recovery metadata in JSON output: %+v", decoded)
		}
	})

	// R9 Major #1: Full command-layer gateway 502/504 + stdin/web outcome-unknown & definite-409 output matrix.
	t.Run("R9 Major #1: Web & stdin gateway 502/504 preserve outcome=unknown, httpStatus, recoveryHint, and zero secret leak", func(t *testing.T) {
		rawHTTPResp := func(status int, ct, body string) *http.Response {
			h := http.Header{}
			h.Set("Content-Type", ct)
			return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
		}
		canary := "r9-secret-canary-4242"
		connID := "vc2_0123456789abcdef0123456789abcdef"

		// 1. Web Vault create hitting HTTP 502 + {"code":500} through real local secureinput.
		origRun := runSecureInputFunc
		defer func() { runSecureInputFunc = origRun }()
		runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			res, err := onSubmit(ctx, map[string]string{"value": canary})
			if err != nil && secureinput.IsAmbiguousSubmitError(err) {
				return secureinput.SubmitResult{}, fmt.Errorf("%w: %w", secureinput.ErrSubmitOutcomeUnknown, err)
			}
			return res, err
		}
		_, webErr := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.CreateCredential":
				return rawHTTPResp(502, "application/json", `{"code":500,"msg":"bad gateway `+canary+`"}`)
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "create", "--app", "shop_beta_", "--name", "GW502", "--target", "https://git.qtech.cn", "--kind", "secret", "--no-open-browser", "--output", "json")
		if !errors.Is(webErr, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("web vault create 502+500 expected ErrSubmitOutcomeUnknown, got: %v", webErr)
		}
		var webJSON bytes.Buffer
		reportExecuteError(&webJSON, webErr)
		if strings.Contains(webJSON.String(), canary) {
			t.Fatalf("web vault create JSON leaked canary: %s", webJSON.String())
		}
		var webDecoded map[string]any
		if uerr := json.Unmarshal(webJSON.Bytes(), &webDecoded); uerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", uerr, webJSON.String())
		}
		if webDecoded["outcome"] != "unknown" || webDecoded["httpStatus"] != float64(502) || webDecoded["code"] != float64(500) || webDecoded["stage"] != "Vault.CreateCredential" || webDecoded["recoveryHint"] == "" {
			t.Fatalf("web vault create 502+500 JSON missing unknown outcome metadata: %+v", webDecoded)
		}

		// 2. stdin Vault create hitting HTTP 504 HTML -> both JSON & text surface unknown outcome + zero retry + zero leak.
		createCalls := 0
		_, stdinCreateErr := runWaveWithStdin(t, strings.NewReader(canary+"\n"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.CreateCredential":
				createCalls++
				return rawHTTPResp(504, "text/html", "<html>504 Gateway Timeout "+canary+"</html>")
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "create", "--app", "shop_beta_", "--name", "Stdin504", "--target", "https://git.qtech.cn", "--kind", "secret", "--input", "stdin", "--output", "json")
		if createCalls != 1 || !errors.Is(stdinCreateErr, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("stdin vault create 504 HTML: calls=%d err=%v", createCalls, stdinCreateErr)
		}
		var stdinJSON bytes.Buffer
		reportExecuteError(&stdinJSON, stdinCreateErr)
		if strings.Contains(stdinJSON.String(), canary) {
			t.Fatalf("stdin vault create JSON leaked canary: %s", stdinJSON.String())
		}
		var stdinDecoded map[string]any
		if uerr := json.Unmarshal(stdinJSON.Bytes(), &stdinDecoded); uerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", uerr, stdinJSON.String())
		}
		if stdinDecoded["outcome"] != "unknown" || stdinDecoded["stage"] != "Vault.CreateCredential" || !strings.Contains(fmt.Sprint(stdinDecoded["recoveryHint"]), "vault list") {
			t.Fatalf("stdin vault create 504 JSON missing recovery metadata: %+v", stdinDecoded)
		}
		resolvedOutput = outputTable
		var stdinText bytes.Buffer
		reportExecuteError(&stdinText, stdinCreateErr)
		resolvedOutput = outputJSON
		if strings.Contains(stdinText.String(), canary) || !strings.Contains(stdinText.String(), "hint:") || !strings.Contains(stdinText.String(), "核对") {
			t.Fatalf("stdin vault create 504 text missing hint or leaked canary: %s", stdinText.String())
		}

		// 3. stdin Vault replace hitting HTTP 502 empty body -> outcome=unknown + zero retry + zero leak.
		replaceCalls := 0
		_, stdinRepErr := runWaveWithStdin(t, strings.NewReader(canary+"\n"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return map[string]any{"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED", "lifecycle": "manual", "referenceName": "K", "target": "https://git.qtech.cn", "kind": "secret", "version": 1}
			case "secret/v1/vault|Vault.ReplaceCredential":
				replaceCalls++
				return rawHTTPResp(502, "text/plain", "")
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "replace", connID, "--app", "shop_beta_", "--version", "1", "--input", "stdin", "--output", "json")
		if replaceCalls != 1 || !errors.Is(stdinRepErr, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("stdin vault replace 502 empty: calls=%d err=%v", replaceCalls, stdinRepErr)
		}
		var repJSON bytes.Buffer
		reportExecuteError(&repJSON, stdinRepErr)
		var repDecoded map[string]any
		_ = json.Unmarshal(repJSON.Bytes(), &repDecoded)
		if repDecoded["outcome"] != "unknown" || repDecoded["stage"] != "Vault.ReplaceCredential" {
			t.Fatalf("stdin vault replace 502 JSON unexpected: %+v", repDecoded)
		}

		// 4. Feishu credential update hitting HTTP 504 JSON -> preserves httpStatus=504 & outcome=unknown & zero leak.
		runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			res, err := onSubmit(ctx, map[string]string{"appSecret": canary})
			if err != nil && secureinput.IsAmbiguousSubmitError(err) {
				return secureinput.SubmitResult{}, fmt.Errorf("%w: %w", secureinput.ErrSubmitOutcomeUnknown, err)
			}
			return res, err
		}
		_, feishu504Err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(boundFeishuAgent)
			case "agent/v1/feishu-registration/credential|UpdateResource":
				return rawHTTPResp(504, "application/json", `{"code":504,"msg":"gateway timeout `+canary+`","data":{"reason":"gateway_timeout"}}`)
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--no-open-browser", "--output", "json")
		var feishuJSON bytes.Buffer
		reportExecuteError(&feishuJSON, feishu504Err)
		if strings.Contains(feishuJSON.String(), canary) {
			t.Fatalf("feishu 504 JSON leaked canary: %s", feishuJSON.String())
		}
		var feishuDecoded map[string]any
		_ = json.Unmarshal(feishuJSON.Bytes(), &feishuDecoded)
		if feishuDecoded["outcome"] != "unknown" || feishuDecoded["httpStatus"] != float64(504) || feishuDecoded["code"] != float64(504) {
			t.Fatalf("feishu 504 JSON missing unknown outcome metadata: %+v", feishuDecoded)
		}

		// 5. Definite 409 version conflict on stdin replace MUST NOT set outcome=unknown.
		_, rep409Err := runWaveWithStdin(t, strings.NewReader(canary+"\n"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return map[string]any{"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED", "lifecycle": "manual", "referenceName": "K", "target": "https://git.qtech.cn", "kind": "secret", "version": 1}
			case "secret/v1/vault|Vault.ReplaceCredential":
				return rawHTTPResp(200, "application/json", `{"code":409,"msg":"version conflict"}`)
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "replace", connID, "--app", "shop_beta_", "--version", "1", "--input", "stdin", "--output", "json")
		if errors.Is(rep409Err, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("409 conflict must NOT wrap ErrSubmitOutcomeUnknown: %v", rep409Err)
		}
		var rep409JSON bytes.Buffer
		reportExecuteError(&rep409JSON, rep409Err)
		var rep409Decoded map[string]any
		_ = json.Unmarshal(rep409JSON.Bytes(), &rep409Decoded)
		if rep409Decoded["code"] != float64(409) || rep409Decoded["outcome"] != nil {
			t.Fatalf("409 conflict JSON must remain definite rejection without outcome=unknown: %+v", rep409Decoded)
		}

		// 6. Read-only vault list hitting HTTP 504 HTML MUST NOT emit write outcome=unknown.
		_, list504Err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.ListCredentials":
				return rawHTTPResp(504, "text/html", "<html>504</html>")
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "list", "--app", "shop_beta_", "--output", "json")
		if errors.Is(list504Err, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("read-only vault list 504 must NOT wrap ErrSubmitOutcomeUnknown: %v", list504Err)
		}
	})
}
