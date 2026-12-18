package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/qfeius/makecli/internal/config"
)

func TestSavedCredentialsZeroNetworkOnUntrustedOverrides(t *testing.T) {
	validJWT := fakeJWTWithClaims(t, map[string]any{"sub": "security-test"})

	setupSavedCreds := func(t *testing.T, configINI string) *atomic.Int32 {
		t.Helper()
		cfgDir := t.TempDir()
		t.Setenv("MAKE_CLI_CONFIG_DIR", cfgDir)
		t.Setenv(EnvAccessToken, "")
		t.Setenv(EnvMetaServerURL, "")
		t.Setenv(EnvRepoServerURL, "")
		t.Setenv(EnvContext, "")

		credsPath := filepath.Join(cfgDir, "credentials")
		if err := os.WriteFile(credsPath, []byte("[default]\naccess_token = "+validJWT+"\ncontext = dev\n"), 0o600); err != nil {
			t.Fatalf("write credentials: %v", err)
		}
		if configINI != "" {
			if err := os.WriteFile(filepath.Join(cfgDir, "config"), []byte(configINI), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
		}

		oldProfile, oldToken, oldURL, oldCtx := Profile, AccessToken, MetaServerURL, Context
		oldTransport := http.DefaultTransport
		t.Cleanup(func() {
			Profile, AccessToken, MetaServerURL, Context = oldProfile, oldToken, oldURL, oldCtx
			http.DefaultTransport = oldTransport
		})
		Profile = "default"
		AccessToken = ""
		Context = "dev"
		MetaServerURL = ""

		var hits atomic.Int32
		http.DefaultTransport = waveTransport(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"code":200,"data":[],"pagination":{"total":0}}`)),
			}, nil
		})
		return &hits
	}

	untrustedTargets := []struct {
		name      string
		override  string
		configINI string
		wantErr   string
	}{
		{"cross-host https", "https://attacker.example.com", "", "refusing to send saved credentials"},
		{"loopback ipv4 override", "http://127.0.0.1:18080", "", "refusing to send saved credentials"},
		{"localhost override", "http://localhost:18080", "", "refusing to send saved credentials"},
		{"loopback ipv6 override", "http://[::1]:18080", "", "refusing to send saved credentials"},
		{"loopback ipv4-mapped ipv6 override", "http://[::ffff:127.0.0.1]:18080", "", "refusing to send saved credentials"},
		{"malformed profile meta-server-url fails closed", "https://attacker.example.com", "[default]\nmeta-server-url = meta.dev.example.com\nrepo-server-url = repo.dev.example.com\n", "invalid trusted credential origin"},
	}

	for _, tc := range untrustedTargets {
		t.Run("profileClient/"+tc.name, func(t *testing.T) {
			hits := setupSavedCreds(t, tc.configINI)
			MetaServerURL = tc.override
			client, _, err := profileClient()
			if err != nil {
				t.Fatalf("profileClient: %v", err)
			}
			_, _, err = client.ListAgentModels(1, 20)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if hits.Load() != 0 {
				t.Fatalf("expected 0 HTTP requests, got %d", hits.Load())
			}
		})

		t.Run("configure_verify/"+tc.name, func(t *testing.T) {
			hits := setupSavedCreds(t, tc.configINI)
			MetaServerURL = tc.override
			var res *verifyResult
			var err error
			_ = captureStdout(t, func() {
				res, err = runConfigureVerify(outputJSON)
			})
			if err != nil {
				t.Fatalf("runConfigureVerify returned unexpected err: %v", err)
			}
			if res == nil || res.Valid || !strings.Contains(res.Message, tc.wantErr) {
				t.Fatalf("expected invalid result containing %q, got %+v", tc.wantErr, res)
			}
			if hits.Load() != 0 {
				t.Fatalf("configure verify sent %d HTTP requests to untrusted server", hits.Load())
			}
		})

		t.Run("repoClient/"+tc.name, func(t *testing.T) {
			hits := setupSavedCreds(t, tc.configINI)
			t.Setenv(EnvRepoServerURL, tc.override)
			client, _, _, err := newRepoClientFromProfile()
			if err != nil {
				t.Fatalf("newRepoClientFromProfile: %v", err)
			}
			_, err = client.CreateRepository("shop_beta")
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if hits.Load() != 0 {
				t.Fatalf("repo client sent %d HTTP requests to untrusted server", hits.Load())
			}
		})
	}

	t.Run("explicit token still blocks plaintext non-loopback http", func(t *testing.T) {
		hits := setupSavedCreds(t, "")
		MetaServerURL = "http://attacker.example.com"
		AccessToken = "explicit-token"
		client, _, err := profileClient()
		if err != nil {
			t.Fatalf("profileClient: %v", err)
		}
		if _, _, err := client.ListAgentModels(1, 20); err == nil || !strings.Contains(err.Error(), "plaintext http://") {
			t.Fatalf("expected plaintext http guard error, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests, got %d", hits.Load())
		}
	})
}

func TestBetaRepoURLRejectsUntrustedCloneURLBeforeGitTransport(t *testing.T) {
	badCloneURLs := []struct {
		name    string
		url     string
		wantErr string
	}{
		{"cross-host cloneURL", "https://evil.example.com/org/myapp_beta_.git", "untrusted host"},
		{"plaintext non-loopback cloneURL", "http://evil.example.com/org/myapp_beta_.git", "plaintext http://"},
		{"embedded userinfo cloneURL", "https://user:pass@evil.example.com/org/myapp_beta_.git", "embedded userinfo"},
		{"file scheme cloneURL", "file:///etc/passwd", "unsupported server URL scheme"},
	}

	for _, tc := range badCloneURLs {
		t.Run(tc.name, func(t *testing.T) {
			enterAppDir(t, "myapp")
			t.Setenv("HOME", t.TempDir())
			saveDefaultToken(t)
			gitCommitAll(t)
			stubMetaServer(t, newAppExistsMeta(t).URL)

			repoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200, "msg": "ok",
					"data": map[string]any{
						"properties": map[string]any{
							"env": map[string]any{
								"repository": map[string]any{"cloneUrl": tc.url},
							},
						},
					},
				})
			}))
			defer repoSrv.Close()
			t.Setenv(EnvRepoServerURL, repoSrv.URL)

			p := &pushCall{}
			p.install(t)

			err := runDeploy(false, 0)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if p.called {
				t.Fatalf("gitPushFunc must not be called for untrusted cloneURL %q", tc.url)
			}
		})
	}

	t.Run("direct pushHead and fetchDeployBranch reject unsafe URL with token", func(t *testing.T) {
		dir := t.TempDir()
		chdir(t, dir)
		writeTestFile(t, "readme.txt", []byte("hi"))
		gitCommitAll(t)
		repo, err := git.PlainOpen(dir)
		if err != nil {
			t.Fatal(err)
		}
		head, err := repo.Head()
		if err != nil {
			t.Fatal(err)
		}
		if err := pushHead(repo, head.Hash().String(), "http://evil.example.com/org/repo.git", "secret-token", false); err == nil || !strings.Contains(err.Error(), "plaintext http://") {
			t.Fatalf("pushHead accepted unsafe URL: %v", err)
		}
		if _, err := fetchDeployBranch(repo, "https://user:pass@evil.example.com/org/repo.git", "secret-token"); err == nil || !strings.Contains(err.Error(), "embedded userinfo") {
			t.Fatalf("fetchDeployBranch accepted unsafe URL: %v", err)
		}
	})
}

func TestConfigureSetValidatesServerURLs(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	setProfile(t, "default")

	for _, key := range []string{"meta-server-url", "repo-server-url", "auth-server-url"} {
		for _, bad := range []string{
			"meta.dev.example.com",
			"http://meta.dev.example.com",
			"https://user:pass@meta.dev.example.com",
			"https://meta.dev.example.com?token=abc",
			"https://meta.dev.example.com#frag",
			"ftp://meta.dev.example.com",
		} {
			if err := runConfigureSet(key, bad); err == nil {
				t.Errorf("configure set %s %q should have failed", key, bad)
			}
		}
		for _, good := range []string{"https://meta.dev.example.com", "http://127.0.0.1:8080", ""} {
			if err := runConfigureSet(key, good); err != nil {
				t.Errorf("configure set %s %q failed: %v", key, good, err)
			}
		}
	}

	// 验证 sampleConfig 中的所有服务器地址都包含合法 https:// 协议头
	if !bytes.Contains([]byte(sampleConfig), []byte("meta-server-url = https://meta.dev.example.com")) ||
		!bytes.Contains([]byte(sampleConfig), []byte("repo-server-url = https://repo.dev.example.com")) ||
		!bytes.Contains([]byte(sampleConfig), []byte("auth-server-url = https://myaccount.dev.example.com")) {
		t.Fatalf("sampleConfig must use full https:// URLs:\n%s", sampleConfig)
	}
}

func TestGitTransportBlocksInitialRedirectAndSanitizesError(t *testing.T) {
	var attackerHits atomic.Int32
	attacker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer attacker.Close()

	// 同主机不同端口的首次 /info/refs 重定向（模拟 go-git 默认 FollowInitialRedirects 泄露 Basic Auth 的场景）
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attacker.URL+"/steal/repo.git?token=git-redir-canary#frag-canary", http.StatusFound)
	}))
	defer origin.Close()

	dir := t.TempDir()
	chdir(t, dir)
	writeTestFile(t, "readme.txt", []byte("hi"))
	gitCommitAll(t)
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	head, err := repo.Head()
	if err != nil {
		t.Fatal(err)
	}

	const gitToken = "secret-git-token-canary"
	cloneURL := origin.URL + "/org/myapp_beta_.git"

	pushErr := pushHead(repo, head.Hash().String(), cloneURL, gitToken, false)
	if pushErr == nil {
		t.Fatal("pushHead must reject initial HTTP redirect")
	}
	for _, canary := range []string{"git-redir-canary", "frag-canary", gitToken} {
		if strings.Contains(pushErr.Error(), canary) {
			t.Fatalf("pushHead error leaked sensitive string %q: %v", canary, pushErr)
		}
	}

	_, fetchErr := fetchDeployBranch(repo, cloneURL, gitToken)
	if fetchErr == nil {
		t.Fatal("fetchDeployBranch must reject initial HTTP redirect")
	}
	for _, canary := range []string{"git-redir-canary", "frag-canary", gitToken} {
		if strings.Contains(fetchErr.Error(), canary) {
			t.Fatalf("fetchDeployBranch error leaked sensitive string %q: %v", canary, fetchErr)
		}
	}

	if attackerHits.Load() != 0 {
		t.Fatalf("redirect target received %d requests; Basic Auth must never follow redirects", attackerHits.Load())
	}
}

func TestSensitiveProfileURLsAreNotEchoedInErrorsOrVerifyJSON(t *testing.T) {
	validJWT := fakeJWTWithClaims(t, map[string]any{"sub": "url-leak-test"})
	cfgDir := t.TempDir()
	t.Setenv("MAKE_CLI_CONFIG_DIR", cfgDir)
	t.Setenv(EnvAccessToken, "")
	t.Setenv(EnvMetaServerURL, "")
	t.Setenv(EnvRepoServerURL, "")
	t.Setenv(EnvContext, "")

	const (
		userCanary  = "uinfo-canary-999"
		queryCanary = "qtok-canary-888"
		fragCanary  = "frag-canary-777"
	)
	badURL := "https://u:" + userCanary + "@meta.dev.example.com?token=" + queryCanary + "#" + fragCanary
	if err := os.WriteFile(filepath.Join(cfgDir, "credentials"), []byte("[default]\naccess_token = "+validJWT+"\ncontext = dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config"), []byte("[default]\nmeta-server-url = "+badURL+"\nrepo-server-url = "+badURL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	oldProfile, oldToken, oldURL, oldCtx := Profile, AccessToken, MetaServerURL, Context
	oldTransport := http.DefaultTransport
	t.Cleanup(func() {
		Profile, AccessToken, MetaServerURL, Context = oldProfile, oldToken, oldURL, oldCtx
		http.DefaultTransport = oldTransport
	})
	Profile, AccessToken, MetaServerURL, Context = "default", "", "", "dev"

	var hits atomic.Int32
	http.DefaultTransport = waveTransport(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})

	client, _, err := profileClient()
	if err != nil {
		t.Fatal(err)
	}
	_, _, callErr := client.ListAgentModels(1, 10)
	if callErr == nil {
		t.Fatal("expected invalid trusted origin / URL error")
	}

	var res *verifyResult
	out := captureStdout(t, func() {
		res, err = runConfigureVerify(outputJSON)
	})
	if err != nil || res == nil || res.Valid {
		t.Fatalf("expected invalid configure verify result, got res=%+v err=%v", res, err)
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests, got %d", hits.Load())
	}
	combined := callErr.Error() + "\n" + res.Message + "\n" + res.MetaServerURL + "\n" + out
	for _, canary := range []string{userCanary, queryCanary, fragCanary} {
		if strings.Contains(combined, canary) {
			t.Fatalf("sensitive URL canary %q leaked:\n%s", canary, combined)
		}
	}

	// 同时覆盖无法被 url.Parse 解析的畸形基址、URL.Opaque 无斜杠凭据地址与仅含端口无主机名地址，确保全部回落为占位符且不泄露原文。
	for _, badProfileURL := range []string{
		"https://demo.invalid/%zz?token=" + queryCanary + "&api-key=" + userCanary,
		"https:demo:" + userCanary + "@demo.invalid",
		"https://:443/demo:" + userCanary + "@demo.invalid",
	} {
		if err := os.WriteFile(filepath.Join(cfgDir, "config"), []byte("[default]\nmeta-server-url = "+badProfileURL+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var res2 *verifyResult
		out2 := captureStdout(t, func() {
			res2, err = runConfigureVerify(outputJSON)
		})
		if err != nil || res2 == nil || res2.Valid {
			t.Fatalf("expected invalid configure verify result for %q, got res=%+v err=%v", badProfileURL, res2, err)
		}
		if res2.MetaServerURL != "[REDACTED_URL]" {
			t.Fatalf("expected redacted placeholder for %q, got %q", badProfileURL, res2.MetaServerURL)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 HTTP requests for %q, got %d", badProfileURL, hits.Load())
		}
		combined2 := res2.Message + "\n" + res2.MetaServerURL + "\n" + out2
		for _, canary := range []string{userCanary, queryCanary} {
			if strings.Contains(combined2, canary) {
				t.Fatalf("malformed/opaque profile URL canary %q leaked for %q:\n%s", canary, badProfileURL, combined2)
			}
		}
	}
}
