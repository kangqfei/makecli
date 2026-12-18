package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVaultClientCRUDAndSecurityIsolation(t *testing.T) {
	connID := "vc2_0123456789abcdef0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/secret/v1/vault" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.URL.RawQuery != "" {
			t.Errorf("vault must not pass query params, got %q", r.URL.RawQuery)
		}
		if r.Header.Get("X-Dry-Run") != "" {
			t.Errorf("vault must not pass X-Dry-Run")
		}
		if r.Header.Get("X-Make-Source") != "cli" {
			t.Errorf("missing X-Make-Source=cli")
		}
		target := r.Header.Get("X-Make-Target")
		w.Header().Set("Content-Type", "application/json")

		switch target {
		case vaultTargetList:
			if r.Header.Get("X-Make-App-Key") != "demo_beta_" {
				t.Errorf("expected X-Make-App-Key=demo_beta_, got %q", r.Header.Get("X-Make-App-Key"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "success",
				"data": map[string]any{
					"items": []map[string]any{
						{"connectionId": connID, "category": "shared", "referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1},
					},
				},
			})
		case vaultTargetGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "success",
				"data": map[string]any{"connectionId": connID, "category": "shared", "referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 1},
			})
		case vaultTargetCreate:
			var req VaultCreateRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode create: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Credential != nil && req.Credential.Value != nil && *req.Credential.Value == "leak-canary-999" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 400, "msg": "bad value leak-canary-999", "data": nil})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "success",
				"data": map[string]any{"connectionId": connID, "category": req.Category, "referenceName": req.ReferenceName, "target": req.Target, "kind": req.Kind, "version": 1},
			})
		case vaultTargetReplace:
			var req VaultReplaceRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode replace: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if req.Version == 99 {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 409, "msg": "vault credential version changed", "data": nil})
				return
			}
			if req.Version == 50 {
				// Simulate buggy backend returning non-incremented version.
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 200, "msg": "success",
					"data": map[string]any{"connectionId": connID, "category": req.Category, "referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": 50},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "success",
				"data": map[string]any{"connectionId": connID, "category": req.Category, "referenceName": "GitLab", "target": "https://git.qtech.cn", "kind": "secret", "version": req.Version + 1},
			})
		case vaultTargetDelete:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "success", "data": map[string]any{}})
		case vaultTargetListMyAuth:
			if r.Header.Get("X-Make-App-Key") != "" {
				t.Errorf("my-auth list must not carry X-Make-App-Key, got %q", r.Header.Get("X-Make-App-Key"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200, "msg": "success",
				"data": map[string]any{"items": []map[string]any{}},
			})
		case vaultTargetRevokeMyAuth:
			if r.Header.Get("X-Make-App-Key") != "" {
				t.Errorf("my-auth revoke must not carry X-Make-App-Key")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "success", "data": map[string]any{}})
		default:
			t.Errorf("unexpected target %q", target)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "tok", WithAppRole(RoleBeta), WithDryRun(true))
	ctx := context.Background()
	scope := VaultScope{AppID: "6429", AppKey: "demo_beta_", AppRole: RoleBeta}

	list, err := c.ListVaultCredentials(ctx, VaultListRequest{VaultScope: scope, Category: VaultCategoryShared})
	if err != nil || len(list.Items) != 1 || list.Items[0].ConnectionID != connID {
		t.Fatalf("ListVaultCredentials: %+v err=%v", list, err)
	}

	got, err := c.GetVaultCredential(ctx, scope, VaultCategoryShared, connID)
	if err != nil || got.Version != 1 {
		t.Fatalf("GetVaultCredential: %+v err=%v", got, err)
	}

	// Secret reflection redaction check (both Error() string and structured VaultError.Message).
	canary := "leak-canary-999"
	_, err = c.CreateVaultCredential(ctx, VaultCreateRequest{
		VaultScope: scope, Category: VaultCategoryShared, ReferenceName: "GitLab", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
		Credential: &VaultCredentialInput{Value: &canary},
	})
	var ve *VaultError
	if !errors.As(err, &ve) || ve.Code != 400 || strings.Contains(err.Error(), canary) || strings.Contains(ve.Message, canary) {
		t.Fatalf("expected redacted VaultError without canary, got: err=%v ve=%+v", err, ve)
	}

	secretVal := "real-secret-token"
	created, err := c.CreateVaultCredential(ctx, VaultCreateRequest{
		VaultScope: scope, Category: VaultCategoryShared, ReferenceName: "GitLab", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
		Credential: &VaultCredentialInput{Value: &secretVal},
	})
	if err != nil || created.ConnectionID != connID || created.Version != 1 {
		t.Fatalf("CreateVaultCredential: %+v err=%v", created, err)
	}

	// Version conflict -> BusinessConflictError + structured VaultError (code 409).
	_, err = c.ReplaceVaultCredential(ctx, VaultReplaceRequest{
		VaultScope: scope, Category: VaultCategoryShared, ConnectionID: connID, Version: 99,
		Credential: &VaultCredentialInput{Value: &secretVal},
	})
	var conflictErr *BusinessConflictError
	if !errors.As(err, &conflictErr) || !errors.As(err, &ve) || ve.Code != 409 || ve.Target != vaultTargetReplace {
		t.Fatalf("expected BusinessConflictError + VaultError(409), got: %v", err)
	}

	// Non-incremented version in replace receipt must fail.
	_, err = c.ReplaceVaultCredential(ctx, VaultReplaceRequest{
		VaultScope: scope, Category: VaultCategoryShared, ConnectionID: connID, Version: 50,
		Credential: &VaultCredentialInput{Value: &secretVal},
	})
	if err == nil || !strings.Contains(err.Error(), "版本号未递增") {
		t.Fatalf("expected version-not-incremented error, got: %v", err)
	}

	replaced, err := c.ReplaceVaultCredential(ctx, VaultReplaceRequest{
		VaultScope: scope, Category: VaultCategoryShared, ConnectionID: connID, Version: 1,
		Credential: &VaultCredentialInput{Value: &secretVal},
	})
	if err != nil || replaced.Version != 2 {
		t.Fatalf("ReplaceVaultCredential: %+v err=%v", replaced, err)
	}

	if err := c.DeleteVaultCredential(ctx, scope, VaultCategoryShared, connID); err != nil {
		t.Fatalf("DeleteVaultCredential: %v", err)
	}
	if myList, err := c.ListMyVaultAuthorizations(ctx, "", nil, ""); err != nil || len(myList.Items) != 0 {
		t.Fatalf("ListMyVaultAuthorizations: %+v err=%v", myList, err)
	}
	if err := c.RevokeMyVaultAuthorization(ctx, connID); err != nil {
		t.Fatalf("RevokeMyVaultAuthorization: %v", err)
	}
}

func TestVaultClientErrorMatrixAndEmptyDataGuard(t *testing.T) {
	connID := "vc2_0123456789abcdef0123456789abcdef"
	scope := VaultScope{AppID: "6429", AppKey: "demo_beta_", AppRole: RoleBeta}

	cases := []struct {
		name       string
		envelope   string
		checkError func(t *testing.T, err error)
	}{
		{
			name:     "401 maps to ErrAuthFailed + VaultError",
			envelope: `{"code":401,"msg":"unauthenticated","data":null}`,
			checkError: func(t *testing.T, err error) {
				var ve *VaultError
				if !errors.Is(err, ErrAuthFailed) || !errors.As(err, &ve) || ve.Code != 401 {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name:     "403 maps to VaultError(403)",
			envelope: `{"code":403,"msg":"forbidden","data":null}`,
			checkError: func(t *testing.T, err error) {
				var ve *VaultError
				if !errors.As(err, &ve) || ve.Code != 403 {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name:     "404 maps to ErrNotFound + VaultError",
			envelope: `{"code":404,"msg":"not found","data":null}`,
			checkError: func(t *testing.T, err error) {
				var ve *VaultError
				if !errors.Is(err, ErrNotFound) || !errors.As(err, &ve) || ve.Code != 404 {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name:     "503 maps to VaultError(503)",
			envelope: `{"code":503,"msg":"openbao unavailable","data":null}`,
			checkError: func(t *testing.T, err error) {
				var ve *VaultError
				if !errors.As(err, &ve) || ve.Code != 503 {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name:     "200 with null data rejected for list/get",
			envelope: `{"code":200,"msg":"ok","data":null}`,
			checkError: func(t *testing.T, err error) {
				if err == nil || !strings.Contains(err.Error(), "缺少 data") {
					t.Fatalf("expected missing data error, got %v", err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.envelope))
			}))
			defer srv.Close()
			c := New(srv.URL, "tok")
			_, err := c.GetVaultCredential(context.Background(), scope, VaultCategoryShared, connID)
			tc.checkError(t, err)
		})
	}

	// Empty {} without items must fail for list & my-auth list (m-12), and replace missing version must fail (T-02).
	t.Run("list rejects empty object without items", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{}}`))
		}))
		defer srv.Close()
		c := New(srv.URL, "tok")
		if _, err := c.ListVaultCredentials(context.Background(), VaultListRequest{VaultScope: scope, Category: VaultCategoryShared}); err == nil || !strings.Contains(err.Error(), "缺少 items") {
			t.Fatalf("ListVaultCredentials expected missing items error, got %v", err)
		}
		if _, err := c.ListMyVaultAuthorizations(context.Background(), "", nil, ""); err == nil || !strings.Contains(err.Error(), "缺少 items") {
			t.Fatalf("ListMyVaultAuthorizations expected missing items error, got %v", err)
		}
	})

	t.Run("replace rejects receipt missing version field", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"msg":"ok","data":{"connectionId":"` + connID + `","category":"shared"}}`))
		}))
		defer srv.Close()
		c := New(srv.URL, "tok")
		v := "secret-val"
		if _, err := c.ReplaceVaultCredential(context.Background(), VaultReplaceRequest{
			VaultScope: scope, Category: VaultCategoryShared, ConnectionID: connID, Version: 1,
			Credential: &VaultCredentialInput{Value: &v},
		}); err == nil || !strings.Contains(err.Error(), "版本号未递增") {
			t.Fatalf("expected missing version error, got %v", err)
		}
	})
}

func TestPatchBindingContextCancellationAndRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 400,
			"msg":  "invalid appSecret canary-bind-secret-999",
			"data": map[string]any{"reason": "invalid_config"},
		})
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	cfg := map[string]any{"appId": "cli_1", "appSecret": "canary-bind-secret-999"}
	_, err := c.PatchBindingContext(context.Background(), BindingPatch{
		BindingMutation: BindingMutation{BindingTarget: BindingTarget{AppKey: "shop", AgentKey: "demo", PluginKey: "channel_feishu"}},
		Config:          &cfg,
	})
	var ae *AgentError
	if !errors.As(err, &ae) || strings.Contains(err.Error(), "canary-bind-secret-999") || strings.Contains(ae.Message, "canary-bind-secret-999") {
		t.Fatalf("expected redacted structured AgentError from PatchBindingContext, got err=%v ae=%+v", err, ae)
	}

	// Cancelled context fails promptly without hanging.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.PatchBindingContext(ctx, BindingPatch{
		BindingMutation: BindingMutation{BindingTarget: BindingTarget{AppKey: "shop", AgentKey: "demo", PluginKey: "channel_feishu"}},
		Config:          &cfg,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}
