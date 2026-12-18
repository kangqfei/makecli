package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
)

func TestAgentVaultLifecycleViaSecureInputAndMetaScope(t *testing.T) {
	origRun := runSecureInputFunc
	defer func() { runSecureInputFunc = origRun }()

	connID := "vc2_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	var seenSpec secureinput.SessionSpec
	runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
		seenSpec = spec
		return onSubmit(ctx, map[string]string{"value": "glpat-super-secret-value-123"})
	}

	var createdBody, replacedBody map[string]any
	handler := func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "meta/v1/app|GetResource":
			key, _ := w.body["key"].(string)
			if key == "shop_beta_" {
				return map[string]any{
					"key": "shop_beta_", "name": "Shop Beta", "type": "Make.App",
					"meta": map[string]any{"appID": "6429", "appRole": "beta", "pairAppKey": "shop"},
				}
			}
			return map[string]any{
				"key": "shop", "name": "Shop", "type": "Make.App",
				"meta": map[string]any{"appID": "6428", "appRole": "prod", "pairAppKey": "shop_beta_"},
			}
		case "secret/v1/vault|Vault.CreateCredential":
			createdBody = w.body
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
				"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1,
			}
		case "secret/v1/vault|Vault.ListCredentials":
			return map[string]any{
				"items": []map[string]any{{
					"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
					"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1, "status": "ACTIVE",
				}},
			}
		case "secret/v1/vault|Vault.GetCredential":
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
				"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1, "status": "ACTIVE",
			}
		case "secret/v1/vault|Vault.ReplaceCredential":
			replacedBody = w.body
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
				"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 2, "status": "ACTIVE",
			}
		case "secret/v1/vault|Vault.DeleteCredential":
			return map[string]any{}
		case "secret/v1/vault|Vault.ListMyAuthorizations":
			return map[string]any{"items": []map[string]any{}}
		case "secret/v1/vault|Vault.RevokeMyAuthorization":
			return map[string]any{}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}

	// 1. Create via secure input page against explicit Beta appKey.
	out, err := runWave(t, handler, "vault", "create", "--app", "shop_beta_",
		"--name", "GitLab", "--target", "https://git.qtech.cn", "--kind", "secret", "--no-open-browser", "--output", "json")
	if err != nil {
		t.Fatalf("vault create failed: %v", err)
	}
	if createdBody["appId"] != "6429" || createdBody["appKey"] != "shop_beta_" || createdBody["appRole"] != api.RoleBeta {
		t.Fatalf("expected beta physical scope (appId=6429), got: %+v", createdBody)
	}
	if seenSpec.ProdWarning {
		t.Fatalf("beta vault create on non-production context should not trigger ProdWarning")
	}
	if strings.Contains(out, "glpat-super-secret-value-123") || !strings.Contains(out, connID) {
		t.Fatalf("vault create output leaked secret or missed connectionId: %s", out)
	}

	// 2. List & Get.
	listOut, err := runWave(t, handler, "vault", "list", "--app", "shop_beta_", "--output", "json")
	if err != nil || !strings.Contains(listOut, connID) {
		t.Fatalf("vault list failed: out=%s err=%v", listOut, err)
	}
	getOut, err := runWave(t, handler, "vault", "get", connID, "--app", "shop_beta_", "--output", "json")
	if err != nil || !strings.Contains(getOut, `"version": 1`) {
		t.Fatalf("vault get failed: out=%s err=%v", getOut, err)
	}

	// 3. Replace (auto-fetches version=1 and rotates to version=2).
	repOut, err := runWave(t, handler, "vault", "replace", connID, "--app", "shop_beta_", "--no-open-browser", "--output", "json")
	if err != nil || !strings.Contains(repOut, `"version": 2`) {
		t.Fatalf("vault replace failed: out=%s err=%v", repOut, err)
	}
	var gotVer json.Number
	switch v := replacedBody["version"].(type) {
	case float64:
		if int(v) != 1 {
			t.Fatalf("expected optimistic lock version=1, got %v", v)
		}
	case json.Number:
		gotVer = v
		if gotVer.String() != "1" {
			t.Fatalf("expected optimistic lock version=1, got %v", gotVer)
		}
	}

	// 4. Delete & my-auth.
	delOut, err := runWave(t, handler, "vault", "delete", connID, "--app", "shop_beta_", "--yes", "--output", "json")
	if err != nil || !strings.Contains(delOut, `"deleted": true`) {
		t.Fatalf("vault delete failed: out=%s err=%v", delOut, err)
	}
	if _, err := runWave(t, handler, "vault", "my-auth", "list", "--output", "json"); err != nil {
		t.Fatalf("vault my-auth list failed: %v", err)
	}
	if _, err := runWave(t, handler, "vault", "my-auth", "revoke", connID, "--yes", "--output", "json"); err != nil {
		t.Fatalf("vault my-auth revoke failed: %v", err)
	}
}

func TestAgentVaultNoRevealAndOfflineValidation(t *testing.T) {
	// Ensure no reveal subcommand exists on agent vault.
	vaultCmd := newAgentVaultCmd()
	for _, sub := range vaultCmd.Commands() {
		if strings.Contains(strings.ToLower(sub.Name()), "reveal") {
			t.Fatalf("vault CLI must never expose a reveal command: %q", sub.Name())
		}
	}
	// Verify SilenceUsage propagated recursively under newAgentCmd().
	root := newAgentCmd()
	var checkSilence func(name string, sub interface{ Commands() []*struct{} })
	_ = checkSilence
	for _, sub := range root.Commands() {
		if sub.Name() == "vault" || sub.Name() == "channel" || sub.Name() == "update" || sub.Name() == "binding" || sub.Name() == "skill" {
			if !sub.SilenceUsage {
				t.Errorf("command %q missing SilenceUsage=true", sub.Name())
			}
			for _, leaf := range sub.Commands() {
				if !leaf.SilenceUsage {
					t.Errorf("subcommand %q %q missing SilenceUsage=true", sub.Name(), leaf.Name())
				}
			}
		}
	}

	// Reject secrets placed into --name or --target offline (zero network calls).
	bad := [][]string{
		{"vault", "create", "--app", "shop_beta_", "--name", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJ1IjoxfQ.abcdef1234567890", "--target", "https://git.qtech.cn"},
		{"vault", "create", "--app", "shop_beta_", "--name", "ok", "--target", "https://user:pass@git.qtech.cn"},
		{"vault", "create", "--app", "shop_beta_", "--name", "ok", "--target", "https://git.qtech.cn", "--category", "shared", "--scope-type", "USER_PERSONAL"},
		{"vault", "get", "bad_id", "--app", "shop_beta_"},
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
			t.Errorf("args %v: made %d network requests", args, hits)
		}
	}
}

func TestAgentVaultRealLoopbackSecurePageAndStdin(t *testing.T) {
	connID := "vc2_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var gotSecret map[string]any
	handler := func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "meta/v1/app|GetResource":
			return map[string]any{
				"key": "shop_beta_", "name": "Shop Beta", "type": "Make.App",
				"meta": map[string]any{"appID": "6429", "appRole": "beta", "pairAppKey": "shop"},
			}
		case "secret/v1/vault|Vault.CreateCredential":
			gotSecret, _ = w.body["credential"].(map[string]any)
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
				"referenceName": "RealPage", "target": "https://git.qtech.cn", "kind": w.body["kind"], "version": 1,
			}
		default:
			t.Fatalf("unexpected request: %+v", w)
			return nil
		}
	}

	// Real 127.0.0.1 secure input page end-to-end (intercepting only browser open to drive HTTP GET + POST).
	origBrowser := openBrowserFunc
	defer func() { openBrowserFunc = origBrowser }()
	pageErrCh := make(chan error, 1)
	csrfRe := regexp.MustCompile(`const csrf = "([0-9a-f]{64})";`)
	openBrowserFunc = func(pageURL string) error {
		go func() {
			localClient := &http.Client{Transport: &http.Transport{}}
			resp, err := localClient.Get(pageURL)
			if err != nil {
				pageErrCh <- err
				return
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			m := csrfRe.FindStringSubmatch(string(raw))
			if len(m) != 2 {
				pageErrCh <- io.ErrUnexpectedEOF
				return
			}
			u, _ := url.Parse(pageURL)
			body := `{"values":{"value":"real-loopback-secret-42"}}`
			req, _ := http.NewRequest(http.MethodPost, pageURL+"/submit", bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "http://"+u.Host)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set("X-CSRF-Token", m[1])
			postResp, err := localClient.Do(req)
			if err != nil {
				pageErrCh <- err
				return
			}
			_ = postResp.Body.Close()
			pageErrCh <- nil
		}()
		return nil
	}

	out, err := runWave(t, handler, "vault", "create", "--app", "shop_beta_",
		"--name", "RealPage", "--target", "https://git.qtech.cn", "--kind", "secret", "--output", "json")
	if err != nil {
		t.Fatalf("real loopback vault create failed: %v", err)
	}
	if pageErr := <-pageErrCh; pageErr != nil {
		t.Fatalf("browser simulation failed: %v", pageErr)
	}
	if gotSecret["value"] != "real-loopback-secret-42" {
		t.Fatalf("unexpected credential sent to backend: %+v", gotSecret)
	}
	if strings.Contains(out, "real-loopback-secret-42") || !strings.Contains(out, connID) {
		t.Fatalf("output leaked secret or missing connectionId: %s", out)
	}
}
