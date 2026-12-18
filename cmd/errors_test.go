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

	t.Run("Feishu poll AgentError preserves sessionId, context/profile flags, and recoveryHint in JSON output", func(t *testing.T) {
		remote := &api.AgentError{HTTPStatus: 503, Code: 503, Message: "upstream busy"}
		remote.Data.Reason = "service_unavailable"
		prevCtx, prevProf, prevTok := Context, Profile, AccessToken
		defer func() { Context, Profile, AccessToken = prevCtx, prevProf, prevTok }()

		Context, Profile, AccessToken = "", "default", "secret-tok-999"
		wrappedDefault := wrapFeishuPollError("demo", "shop", "freg_abc123", "production", remote)
		var buf bytes.Buffer
		reportExecuteError(&buf, wrappedDefault)
		var decoded map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", uerr, buf.String())
		}
		if decoded["sessionId"] != "freg_abc123" || decoded["recoveryHint"] != "makecli agent channel feishu register demo --app shop --session-id freg_abc123" || decoded["code"] != float64(503) {
			t.Fatalf("unexpected default poll recovery metadata in JSON output: %+v", decoded)
		}

		// Non-default resolved epContext + custom profile MUST be preserved without leaking tokens.
		Context, Profile = "", "dev-team"
		wrappedScoped := wrapFeishuPollError("demo", "shop_beta_", "freg_dev456", "dev", remote)
		var scopedBuf bytes.Buffer
		reportExecuteError(&scopedBuf, wrappedScoped)
		if strings.Contains(scopedBuf.String(), "secret-tok-999") || strings.Contains(scopedBuf.String(), "--access-token") {
			t.Fatalf("feishu poll JSON leaked token: %s", scopedBuf.String())
		}
		var scopedDecoded map[string]any
		if uerr := json.Unmarshal(scopedBuf.Bytes(), &scopedDecoded); uerr != nil {
			t.Fatalf("invalid scoped JSON: %v\n%s", uerr, scopedBuf.String())
		}
		wantHint := "makecli agent channel feishu register demo --app shop_beta_ --session-id freg_dev456 --context dev --profile dev-team"
		if scopedDecoded["recoveryHint"] != wantHint {
			t.Fatalf("scoped poll recoveryHint = %v, want %q", scopedDecoded["recoveryHint"], wantHint)
		}

		// Env MAKE_CLI_CONTEXT=production overriding a non-default profile MUST be preserved, and space-containing sessionId must be shell-quoted.
		t.Setenv(EnvContext, "production")
		Context, Profile = "", "dev-team"
		wrappedEnvProd := wrapFeishuPollError("demo", "shop beta", "freg A B", "production", remote)
		var envBuf bytes.Buffer
		reportExecuteError(&envBuf, wrappedEnvProd)
		var envDecoded map[string]any
		if uerr := json.Unmarshal(envBuf.Bytes(), &envDecoded); uerr != nil {
			t.Fatalf("invalid envProd JSON: %v\n%s", uerr, envBuf.String())
		}
		wantEnvHint := "makecli agent channel feishu register demo --app 'shop beta' --session-id 'freg A B' --context production --profile dev-team"
		if envDecoded["recoveryHint"] != wantEnvHint {
			t.Fatalf("envProd recoveryHint = %v, want %q", envDecoded["recoveryHint"], wantEnvHint)
		}
	})

	// R9/R10 M-01 + m-05: Full command-layer gateway 502/504 + stdin/web outcome-unknown, real httpStatus, stage, recoveryHint & definite-4xx output matrix.
	t.Run("R9/R10 M-01 & m-05: Web & stdin gateway 502/504 preserve outcome=unknown, httpStatus, stage, recoveryHint, and zero secret leak", func(t *testing.T) {
		rawHTTPResp := func(status int, ct, body string) *http.Response {
			h := http.Header{}
			h.Set("Content-Type", ct)
			return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}
		}
		requireNonEmptyString := func(t *testing.T, m map[string]any, key string) string {
			t.Helper()
			raw, exists := m[key]
			if !exists {
				t.Fatalf("expected key %q to exist in JSON output: %+v", key, m)
			}
			s, ok := raw.(string)
			if !ok || strings.TrimSpace(s) == "" {
				t.Fatalf("expected key %q to be non-empty string, got %#v in %+v", key, raw, m)
			}
			return s
		}
		canary := "r9-secret-canary-4242"
		connID := "vc2_0123456789abcdef0123456789abcdef"

		// 1. Web Vault create hitting HTTP 502 + {"code":500}.
		origRun := runSecureInputFunc
		defer func() { runSecureInputFunc = origRun }()
		runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			res, err := onSubmit(ctx, map[string]string{"value": canary})
			if err != nil && secureinput.IsAmbiguousSubmitError(err) {
				return secureinput.SubmitResult{}, fmt.Errorf("%w: %w", secureinput.ErrSubmitOutcomeUnknown, err)
			}
			return res, err
		}
		webCalls := 0
		_, webErr := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.CreateCredential":
				webCalls++
				return rawHTTPResp(502, "application/json", `{"code":500,"msg":"bad gateway `+canary+`"}`)
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "create", "--app", "shop_beta_", "--name", "GW502", "--target", "https://git.qtech.cn", "--kind", "secret", "--no-open-browser", "--output", "json")
		if webCalls != 1 || !errors.Is(webErr, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("web vault create 502+500: calls=%d err=%v", webCalls, webErr)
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
		webHint := requireNonEmptyString(t, webDecoded, "recoveryHint")
		if webDecoded["outcome"] != "unknown" || webDecoded["httpStatus"] != float64(502) || webDecoded["code"] != float64(500) || webDecoded["stage"] != "Vault.CreateCredential" || !strings.Contains(webHint, "vault list --app shop_beta_ --category shared --all") {
			t.Fatalf("web vault create 502+500 JSON missing unknown outcome metadata: %+v", webDecoded)
		}

		// 1b. Web Vault create hitting HTTP 504 HTML -> preserves outcome=unknown, httpStatus=504, stage, recoveryHint, omits fake code, zero leak.
		webHTMLCalls := 0
		_, webHTMLErr := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.CreateCredential":
				webHTMLCalls++
				return rawHTTPResp(504, "text/html", "<html>504 Gateway Timeout "+canary+"</html>")
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "create", "--app", "shop_beta_", "--name", "Web504HTML", "--target", "https://git.qtech.cn", "--kind", "secret", "--no-open-browser", "--output", "json")
		if webHTMLCalls != 1 || !errors.Is(webHTMLErr, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("web vault create 504 HTML: calls=%d err=%v", webHTMLCalls, webHTMLErr)
		}
		var webHTMLJSON bytes.Buffer
		reportExecuteError(&webHTMLJSON, webHTMLErr)
		if strings.Contains(webHTMLJSON.String(), canary) {
			t.Fatalf("web vault create 504 HTML JSON leaked canary: %s", webHTMLJSON.String())
		}
		var webHTMLDecoded map[string]any
		if uerr := json.Unmarshal(webHTMLJSON.Bytes(), &webHTMLDecoded); uerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", uerr, webHTMLJSON.String())
		}
		webHTMLHint := requireNonEmptyString(t, webHTMLDecoded, "recoveryHint")
		if _, hasCode := webHTMLDecoded["code"]; hasCode {
			t.Fatalf("web vault create 504 HTML must NOT fabricate code: %+v", webHTMLDecoded)
		}
		if webHTMLDecoded["outcome"] != "unknown" || webHTMLDecoded["httpStatus"] != float64(504) || webHTMLDecoded["stage"] != "Vault.CreateCredential" || !strings.Contains(webHTMLHint, "vault list --app shop_beta_ --category shared --all") {
			t.Fatalf("web vault create 504 HTML JSON mismatch: %+v", webHTMLDecoded)
		}

		// 2. stdin Vault create hitting HTTP 504 HTML -> preserves real httpStatus=504, stage, recoveryHint, text hint, zero retry & zero leak.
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
		stdinHint := requireNonEmptyString(t, stdinDecoded, "recoveryHint")
		if _, hasCode := stdinDecoded["code"]; hasCode {
			t.Fatalf("stdin vault create 504 HTML must NOT fabricate code: %+v", stdinDecoded)
		}
		if stdinDecoded["outcome"] != "unknown" || stdinDecoded["httpStatus"] != float64(504) || stdinDecoded["stage"] != "Vault.CreateCredential" || !strings.Contains(stdinHint, "makecli agent vault list --app shop_beta_ --category shared --all") {
			t.Fatalf("stdin vault create 504 JSON missing recovery metadata: %+v", stdinDecoded)
		}
		resolvedOutput = outputTable
		var stdinText bytes.Buffer
		reportExecuteError(&stdinText, stdinCreateErr)
		resolvedOutput = outputJSON
		if strings.Contains(stdinText.String(), canary) || !strings.Contains(stdinText.String(), "hint:") || !strings.Contains(stdinText.String(), "核对") {
			t.Fatalf("stdin vault create 504 text missing hint or leaked canary: %s", stdinText.String())
		}

		// 2b. m-05: Personal stdin Vault create with non-default --context & --profile carries exact category + --all + context/profile (never token).
		_, personalCreateErr := runWaveWithStdin(t, strings.NewReader(canary+"\n"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				Profile = "custom"
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.CreateCredential":
				return rawHTTPResp(504, "text/html", "<html>504</html>")
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "create", "--app", "shop_beta_", "--category", "personal", "--name", "Pers504", "--target", "https://git.qtech.cn", "--kind", "secret", "--input", "stdin", "--output", "json")
		var persJSON bytes.Buffer
		reportExecuteError(&persJSON, personalCreateErr)
		var persDecoded map[string]any
		_ = json.Unmarshal(persJSON.Bytes(), &persDecoded)
		persHint := requireNonEmptyString(t, persDecoded, "recoveryHint")
		if persDecoded["httpStatus"] != float64(504) || !strings.Contains(persHint, "makecli agent vault list --app shop_beta_ --category personal --all --context dev --profile custom") || strings.Contains(persHint, "--access-token") {
			t.Fatalf("personal vault create recoveryHint mismatch: %+v", persDecoded)
		}

		// 3. stdin Vault replace (--category personal + non-default context/profile) hitting HTTP 502 empty body -> httpStatus=502 + vault get recovery hint.
		replaceCalls := 0
		_, stdinRepErr := runWaveWithStdin(t, strings.NewReader(canary+"\n"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				Profile = "custom"
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return map[string]any{"connectionId": connID, "category": "personal", "scopeType": "USER_PERSONAL", "lifecycle": "manual", "referenceName": "K", "target": "https://git.qtech.cn", "kind": "secret", "version": 1}
			case "secret/v1/vault|Vault.ReplaceCredential":
				replaceCalls++
				return rawHTTPResp(502, "text/plain", "")
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "replace", connID, "--app", "shop_beta_", "--category", "personal", "--version", "1", "--input", "stdin", "--output", "json")
		if replaceCalls != 1 || !errors.Is(stdinRepErr, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("stdin vault replace 502 empty: calls=%d err=%v", replaceCalls, stdinRepErr)
		}
		var repJSON bytes.Buffer
		reportExecuteError(&repJSON, stdinRepErr)
		var repDecoded map[string]any
		_ = json.Unmarshal(repJSON.Bytes(), &repDecoded)
		repHint := requireNonEmptyString(t, repDecoded, "recoveryHint")
		if _, hasCode := repDecoded["code"]; hasCode {
			t.Fatalf("stdin vault replace 502 empty must NOT fabricate code: %+v", repDecoded)
		}
		if repDecoded["outcome"] != "unknown" || repDecoded["httpStatus"] != float64(502) || repDecoded["stage"] != "Vault.ReplaceCredential" || !strings.Contains(repHint, "makecli agent vault get "+connID+" --app shop_beta_ --category personal --context dev --profile custom") {
			t.Fatalf("stdin vault replace 502 JSON unexpected: %+v", repDecoded)
		}

		// Direct unit check on vaultRecoveryCommand for default production+default profile (omits redundant global flags).
		prevCtx, prevProf := Context, Profile
		Context, Profile = "", "default"
		if got := vaultRecoveryCommand("shop_beta_", "personal", "", "production"); got != "makecli agent vault list --app shop_beta_ --category personal --all" {
			Context, Profile = prevCtx, prevProf
			t.Fatalf("unexpected default vaultRecoveryCommand(create): %q", got)
		}
		if got := vaultRecoveryCommand("shop_beta_", "shared", connID, "production"); got != "makecli agent vault get "+connID+" --app shop_beta_ --category shared" {
			Context, Profile = prevCtx, prevProf
			t.Fatalf("unexpected default vaultRecoveryCommand(replace): %q", got)
		}
		Context, Profile = prevCtx, prevProf

		// 4. Feishu credential update hitting HTTP 504 JSON -> preserves httpStatus=504, code=504, stage, recoveryHint, outcome=unknown & zero leak.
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
		feishuHint := requireNonEmptyString(t, feishuDecoded, "recoveryHint")
		if feishuDecoded["outcome"] != "unknown" || feishuDecoded["httpStatus"] != float64(504) || feishuDecoded["code"] != float64(504) || feishuDecoded["stage"] != "feishu_credential_update" || feishuDecoded["resourceKey"] != "demo" || !strings.Contains(feishuHint, "makecli agent channel status demo --app shop --channel feishu") {
			t.Fatalf("feishu 504 JSON missing unknown outcome metadata: %+v", feishuDecoded)
		}

		// 4b. Feishu credential update hitting HTTP 504 HTML -> preserves httpStatus=504, stage, non-empty msg, recoveryHint, omits fake code, zero leak.
		_, feishuHTML504Err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "agent/v1/agent|GetResource":
				return json.RawMessage(boundFeishuAgent)
			case "agent/v1/feishu-registration/credential|UpdateResource":
				return rawHTTPResp(504, "text/html", "<html>504 "+canary+"</html>")
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "channel", "feishu", "credential", "demo", "--app", "shop", "--no-open-browser", "--output", "json")
		var feishuHTMLJSON bytes.Buffer
		reportExecuteError(&feishuHTMLJSON, feishuHTML504Err)
		if strings.Contains(feishuHTMLJSON.String(), canary) {
			t.Fatalf("feishu 504 HTML leaked canary: %s", feishuHTMLJSON.String())
		}
		var feishuHTMLDecoded map[string]any
		_ = json.Unmarshal(feishuHTMLJSON.Bytes(), &feishuHTMLDecoded)
		requireNonEmptyString(t, feishuHTMLDecoded, "msg")
		requireNonEmptyString(t, feishuHTMLDecoded, "recoveryHint")
		if _, hasCode := feishuHTMLDecoded["code"]; hasCode {
			t.Fatalf("feishu 504 HTML must NOT fabricate code: %+v", feishuHTMLDecoded)
		}
		if feishuHTMLDecoded["outcome"] != "unknown" || feishuHTMLDecoded["httpStatus"] != float64(504) || feishuHTMLDecoded["stage"] != "feishu_credential_update" {
			t.Fatalf("feishu 504 HTML JSON mismatch: %+v", feishuHTMLDecoded)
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

		// 5b. Definite HTTP 403 JSON without "code" on stdin create MUST NOT set outcome=unknown or fabricate code.
		_, create403Err := runWaveWithStdin(t, strings.NewReader(canary+"\n"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.CreateCredential":
				return rawHTTPResp(403, "application/json", `{}`)
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "create", "--app", "shop_beta_", "--name", "Def403", "--target", "https://git.qtech.cn", "--kind", "secret", "--input", "stdin", "--output", "json")
		if errors.Is(create403Err, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("HTTP 403 missing code must NOT wrap ErrSubmitOutcomeUnknown: %v", create403Err)
		}
		var c403JSON bytes.Buffer
		reportExecuteError(&c403JSON, create403Err)
		var c403Decoded map[string]any
		if uerr := json.Unmarshal(c403JSON.Bytes(), &c403Decoded); uerr != nil {
			t.Fatalf("invalid 403 JSON: %v\n%s", uerr, c403JSON.String())
		}
		if _, hasCode := c403Decoded["code"]; hasCode {
			t.Fatalf("HTTP 403 missing code must NOT fabricate code: %+v", c403Decoded)
		}
		if c403Decoded["httpStatus"] != float64(403) || c403Decoded["stage"] != "Vault.CreateCredential" || c403Decoded["outcome"] != nil {
			t.Fatalf("HTTP 403 missing code JSON mismatch: %+v", c403Decoded)
		}

		// 6. Read-only vault list hitting HTTP 504 HTML or JSON MUST NOT emit write outcome=unknown or recoveryHint.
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
			t.Fatalf("read-only vault list 504 HTML must NOT wrap ErrSubmitOutcomeUnknown: %v", list504Err)
		}
		var listHTMLOut bytes.Buffer
		reportExecuteError(&listHTMLOut, list504Err)
		if strings.Contains(listHTMLOut.String(), `"unknown"`) || strings.Contains(listHTMLOut.String(), "hint:") {
			t.Fatalf("read-only vault list 504 HTML output must NOT mark write outcome unknown: %s", listHTMLOut.String())
		}

		_, list504JSONErr := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.ListCredentials":
				return rawHTTPResp(504, "application/json", `{"code":504,"msg":"gw timeout"}`)
			default:
				return errors.New("unexpected: " + w.path)
			}
		}, "vault", "list", "--app", "shop_beta_", "--output", "json")
		if errors.Is(list504JSONErr, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("read-only vault list 504 JSON must NOT wrap ErrSubmitOutcomeUnknown: %v", list504JSONErr)
		}
		var listJSONOut bytes.Buffer
		reportExecuteError(&listJSONOut, list504JSONErr)
		var listDecoded map[string]any
		if uerr := json.Unmarshal(listJSONOut.Bytes(), &listDecoded); uerr != nil {
			t.Fatalf("invalid read-only 504 JSON: %v\n%s", uerr, listJSONOut.String())
		}
		if listDecoded["httpStatus"] != float64(504) || listDecoded["outcome"] != nil || listDecoded["recoveryHint"] != nil {
			t.Fatalf("read-only vault list 504 JSON must NOT include write outcome/recoveryHint: %+v", listDecoded)
		}
	})
}

func TestSanitizeTerminalInlineTextAndShellQuoteArg(t *testing.T) {
	sanitizeCases := []struct {
		name string
		in   string
		want string
	}{
		{"plain chinese", "  智书企飞团队  ", "智书企飞团队"},
		{"ansi csi color", "Make\x1b[31m团队\x1b[0m\n", "Make团队"},
		{"c1 8-bit csi", "Make\u009b31m团队", "Make团队"},
		{"osc8 hyperlink", "\x1b]8;;https://evil.example\x07click\x1b]8;;\x07", "click"},
		{"crlf collapsed", "A\n\rB", "A B"},
		{"unicode line and para sep", "A\u2028B\u2029C", "A B C"},
		{"bidi override stripped", "A\u202eB\u200fC", "ABC"},
	}
	for _, tc := range sanitizeCases {
		t.Run("sanitize_"+tc.name, func(t *testing.T) {
			if got := sanitizeTerminalInlineText(tc.in); got != tc.want {
				t.Fatalf("sanitizeTerminalInlineText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	quoteCases := []struct {
		name string
		in   string
		want string
	}{
		{"safe identifier", "shop_beta_1:prod", "shop_beta_1:prod"},
		{"space quoted", "freg A B", "'freg A B'"},
		{"single quote escaped", "a'b", `'a'\''b'`},
		{"ansi and space sanitized then quoted", "bad\x1b[31m id\n2", "'bad id 2'"},
		{"empty", "   ", "''"},
	}
	for _, tc := range quoteCases {
		t.Run("quote_"+tc.name, func(t *testing.T) {
			if got := shellQuoteArg(tc.in); got != tc.want {
				t.Fatalf("shellQuoteArg(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	t.Run("reportExecuteError text output strips ANSI and BiDi from remote API errors while keeping JSON intact", func(t *testing.T) {
		oldOut := resolvedOutput
		defer func() { resolvedOutput = oldOut }()

		dirtyErr := &api.AgentError{
			HTTPStatus: 400,
			Code:       400,
			Message:    "bad\x1b[31m org\u202e\u2028\x1b]8;;https://evil.example\x07click\x1b]8;;\x07",
		}
		resolvedOutput = outputTable
		var textBuf bytes.Buffer
		reportExecuteError(&textBuf, dirtyErr)
		gotText := textBuf.String()
		for _, bad := range []string{"\x1b", "[31m", "\u202e", "\u2028", "\x07"} {
			if strings.Contains(gotText, bad) {
				t.Fatalf("text reportExecuteError leaked %q in %q", bad, gotText)
			}
		}
		if !strings.Contains(gotText, "bad org click") {
			t.Fatalf("text reportExecuteError lost readable message: %q", gotText)
		}

		// Auth failed hint keeps legitimate multi-line layout while stripping ANSI/BiDi from remote err.
		authDirty := fmt.Errorf("%w: token\x1b[31m无效\u202e", api.ErrAuthFailed)
		var authBuf bytes.Buffer
		reportExecuteError(&authBuf, authDirty)
		if strings.ContainsAny(authBuf.String(), "\x1b\u202e") || strings.Contains(authBuf.String(), "[31m") || !strings.Contains(authBuf.String(), "\n    makecli login\n") {
			t.Fatalf("authFailed text output unexpected: %q", authBuf.String())
		}

		// JSON mode preserves original structured Message contract.
		resolvedOutput = outputJSON
		var jsonBuf bytes.Buffer
		reportExecuteError(&jsonBuf, dirtyErr)
		var decoded map[string]any
		if err := json.Unmarshal(jsonBuf.Bytes(), &decoded); err != nil {
			t.Fatalf("invalid JSON error: %v", err)
		}
		if decoded["msg"] != dirtyErr.Message {
			t.Fatalf("JSON error msg mutated: got %q want %q", decoded["msg"], dirtyErr.Message)
		}
	})
}
