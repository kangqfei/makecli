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
				t.Fatalf("decode create: %v", err)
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
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Version == 99 {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 409, "msg": "vault credential version changed", "data": nil})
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

	// Secret reflection redaction check.
	canary := "leak-canary-999"
	_, err = c.CreateVaultCredential(ctx, VaultCreateRequest{
		VaultScope: scope, Category: VaultCategoryShared, ReferenceName: "GitLab", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
		Credential: &VaultCredentialInput{Value: &canary},
	})
	if err == nil || strings.Contains(err.Error(), canary) {
		t.Fatalf("expected redacted error without canary, got: %v", err)
	}

	secretVal := "real-secret-token"
	created, err := c.CreateVaultCredential(ctx, VaultCreateRequest{
		VaultScope: scope, Category: VaultCategoryShared, ReferenceName: "GitLab", Target: "https://git.qtech.cn", Kind: VaultKindSecret,
		Credential: &VaultCredentialInput{Value: &secretVal},
	})
	if err != nil || created.ConnectionID != connID || created.Version != 1 {
		t.Fatalf("CreateVaultCredential: %+v err=%v", created, err)
	}

	// Version conflict -> BusinessConflictError.
	_, err = c.ReplaceVaultCredential(ctx, VaultReplaceRequest{
		VaultScope: scope, Category: VaultCategoryShared, ConnectionID: connID, Version: 99,
		Credential: &VaultCredentialInput{Value: &secretVal},
	})
	var conflictErr *BusinessConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected BusinessConflictError on 409, got: %v", err)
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
