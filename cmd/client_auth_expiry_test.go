// [INPUT]: cmd 包内的 agent update / configure verify / whoami / doctor / resolveProfile / newRepoClientFromProfile / pushHead / fetchDeployBranch / publishSkill / wrapFeishuPollError / wrapFeishuWriteOutcomeError / reportExecuteError
// [OUTPUT]: 回归验证 TC-101（正常过期、畸形 iat+过期 exp、exp<=0、畸形 exp 在 verify/agent update 均零请求拦截；不切备用账号；短时会话经统一时钟自然到期；Git push/fetch 在 CreateRepository 后与 /info/refs 发现后到期拦截；模拟服务器分别让 GetApp 与 UpdateAgent 返回 HTTP 401 均输出合法 JSON 与登录恢复引导且脱敏回显凭证；publishSkill 发包前过期不提示查 status；Feishu 轮询 401 先给续凭证再留续查；真实 outcome=unknown/502 不被鉴权提示覆盖）。
// [POS]: cmd 模块本地 JWT 过期 fail-closed 与鉴权错误呈现的端到端单元测试。
// [PROTOCOL]: 变更时更新此头部，然后检查 CLAUDE.md
package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/config"
	"github.com/qfeius/makecli/internal/secureinput"
	"github.com/spf13/cobra"
)

func stubCmdNow(t *testing.T, fn func() time.Time) {
	t.Helper()
	orig := cmdNow
	cmdNow = fn
	t.Cleanup(func() { cmdNow = orig })
}

// isolateConfigEnv 同时隔离 HOME 与 MAKE_CLI_CONFIG_DIR，防止在设置了 MAKE_CLI_CONFIG_DIR 的主机上覆写真实凭证和配置。
func isolateConfigEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv(config.EnvConfigDir, t.TempDir())
}

func fakeJWTRawPayload(payload string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc([]byte(payload)) + "." + enc([]byte("signature"))
}

func pktLine(s string) string {
	return fmt.Sprintf("%04x%s", len(s)+4, s)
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
			isolateConfigEnv(t)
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
			if !strings.Contains(verifyRes.Message, "makecli login --context test --profile default") {
				t.Fatalf("configure verify message missing --context/--profile login command: %q", verifyRes.Message)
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

func TestMalformedIATAndNonPositiveOrMalformedExpBlockedAcrossVerifyAndAgentUpdate(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stubCmdNow(t, func() time.Time { return now })
	expiredSec := fmt.Sprintf("%d", now.Add(-time.Minute).Unix())

	cases := []struct {
		name    string
		payload string
	}{
		{"string iat + expired exp", `{"iat":"not-a-number","exp":` + expiredSec + `}`},
		{"array iat + expired exp", `{"iat":[1,2],"exp":` + expiredSec + `}`},
		{"overflow iat + expired exp", `{"iat":1e309,"exp":` + expiredSec + `}`},
		{"explicit exp=0", `{"exp":0}`},
		{"explicit negative exp", `{"exp":-10}`},
		{"malformed string exp", `{"exp":"soon"}`},
		{"malformed null exp", `{"exp":null}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigEnv(t)
			t.Setenv(EnvAccessToken, "")
			t.Setenv(EnvContext, "")
			setAccessTokenFlag(t, "")
			setContextFlag(t, "test")
			setProfile(t, "default")

			tok := fakeJWTRawPayload(tc.payload)
			if err := config.Save(config.Credentials{
				"default": {AccessToken: tok, Context: "test"},
			}); err != nil {
				t.Fatal(err)
			}

			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{}}`))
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
				t.Fatalf("configure verify expected valid=false for %s, got true", tc.name)
			}

			oldOut := resolvedOutput
			t.Cleanup(func() { resolvedOutput = oldOut })
			cmd := newAgentCmd()
			cmd.PersistentPreRun = func(c *cobra.Command, _ []string) { resolveInvokedOutput(c) }
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"update", "demo", "--app", "shop_beta_", "--appRole", "beta", "--description", "SESSION88", "--output", "json"})
			err := cmd.Execute()
			if !errors.Is(err, api.ErrAuthFailed) || ExitCode(err) != 1 {
				t.Fatalf("agent update expected ErrAuthFailed/exit=1 for %s, got %v (exit=%d)", tc.name, err, ExitCode(err))
			}
			if hits.Load() != 0 {
				t.Fatalf("%s expected 0 HTTP requests across verify + agent update, got %d", tc.name, hits.Load())
			}
		})
	}
}

func TestShortLivedTokenNaturalExpiryBlocksAgentUpdate(t *testing.T) {
	// buildProfileClient 通过 api.WithClock 共享 cmdNow，使用完全确定性时钟消除真实时间窗抖动。
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stubCmdNow(t, func() time.Time { return now })

	isolateConfigEnv(t)
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvContext, "")
	setAccessTokenFlag(t, "")
	setContextFlag(t, "test")
	setProfile(t, "default")

	shortTok := fakeJWTWithClaims(t, map[string]any{
		"iat": now.Unix(),
		"exp": now.Add(5 * time.Second).Unix(),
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
	now = now.Add(5 * time.Second)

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
	cmd.PersistentPreRun = func(c *cobra.Command, _ []string) { resolveInvokedOutput(c) }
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

func TestGitHTTPMidFlightExpiryBlocksPushAndFetch(t *testing.T) {
	t.Run("expired after CreateRepository blocks pushHead and fetchDeployBranch with zero Git HTTP calls", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		stubCmdNow(t, func() time.Time { return now })

		var gitHits atomic.Int32
		gitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			gitHits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer gitSrv.Close()

		dir := t.TempDir()
		repo, err := git.PlainInit(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := stageAndCommit(repo, "init"); err != nil {
			t.Fatal(err)
		}
		head, err := repo.Head()
		if err != nil {
			t.Fatal(err)
		}

		// 模拟 CreateRepository 返回时尚未过期，随后跨过到期时刻再进 pushHead / fetchDeployBranch。
		shortTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(2 * time.Second).Unix()})
		now = now.Add(5 * time.Second)

		pushErr := pushHead(repo, head.Hash().String(), gitSrv.URL+"/org/app.git", shortTok, false)
		var preSend *api.PreSendError
		if !errors.Is(pushErr, api.ErrAuthFailed) || !errors.As(pushErr, &preSend) {
			t.Fatalf("pushHead expected PreSendError wrapping ErrAuthFailed, got: %v", pushErr)
		}

		emptyRepo, err := git.PlainInit(t.TempDir(), false)
		if err != nil {
			t.Fatal(err)
		}
		_, fetchErr := fetchDeployBranch(emptyRepo, gitSrv.URL+"/org/app.git", shortTok)
		preSend = nil
		if !errors.Is(fetchErr, api.ErrAuthFailed) || !errors.As(fetchErr, &preSend) {
			t.Fatalf("fetchDeployBranch expected PreSendError wrapping ErrAuthFailed, got: %v", fetchErr)
		}
		if gitHits.Load() != 0 {
			t.Fatalf("expected 0 Git HTTP requests after post-CreateRepository expiry, got %d", gitHits.Load())
		}
	})

	t.Run("expired between /info/refs discovery and pack POST blocks pushHead and fetchDeployBranch", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		stubCmdNow(t, func() time.Time { return now })

		var infoRefsHits, receivePackHits, uploadPackHits atomic.Int32
		gitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/info/refs") && r.URL.Query().Get("service") == "git-receive-pack":
				infoRefsHits.Add(1)
				// 发现阶段放行，但在随后 git-receive-pack POST 前跨过到期时刻。
				now = now.Add(10 * time.Second)
				w.Header().Set("Content-Type", "application/x-git-receive-pack-advertisement")
				_, _ = w.Write([]byte(
					pktLine("# service=git-receive-pack\n") +
						"0000" +
						pktLine("0000000000000000000000000000000000000000 capabilities^{}\x00report-status delete-refs ofs-delta\n") +
						"0000",
				))
			case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
				receivePackHits.Add(1)
				w.WriteHeader(http.StatusOK)
			case strings.HasSuffix(r.URL.Path, "/info/refs") && r.URL.Query().Get("service") == "git-upload-pack":
				infoRefsHits.Add(1)
				// 发现阶段放行，但在随后 git-upload-pack POST 前跨过到期时刻。
				now = now.Add(10 * time.Second)
				w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
				_, _ = w.Write([]byte(
					pktLine("# service=git-upload-pack\n") +
						"0000" +
						pktLine("1111111111111111111111111111111111111111 refs/heads/main\x00multi_ack_detailed side-band-64k ofs-delta\n") +
						"0000",
				))
			case strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
				uploadPackHits.Add(1)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer gitSrv.Close()

		// 1) pushHead: /info/refs 成功一次，git-receive-pack 零次，返回 ErrAuthFailed + PreSendError
		pushDir := t.TempDir()
		pushRepo, err := git.PlainInit(pushDir, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pushDir, "app.yaml"), []byte("kind: Make.App\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err := stageAndCommit(pushRepo, "init"); err != nil {
			t.Fatal(err)
		}
		head, err := pushRepo.Head()
		if err != nil {
			t.Fatal(err)
		}

		pushTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(3 * time.Second).Unix()})
		pushErr := pushHead(pushRepo, head.Hash().String(), gitSrv.URL+"/org/app.git", pushTok, false)
		var preSend *api.PreSendError
		if !errors.Is(pushErr, api.ErrAuthFailed) || !errors.As(pushErr, &preSend) {
			t.Fatalf("pushHead mid-flight expiry expected PreSendError wrapping ErrAuthFailed, got: %v", pushErr)
		}
		if receivePackHits.Load() != 0 {
			t.Fatalf("git-receive-pack must not be sent after expiry, hits=%d", receivePackHits.Load())
		}

		// 2) fetchDeployBranch: 重置时钟，/info/refs 成功一次，git-upload-pack 零次，返回 ErrAuthFailed + PreSendError
		now = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		fetchRepo, err := git.PlainInit(t.TempDir(), false)
		if err != nil {
			t.Fatal(err)
		}
		fetchTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(3 * time.Second).Unix()})
		_, fetchErr := fetchDeployBranch(fetchRepo, gitSrv.URL+"/org/app.git", fetchTok)
		preSend = nil
		if !errors.Is(fetchErr, api.ErrAuthFailed) || !errors.As(fetchErr, &preSend) {
			t.Fatalf("fetchDeployBranch mid-flight expiry expected PreSendError wrapping ErrAuthFailed, got: %v", fetchErr)
		}
		if uploadPackHits.Load() != 0 {
			t.Fatalf("git-upload-pack must not be sent after expiry, hits=%d", uploadPackHits.Load())
		}
		if infoRefsHits.Load() != 2 {
			t.Fatalf("expected exactly 2 /info/refs discovery calls (push + fetch), got %d", infoRefsHits.Load())
		}
	})
}

func TestRemote401OnGetAppAndUpdateAgentReturnJSONWithLoginHint(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stubCmdNow(t, func() time.Time { return now })
	liveTok := fakeJWTWithClaims(t, map[string]any{
		"iat": now.Add(-time.Minute).Unix(),
		"exp": now.Add(time.Hour).Unix(),
	})

	for _, tc := range []struct {
		name           string
		getAppStatus   int
		getAppBody     string
		updateStatus   int
		updateBody     string
		wantGetHits    int32
		wantUpdateHits int32
		wantHTTPStatus float64 // 0 表示普通 Meta 401（不伪造 httpStatus）
	}{
		{
			name:           "GetApp HTTP 401 code 401 stops before UpdateAgent",
			getAppStatus:   http.StatusUnauthorized,
			getAppBody:     `{"code":401,"msg":"meta token rejected Bearer ` + liveTok + `"}`,
			wantGetHits:    1,
			wantUpdateHits: 0,
		},
		{
			name:           "GetApp HTTP 401 empty body stops before UpdateAgent",
			getAppStatus:   http.StatusUnauthorized,
			getAppBody:     ``,
			wantGetHits:    1,
			wantUpdateHits: 0,
		},
		{
			name:           "UpdateAgent HTTP 401 returns structured AgentError JSON with recoveryHint",
			getAppStatus:   http.StatusOK,
			getAppBody:     `{"code":200,"msg":"ok","data":{"key":"shop_beta_","name":"Shop","meta":{"appRole":"beta"}}}`,
			updateStatus:   http.StatusUnauthorized,
			updateBody:     `{"code":401,"msg":"agent token expired Bearer ` + liveTok + `","data":{"reason":"unauthorized"}}`,
			wantGetHits:    1,
			wantUpdateHits: 1,
			wantHTTPStatus: 401,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateConfigEnv(t)
			t.Setenv(EnvAccessToken, "")
			t.Setenv(EnvContext, "")
			setAccessTokenFlag(t, "")
			setContextFlag(t, "test")
			setProfile(t, "default")
			if err := config.Save(config.Credentials{
				"default": {AccessToken: liveTok, Context: "test"},
			}); err != nil {
				t.Fatal(err)
			}

			var getHits, updateHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/make/meta/v1/app":
					getHits.Add(1)
					w.WriteHeader(tc.getAppStatus)
					_, _ = w.Write([]byte(tc.getAppBody))
				case "/api/make/agent/v1/agent":
					updateHits.Add(1)
					status := tc.updateStatus
					if status == 0 {
						status = http.StatusInternalServerError
					}
					w.WriteHeader(status)
					_, _ = w.Write([]byte(tc.updateBody))
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			if err := config.SaveConfig(config.Config{
				"default": {MetaServerURL: srv.URL, Context: "test"},
			}); err != nil {
				t.Fatal(err)
			}
			stubMetaServer(t, "")

			oldOut := resolvedOutput
			t.Cleanup(func() { resolvedOutput = oldOut })
			cmd := newAgentCmd()
			cmd.PersistentPreRun = func(c *cobra.Command, _ []string) { resolveInvokedOutput(c) }
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			// 传入 --appRole beta（对齐 TC-101），触发前置 Meta GetApp 校验，再进入 UpdateAgent。
			cmd.SetArgs([]string{"update", "demo", "--app", "shop_beta_", "--appRole", "beta", "--description", "SESSION88", "--output", "json"})
			err := cmd.Execute()
			if !errors.Is(err, api.ErrAuthFailed) {
				t.Fatalf("expected api.ErrAuthFailed, got: %v", err)
			}
			if ExitCode(err) != 1 {
				t.Fatalf("ExitCode = %d, want 1", ExitCode(err))
			}
			if getHits.Load() != tc.wantGetHits || updateHits.Load() != tc.wantUpdateHits {
				t.Fatalf("hits get=%d update=%d, want %d/%d", getHits.Load(), updateHits.Load(), tc.wantGetHits, tc.wantUpdateHits)
			}

			var buf bytes.Buffer
			reportExecuteError(&buf, err)
			if strings.Contains(buf.String(), liveTok) {
				t.Fatalf("JSON error output leaked echoed token: %s", buf.String())
			}
			var decoded map[string]any
			if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
				t.Fatalf("invalid JSON error output: %v\n%s", uerr, buf.String())
			}
			hint, _ := decoded["recoveryHint"].(string)
			if !strings.Contains(hint, "makecli login --context test --profile default") {
				t.Fatalf("recoveryHint missing login guidance: %+v", decoded)
			}
			if tc.wantHTTPStatus != 0 && decoded["httpStatus"] != tc.wantHTTPStatus {
				t.Fatalf("httpStatus = %v, want %v", decoded["httpStatus"], tc.wantHTTPStatus)
			}
		})
	}
}

func TestCommandErrorContextPreservesAuthAndUnknownRecoveryHints(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stubCmdNow(t, func() time.Time { return now })

	t.Run("publishSkill pre-send expiry omits unsent requestId and skill status hint", func(t *testing.T) {
		isolateConfigEnv(t)
		t.Setenv(EnvAccessToken, "")
		t.Setenv(EnvContext, "")
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		setProfile(t, "default")

		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		expiredTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(-time.Minute).Unix()})
		c := api.New(srv.URL+"/api/make", expiredTok, api.WithClock(func() time.Time { return now }))
		_, err := publishSkill(context.Background(), c, api.PluginWrite{
			AppKey:    "shop_beta_",
			Key:       "demo-skill",
			RequestID: "req_unsent_123",
		})
		if !errors.Is(err, api.ErrAuthFailed) {
			t.Fatalf("expected ErrAuthFailed, got: %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP hits, got %d", hits.Load())
		}

		oldOut := resolvedOutput
		resolvedOutput = outputJSON
		t.Cleanup(func() { resolvedOutput = oldOut })
		var buf bytes.Buffer
		reportExecuteError(&buf, err)
		var decoded map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", uerr, buf.String())
		}
		if decoded["stage"] != "skill_publish" {
			t.Fatalf("stage = %v, want skill_publish", decoded["stage"])
		}
		if _, hasReq := decoded["requestId"]; hasReq {
			t.Fatalf("pre-send publish failure must not expose unsent requestId: %+v", decoded)
		}
		hint, _ := decoded["recoveryHint"].(string)
		if !strings.Contains(hint, "makecli login --context test --profile default") {
			t.Fatalf("recoveryHint missing auth renewal guidance: %q", hint)
		}
		if strings.Contains(hint, "agent skill status") || strings.Contains(hint, "req_unsent_123") {
			t.Fatalf("pre-send publish failure must not suggest polling unsent skill status: %q", hint)
		}
	})

	t.Run("feishu poll 401 surfaces auth renewal first and preserves session resume command", func(t *testing.T) {
		isolateConfigEnv(t)
		t.Setenv(EnvAccessToken, "")
		t.Setenv(EnvContext, "")
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		setProfile(t, "default")

		for _, tc := range []struct {
			name string
			err  error
		}{
			{"remote AgentError 401", &api.AgentError{HTTPStatus: 401, Code: 401, Message: "token expired"}},
			{"local pre-send ErrAuthFailed", &api.PreSendError{Err: api.CheckTokenExpired(fakeJWTWithClaims(t, map[string]any{"exp": now.Add(-time.Minute).Unix()}), now)}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wrapped := wrapFeishuPollError("demo", "shop_beta_", "freg_401_1", "test", tc.err)
				oldOut := resolvedOutput
				resolvedOutput = outputJSON
				t.Cleanup(func() { resolvedOutput = oldOut })
				var buf bytes.Buffer
				reportExecuteError(&buf, wrapped)
				var decoded map[string]any
				if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
					t.Fatalf("invalid JSON: %v\n%s", uerr, buf.String())
				}
				hint, _ := decoded["recoveryHint"].(string)
				loginIdx := strings.Index(hint, "makecli login --context test --profile default")
				resumeIdx := strings.Index(hint, "makecli agent channel feishu register demo --app shop_beta_ --session-id freg_401_1")
				if loginIdx < 0 || resumeIdx < 0 || loginIdx > resumeIdx {
					t.Fatalf("expected auth renewal before session resume in recoveryHint, got: %q", hint)
				}
			})
		}
	})

	t.Run("genuine outcomeUnknown 502 with code 401 never overwritten by auth hint", func(t *testing.T) {
		isolateConfigEnv(t)
		t.Setenv(EnvAccessToken, "")
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		setProfile(t, "default")

		ambig502 := &api.AmbiguousResponseError{
			HTTPStatus: http.StatusBadGateway,
			Err:        &api.AgentError{HTTPStatus: http.StatusBadGateway, Code: 401, Message: "bad gateway"},
		}
		wrapped := wrapFeishuWriteOutcomeError("feishu_bind", "demo", "shop_beta_", "test", ambig502)
		if !errors.Is(wrapped, secureinput.ErrSubmitOutcomeUnknown) {
			t.Fatalf("expected ErrSubmitOutcomeUnknown, got: %v", wrapped)
		}

		oldOut := resolvedOutput
		resolvedOutput = outputJSON
		t.Cleanup(func() { resolvedOutput = oldOut })
		var buf bytes.Buffer
		reportExecuteError(&buf, wrapped)
		var decoded map[string]any
		if uerr := json.Unmarshal(buf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON: %v\n%s", uerr, buf.String())
		}
		if decoded["outcome"] != "unknown" {
			t.Fatalf("expected outcome=unknown, got: %+v", decoded)
		}
		hint, _ := decoded["recoveryHint"].(string)
		if !strings.Contains(hint, "agent channel status demo") || strings.Contains(hint, "makecli login") {
			t.Fatalf("unknown outcome recoveryHint must keep verification command without login override: %q", hint)
		}
	})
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
			isolateConfigEnv(t)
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
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	stubCmdNow(t, func() time.Time { return now })

	expiredTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(-time.Minute).Unix()})
	freshTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(time.Hour).Unix()})

	t.Run("whoami credentials expired triggers login without sending expired token", func(t *testing.T) {
		isolateConfigEnv(t)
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
		isolateConfigEnv(t)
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

	t.Run("doctor flags expired JWT with context and profile login hint", func(t *testing.T) {
		healthyDoctorEnv(t)
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		if err := config.Save(config.Credentials{"default": {AccessToken: expiredTok, Context: "test"}}); err != nil {
			t.Fatal(err)
		}
		var err error
		out := squash(captureStdout(t, func() { err = runDoctor(false) }))
		if !errors.Is(err, errDoctorFailed) {
			t.Fatalf("expected errDoctorFailed, got %v\n%s", err, out)
		}
		if !strings.Contains(out, "✗ token") || !strings.Contains(out, "token expired") || !strings.Contains(out, "makecli login --context test --profile default") {
			t.Fatalf("doctor output missing expired token diagnostic:\n%s", out)
		}
	})

	t.Run("text authFailedHint preserves explicit context and strips control chars", func(t *testing.T) {
		isolateConfigEnv(t)
		oldOut := resolvedOutput
		resolvedOutput = outputTable
		t.Cleanup(func() { resolvedOutput = oldOut })
		t.Setenv(EnvAccessToken, "")
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		setProfile(t, "work")

		var buf bytes.Buffer
		reportExecuteError(&buf, fmt.Errorf("%w [401]: bad\x1b[31m token\u202e", api.ErrAuthFailed))
		got := buf.String()
		if strings.ContainsAny(got, "\x1b\u202e") || !strings.Contains(got, "makecli login --context test --profile work") {
			t.Fatalf("unexpected text auth error output: %q", got)
		}
	})

	t.Run("doctor reports malformed exp distinctly from expired", func(t *testing.T) {
		healthyDoctorEnv(t)
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		malformedTok := fakeJWTRawPayload(`{"exp":"soon"}`)
		if err := config.Save(config.Credentials{"default": {AccessToken: malformedTok, Context: "test"}}); err != nil {
			t.Fatal(err)
		}
		var err error
		out := squash(captureStdout(t, func() { err = runDoctor(false) }))
		if !errors.Is(err, errDoctorFailed) {
			t.Fatalf("expected errDoctorFailed, got %v\n%s", err, out)
		}
		if !strings.Contains(out, "malformed exp claim") || strings.Contains(out, "token expired") {
			t.Fatalf("doctor expected malformed exp wording (not expired):\n%s", out)
		}
	})
}

func TestSkillPushRunExpiryBeforePublishAndPostSendRedirect(t *testing.T) {
	digest := strings.Repeat("a", 64)
	readyCandidate := map[string]any{
		"name":        "Demo",
		"description": "demo skill",
		"package": map[string]any{
			"sourceType":     "github",
			"entryPath":      "SKILL.md",
			"manifestDigest": digest,
			"files": []map[string]any{
				{"path": "SKILL.md", "mediaType": "text/markdown", "size": 10, "digestSha256": digest},
			},
		},
	}

	t.Run("token expires between preview and publish suppresses Publishing requestId on stderr and omits status hint", func(t *testing.T) {
		now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
		stubCmdNow(t, func() time.Time { return now })
		isolateConfigEnv(t)
		t.Setenv(EnvAccessToken, "")
		t.Setenv(EnvContext, "")
		setAccessTokenFlag(t, "")
		setContextFlag(t, "test")
		setProfile(t, "default")

		shortTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(3 * time.Second).Unix()})
		if err := config.Save(config.Credentials{"default": {AccessToken: shortTok, Context: "test"}}); err != nil {
			t.Fatal(err)
		}

		var previewHits, publishHits atomic.Int32
		var previewReqID string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				RequestID string `json:"requestId"`
				DryRun    bool   `json:"dryRun"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Make-Agent-Capabilities", api.PluginPackageV1)
			if body.DryRun {
				previewHits.Add(1)
				previewReqID = body.RequestID
				// 预览成功后推进时钟使其越过到期边界，模拟确认等待期间自然过期。
				now = now.Add(10 * time.Second)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200, "msg": "ok",
					"data": map[string]any{
						"requestId":  body.RequestID,
						"dryRun":     true,
						"status":     "ready",
						"sourceKind": "github",
						"candidate":  readyCandidate,
					},
				})
				return
			}
			publishHits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		if err := config.SaveConfig(config.Config{"default": {MetaServerURL: srv.URL, Context: "test"}}); err != nil {
			t.Fatal(err)
		}
		stubMetaServer(t, "")

		oldOut := resolvedOutput
		t.Cleanup(func() { resolvedOutput = oldOut })
		var runErr error
		stderr := captureStderr(t, func() {
			cmd := newAgentCmd()
			cmd.PersistentPreRun = func(c *cobra.Command, _ []string) { resolveInvokedOutput(c) }
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{
				"skill", "push", "gh:org/repo",
				"--app", "shop_beta_", "--yes",
				"--request-id", "pub_unsent_42",
				"--output", "json",
			})
			runErr = cmd.Execute()
		})

		if !errors.Is(runErr, api.ErrAuthFailed) {
			t.Fatalf("expected api.ErrAuthFailed, got: %v", runErr)
		}
		if previewHits.Load() != 1 || publishHits.Load() != 0 {
			t.Fatalf("hits preview=%d publish=%d, want 1/0", previewHits.Load(), publishHits.Load())
		}
		if previewReqID == "" || !strings.Contains(stderr, previewReqID) {
			t.Fatalf("stderr missing preview receipt requestId %q:\n%s", previewReqID, stderr)
		}
		if strings.Contains(stderr, "Publishing requestId=") || strings.Contains(stderr, "pub_unsent_42") {
			t.Fatalf("stderr must not print unsent publish requestId:\n%s", stderr)
		}

		var errBuf bytes.Buffer
		reportExecuteError(&errBuf, runErr)
		var decoded map[string]any
		if uerr := json.Unmarshal(errBuf.Bytes(), &decoded); uerr != nil {
			t.Fatalf("invalid JSON error: %v\n%s", uerr, errBuf.String())
		}
		if decoded["stage"] != "skill_publish" {
			t.Fatalf("stage = %v, want skill_publish", decoded["stage"])
		}
		if _, hasReq := decoded["requestId"]; hasReq {
			t.Fatalf("pre-send expiry must omit unsent requestId: %+v", decoded)
		}
		hint, _ := decoded["recoveryHint"].(string)
		if !strings.Contains(hint, "makecli login --context test --profile default") || strings.Contains(hint, "agent skill status") {
			t.Fatalf("unexpected recoveryHint: %q", hint)
		}
	})

	for _, redirectCode := range []int{http.StatusSeeOther, http.StatusTemporaryRedirect} {
		t.Run(fmt.Sprintf("post-send HTTP %d redirect keeps requestId and skill status hint", redirectCode), func(t *testing.T) {
			now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
			stubCmdNow(t, func() time.Time { return now })
			isolateConfigEnv(t)
			t.Setenv(EnvAccessToken, "")
			t.Setenv(EnvContext, "")
			setAccessTokenFlag(t, "")
			setContextFlag(t, "test")
			setProfile(t, "default")

			liveTok := fakeJWTWithClaims(t, map[string]any{"exp": now.Add(time.Hour).Unix()})
			if err := config.Save(config.Credentials{"default": {AccessToken: liveTok, Context: "test"}}); err != nil {
				t.Fatal(err)
			}

			var previewHits, publishHits, redirectHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					redirectHits.Add(1)
					w.WriteHeader(http.StatusOK)
					return
				}
				var body struct {
					RequestID string `json:"requestId"`
					DryRun    bool   `json:"dryRun"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.DryRun {
					previewHits.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("X-Make-Agent-Capabilities", api.PluginPackageV1)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 200, "msg": "ok",
						"data": map[string]any{
							"requestId":  body.RequestID,
							"dryRun":     true,
							"status":     "ready",
							"sourceKind": "github",
							"candidate":  readyCandidate,
						},
					})
					return
				}
				// 首个正式 POST 已送达服务端，返回 303/307 重定向。
				publishHits.Add(1)
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(redirectCode)
			}))
			defer srv.Close()
			if err := config.SaveConfig(config.Config{"default": {MetaServerURL: srv.URL, Context: "test"}}); err != nil {
				t.Fatal(err)
			}
			stubMetaServer(t, "")

			oldOut := resolvedOutput
			t.Cleanup(func() { resolvedOutput = oldOut })
			var runErr error
			stderr := captureStderr(t, func() {
				cmd := newAgentCmd()
				cmd.PersistentPreRun = func(c *cobra.Command, _ []string) { resolveInvokedOutput(c) }
				cmd.SetOut(&bytes.Buffer{})
				cmd.SetErr(&bytes.Buffer{})
				cmd.SetArgs([]string{
					"skill", "push", "gh:org/repo",
					"--app", "shop_beta_", "--yes",
					"--request-id", "pub_redirect_77",
					"--output", "json",
				})
				runErr = cmd.Execute()
			})

			if runErr == nil || errors.Is(runErr, api.ErrAuthFailed) {
				t.Fatalf("expected non-auth redirect refusal error, got: %v", runErr)
			}
			if previewHits.Load() != 1 || publishHits.Load() != 1 || redirectHits.Load() != 0 {
				t.Fatalf("hits preview=%d publish=%d redirect=%d, want 1/1/0", previewHits.Load(), publishHits.Load(), redirectHits.Load())
			}
			if !strings.Contains(stderr, "Publishing requestId=pub_redirect_77") {
				t.Fatalf("stderr should record sent publish requestId:\n%s", stderr)
			}
			ctxErr := mergeCommandErrorContext(runErr)
			if ctxErr == nil || ctxErr.RequestID != "pub_redirect_77" || !strings.Contains(ctxErr.RecoveryHint, "makecli agent skill status pub_redirect_77 --app shop_beta_") {
				t.Fatalf("post-send redirect must preserve requestId and status recovery hint, got ctx=%+v err=%v", ctxErr, runErr)
			}
		})
	}
}
