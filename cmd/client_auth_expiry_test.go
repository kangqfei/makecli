// [INPUT]: cmd 包内的 agent update / configure verify / whoami / doctor / resolveProfile / newRepoClientFromProfile / reportExecuteError
// [OUTPUT]: 回归验证 TC-101（本地过期 JWT 在模拟服务端返回 200 时仍零请求拦截，不切换备用账号，短时会话自然到期后同样拦截，JSON/文本均给登录引导，whoami 凭据过期可自动重登而覆盖态不重登）。
// [POS]: cmd 模块本地 JWT 过期 fail-closed 行为的端到端单元测试。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/config"
	"github.com/spf13/cobra"
)

func stubCmdNow(t *testing.T, fn func() time.Time) {
	t.Helper()
	orig := cmdNow
	cmdNow = fn
	t.Cleanup(func() { cmdNow = orig })
}

func TestExpiredJWTBlocksAgentUpdateWithoutNetworkOrAccountSwitch(t *testing.T) {
	now := time.Date(2026, 12, 23, 11, 10, 0, 0, time.FixedZone("CST", 8*3600))
	stubCmdNow(t, func() time.Time { return now })

	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "explicit app and appRole (TC-101)",
			args: []string{"update", "demo", "--app", "shop_beta_", "--appRole", "beta", "--description", "SESSION88", "--output", "json"},
		},
		{
			name: "explicit app without appRole",
			args: []string{"update", "demo", "--app", "shop_beta_", "--description", "SESSION88", "--output", "json"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv(EnvAccessToken, "")
			t.Setenv(EnvContext, "")
			setAccessTokenFlag(t, "")
			setContextFlag(t, "test")
			setProfile(t, "default")

			// 同时写入已过期主账号与有效备用账号，验证绝不静默切换备用账号。
			expiredTok := fakeJWTWithClaims(t, map[string]any{
				"iat": now.Add(-2 * time.Hour).Unix(),
				"exp": now.Add(-time.Hour).Unix(),
			})
			validBackupTok := fakeJWTWithClaims(t, map[string]any{
				"iat": now.Add(-time.Minute).Unix(),
				"exp": now.Add(24 * time.Hour).Unix(),
			})
			if err := config.Save(config.Credentials{
				"default": {AccessToken: expiredTok, Context: "test"},
				"backup":  {AccessToken: validBackupTok, Context: "test"},
			}); err != nil {
				t.Fatal(err)
			}

			// 模拟即使服务端全部返回 200，客户端也不得发出任何请求。
			var hits []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits = append(hits, r.Method+" "+r.URL.Path+" "+r.Header.Get("X-Make-Target"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{"key":"shop_beta_","meta":{"appRole":"beta"}}}`))
			}))
			defer srv.Close()
			if err := config.SaveConfig(config.Config{
				"default": {MetaServerURL: srv.URL, Context: "test"},
			}); err != nil {
				t.Fatal(err)
			}
			stubMetaServer(t, "")

			var verifyRes *verifyResult
			_ = captureStdout(t, func() {
				var err error
				verifyRes, err = runConfigureVerify(outputJSON)
				if err != nil {
					t.Fatalf("runConfigureVerify: %v", err)
				}
			})
			if verifyRes.Valid {
				t.Fatalf("expected configure verify valid=false, got valid=true")
			}

			oldOut := resolvedOutput
			t.Cleanup(func() { resolvedOutput = oldOut })
			cmd := newAgentCmd()
			cmd.PersistentPreRun = func(c *cobra.Command, _ []string) { resolveInvokedOutput(c) }
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if !errors.Is(err, api.ErrAuthFailed) {
				t.Fatalf("expected api.ErrAuthFailed, got: %v", err)
			}
			if ExitCode(err) != 1 {
				t.Fatalf("ExitCode = %d, want 1", ExitCode(err))
			}
			if len(hits) != 0 {
				t.Fatalf("expected 0 HTTP requests for expired JWT, got: %v", hits)
			}

			// 验证 --output json 下错误出口返回合法 JSON 且带登录恢复提示、不伪造 httpStatus/code。
			var errBuf bytes.Buffer
			reportExecuteError(&errBuf, err)
			var decoded map[string]any
			if uerr := json.Unmarshal(errBuf.Bytes(), &decoded); uerr != nil {
				t.Fatalf("invalid JSON error output: %v\n%s", uerr, errBuf.String())
			}
			if _, hasHTTP := decoded["httpStatus"]; hasHTTP {
				t.Fatalf("local expiry must not fabricate httpStatus: %+v", decoded)
			}
			if _, hasCode := decoded["code"]; hasCode {
				t.Fatalf("local expiry must not fabricate code: %+v", decoded)
			}
			if decoded["stage"] != "auth" {
				t.Fatalf("stage = %v, want auth", decoded["stage"])
			}
			hint, _ := decoded["recoveryHint"].(string)
			if !strings.Contains(hint, "makecli login --context test --profile default") {
				t.Fatalf("recoveryHint missing login command with context/profile: %q", hint)
			}
		})
	}
}

func TestShortLivedTokenNaturalExpiryBlocksAgentUpdate(t *testing.T) {
	// 使用相对真实时钟的短时 exp，保证到期前 cmdNow 与 api 传输层 tokenNow 一致放行，
	// 再通过 cmdNow 推进跨过 exp 边界验证自然到期。
	now := time.Now().Truncate(time.Second)
	stubCmdNow(t, func() time.Time { return now })

	t.Setenv("HOME", t.TempDir())
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvContext, "")
	setAccessTokenFlag(t, "")
	setContextFlag(t, "test")
	setProfile(t, "default")

	shortTok := fakeJWTWithClaims(t, map[string]any{
		"iat": now.Unix(),
		"exp": now.Add(30 * time.Second).Unix(),
	})
	if err := config.Save(config.Credentials{
		"default": {AccessToken: shortTok, Context: "test"},
	}); err != nil {
		t.Fatal(err)
	}

	updateHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Make-Target") == "MakeService.UpdateResource" {
			updateHits++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":[],"pagination":{"total":0}}`))
	}))
	defer srv.Close()
	if err := config.SaveConfig(config.Config{
		"default": {MetaServerURL: srv.URL, Context: "test"},
	}); err != nil {
		t.Fatal(err)
	}
	stubMetaServer(t, "")

	// 到期前校验有效
	var before *verifyResult
	_ = captureStdout(t, func() {
		var err error
		before, err = runConfigureVerify(outputJSON)
		if err != nil {
			t.Fatalf("verify before expiry: %v", err)
		}
	})
	if !before.Valid {
		t.Fatalf("expected valid before expiry, got: %s", before.Message)
	}

	// 自然跨过 exp 边界（exact now == exp）
	now = now.Add(30 * time.Second)

	var after *verifyResult
	_ = captureStdout(t, func() {
		var err error
		after, err = runConfigureVerify(outputJSON)
		if err != nil {
			t.Fatalf("verify after expiry: %v", err)
		}
	})
	if after.Valid || !strings.Contains(after.Message, "token expired") {
		t.Fatalf("expected expired after boundary, got: %+v", after)
	}

	oldOut := resolvedOutput
	t.Cleanup(func() { resolvedOutput = oldOut })
	cmd := newAgentCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"update", "demo", "--app", "shop_beta_", "--appRole", "beta", "--description", "SESSION88", "--output", "json"})
	err := cmd.Execute()
	if !errors.Is(err, api.ErrAuthFailed) {
		t.Fatalf("expected ErrAuthFailed after natural expiry, got: %v", err)
	}
	if updateHits != 0 {
		t.Fatalf("expected 0 UpdateResource requests after natural expiry, got %d", updateHits)
	}
}

func TestExpiredOverrideTokenAndRepoClientFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stubCmdNow(t, func() time.Time { return now })

	expiredTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(-time.Minute).Unix()})
	validTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(time.Hour).Unix()})

	for _, tc := range []struct {
		name     string
		flagTok  string
		envTok   string
		wantHint string
	}{
		{"expired --access-token", expiredTok, "", "--access-token"},
		{"expired $MAKE_ACCESS_TOKEN", "", expiredTok, "$" + EnvAccessToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv(EnvAccessToken, tc.envTok)
			setAccessTokenFlag(t, tc.flagTok)
			setProfile(t, "default")
			if err := config.Save(config.Credentials{"default": {AccessToken: validTok}}); err != nil {
				t.Fatal(err)
			}

			if _, _, _, err := resolveProfile(); !errors.Is(err, api.ErrAuthFailed) {
				t.Fatalf("resolveProfile expected ErrAuthFailed, got: %v", err)
			}
			if _, _, _, err := newRepoClientFromProfile(); !errors.Is(err, api.ErrAuthFailed) {
				t.Fatalf("newRepoClientFromProfile expected ErrAuthFailed, got: %v", err)
			}

			oldOut := resolvedOutput
			resolvedOutput = outputJSON
			t.Cleanup(func() { resolvedOutput = oldOut })
			var buf bytes.Buffer
			reportExecuteError(&buf, api.CheckTokenExpired(expiredTok, now))
			var decoded map[string]any
			if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
			}
			hint, _ := decoded["recoveryHint"].(string)
			if !strings.Contains(hint, tc.wantHint) {
				t.Fatalf("recoveryHint = %q, want substring %q", hint, tc.wantHint)
			}
		})
	}
}

func TestWhoamiAutoReloginAndDoctorDetectExpiredJWT(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	stubCmdNow(t, func() time.Time { return now })

	expiredTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(-time.Minute).Unix()})
	freshTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(time.Hour).Unix()})

	t.Run("whoami credentials expired triggers login without sending expired token", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv(EnvAccessToken, "")
		setAccessTokenFlag(t, "")
		setProfile(t, "default")
		saveToken(t, expiredTok)

		expiredSeen := false
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") == "Bearer "+expiredTok {
				expiredSeen = true
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "ok",
				"data": map[string]any{
					"id": "1001", "name": "alice",
					"tenant": map[string]any{"id": "10", "tenantName": "Make"},
					"valid":  true,
				},
			})
		}))
		defer srv.Close()
		if err := config.SaveConfig(config.Config{
			"default": {MetaServerURL: srv.URL},
		}); err != nil {
			t.Fatal(err)
		}
		stubMetaServer(t, "")

		loginCalls := stubLogin(t, func() error {
			saveToken(t, freshTok)
			return nil
		})

		var err error
		_ = captureStderr(t, func() {
			_ = captureStdout(t, func() { err = runWhoami(outputJSON) })
		})
		if err != nil {
			t.Fatalf("runWhoami: %v", err)
		}
		if *loginCalls != 1 {
			t.Fatalf("loginCalls = %d, want 1", *loginCalls)
		}
		if expiredSeen {
			t.Fatal("expired JWT must not be transmitted to server before relogin")
		}
	})

	t.Run("whoami env override expired fails without login or HTTP", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv(EnvAccessToken, expiredTok)
		setAccessTokenFlag(t, "")
		setProfile(t, "default")

		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits++
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		stubMetaServer(t, srv.URL)
		loginCalls := stubLogin(t, func() error {
			t.Error("login must not run when token comes from env")
			return nil
		})

		err := runWhoami(outputJSON)
		if !errors.Is(err, api.ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed, got: %v", err)
		}
		if *loginCalls != 0 || hits != 0 {
			t.Fatalf("loginCalls=%d hits=%d, want 0/0", *loginCalls, hits)
		}
	})

	t.Run("doctor flags expired JWT", func(t *testing.T) {
		healthyDoctorEnv(t)
		setAccessTokenFlag(t, "")
		if err := config.Save(config.Credentials{"default": {AccessToken: expiredTok}}); err != nil {
			t.Fatal(err)
		}
		var err error
		out := squash(captureStdout(t, func() { err = runDoctor(false) }))
		if !errors.Is(err, errDoctorFailed) {
			t.Fatalf("expected errDoctorFailed, got %v\n%s", err, out)
		}
		if !strings.Contains(out, "✗ token") || !strings.Contains(out, "token expired") || !strings.Contains(out, "makecli login --profile default") {
			t.Fatalf("doctor output missing expired token diagnostic:\n%s", out)
		}
	})

	t.Run("reportExecuteError JSON remote 401 AgentError includes recoveryHint", func(t *testing.T) {
		oldOut := resolvedOutput
		resolvedOutput = outputJSON
		t.Cleanup(func() { resolvedOutput = oldOut })
		t.Setenv(EnvAccessToken, "")
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		setProfile(t, "default")

		remote401 := &api.AgentError{HTTPStatus: 401, Code: 401, Message: "QA expired"}
		var buf bytes.Buffer
		reportExecuteError(&buf, remote401)
		var decoded map[string]any
		if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
			t.Fatalf("invalid JSON: %v\n%s", err, buf.String())
		}
		hint, _ := decoded["recoveryHint"].(string)
		if decoded["httpStatus"] != float64(401) || decoded["code"] != float64(401) || !strings.Contains(hint, "makecli login --context test --profile default") {
			t.Fatalf("remote 401 JSON missing expected fields/recoveryHint: %+v", decoded)
		}
	})
}
