/**
 * [INPUT]: 本地 HTTP 与 HTTPS 模拟服务、Discover 及设备授权请求
 * [OUTPUT]: 验证来源标识、端点发现、HTTP 错误、不安全端点、HTTPS 重定向和协议降级保护
 * [POS]: internal/oauth 模块 discovery.go 的配套测试，用 httptest 隔离网络
 * [PROTOCOL]: 变更时更新此头部，然后检查 AGENTS.md
 */

package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDiscover(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Make-Source"); got != "cli" {
			t.Errorf("X-Make-Source = %q, want cli", got)
		}
		_, _ = w.Write([]byte(`{
			"issuer": "https://idp.example",
			"authorization_endpoint": "https://idp.example/authorize",
			"token_endpoint": "https://idp.example/token",
			"registration_endpoint": "https://idp.example/register"
		}`))
	}))
	defer srv.Close()

	meta, err := Discover(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if meta.AuthorizationEndpoint != "https://idp.example/authorize" {
		t.Errorf("authorization_endpoint = %q", meta.AuthorizationEndpoint)
	}
	if meta.TokenEndpoint != "https://idp.example/token" {
		t.Errorf("token_endpoint = %q", meta.TokenEndpoint)
	}
	if meta.RegistrationEndpoint != "https://idp.example/register" {
		t.Errorf("registration_endpoint = %q", meta.RegistrationEndpoint)
	}
}

func TestDiscoverHTTPError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := Discover(context.Background(), srv.Client(), srv.URL)
	if err == nil {
		t.Fatal("expected error on 500 response")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error = %v, want mention of status 500", err)
	}
}

func TestDiscoverMissingEndpoints(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"issuer":"https://idp.example"}`))
	}))
	defer srv.Close()
	if _, err := Discover(context.Background(), srv.Client(), srv.URL); err == nil {
		t.Error("expected error when authorization_endpoint/token_endpoint are missing")
	}
}

func TestDiscoverRejectsInsecureEndpoints(t *testing.T) {
	for _, tc := range []struct{ field, metadata string }{
		{"device_authorization_endpoint", `{"device_authorization_endpoint":"http://auth.example/start","authorization_endpoint":"https://auth.example/authorize","token_endpoint":"https://auth.example/token"}`},
		{"token_endpoint", `{"device_authorization_endpoint":"https://auth.example/start","token_endpoint":"http://auth.example/token"}`},
		{"token_endpoint", `{"device_authorization_endpoint":"https://auth.example/start","token_endpoint":"https://user:private@auth.example/token"}`},
		{"authorization_endpoint", `{"authorization_endpoint":"http://auth.example/authorize","token_endpoint":"https://auth.example/token"}`},
		{"registration_endpoint", `{"authorization_endpoint":"https://auth.example/authorize","registration_endpoint":"http://auth.example/register","token_endpoint":"https://auth.example/token"}`},
	} {
		t.Run(tc.field, func(t *testing.T) {
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.metadata))
			}))
			defer srv.Close()
			_, err := Discover(t.Context(), srv.Client(), srv.URL)
			if err == nil || !strings.Contains(err.Error(), tc.field) || strings.Contains(err.Error(), "private") {
				t.Fatalf("unexpected discovery error: %v", err)
			}
		})
	}
}

func TestDeviceRejectsHTTPAndDowngrade(t *testing.T) {
	insecure := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("sent OAuth request over HTTP")
	}))
	defer insecure.Close()
	redirect := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, insecure.URL, http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	client := redirect.Client()
	grant := DeviceAuthorization{DeviceCode: "private", ExpiresAt: time.Now().Add(time.Minute)}
	for endpoint, want := range map[string]string{insecure.URL: "HTTPS", redirect.URL: "redirect"} {
		check := func(err error) {
			t.Helper()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("expected %s error, got %v", want, err)
			}
		}
		_, err := Discover(t.Context(), client, endpoint)
		check(err)
		_, err = StartDeviceAuthorization(t.Context(), client, endpoint, DeviceRequest{})
		check(err)
		_, err = grant.poll(t.Context(), client, endpoint, "public", func(context.Context, time.Duration) error { return nil })
		check(err)
	}
}

func TestOAuthHTTPSRedirects(t *testing.T) {
	metadata := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("X-Make-Source") != "cli" {
			t.Error("unexpected redirected discovery request")
		}
		_, _ = w.Write([]byte(`{"device_authorization_endpoint":"https://auth.example/start","token_endpoint":"https://auth.example/token"}`))
	}))
	defer metadata.Close()
	mux := http.NewServeMux()
	mux.Handle("/metadata", http.RedirectHandler(metadata.URL, http.StatusMovedPermanently))
	mux.Handle("/code", http.RedirectHandler("/token", http.StatusTemporaryRedirect))
	mux.Handle("/device", http.RedirectHandler("/token", http.StatusPermanentRedirect))
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.PostFormValue("code") != "test-code" && r.PostFormValue("device_code") != "test-device") {
			t.Error("redirect lost the token request form")
		}
		_, _ = w.Write([]byte(`{"access_token":"test-access"}`))
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	client := srv.Client()
	ctx := t.Context()
	meta, err := Discover(ctx, client, srv.URL+"/metadata")
	if err != nil || meta.DeviceAuthorizationEndpoint != "https://auth.example/start" {
		t.Errorf("discovery redirect: meta=%+v err=%v", meta, err)
	}
	if _, err := ExchangeAuthorizationCode(ctx, client, TokenExchangeRequest{TokenEndpoint: srv.URL + "/code", Code: "test-code"}); err != nil {
		t.Errorf("authorization code redirect: %v", err)
	}
	grant := DeviceAuthorization{DeviceCode: "test-device", ExpiresAt: time.Now().Add(time.Minute)}
	if _, err := grant.poll(ctx, client, srv.URL+"/device", "public", func(context.Context, time.Duration) error { return nil }); err != nil {
		t.Errorf("device redirect: %v", err)
	}
	if client.CheckRedirect != nil {
		t.Error("OAuth flow changed the caller's redirect policy")
	}
	blocked := errors.New("blocked by caller")
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return blocked }
	if _, err := Discover(ctx, client, srv.URL+"/metadata"); !errors.Is(err, blocked) {
		t.Errorf("custom redirect policy: %v", err)
	}
}

func TestOAuthRedirectLimit(t *testing.T) {
	srv := httptest.NewTLSServer(http.RedirectHandler("/loop", http.StatusFound))
	defer srv.Close()
	if _, err := Discover(t.Context(), srv.Client(), srv.URL); err == nil || !strings.Contains(err.Error(), "10 redirects") {
		t.Errorf("expected default redirect limit, got %v", err)
	}
}
