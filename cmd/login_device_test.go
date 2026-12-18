/**
 * [INPUT]: httptest HTTPS 授权服务、临时 profile、openBrowserFunc 桩
 * [OUTPUT]: 验证 login 和 whoami 的统一设备授权及凭证写入边界
 * [POS]: cmd 登录命令集成测试
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/qfeius/makecli/internal/config"
)

const verificationLink = "https://auth.example/device?user_code=example"

func setupDeviceLogin(t *testing.T, interval int) *string {
	t.Helper()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	t.Setenv(EnvContext, "dev")
	t.Setenv(EnvAccessToken, "")
	opened := ""
	old := openBrowserFunc
	openBrowserFunc = func(link string) error { opened = link; return nil }
	t.Cleanup(func() { openBrowserFunc = old })
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Make-Source") != "cli" {
			t.Error("missing source")
		}
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server/make":
			_, _ = fmt.Fprintf(w, `{"device_authorization_endpoint":"https://%s/start","token_endpoint":"https://%s/token"}`, r.Host, r.Host)
		case "/start":
			want := url.Values{"client_id": {"zscli_14821ddffe6b0d0a"}, "scope": {"make:resources"}, "resource": {"https://dev-make.qtech.cn"}}
			if err := r.ParseForm(); err != nil || !reflect.DeepEqual(r.PostForm, want) || r.Method != "POST" {
				t.Errorf("unexpected form %v", r.PostForm)
			}
			_, _ = fmt.Fprintf(w, `{"verification_uri_complete":%q,"device_code":"private-code","user_code":"example","expires_in":600,"interval":%d}`, verificationLink, interval)
		case "/token":
			if r.PostFormValue("client_id") != "zscli_14821ddffe6b0d0a" || r.PostFormValue("device_code") != "private-code" {
				t.Error("bad token request")
			}
			_, _ = fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"private-refresh","expires_in":100}`)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	setAuthBaseURL(t, srv)
	return &opened
}

func TestLoginUsesDevice(t *testing.T) {
	setProfile(t, "selected")
	opened := setupDeviceLogin(t, 1)
	if err := config.Save(config.Credentials{"default": {AccessToken: "keep"}, "selected": {NodeKey: "node", Context: "dev"}}); err != nil {
		t.Fatal(err)
	}
	var err error
	cmd := newLoginCmd()
	cmd.SetArgs([]string{})
	out := captureStdout(t, func() { err = cmd.Execute() })
	if err != nil || *opened != verificationLink || !strings.Contains(out, verificationLink) || !strings.Contains(out, "Login succeeded") {
		t.Fatalf("err=%v opened=%s out=%s", err, *opened, out)
	}
	for _, secret := range []string{"private-code", "new-access", "private-refresh"} {
		if strings.Contains(out, secret) {
			t.Error("credential leaked")
		}
	}
	creds, err := config.Load()
	if err != nil || creds["default"].AccessToken != "keep" || creds["selected"] != (config.Profile{AccessToken: "new-access", NodeKey: "node", Context: "dev"}) {
		t.Fatalf("unexpected credentials: %v", err)
	}
}

func TestDeviceLoginNoBrowserTimeout(t *testing.T) {
	opened := setupDeviceLogin(t, 0)
	saveToken(t, "old")
	var err error
	out := captureStdout(t, func() {
		cmd := newLoginCmd()
		cmd.SetArgs([]string{"--no-open-browser", "--timeout", "150ms"})
		err = cmd.Execute()
	})
	if !errors.Is(err, context.DeadlineExceeded) || *opened != "" || !strings.Contains(out, verificationLink) {
		t.Fatalf("err=%v opened=%s out=%s", err, *opened, out)
	}
	creds, err := config.Load()
	if err != nil || creds["default"].AccessToken != "old" {
		t.Error("timeout changed credentials")
	}
}

func TestDeviceLoginNoFallbackOnError(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	saveToken(t, "keep")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server/make":
			base := "https://" + r.Host
			_, _ = fmt.Fprintf(w, `{"authorization_endpoint":"%[1]s/authorize","registration_endpoint":"%[1]s/register","token_endpoint":"%[1]s/token","device_authorization_endpoint":"%[1]s/start"}`, base)
		case "/start":
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"error":"invalid_client"}`)
		default:
			t.Errorf("unexpected fallback to %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	setAuthBaseURL(t, srv)
	err := runLogin(io.Discard, time.Second, true)
	if err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Fatalf("unexpected result %v", err)
	}
	creds, err := config.Load()
	if err != nil || creds["default"].AccessToken != "keep" {
		t.Error("failed device authorization changed credentials")
	}
}

func setProfileMetaServerURL(t *testing.T, metaURL string) {
	t.Helper()
	t.Setenv(EnvMetaServerURL, "")
	stubMetaServer(t, "")
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	p := cfg[Profile]
	p.MetaServerURL = metaURL
	cfg[Profile] = p
	if err := config.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestWhoamiFallsBackToAuthorizationCode(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	t.Setenv(EnvAccessToken, "")
	srv := newOAuthServer(t, true, "fallback")
	defer srv.Close()
	setAuthBaseURL(t, srv)
	stubBrowserInjectCallback(t, "code")
	user := newUserInfoServer(t, "fallback", true)
	defer user.Close()
	setProfileMetaServerURL(t, user.URL)
	var err error
	out := captureStdout(t, func() { err = runWhoami(outputJSON) })
	if err != nil || !json.Valid([]byte(out)) {
		t.Fatalf("whoami fallback failed: %v, out=%s", err, out)
	}
}

func TestWhoamiUsesDevice(t *testing.T) {
	opened := setupDeviceLogin(t, 1)
	srv := newUserInfoServer(t, "new-access", true)
	defer srv.Close()
	setProfileMetaServerURL(t, srv.URL)
	var err error
	var out string
	progress := captureStderr(t, func() {
		out = captureStdout(t, func() { err = runWhoami(outputJSON) })
	})
	if err != nil || *opened != verificationLink || !strings.Contains(progress, verificationLink) || !json.Valid([]byte(out)) || !strings.Contains(out, "test-user") {
		t.Fatalf("err=%v opened=%s out=%s", err, *opened, out)
	}
}
