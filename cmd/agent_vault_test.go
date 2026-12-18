package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/qfeius/makecli/internal/api"
	"github.com/qfeius/makecli/internal/secureinput"
)

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("broken pipe") }

func vaultMetaHandler(key string) map[string]any {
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
}

func assertJSONInt(t *testing.T, raw any, want int64) {
	t.Helper()
	switch v := raw.(type) {
	case float64:
		if int64(v) != want {
			t.Fatalf("got %v, want %d", v, want)
		}
	case json.Number:
		n, err := v.Int64()
		if err != nil || n != want {
			t.Fatalf("got %v (err=%v), want %d", v, err, want)
		}
	default:
		t.Fatalf("missing or non-numeric version field: %T (%v)", raw, raw)
	}
}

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
	var listProviderSeen string
	handler := func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "meta/v1/app|GetResource":
			key, _ := w.body["key"].(string)
			return vaultMetaHandler(key)
		case "secret/v1/vault|Vault.CreateCredential":
			createdBody = w.body
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
				"providerId": "gitlab", "lifecycle": "manual",
				"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1,
			}
		case "secret/v1/vault|Vault.ListCredentials":
			listProviderSeen, _ = w.body["providerId"].(string)
			return map[string]any{
				"items": []map[string]any{{
					"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
					"providerId": "gitlab", "lifecycle": "manual",
					"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1, "status": "ACTIVE",
				}},
			}
		case "secret/v1/vault|Vault.GetCredential":
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
				"providerId": "gitlab", "lifecycle": "manual",
				"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1, "status": "ACTIVE",
			}
		case "secret/v1/vault|Vault.ReplaceCredential":
			replacedBody = w.body
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
				"providerId": "gitlab", "lifecycle": "manual",
				"referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 2, "status": "ACTIVE",
			}
		case "secret/v1/vault|Vault.DeleteCredential":
			return map[string]any{}
		case "secret/v1/vault|Vault.ListMyAuthorizations":
			return map[string]any{"items": []map[string]any{}}
		case "secret/v1/vault|Vault.RevokeMyAuthorization":
			return map[string]any{}
		default:
			return errors.New("unexpected loopback wave request: " + w.path + "|" + w.action)
		}
	}

	// 1. Create via secure input page against explicit Beta appKey + mixed-case provider normalization.
	out, err := runWave(t, handler, "vault", "create", "--app", "shop_beta_",
		"--name", "GitLab", "--target", "https://git.qtech.cn", "--provider", "GitLab", "--kind", "secret", "--no-open-browser", "--output", "json")
	if err != nil {
		t.Fatalf("vault create failed: %v", err)
	}
	if createdBody["appId"] != "6429" || createdBody["appKey"] != "shop_beta_" || createdBody["appRole"] != api.RoleBeta || createdBody["providerId"] != "gitlab" {
		t.Fatalf("expected beta physical scope & normalized providerId, got: %+v", createdBody)
	}
	if seenSpec.ProdWarning {
		t.Fatalf("beta vault create on non-production context should not trigger ProdWarning")
	}
	if strings.Contains(out, "glpat-super-secret-value-123") || !strings.Contains(out, connID) {
		t.Fatalf("vault create output leaked secret or missed connectionId: %s", out)
	}

	// 2. List with mixed-case --provider normalizes to lowercase.
	listOut, err := runWave(t, handler, "vault", "list", "--app", "shop_beta_", "--provider", "GitLab", "--output", "json")
	if err != nil || !strings.Contains(listOut, connID) || listProviderSeen != "gitlab" {
		t.Fatalf("vault list failed: provider=%q out=%s err=%v", listProviderSeen, listOut, err)
	}
	getOut, err := runWave(t, handler, "vault", "get", connID, "--app", "shop_beta_", "--output", "json")
	if err != nil || !strings.Contains(getOut, `"version": 1`) {
		t.Fatalf("vault get failed: out=%s err=%v", getOut, err)
	}

	// 3. Replace with explicit --version 1 (regression test for M-01 Int64Var/GetInt bug).
	repOut, err := runWave(t, handler, "vault", "replace", connID, "--app", "shop_beta_", "--version", "1", "--no-open-browser", "--output", "json")
	if err != nil || !strings.Contains(repOut, `"version": 2`) {
		t.Fatalf("vault replace --version 1 failed: out=%s err=%v", repOut, err)
	}
	assertJSONInt(t, replacedBody["version"], 1)

	// 4. Auto-fetch replace (omitting --version) also sends version=1.
	replacedBody = nil
	repOut, err = runWave(t, handler, "vault", "replace", connID, "--app", "shop_beta_", "--no-open-browser", "--output", "json")
	if err != nil || !strings.Contains(repOut, `"version": 2`) {
		t.Fatalf("vault replace auto-version failed: out=%s err=%v", repOut, err)
	}
	assertJSONInt(t, replacedBody["version"], 1)

	// 5. Delete & my-auth (including notifyAgentValidated hook check for m-16).
	validatedCount := 0
	origValidated := agentAfterValidation
	agentAfterValidation = func(_ string) { validatedCount++ }
	defer func() { agentAfterValidation = origValidated }()

	delOut, err := runWave(t, handler, "vault", "delete", connID, "--app", "shop_beta_", "--yes", "--output", "json")
	if err != nil || !strings.Contains(delOut, `"deleted": true`) {
		t.Fatalf("vault delete failed: out=%s err=%v", delOut, err)
	}
	if _, err := runWave(t, handler, "vault", "my-auth", "list", "--provider", "Feishu", "--output", "json"); err != nil {
		t.Fatalf("vault my-auth list failed: %v", err)
	}
	if _, err := runWave(t, handler, "vault", "my-auth", "revoke", connID, "--yes", "--output", "json"); err != nil {
		t.Fatalf("vault my-auth revoke failed: %v", err)
	}
	if validatedCount < 3 {
		t.Fatalf("expected notifyAgentValidated to run for delete + my-auth list + my-auth revoke, got %d", validatedCount)
	}
}

func TestAgentVaultReplaceGuardsAndConflicts(t *testing.T) {
	connID := "vc2_cccccccccccccccccccccccccccccccc"
	origRun := runSecureInputFunc
	defer func() { runSecureInputFunc = origRun }()

	// C-01: Managed credentials (connector_bound, mcp_oauth, workload slot) MUST be rejected before launching secure input.
	for _, tc := range []struct {
		name     string
		meta     map[string]any
		wantText string
	}{
		{
			name: "connector_bound rejected",
			meta: map[string]any{
				"connectionId": connID, "category": "personal", "scopeType": "USER_PERSONAL",
				"providerId": "feishu", "lifecycle": "connector_bound", "referenceName": "飞书授权",
				"target": "https://open.feishu.cn", "kind": "secret", "version": 1,
			},
			wantText: "re-authorize",
		},
		{
			name: "mcp_oauth provider rejected",
			meta: map[string]any{
				"connectionId": connID, "category": "personal", "scopeType": "USER_PERSONAL",
				"providerId": "mcp_oauth", "lifecycle": "manual", "referenceName": "MCP OAuth",
				"target": "https://mcp.example.com", "kind": "secret", "version": 1,
			},
			wantText: "connector",
		},
		{
			name: "workload slot record rejected",
			meta: map[string]any{
				"connectionId": connID, "category": "personal", "scopeType": "USER_PERSONAL",
				"providerId": "custom_secret", "targetKey": "slot:shop_beta_:abc123", "lifecycle": "manual",
				"referenceName": "Workload", "target": "https://api.internal", "kind": "secret", "version": 1,
			},
			wantText: "workload-managed",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uiOpened := false
			runSecureInputFunc = func(context.Context, secureinput.SessionSpec, secureinput.SessionReady, secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
				uiOpened = true
				return secureinput.SubmitResult{}, nil
			}
			_, err := runWave(t, func(w waveRequest) any {
				switch w.path + "|" + w.action {
				case "meta/v1/app|GetResource":
					return vaultMetaHandler("shop_beta_")
				case "secret/v1/vault|Vault.GetCredential":
					return tc.meta
				default:
					t.Fatalf("unexpected write for managed credential: %+v", w)
					return nil
				}
			}, "vault", "replace", connID, "--app", "shop_beta_", "--no-open-browser")
			if err == nil || !strings.Contains(err.Error(), tc.wantText) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantText, err)
			}
			if uiOpened {
				t.Fatalf("secure input UI must not open for managed credential")
			}
		})
	}

	// M-01 / T-02: Expected version mismatch fails fast before launching UI; server 409 does not auto-retry.
	t.Run("explicit version mismatch fails fast with 409", func(t *testing.T) {
		uiOpened := false
		runSecureInputFunc = func(context.Context, secureinput.SessionSpec, secureinput.SessionReady, secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			uiOpened = true
			return secureinput.SubmitResult{}, nil
		}
		_, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return map[string]any{
					"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
					"lifecycle": "manual", "referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 2,
				}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "replace", connID, "--app", "shop_beta_", "--version", "1", "--no-open-browser")
		var ve *api.VaultError
		if !errors.As(err, &ve) || ve.Code != 409 {
			t.Fatalf("expected VaultError(409) on version mismatch, got: %v", err)
		}
		if uiOpened {
			t.Fatalf("secure input UI must not open when expected version mismatches")
		}
	})

	t.Run("server 409 on replace does not auto-retry", func(t *testing.T) {
		replaceCalls := 0
		runSecureInputFunc = func(ctx context.Context, _ secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			return onSubmit(ctx, map[string]string{"value": "new-val"})
		}
		_, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return map[string]any{
					"connectionId": connID, "category": "shared", "scopeType": "TENANT_SHARED",
					"lifecycle": "manual", "referenceName": "NetBird", "target": "https://vpn.internal", "kind": "secret", "version": 1,
				}
			case "secret/v1/vault|Vault.ReplaceCredential":
				replaceCalls++
				return waveResponse(409, nil, false)
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "replace", connID, "--app", "shop_beta_", "--version", "1", "--no-open-browser")
		var conflict *api.BusinessConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("expected BusinessConflictError on 409, got: %v", err)
		}
		if replaceCalls != 1 {
			t.Fatalf("replace must not auto-retry on 409, got %d calls", replaceCalls)
		}
	})
}

func TestAgentVaultDeleteRetryCleanupAndScopeContext(t *testing.T) {
	connID := "vc2_dddddddddddddddddddddddddddddddd"
	origConfirm := confirmVaultDeleteFunc
	defer func() { confirmVaultDeleteFunc = origConfirm }()

	// M-02: --yes bypasses active GET so retrying a partially-deleted record (where GET returns 404) succeeds!
	t.Run("--yes calls DeleteCredential directly without requiring active GET", func(t *testing.T) {
		getCalled := false
		deleteCalled := false
		out, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				getCalled = true
				return waveResponse(404, nil, false)
			case "secret/v1/vault|Vault.DeleteCredential":
				deleteCalled = true
				return map[string]any{}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "delete", connID, "--app", "shop_beta_", "--yes", "--output", "json")
		if err != nil || !deleteCalled || getCalled || !strings.Contains(out, `"deleted": true`) {
			t.Fatalf("delete --yes retry failed: getCalled=%v deleteCalled=%v out=%s err=%v", getCalled, deleteCalled, out, err)
		}
	})

	// M-02: interactive delete when GET returns 404 still prompts by ID and retries DeleteCredential.
	t.Run("interactive delete retries pending cleanup on 404 from GET", func(t *testing.T) {
		var promptDesc string
		confirmVaultDeleteFunc = func(expected, desc string) error {
			if expected != connID {
				t.Errorf("confirm expected=%q, want %q", expected, connID)
			}
			promptDesc = desc
			return nil
		}
		deleteCalled := false
		_, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return waveResponse(404, nil, false)
			case "secret/v1/vault|Vault.DeleteCredential":
				deleteCalled = true
				return map[string]any{}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "delete", connID, "--app", "shop_beta_")
		if err != nil || !deleteCalled || !strings.Contains(promptDesc, "retry pending cleanup") {
			t.Fatalf("interactive delete retry failed: deleteCalled=%v desc=%q err=%v", deleteCalled, promptDesc, err)
		}
	})

	// M-05: interactive delete on TENANT_SHARED surfaces cross-app impact in confirmation prompt.
	t.Run("interactive delete surfaces TENANT_SHARED cross-app impact", func(t *testing.T) {
		var promptDesc string
		confirmVaultDeleteFunc = func(_ string, desc string) error {
			promptDesc = desc
			return nil
		}
		_, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return map[string]any{
					"connectionId": connID, "category": "shared", "scopeType": "TENANT_SHARED",
					"providerId": "netbird", "lifecycle": "manual", "referenceName": "Corp VPN",
					"target": "https://vpn.internal", "kind": "secret", "version": 1,
				}
			case "secret/v1/vault|Vault.DeleteCredential":
				return map[string]any{}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "delete", connID, "--app", "shop_beta_")
		if err != nil || !strings.Contains(promptDesc, "TENANT_SHARED") || !strings.Contains(promptDesc, "跨应用") {
			t.Fatalf("expected TENANT_SHARED cross-app description, got desc=%q err=%v", promptDesc, err)
		}
	})
}

func TestAgentVaultStdinMatrixAndBoundaries(t *testing.T) {
	connID := "vc2_eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

	// T-01: real Cobra --input stdin tests across secret, account_password, CRLF/multiline, 8192 boundary, and rejections.
	t.Run("secret stdin preserves spaces, strips single trailing CRLF, handles multiline and 8192 bytes", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			stdin     string
			wantValue string
			wantErr   bool
		}{
			{"single line with trailing LF", " my-token \n", " my-token ", false},
			{"single line with trailing CRLF", "my-token\r\n", "my-token", false},
			{"pure spaces preserved", "   ", "   ", false},
			{"multiline PEM key", "line1\nline2\n", "line1\nline2", false},
			{"exact 8191 bytes", strings.Repeat("a", 8191), strings.Repeat("a", 8191), false},
			{"exact 8192 bytes", strings.Repeat("b", 8192) + "\n", strings.Repeat("b", 8192), false},
			{"multibyte UTF-8 8190 bytes passes", strings.Repeat("中", 2730), strings.Repeat("中", 2730), false},
			{"multibyte UTF-8 8193 bytes rejected", strings.Repeat("中", 2731), "", true},
			{"8193 bytes rejected", strings.Repeat("c", 8193), "", true},
			{"empty stdin rejected", "", "", true},
			{"only newline rejected", "\r\n", "", true},
			{"NUL byte rejected", "abc\x00def", "", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotCred map[string]any
				_, err := runWaveWithStdin(t, strings.NewReader(tc.stdin), func(w waveRequest) any {
					switch w.path + "|" + w.action {
					case "meta/v1/app|GetResource":
						return vaultMetaHandler("shop_beta_")
					case "secret/v1/vault|Vault.CreateCredential":
						gotCred, _ = w.body["credential"].(map[string]any)
						return map[string]any{
							"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
							"referenceName": "StdinSecret", "target": "https://git.qtech.cn", "kind": "secret", "version": 1,
						}
					default:
						t.Fatalf("unexpected request: %+v", w)
						return nil
					}
				}, "vault", "create", "--app", "shop_beta_", "--name", "StdinSecret", "--target", "https://git.qtech.cn", "--kind", "secret", "--input", "stdin", "--output", "json")
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error for %s", tc.name)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if gotCred["value"] != tc.wantValue {
					t.Fatalf("sent value len=%d got=%q, want=%q", len(tc.wantValue), gotCred["value"], tc.wantValue)
				}
			})
		}
	})

	t.Run("account_password stdin sends username and password", func(t *testing.T) {
		var gotCred map[string]any
		out, err := runWaveWithStdin(t, strings.NewReader("p@ss word!\r\n"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.CreateCredential":
				gotCred, _ = w.body["credential"].(map[string]any)
				return map[string]any{
					"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
					"referenceName": "DB", "target": "https://db.internal", "kind": "account_password", "version": 1,
				}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "create", "--app", "shop_beta_", "--name", "DB", "--target", "https://db.internal",
			"--kind", "account_password", "--input", "stdin", "--username", "svc_db", "--output", "json")
		if err != nil {
			t.Fatalf("account_password stdin failed: %v", err)
		}
		if gotCred["username"] != "svc_db" || gotCred["password"] != "p@ss word!" {
			t.Fatalf("unexpected account_password cred: %+v", gotCred)
		}
		if strings.Contains(out, "p@ss word!") {
			t.Fatalf("password leaked in stdout: %s", out)
		}
	})

	t.Run("replace --input stdin rejects --username on secret kind", func(t *testing.T) {
		_, err := runWaveWithStdin(t, strings.NewReader("val"), func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.GetCredential":
				return map[string]any{
					"connectionId": connID, "category": "shared", "scopeType": "APP_SHARED",
					"lifecycle": "manual", "referenceName": "Key", "target": "https://git.qtech.cn", "kind": "secret", "version": 1,
				}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "replace", connID, "--app", "shop_beta_", "--input", "stdin", "--username", "ignored")
		if err == nil || !strings.Contains(err.Error(), "--username") {
			t.Fatalf("expected --username conflict error on secret replace, got: %v", err)
		}
	})

	t.Run("stdin read error fails cleanly", func(t *testing.T) {
		_, err := runWaveWithStdin(t, failingReader{}, func(w waveRequest) any {
			return vaultMetaHandler("shop_beta_")
		}, "vault", "create", "--app", "shop_beta_", "--name", "Broken", "--target", "https://git.qtech.cn", "--kind", "secret", "--input", "stdin")
		if err == nil || !strings.Contains(err.Error(), "broken pipe") {
			t.Fatalf("expected stdin read error, got: %v", err)
		}
	})

	// R4 Major #4: interactive TTY on --input stdin must be rejected before reading or echoing secrets.
	t.Run("interactive TTY rejected offline on create and replace --input stdin", func(t *testing.T) {
		origTTY := isInteractiveTerminalFunc
		defer func() { isInteractiveTerminalFunc = origTTY }()
		isInteractiveTerminalFunc = func(*os.File) bool { return true }

		f, err := os.CreateTemp(t.TempDir(), "fake-tty-*")
		if err != nil {
			t.Fatalf("create temp file: %v", err)
		}
		defer func() { _ = f.Close() }()

		for _, args := range [][]string{
			{"vault", "create", "--app", "shop_beta_", "--name", "NoEcho", "--target", "https://git.qtech.cn", "--kind", "secret", "--input", "stdin"},
			{"vault", "replace", connID, "--app", "shop_beta_", "--input", "stdin"},
		} {
			hits := 0
			_, err := runWaveWithStdin(t, f, func(w waveRequest) any {
				hits++
				return map[string]any{}
			}, args...)
			if err == nil || !strings.Contains(err.Error(), "interactive terminal") || !strings.Contains(err.Error(), "127.0.0.1") {
				t.Fatalf("args %v: expected interactive TTY rejection with secure input guidance, got: %v", args, err)
			}
			if hits != 0 {
				t.Fatalf("args %v: made %d network requests before rejecting interactive TTY", args, hits)
			}
		}
	})
}

func TestAgentVaultPaginationTargetingAndMalformedRole(t *testing.T) {
	id1 := "vc2_11111111111111111111111111111111"
	id2 := "vc2_22222222222222222222222222222222"

	// T-07: Multi-page --all fetches all pages; non-advancing cursor errors cleanly instead of looping forever.
	t.Run("multi-page --all pagination", func(t *testing.T) {
		pageCalls := 0
		out, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.ListCredentials":
				pageCalls++
				if pageCalls == 1 {
					return map[string]any{
						"items":     []map[string]any{{"connectionId": id1, "category": "shared", "scopeType": "APP_SHARED", "referenceName": "One", "target": "https://a.example", "kind": "secret", "version": 1}},
						"nextAfter": id1,
					}
				}
				if w.body["after"] != id1 {
					t.Errorf("page 2 missing after=%s: %+v", id1, w.body)
				}
				return map[string]any{
					"items": []map[string]any{{"connectionId": id2, "category": "shared", "scopeType": "TENANT_SHARED", "referenceName": "Two", "target": "https://b.example", "kind": "secret", "version": 1}},
				}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "list", "--app", "shop_beta_", "--all", "--output", "json")
		if err != nil || pageCalls != 2 || !strings.Contains(out, id1) || !strings.Contains(out, id2) {
			t.Fatalf("multi-page --all failed: calls=%d out=%s err=%v", pageCalls, out, err)
		}
	})

	t.Run("non-advancing cursor stops cleanly", func(t *testing.T) {
		_, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop_beta_")
			case "secret/v1/vault|Vault.ListCredentials":
				return map[string]any{
					"items":     []map[string]any{{"connectionId": id1, "category": "shared", "referenceName": "One", "target": "https://a.example", "kind": "secret", "version": 1}},
					"nextAfter": id1,
				}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "list", "--app", "shop_beta_", "--after", id1, "--all")
		if err == nil || !strings.Contains(err.Error(), "cursor did not advance") {
			t.Fatalf("expected non-advancing cursor error, got: %v", err)
		}
	})

	// m-09: malformed raw appRole in Meta is rejected even when appKey lacks _beta_ suffix.
	t.Run("malformed raw appRole rejected", func(t *testing.T) {
		_, err := runWave(t, func(w waveRequest) any {
			return map[string]any{
				"key": "shop", "name": "Shop", "type": "Make.App",
				"meta": map[string]any{"appID": "6428", "appRole": "staging"},
			}
		}, "vault", "list", "--app", "shop")
		if err == nil || !strings.Contains(err.Error(), "unsupported appRole") {
			t.Fatalf("expected unsupported appRole error, got: %v", err)
		}
	})

	// Project default targeting resolves apps/dsl/app.yaml -> paired Beta app.
	t.Run("project default targets paired Beta", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if err := os.MkdirAll(filepath.Dir(appDSLPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(appDSLPath, []byte("key: shop\ntype: Make.App\nname: Shop\n"), 0600); err != nil {
			t.Fatal(err)
		}
		var listScope map[string]any
		_, err := runWave(t, func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				key, _ := w.body["key"].(string)
				return vaultMetaHandler(key)
			case "secret/v1/vault|Vault.ListCredentials":
				listScope = w.body
				return map[string]any{"items": []map[string]any{}}
			default:
				t.Fatalf("unexpected request: %+v", w)
				return nil
			}
		}, "vault", "list", "--output", "json")
		if err != nil {
			t.Fatalf("project default vault list failed: %v", err)
		}
		if listScope["appKey"] != "shop_beta_" || listScope["appId"] != "6429" || listScope["appRole"] != "beta" {
			t.Fatalf("expected project default Beta scope, got %+v", listScope)
		}
	})

	// T-07: Explicit Prod app targeting sets ProdWarning=true and sends prod physical appID; personal lifecycle & 503->retry delete.
	t.Run("explicit prod create sets ProdWarning and personal scope + 503->retry delete", func(t *testing.T) {
		origRun := runSecureInputFunc
		defer func() { runSecureInputFunc = origRun }()
		var prodSpec secureinput.SessionSpec
		runSecureInputFunc = func(ctx context.Context, spec secureinput.SessionSpec, _ secureinput.SessionReady, onSubmit secureinput.SubmitHandler) (secureinput.SubmitResult, error) {
			prodSpec = spec
			return onSubmit(ctx, map[string]string{"value": "personal-tok"})
		}
		var createScope map[string]any
		delAttempt := 0
		handler := func(w waveRequest) any {
			switch w.path + "|" + w.action {
			case "meta/v1/app|GetResource":
				return vaultMetaHandler("shop")
			case "secret/v1/vault|Vault.CreateCredential":
				createScope = w.body
				return map[string]any{
					"connectionId": id1, "category": "personal", "scopeType": "USER_PERSONAL",
					"lifecycle": "manual", "referenceName": "MyProdKey", "target": "https://prod.example", "kind": "secret", "version": 1,
				}
			case "secret/v1/vault|Vault.DeleteCredential":
				delAttempt++
				if delAttempt == 1 {
					return waveResponse(503, nil, false)
				}
				return map[string]any{}
			default:
				return errors.New("unexpected: " + w.path + "|" + w.action)
			}
		}
		_, err := runWave(t, handler, "vault", "create", "--app", "shop", "--category", "personal",
			"--name", "MyProdKey", "--target", "https://prod.example", "--kind", "secret", "--no-open-browser", "--output", "json")
		if err != nil {
			t.Fatalf("explicit prod personal create failed: %v", err)
		}
		if !prodSpec.ProdWarning || createScope["appId"] != "6428" || createScope["appRole"] != "prod" {
			t.Fatalf("expected ProdWarning and prod appID=6428, got prodWarning=%v scope=%+v", prodSpec.ProdWarning, createScope)
		}
		// 503 on first delete, then retry succeeds with --yes.
		_, err = runWave(t, handler, "vault", "delete", id1, "--app", "shop", "--category", "personal", "--yes")
		var ve *api.VaultError
		if !errors.As(err, &ve) || ve.Code != 503 {
			t.Fatalf("expected 503 VaultError on first delete, got: %v", err)
		}
		if _, err := runWave(t, handler, "vault", "delete", id1, "--app", "shop", "--category", "personal", "--yes"); err != nil {
			t.Fatalf("retry delete after 503 failed: %v", err)
		}
	})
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

	// Reject secrets & invalid option combos offline (zero network calls).
	bad := [][]string{
		{"vault", "create", "--app", "shop_beta_", "--name", "Bearer eyJhbGciOiJIUzI1NiJ9.eyJ1IjoxfQ.abcdef1234567890", "--target", "https://git.qtech.cn"},
		{"vault", "create", "--app", "shop_beta_", "--name", "ok", "--target", "https://user:pass@git.qtech.cn"},
		{"vault", "create", "--app", "shop_beta_", "--name", "ok", "--target", "https://git.qtech.cn", "--category", "shared", "--scope-type", "USER_PERSONAL"},
		{"vault", "create", "--app", "shop_beta_", "--name", "ok", "--target", "https://git.qtech.cn", "--kind", "secret", "--input", "stdin", "--username", "nope"},
		{"vault", "create", "--app", "shop_beta_", "--name", "ok", "--target", "https://git.qtech.cn", "--target-key", "slot:manual"},
		{"vault", "replace", "vc2_0123456789abcdef0123456789abcdef", "--app", "shop_beta_", "--version", "0"},
		{"vault", "replace", "vc2_0123456789abcdef0123456789abcdef", "--app", "shop_beta_", "--version", "-3"},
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

func TestAgentVaultRealLoopbackSecurePage(t *testing.T) {
	connID := "vc2_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	var gotSecret map[string]any
	handler := func(w waveRequest) any {
		switch w.path + "|" + w.action {
		case "meta/v1/app|GetResource":
			return vaultMetaHandler("shop_beta_")
		case "secret/v1/vault|Vault.CreateCredential":
			gotSecret, _ = w.body["credential"].(map[string]any)
			return map[string]any{
				"connectionId": connID, "category": "shared", "scopeType": "TENANT_SHARED",
				"referenceName": "RealPage", "target": "https://git.qtech.cn", "kind": w.body["kind"], "version": 1,
			}
		default:
			return errors.New("unexpected loopback wave request: " + w.path + "|" + w.action)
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
			html := string(raw)
			if !strings.Contains(html, "TENANT_SHARED") || !strings.Contains(html, "跨应用") {
				pageErrCh <- errors.New("missing TENANT_SHARED scope warning on rendered page")
				return
			}
			m := csrfRe.FindStringSubmatch(html)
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
		"--name", "RealPage", "--target", "https://git.qtech.cn", "--scope-type", "TENANT_SHARED", "--kind", "secret", "--output", "json")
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

func TestAgentBindingInvalidVersionRejectsBeforeReadingStdin(t *testing.T) {
	origFlagStdin := flagStdin
	flagStdin = failingReader{}
	defer func() { flagStdin = origFlagStdin }()

	for _, bArgs := range [][]string{
		{"binding", "add", "demo", "--app", "shop_beta_", "--plugin", "make_model", "--version-policy", "pinned", "--version", "0", "--config-json", "-"},
		{"binding", "update", "demo", "--app", "shop_beta_", "--binding", "b1", "--version", "0", "--config-json", "-"},
	} {
		_, bErr := runWave(t, func(w waveRequest) any {
			t.Fatalf("unexpected network call for invalid binding version: %+v", w)
			return nil
		}, bArgs...)
		if bErr == nil || !strings.Contains(bErr.Error(), "invalid --version") {
			t.Fatalf("args %v: expected invalid --version BEFORE stdin read, got: %v", bArgs, bErr)
		}
	}
}
